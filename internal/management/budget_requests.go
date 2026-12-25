package management

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/edition"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

const budgetRequestPolicySchema = `
ALTER TABLE budget_requests ADD COLUMN applies_to TEXT NOT NULL DEFAULT '';
ALTER TABLE budget_requests ADD COLUMN target_month TEXT NOT NULL DEFAULT '';
ALTER TABLE budget_requests ADD COLUMN unlimited INTEGER NOT NULL DEFAULT 0 CHECK(unlimited IN (0,1));
CREATE INDEX budget_requests_tenant_created ON budget_requests(tenant,created,id);
`

const budgetApplicationColumns = `b.id,b.member,m.name,b.amount,b.reason,b.state,b.created,b.applies_to,b.target_month,b.unlimited,m.department`

type budgetApplication struct {
	ID        string  `json:"id"`
	Member    string  `json:"member_id"`
	Target    *string `json:"target_limit_micro"`
	Applies   string  `json:"applies_to"`
	Period    *string `json:"period_id"`
	Status    string  `json:"status"`
	Reason    string  `json:"reason"`
	Version   int64   `json:"version"`
	CreatedAt string  `json:"created_at"`

	name, targetMonth, department string
	created                       int64
	legacy                        bool
}

func readBudgetApplication(row interface{ Scan(...any) error }, tenant string, now time.Time, zone *time.Location) (budgetApplication, error) {
	var b budgetApplication
	var requested int64
	var unlimited bool
	if err := row.Scan(&b.ID, &b.Member, &b.name, &requested, &b.Reason, &b.Status, &b.created, &b.Applies, &b.targetMonth, &unlimited, &b.department); err != nil {
		return b, err
	}
	if !unlimited {
		b.Target = protocol.OptionalString(amount(requested))
	}
	b.legacy = b.Applies == ""
	if b.legacy {
		b.Applies = currentBudgetPeriod
		b.targetMonth = budgetStart(time.Unix(b.created, 0), currentBudgetPeriod, zone).Format("2006-01")
	}
	b.setPeriod(tenant)
	b.CreatedAt, b.Version = at(b.created), 1
	if b.Status == "pending" &&
		budgetStart(now, b.Applies, zone).Format("2006-01") != b.targetMonth {
		b.Status = "expired"
	}
	if b.Status != "pending" {
		b.Version = 2
	}
	return b, nil
}

func (b *budgetApplication) setPeriod(tenant string) {
	if b.Applies == currentBudgetPeriod {
		b.Period = protocol.OptionalString(budgetPeriodID(tenant, "member", b.Member, b.targetMonth))
	}
}

type budgetApplicationCursor struct {
	ID      string
	Created int64
}

func (s *Server) budgetRequests(w http.ResponseWriter, r *http.Request, i Identity) error {
	legacy := r.Header.Get("Accept") == legacyBudgetMedia
	scope := r.URL.Query().Get("scope")
	if scope != "" && scope != "me" {
		return invalid
	}
	dept := ""
	if i.DeptAdmin() {
		var err error
		dept, err = i.departmentScope(r.URL.Query().Get("department_id"))
		if err != nil {
			return err
		}
		if scope == "me" {
			dept = ""
		}
	}
	filter := []any{i.Tenant, i.Member, i.Role, scope, legacy, dept}
	limit := 20
	if legacy {
		limit = 100
	}
	if v := r.URL.Query().Get("limit"); v != "" {
		var err error
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 || limit > 100 {
			return invalid
		}
	}
	var cursor budgetApplicationCursor
	if v := r.URL.Query().Get("cursor"); v != "" {
		if err := s.readPageCursor("budget-requests-page", filter, v, &cursor); err != nil || !validUUID(cursor.ID) {
			return invalid
		}
	}
	rows, err := s.DB.QueryContext(r.Context(), "SELECT "+budgetApplicationColumns+`
		FROM budget_requests b JOIN members m ON m.id=b.member AND m.tenant=b.tenant
		WHERE b.tenant=$1 AND (b.member=$2 OR $3 OR ($7<>'' AND m.department=$7))
		AND ($4='' OR b.created<$5 OR (b.created=$5 AND b.id<$4))
		ORDER BY b.created DESC,b.id DESC LIMIT $6`, i.Tenant, i.Member, i.Admin() && scope != "me", cursor.ID, cursor.Created, limit+1, dept)
	if err != nil {
		return err
	}
	defer rows.Close()
	now := time.Now()
	items := make([]any, 0, limit)
	var next any
	for rows.Next() {
		if len(items) == limit {
			next = s.pageCursor("budget-requests-page", filter, cursor)
			break
		}
		b, err := readBudgetApplication(rows, i.Tenant, now, i.billingLocation())
		if err != nil {
			return err
		}
		cursor = budgetApplicationCursor{ID: b.ID, Created: b.created}
		var item any = b
		if legacy {
			item = map[string]any{"request_id": b.ID, "member_id": b.Member, "name": b.name, "requested_micro_cny": b.Target,
				"reason": b.Reason, "state": b.Status, "created": b.created, "version": b.Version,
				"applies_to": b.Applies, "effective_month": b.targetMonth}
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	w.Header().Add("Vary", "Accept")
	respond(w, 200, map[string]any{"items": items, "next_cursor": next, "has_more": next != nil})
	return nil
}

func (s *Server) newBudgetRequest(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !deploymentParticipant(i) || (i.DeptAdmin() && i.Department == "") {
		return denied
	}
	var input struct {
		Target  json.RawMessage `json:"target_limit_micro"`
		Legacy  json.RawMessage `json:"requested_micro_cny"`
		Applies string          `json:"applies_to"`
		Reason  string          `json:"reason"`
	}
	if err := decode(w, r, &input); err != nil {
		return err
	}
	legacy := len(input.Target) == 0 && len(input.Legacy) != 0 && input.Applies == ""
	raw, applies, response := input.Target, input.Applies, http.StatusCreated
	if legacy {
		raw, applies, response = input.Legacy, currentBudgetPeriod, http.StatusOK
	} else if len(input.Legacy) != 0 || !validBudgetScope(applies) {
		return invalid
	}
	limit, value, err := parseBudgetLimit(raw)
	originalReason := input.Reason
	input.Reason = strings.TrimSpace(input.Reason)
	if err != nil || !bounded(input.Reason, 2000) || (legacy && value == nil) {
		return invalid
	}
	periodID := r.Header.Get("X-YUE-Budget-Period")
	if periodID != "" && !validUUID(periodID) {
		return invalid
	}
	var outcome any = []any{limit, applies, input.Reason, periodID}
	if legacy {
		outcome = struct {
			Limit  *string `json:"requested_micro_cny"`
			Reason string  `json:"reason"`
		}{limit, originalReason}
	}
	return s.mutateStatus(w, r, i, outcome, response, func(tx *sql.Tx) (any, error) {
		now := time.Now()
		period := budgetStart(now, applies, i.billingLocation()).Format("2006-01")
		if periodID != "" && budgetPeriodID(i.Tenant, "member", i.Member, period) != periodID {
			return nil, staleBudgetVersion
		}
		out := budgetApplication{ID: uuid.NewString(), Member: i.Member, Target: limit, Applies: applies,
			Status: "pending", Reason: input.Reason, Version: 1, CreatedAt: at(now.Unix()), targetMonth: period}
		out.setPeriod(i.Tenant)
		storedApplies := applies
		if legacy {
			storedApplies = ""
		}
		unlimited := 0
		if value == nil {
			value, unlimited = int64(0), 1
		}
		if _, err := tx.ExecContext(r.Context(), `INSERT INTO budget_requests
			(id,tenant,member,amount,reason,state,created,applies_to,target_month,unlimited)
			VALUES($1,$2,$3,$4,$5,'pending',$6,$7,$8,$9)`, out.ID, i.Tenant, i.Member, value, out.Reason, now.Unix(), storedApplies, period, unlimited); err != nil {
			return nil, err
		}
		var result any = out
		if legacy {
			result = map[string]string{"request_id": out.ID, "state": "pending"}
		}
		return result, auditMutation(tx, w, i, "budget.request", "budget_request", out.ID, out.Reason,
			auditChange{"limit_micro_cny", nil, limit}, auditField("effective_month", "", period), auditField("applies_to", "", applies))
	})
}

func (s *Server) reviewBudget(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() && !i.DeptAdmin() {
		return denied
	}
	id := r.PathValue("id")
	if i.DeptAdmin() {
		if i.Department == "" {
			return denied
		}
		// Replays can return an idempotency record before the mutation callback.
		// A member transfer must revoke access to that response as well.
		var allowed bool
		if err := s.DB.QueryRowContext(r.Context(), `SELECT EXISTS(SELECT 1 FROM budget_requests b
            JOIN members m ON m.tenant=b.tenant AND m.id=b.member
            WHERE b.tenant=$1 AND b.id=$2 AND m.department=$3 AND b.member<>$4)`,
			i.Tenant, id, i.Department, i.Member).Scan(&allowed); err != nil {
			return err
		}
		if !allowed {
			return denied
		}
	}
	var input struct {
		Decision string          `json:"decision"`
		Reason   string          `json:"reason"`
		Limit    json.RawMessage `json:"approved_limit_micro"`
		Budget   string          `json:"budget_if_match"`
	}
	if err := decode(w, r, &input); err != nil {
		return err
	}
	originalReason := input.Reason
	input.Reason = strings.TrimSpace(input.Reason)
	if (input.Decision != "approved" && input.Decision != "rejected") || !bounded(input.Reason, 2000) {
		return invalid
	}
	if !validUUID(id) {
		return notFound
	}
	legacy := r.Header.Get("If-Match") == "" && len(input.Limit) == 0 && input.Budget == ""
	var reqVersion, policyVersion int64
	var limit *string
	var value any
	if !legacy {
		var err error
		if reqVersion, err = matchVersion(r); err != nil {
			return err
		}
		if input.Decision == "approved" {
			if policyVersion, err = parseVersionTag(input.Budget); err != nil {
				return err
			}
			if limit, value, err = parseBudgetLimit(input.Limit); err != nil {
				return err
			}
		}
	}
	var key any = []any{input.Decision, input.Reason, limit, policyVersion, reqVersion}
	if legacy {
		key = struct {
			Decision string `json:"decision"`
			Reason   string `json:"reason"`
		}{input.Decision, originalReason}
	}
	return s.mutate(w, r, i, key, func(tx *sql.Tx) (any, error) {
		ctx, now := r.Context(), time.Now()
		b, err := readBudgetApplication(tx.QueryRowContext(ctx, "SELECT "+budgetApplicationColumns+`
			FROM budget_requests b JOIN members m ON m.id=b.member AND m.tenant=b.tenant
			WHERE b.tenant=$1 AND b.id=$2`, i.Tenant, id), i.Tenant, now, i.billingLocation())
		if err != nil {
			return nil, err
		}
		if i.DeptAdmin() && (!i.CanManageDepartment(b.department) || b.Member == i.Member) {
			return nil, denied
		}
		if b.Status == "expired" {
			return nil, fault{409, "BUDGET_REQUEST_EXPIRED", "申请对应的办理月份已结束，请按当前周期重新申请"}
		}
		if reqVersion != 0 && b.Version != reqVersion {
			return nil, staleBudgetVersion
		}
		if b.Status != "pending" {
			return nil, conflict
		}
		if legacy && !b.legacy {
			return nil, invalid
		}
		if input.Decision == "approved" {
			if b.Member == i.Member {
				caps := s.Caps()
				if !i.Admin() || !(s.Config.SelfHosted || caps.Edition == edition.Community) || caps.SeparatedOperators {
					return nil, denied
				}
				var admins int
				if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM members WHERE tenant=$1 AND role='admin' AND active=1", i.Tenant).Scan(&admins); err != nil {
					return nil, err
				}
				if admins > 1 {
					return nil, denied
				}
			}
			if err = s.approveBudgetApplication(w, ctx, tx, i, b, now, input.Reason, legacy, policyVersion, limit, value); err != nil {
				return nil, err
			}
		}
		if _, err = tx.ExecContext(ctx, "UPDATE budget_requests SET state=$1 WHERE tenant=$2 AND id=$3", input.Decision, i.Tenant, id); err != nil {
			return nil, err
		}
		b.Status, b.Version = input.Decision, 2
		var result any = b
		if legacy {
			result = map[string]string{"state": input.Decision}
		}
		return result, auditMutation(tx, w, i, "budget.review", "budget_request", id, input.Reason, auditField("status", "pending", b.Status))
	})
}

func (s *Server) approveBudgetApplication(w http.ResponseWriter, ctx context.Context, tx *sql.Tx, i Identity,
	b budgetApplication, now time.Time, reason string, legacy bool, version int64, limit *string, value any) error {
	if legacy {
		value, err := capValue(b.Target)
		if err != nil {
			return err
		}
		before, err := setMemberCap(tx, i.Tenant, b.Member, value, 0)
		if err != nil {
			return err
		}
		return auditMutation(tx, w, i, "budget.member", "member", b.Member, reason, auditChange{"limit_micro_cny", auditLimit(before), b.Target})
	}
	start := budgetStart(now, b.Applies, i.billingLocation())
	if start.Format("2006-01") != b.targetMonth {
		return fault{409, "BUDGET_REQUEST_EXPIRED", "申请对应的办理月份已结束，请按当前周期重新申请"}
	}
	_, err := s.writeBudgetRule(w, ctx, tx, i, b.Member, start, b.Applies, reason, version, limit, value)
	return err
}
