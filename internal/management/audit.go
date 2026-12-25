package management

import (
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

const auditSchema = `
ALTER TABLE audit ADD COLUMN object_type TEXT NOT NULL DEFAULT '';
ALTER TABLE audit ADD COLUMN actor_type TEXT NOT NULL DEFAULT '';
ALTER TABLE audit ADD COLUMN trace_id TEXT NOT NULL DEFAULT '';
ALTER TABLE audit ADD COLUMN changes TEXT NOT NULL DEFAULT '[]';
CREATE INDEX audit_tenant_timeline ON audit(tenant,created DESC,id DESC);
CREATE INDEX audit_tenant_object ON audit(tenant,target,created DESC,id DESC);
`

type auditChange struct {
	Field  string  `json:"field"`
	Before *string `json:"before"`
	After  *string `json:"after"`
}

type auditEntry struct {
	ID         string        `json:"id"`
	Occurred   string        `json:"occurred_at"`
	Actor      string        `json:"actor_id"`
	ActorType  string        `json:"actor_type"`
	Action     string        `json:"action"`
	ObjectType string        `json:"object_type"`
	ObjectID   string        `json:"object_id"`
	Reason     *string       `json:"reason"`
	Trace      string        `json:"trace_id"`
	Changes    []auditChange `json:"changes"`
}

type auditPage struct {
	Items   []auditEntry `json:"items"`
	Cursor  *string      `json:"next_cursor"`
	HasMore bool         `json:"has_more"`
}

func auditLimit(value sql.NullInt64) *string {
	if !value.Valid {
		return nil
	}
	return protocol.OptionalString(amount(value.Int64))
}

func auditBool(field string, before, after bool) auditChange {
	return auditChange{field, protocol.OptionalString(strconv.FormatBool(before)), protocol.OptionalString(strconv.FormatBool(after))}
}

func auditField(field, before, after string) auditChange {
	return auditChange{field, protocol.OptionalString(before), protocol.OptionalString(after)}
}

func auditMutation(tx *sql.Tx, w http.ResponseWriter, i Identity, action, kind, target, reason string, changes ...auditChange) error {
	if changes == nil {
		changes = []auditChange{}
	}
	actor, actorType := i.Member, "user"
	if i.Device != "" {
		actor, actorType = i.Device, "device"
	} else if i.Role == "system" {
		actorType = "service"
	}
	reason = strings.TrimSpace(reason)
	if utf8.RuneCountInString(reason) > 2000 {
		reason = string([]rune(reason)[:2000])
	}
	_, err := tx.Exec(`INSERT INTO audit(id,tenant,actor,action,target,detail,created,object_type,actor_type,trace_id,changes)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, uuid.NewString(), i.Tenant, actor, action, target, reason,
		time.Now().Unix(), kind, actorType, w.Header().Get("X-Request-Id"), j(changes))
	return err
}

func (s *Server) auditDenied(w http.ResponseWriter, r *http.Request, i Identity, operation string) error {
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.lockPortal(r, tx, i); err != nil {
		return err
	}
	if err = auditMutation(tx, w, i, "permission.denied", "tenant", i.Tenant, "当前角色无权执行",
		auditField("operation", "", operation)); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	return denied
}

const auditColumns = `id,actor,action,target,detail,created,object_type,actor_type,trace_id,changes`

func readAuditEntry(rows *sql.Rows, tenant string) (auditEntry, error) {
	var e auditEntry
	var detail, changes string
	var created int64
	if err := rows.Scan(&e.ID, &e.Actor, &e.Action, &e.ObjectID, &detail, &created, &e.ObjectType, &e.ActorType, &e.Trace, &changes); err != nil {
		return e, err
	}
	e.Occurred = at(created)
	if e.ObjectType == "" {
		// Older records did not identify which parts of detail were safe to expose.
		e.ObjectType, _, _ = strings.Cut(e.Action, ".")
		e.ActorType = "user"
		if e.ObjectID == "tenant" {
			e.ObjectType, e.ObjectID = "tenant", tenant
		}
		if !validUUID(e.ObjectID) {
			e.ObjectType, e.ObjectID = "operation", e.ID
		}
	} else {
		e.Reason = protocol.OptionalString(detail)
	}
	if err := json.Unmarshal([]byte(changes), &e.Changes); err != nil {
		return e, err
	}
	return e, nil
}

type auditQueryer interface {
	queryer
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

const auditScope = `tenant=$1 AND ($2='' OR (
	(target=$2 AND action IN ('support.open','support.grant','support.revoke','support.collect_diagnostics','support.validate_sample','support.verify_result'))
	OR (action IN ('support.diagnostic.delete','support.diagnostic.ticket','support.diagnostic.download')
		AND EXISTS(SELECT 1 FROM support_diagnostic_packages p WHERE p.id=audit.target AND p.support_case=$2))))`

func listAuditPage(r *http.Request, db auditQueryer, tenant, scope string) (auditPage, error) {
	var page auditPage
	q := r.URL.Query()
	actor, action, cursor := q.Get("actor_id"), q.Get("action"), q.Get("cursor")
	if actor != "" && !validUUID(actor) || cursor != "" && !validUUID(cursor) || utf8.RuneCountInString(action) > 120 {
		return page, invalid
	}
	limit := 50
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			return page, invalid
		}
		limit = n
	}
	start, since, err := usageBoundary(q.Get("start_at"))
	if err != nil {
		return page, err
	}
	end, until, err := usageBoundary(q.Get("end_at"))
	if err != nil || (!start.IsZero() && !end.IsZero() && !end.After(start)) {
		return page, invalid
	}
	const filter = auditScope + ` AND ($3='' OR actor=$3) AND ($4='' OR action=$4)
		AND (NOT $5 OR created>=$6) AND (NOT $7 OR created<$8)`
	args := []any{tenant, scope, actor, action, !start.IsZero(), since, !end.IsZero(), until}
	var before, order int64
	if cursor != "" {
		err = db.QueryRowContext(r.Context(), "SELECT created,rowid FROM audit WHERE "+filter+" AND id=$9", append(args, cursor)...).Scan(&before, &order)
		if err != nil {
			return page, err
		}
	}
	rows, err := db.QueryContext(r.Context(), "SELECT "+auditColumns+" FROM audit WHERE "+filter+`
		AND (NOT $9 OR created<$10 OR (created=$10 AND rowid<$11)) ORDER BY created DESC,rowid DESC LIMIT $12`,
		append(args, cursor != "", before, order, limit+1)...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	page.Items = make([]auditEntry, 0, limit)
	for rows.Next() {
		if len(page.Items) == limit {
			page.HasMore = true
			page.Cursor = &page.Items[limit-1].ID
			break
		}
		e, err := readAuditEntry(rows, tenant)
		if err != nil {
			return page, err
		}
		page.Items = append(page.Items, e)
	}
	return page, rows.Err()
}

func (s *Server) auditEvents(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	page, err := listAuditPage(r, s.DB, i.Tenant, "")
	if err != nil {
		return err
	}
	respond(w, 200, page)
	return nil
}

func (s *Server) supportAuditEvents(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() && !i.SupportOperator() {
		return denied
	}
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.lockPortal(r, tx, i); err != nil {
		return err
	}
	var id string
	err = tx.QueryRowContext(r.Context(), `SELECT c.id FROM support_cases c WHERE c.id=$1 AND c.tenant=$2 AND ($3 OR EXISTS(
		SELECT 1 FROM support_case_grants g WHERE g.support_case=c.id AND g.operator=$4 AND g.expires>$5))`,
		r.PathValue("id"), i.Tenant, i.Admin(), i.Member, time.Now().Unix()).Scan(&id)
	if err != nil {
		return err
	}
	page, err := listAuditPage(r, tx, i.Tenant, id)
	if err != nil {
		return err
	}
	if i.SupportOperator() {
		if err = auditMutation(tx, w, i, "support.audit.read", "support_case", id, "在有效工单授权范围内查阅"); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	respond(w, 200, page)
	return nil
}

func exportAudit(ctx context.Context, tx *sql.Tx, tenant string, since, until int64) ([]byte, error) {
	rows, err := tx.QueryContext(ctx, "SELECT "+auditColumns+` FROM audit
		WHERE tenant=$1 AND ($2=0 OR created>=$2) AND ($3=0 OR created<$3) ORDER BY created,rowid`, tenant, since, until)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out exportBuffer
	_, _ = out.WriteString("\uFEFF")
	writer := csv.NewWriter(&out)
	if err = writer.Write([]string{"id", "occurred_at", "actor_id", "actor_type", "action", "object_type", "object_id", "reason", "trace_id", "changes"}); err != nil {
		return nil, err
	}
	for rows.Next() {
		e, err := readAuditEntry(rows, tenant)
		if err != nil {
			return nil, err
		}
		reason := ""
		if e.Reason != nil {
			reason = exportCell("reason", *e.Reason)
		}
		if err = writer.Write([]string{e.ID, e.Occurred, e.Actor, e.ActorType, e.Action, e.ObjectType, e.ObjectID, reason, e.Trace, j(e.Changes)}); err != nil {
			return nil, err
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	writer.Flush()
	return out.Bytes(), writer.Error()
}
