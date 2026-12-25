package management

import (
	"context"
	"database/sql"
	"fmt"
	"math/big"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/database"
	"github.com/google/uuid"
)

const usageStatementSchema = `
CREATE INDEX usage_tenant_order ON usage_requests(tenant,created);
CREATE INDEX usage_member_order ON usage_requests(tenant,member,created);
CREATE INDEX usage_tenant_route ON usage_requests(tenant,route);
CREATE INDEX adjustments_by_source ON adjustments(tenant,correction,id);
`

const usageStatementColumns = `u.id,u.member,u.device,u.route,u.month,u.price_id,u.state,u.member_name,u.department_id,u.department_name,
	u.reserved,u.amount,u.input_tokens,u.cached_tokens,u.output_tokens,u.reasoning_tokens,u.created,u.rowid,COALESCE(o.created,e.created),
    u.channel_id,COALESCE(NULLIF(ch.display_name,''),ch.public_name,''),u.channel_group,u.source_kind,u.endpoint,u.stream,
    u.cache_creation_tokens,u.standard_micro,u.wholesale_micro,u.latency_ms,u.ttft_ms,u.http_status,u.error_code,u.failover_attempts,
    COALESCE(NULLIF(u.department_id,''),m_dept.department,''),u.skill_slug,u.skill_version`

const usageStatementFrom = ` FROM usage_requests u
    LEFT JOIN dynamic_model_channels ch ON ch.tenant=u.tenant AND ch.id=u.channel_id
    LEFT JOIN members m_dept ON m_dept.tenant=u.tenant AND m_dept.id=u.member
	LEFT JOIN usage_settlement_outbox o ON o.request_id=u.id AND o.state='settled'
	LEFT JOIN wallet_entries e ON e.tenant=u.tenant AND e.source=u.id AND e.kind='usage'`

type usageTuple struct {
	Created, Order int64
}

type usageRow struct {
	usageTuple
	SkillSlug, SkillVersion                                                                             string
	ID, Member, Device, Model, Month, Price, State                                                      string
	MemberName, DepartmentID, DepartmentName                                                            string
	Reserved                                                                                            int64
	Settled, Input, Cached, Output, Reasoning, Closed                                                   sql.NullInt64
	ChannelID, ChannelName, ChannelGroup, SourceKind, Endpoint, ErrorCode, EffectiveDepartment          string
	Stream                                                                                              bool
	CacheCreationTokens, StandardMicro, WholesaleMicro, LatencyMS, TTFTMS, HTTPStatus, FailoverAttempts int64
}

func readUsageRow(row interface{ Scan(...any) error }) (usageRow, error) {
	var u usageRow
	err := row.Scan(&u.ID, &u.Member, &u.Device, &u.Model, &u.Month, &u.Price, &u.State, &u.MemberName, &u.DepartmentID, &u.DepartmentName,
		&u.Reserved, &u.Settled, &u.Input, &u.Cached, &u.Output, &u.Reasoning, &u.Created, &u.Order, &u.Closed,
		&u.ChannelID, &u.ChannelName, &u.ChannelGroup, &u.SourceKind, &u.Endpoint, &u.Stream, &u.CacheCreationTokens,
		&u.StandardMicro, &u.WholesaleMicro, &u.LatencyMS, &u.TTFTMS, &u.HTTPStatus, &u.ErrorCode, &u.FailoverAttempts, &u.EffectiveDepartment, &u.SkillSlug, &u.SkillVersion)
	return u, err
}

func numberIfKnown(v sql.NullInt64) any {
	if v.Valid {
		return v.Int64
	}
	return nil
}

func billingPriceID(model, label string) string {
	if validUUID(label) {
		return label
	}
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("YUE/billing-price/"+j([]string{model, label}))).String()
}

func (u usageRow) contract(tenant string, adjusted *big.Int) map[string]any {
	var done, settled any
	if u.State == "settled" {
		if u.Settled.Valid {
			settled = amount(u.Settled.Int64)
		}
		if u.Closed.Valid {
			done = at(u.Closed.Int64)
		}
	}
	record := map[string]any{
		"request_id": u.ID, "member_id": u.Member, "device_id": nullable(u.Device), "model_id": makeModelID(u.Model), "model_name": u.Model,
		"price_version_id": billingPriceID(u.Model, u.Price), "period_id": budgetPeriodID(tenant, "member", u.Member, u.Month),
		"state": u.State, "input_tokens_total": numberIfKnown(u.Input), "input_cached_tokens": numberIfKnown(u.Cached), "output_tokens_total": numberIfKnown(u.Output),
		"reserved_micro": amount(u.Reserved), "settled_micro": settled, "adjustment_micro": adjusted.String(), "admitted_at": at(u.Created), "settled_at": done,
	}
	if u.SkillSlug != "" {
		record["skill_slug"], record["skill_version"] = u.SkillSlug, u.SkillVersion
	}
	return record
}

func (u usageRow) statement(tenant string, adjusted *big.Int, showWholesale bool) map[string]any {
	record := u.contract(tenant, adjusted)
	record["channel_id"], record["channel_name"], record["channel_group"] = u.ChannelID, u.ChannelName, u.ChannelGroup
	record["source_kind"], record["endpoint"], record["stream"] = u.SourceKind, firstNonEmptyString(u.Endpoint, "/v1/responses"), u.Stream
	record["cache_creation_tokens"], record["standard_micro"] = u.CacheCreationTokens, u.StandardMicro
	if showWholesale {
		record["wholesale_micro"] = u.WholesaleMicro
	}
	record["latency_ms"], record["ttft_ms"], record["http_status"] = u.LatencyMS, u.TTFTMS, u.HTTPStatus
	record["error_code"], record["failover_attempts"] = u.ErrorCode, u.FailoverAttempts
	record["model"], record["month"], record["price_version"] = u.Model, u.Month, u.Price
	record["member_name"], record["department_id"], record["department_name"] = u.MemberName, u.DepartmentID, u.DepartmentName
	record["output_reasoning_tokens_subset"] = numberIfKnown(u.Reasoning)
	record["reservation_micro_cny"], record["created"] = amount(u.Reserved), at(u.Created)
	var charged, net any
	if u.Settled.Valid {
		charged = amount(u.Settled.Int64)
		if u.State == "settled" {
			net = new(big.Int).Sub(big.NewInt(u.Settled.Int64), adjusted).String()
		}
	}
	record["charge_micro_cny"], record["net_charge_micro"] = charged, net
	return record
}

func canViewTenantUsage(i Identity) bool { return tenantUsageAccess(i) || i.TenantOperator() }

func tenantUsageAccess(i Identity) bool { return i.Admin() || i.Role == "ops" || i.Role == "finance" }

type usageFilter struct {
	Tenant, Viewer, Role, Member, ModelID, State, DepartmentID string
	Start, End                                                 string
}

func (s *Server) usageFilter(r *http.Request, i Identity) (usageFilter, error) {
	q := r.URL.Query()
	f := usageFilter{Tenant: i.Tenant, Viewer: i.Member, Role: i.Role, Member: q.Get("member_id"), ModelID: q.Get("model_id"),
		State: q.Get("state")}
	var err error
	f.Start, err = usageTimeInput(q, "start", i.billingLocation())
	if err != nil {
		return f, err
	}
	f.End, err = usageTimeInput(q, "end", i.billingLocation())
	if err != nil {
		return f, err
	}
	if (f.Member != "" && !validUUID(f.Member)) || (f.ModelID != "" && !validUUID(f.ModelID)) {
		return f, invalid
	}
	switch f.State {
	case "", "received", "reserved", "dispatched", "pending_usage", "settled", "released", "reconciliation_required":
	default:
		return f, invalid
	}
	f.DepartmentID, err = i.departmentScope(q.Get("department_id"))
	if err != nil {
		return f, err
	}
	if i.DeptAdmin() {
		if f.Member != "" {
			err = i.requireDepartmentMember(r.Context(), s.readDB(), f.Member)
		}
		return f, err
	}
	if !canViewTenantUsage(i) {
		if f.Member != "" && f.Member != i.Member {
			return f, notFound
		}
		f.Member = i.Member
	} else if f.Member != "" {
		var id string
		if err := s.readDB().QueryRowContext(r.Context(), "SELECT id FROM members WHERE tenant=$1 AND id=$2", i.Tenant, f.Member).Scan(&id); err != nil {
			return f, err
		}
	}
	return f, nil
}

func usageBoundary(raw string) (time.Time, int64, error) {
	if raw == "" {
		return time.Time{}, 0, nil
	}
	v, err := queryTime(raw, time.Time{})
	if err != nil || len(raw) > len("2006-01-02T15:04:05.000000Z") || strings.Contains(raw, ",") {
		return time.Time{}, 0, invalid
	}
	second := v.Unix()
	if v.Nanosecond() != 0 {
		second++
	}
	return v, second, nil
}

func (s *Server) usagePosition(f usageFilter, cursor string) (usageTuple, error) {
	var pos usageTuple
	if cursor != "" {
		if err := s.readPageCursor("usage-page", f, cursor, &pos); err != nil || pos.Order < 1 {
			return pos, invalid
		}
	}
	return pos, nil
}

func (s *Server) makeUsageCursor(f usageFilter, pos usageTuple) string {
	return s.pageCursor("usage-page", f, pos)
}

type usageModel struct {
	ID   string `json:"model_id"`
	Name string `json:"model_name"`
}

func usageModels(ctx context.Context, db *sql.DB, tenant, member string) ([]usageModel, error) {
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT route FROM usage_requests WHERE tenant=$1 AND ($2='' OR member=$2) ORDER BY route`, tenant, member)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	models := make([]usageModel, 0)
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			return nil, err
		}
		models = append(models, usageModel{ID: makeModelID(name), Name: name})
	}
	return models, rows.Err()
}

func (s *Server) usageReadTx(ctx context.Context) (*sql.Tx, error) {
	if s.dialect == database.PostgreSQL {
		return s.readDB().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	}
	return s.readDB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
}

func (s *Server) usage(w http.ResponseWriter, r *http.Request, i Identity) error {
	ctx := r.Context()
	w.Header().Add("Vary", "Accept")
	accept, _, _ := mime.ParseMediaType(r.Header.Get("Accept"))
	contract := accept == "application/json"
	limit := 100
	if contract {
		limit = 20
	}
	q := r.URL.Query()
	if value := q.Get("limit"); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > 100 {
			return invalid
		}
		limit = n
	}
	f, err := s.usageFilter(r, i)
	if err != nil {
		return err
	}
	start, since, err := usageBoundary(f.Start)
	if err != nil {
		return err
	}
	end, until, err := usageBoundary(f.End)
	if err != nil || (f.Start != "" && f.End != "" && !end.After(start)) {
		return invalid
	}
	pos, err := s.usagePosition(f, q.Get("cursor"))
	if err != nil {
		return err
	}
	model := ""
	if f.ModelID != "" {
		models, err := usageModels(ctx, s.readDB(), i.Tenant, f.Member)
		if err != nil {
			return err
		}
		for _, m := range models {
			if m.ID == f.ModelID {
				model = m.Name
				break
			}
		}
		if model == "" {
			writeUsagePage(w, nil, nil, contract)
			return nil
		}
	}

	tx, err := s.usageReadTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT `+usageStatementColumns+usageStatementFrom+`
		WHERE u.tenant=$1 AND ($2='' OR u.member=$2) AND ($3='' OR u.route=$3) AND ($4='' OR u.state=$4)
		AND (NOT $5 OR u.created>=$6) AND (NOT $7 OR u.created<$8)
		AND (CAST($9 AS BIGINT)=0 OR u.created<$10 OR (u.created=$10 AND u.rowid<$9))
		AND ($12='' OR ($12='unassigned' AND u.department_id='' AND COALESCE(m_dept.department,'')='')
            OR u.department_id=$12 OR (u.department_id='' AND m_dept.department=$12))
        ORDER BY u.created DESC,u.rowid DESC LIMIT $11`, i.Tenant, f.Member, model, f.State, f.Start != "", since, f.End != "", until,
		pos.Order, pos.Created, limit+1, f.DepartmentID)
	if err != nil {
		return err
	}
	page := make([]usageRow, 0, limit+1)
	for rows.Next() {
		row, err := readUsageRow(rows)
		if err != nil {
			rows.Close()
			return err
		}
		page = append(page, row)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	var next *string
	if len(page) > limit {
		page = page[:limit]
		cursor := s.makeUsageCursor(f, page[len(page)-1].usageTuple)
		next = &cursor
	}
	ids := make([]string, 0, len(page))
	for _, row := range page {
		ids = append(ids, row.ID)
	}
	corrections, err := usageCorrections(ctx, tx, i.Tenant, ids, false)
	if err != nil {
		return err
	}
	showWholesale := s.canSeeTenantWholesale(i)
	items := make([]map[string]any, 0, len(page))
	for _, row := range page {
		adjusted := corrections[row.ID].Total
		if contract {
			if !adjusted.IsInt64() {
				return fault{503, "BILLING_TOTAL_OUT_OF_RANGE", "调整合计超出账单范围，请核对原始更正流水"}
			}
			items = append(items, row.contract(i.Tenant, &adjusted))
		} else {
			items = append(items, row.statement(i.Tenant, &adjusted, showWholesale))
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	writeUsagePage(w, items, next, contract)
	return nil
}

func writeUsagePage(w http.ResponseWriter, items []map[string]any, next *string, contract bool) {
	if items == nil {
		items = []map[string]any{}
	}
	result := map[string]any{"items": items, "next_cursor": next}
	if contract {
		result["has_more"] = next != nil
	}
	respond(w, http.StatusOK, result)
}

type usageCorrection struct {
	ID      string `json:"adjustment_id"`
	Source  string `json:"correction_of"`
	Amount  string `json:"signed_amount_micro"`
	Reason  string `json:"reason,omitempty"`
	Created string `json:"created_at"`
}

type usageCorrectionSet struct {
	Total big.Int
	Lines []usageCorrection
}

const correctionLinks = `links(root,id) AS (
	SELECT id,id FROM selected
	UNION
	SELECT l.root,a.id FROM links l JOIN adjustments a ON a.tenant=$1 AND a.correction=l.id
)`

func usageCorrections(ctx context.Context, tx *sql.Tx, tenant string, ids []string, history bool) (map[string]usageCorrectionSet, error) {
	out := make(map[string]usageCorrectionSet, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	bind := make([]string, 0, len(ids))
	args := []any{tenant}
	for _, id := range ids {
		args = append(args, id)
		bind = append(bind, "$"+strconv.Itoa(len(args)))
	}
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(`WITH RECURSIVE selected AS (
		SELECT id FROM usage_requests WHERE tenant=$1 AND id IN (%s)
	), `+correctionLinks+`
	SELECT l.root,a.id,a.correction,a.amount,a.reason,a.created FROM links l
	JOIN adjustments a ON a.tenant=$1 AND a.id=l.id
	LEFT JOIN wallet_entries e ON e.tenant=$1 AND e.source=a.id AND e.kind='adjustment'
	WHERE l.root<>l.id ORDER BY a.created,COALESCE(e.rowid,0),a.id`, strings.Join(bind, ",")), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var root string
		var amountMicro, created int64
		var line usageCorrection
		if err = rows.Scan(&root, &line.ID, &line.Source, &amountMicro, &line.Reason, &created); err != nil {
			return nil, err
		}
		entry := out[root]
		entry.Total.Add(&entry.Total, big.NewInt(amountMicro))
		if history {
			line.Amount, line.Created = amount(amountMicro), at(created)
			entry.Lines = append(entry.Lines, line)
		}
		out[root] = entry
	}
	return out, rows.Err()
}

func (s *Server) usageStatement(w http.ResponseWriter, r *http.Request, i Identity) error {
	id := r.PathValue("id")
	if !validUUID(id) {
		return invalid
	}
	ctx := r.Context()
	tx, err := s.usageReadTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	u, err := readUsageRow(tx.QueryRowContext(ctx, `SELECT `+usageStatementColumns+usageStatementFrom+`
		WHERE u.tenant=$1 AND u.id=$2 AND (u.member=$3 OR $4)`, i.Tenant, id, i.Member, canViewTenantUsage(i) || i.DeptAdmin()))
	if err != nil {
		return err
	}
	if i.DeptAdmin() && (i.Department == "" || (u.Member != i.Member && !i.CanManageDepartment(u.EffectiveDepartment))) {
		return denied
	}
	corrections, err := usageCorrections(ctx, tx, i.Tenant, []string{id}, true)
	if err != nil {
		return err
	}
	c := corrections[id]
	if c.Lines == nil {
		c.Lines = []usageCorrection{}
	}
	if !canViewTenantUsage(i) {
		for n := range c.Lines {
			c.Lines[n].Reason = ""
		}
	}
	record := u.statement(i.Tenant, &c.Total, s.canSeeTenantWholesale(i))
	record["corrections"] = c.Lines
	if err = tx.Commit(); err != nil {
		return err
	}
	respond(w, http.StatusOK, record)
	return nil
}

func (s *Server) usageOptions(w http.ResponseWriter, r *http.Request, i Identity) error {
	ctx := r.Context()
	member := i.Member
	if tenantUsageAccess(i) {
		member = ""
	}
	models, err := usageModels(ctx, s.readDB(), i.Tenant, member)
	if err != nil {
		return err
	}
	members := make([]map[string]string, 0)
	if member == "" {
		rows, err := s.readDB().QueryContext(ctx, `SELECT DISTINCT m.id,m.name FROM members m JOIN usage_requests u ON u.tenant=m.tenant AND u.member=m.id
			WHERE m.tenant=$1 ORDER BY m.name,m.id`, i.Tenant)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, name string
			if err = rows.Scan(&id, &name); err != nil {
				return err
			}
			members = append(members, map[string]string{"member_id": id, "display_name": name})
		}
		if err = rows.Err(); err != nil {
			return err
		}
	}
	respond(w, http.StatusOK, map[string]any{"models": models, "members": members})
	return nil
}
