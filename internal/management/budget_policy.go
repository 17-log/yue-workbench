package management

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/google/uuid"
)

const (
	currentBudgetPeriod = "current_period"
	nextBudgetDefault   = "next_period_default"
	legacyBudgetMedia   = "application/vnd.yue.budget-legacy+json"
)

var staleBudgetVersion = fault{409, "VERSION_CONFLICT", "预算版本已变化，请刷新后重试"}

func validBudgetScope(scope string) bool {
	return scope == currentBudgetPeriod || scope == nextBudgetDefault
}

func budgetStart(now time.Time, applies string, zone *time.Location) time.Time {
	start, next := billingPeriod(now, zone)
	if applies == nextBudgetDefault {
		return next
	}
	return start
}

type periodBudget struct {
	Scope       string                `json:"scope"`
	Subject     string                `json:"scope_id"`
	PeriodID    string                `json:"period_id"`
	Start       string                `json:"start_at"`
	End         string                `json:"end_at"`
	Zone        string                `json:"timezone"`
	Policy      int64                 `json:"policy_version"`
	Version     int64                 `json:"version"`
	Limit       *string               `json:"limit_micro"`
	Used        string                `json:"used_micro"`
	Reserved    string                `json:"reserved_micro"`
	Remaining   *string               `json:"remaining_micro"`
	PoolSummary *analyticsPoolSummary `json:"pool_summary,omitempty"`
}

func readPeriodBudget(ctx context.Context, db queryer, tenant, id string, start time.Time) (periodBudget, error) {
	zone := start.Location()
	end := monthBoundary(start.Year(), start.Month()+1, zone)
	out := periodBudget{Scope: "tenant", Subject: tenant, Start: at(start.Unix()), End: at(end.Unix()), Zone: zone.String()}
	period := start.Format("2006-01")
	var used, reserved int64
	var cap sql.NullInt64
	var err error
	if id == "" {
		err = db.QueryRowContext(ctx, "SELECT "+ledger.EffectiveCap("w.cap")+",w.version,COALESCE(p.spent,0),COALESCE(p.reserved,0)"+
			" FROM wallets w LEFT JOIN periods p ON p.tenant=w.tenant AND p.subject='tenant' AND p.month=$1"+
			ledger.BudgetRuleJoin("w.tenant", "'tenant'", "$1")+"WHERE w.tenant=$2",
			period, tenant).Scan(&cap, &out.Version, &used, &reserved)
	} else {
		out.Scope, out.Subject = "member", id
		err = db.QueryRowContext(ctx, "SELECT "+ledger.EffectiveCap("c.cap")+",COALESCE(c.version,1),COALESCE(p.spent,0),COALESCE(p.reserved,0)"+
			" FROM members m LEFT JOIN member_caps c ON c.tenant=m.tenant AND c.member=m.id"+
			" LEFT JOIN periods p ON p.tenant=m.tenant AND p.subject=m.id AND p.month=$1"+
			ledger.BudgetRuleJoin("m.tenant", "m.id", "$1")+"WHERE m.tenant=$2 AND m.id=$3 AND m.role IN ('admin','dept_admin','reviewer','ops','member')",
			period, tenant, id).Scan(&cap, &out.Version, &used, &reserved)
	}
	if err != nil {
		return out, err
	}
	out.Policy = out.Version
	out.PeriodID = budgetPeriodID(tenant, out.Scope, out.Subject, period)
	out.Limit = auditLimit(cap)
	out.Used, out.Reserved = amount(used), amount(reserved)
	if cap.Valid {
		value := amount(cap.Int64 - used - reserved)
		out.Remaining = &value
	}
	return out, nil
}

func parseBudgetLimit(raw json.RawMessage) (*string, any, error) {
	if len(raw) == 0 {
		return nil, nil, invalid
	}
	var limit *string
	if json.Unmarshal(raw, &limit) != nil {
		var num int64
		if json.Unmarshal(raw, &num) != nil || num < 0 {
			return nil, nil, invalid
		}
		s := amount(num)
		limit = &s
	}
	value, err := capValue(limit)
	return limit, value, err
}

func (s *Server) writeBudgetRule(w http.ResponseWriter, ctx context.Context, tx *sql.Tx, i Identity, id string,
	start time.Time, applies, reason string, version int64, limit *string, value any) (periodBudget, error) {
	before, err := readPeriodBudget(ctx, tx, i.Tenant, id, start)
	if err != nil {
		return before, err
	}
	if version > 0 && before.Version != version {
		return before, staleBudgetVersion
	}
	subject := id
	action := "budget.member"
	if id == "" {
		subject, action = "tenant", "budget.tenant"
		_, err = tx.ExecContext(ctx, "UPDATE wallets SET version=version+1 WHERE tenant=$1", i.Tenant)
	} else {
		_, err = tx.ExecContext(ctx, `INSERT INTO member_caps(tenant,member,cap,version) VALUES($1,$2,NULL,2)
			ON CONFLICT(tenant,member) DO UPDATE SET version=member_caps.version+1`, i.Tenant, id)
	}
	if err != nil {
		return before, err
	}
	recurring := 0
	if applies == nextBudgetDefault {
		recurring = 1
	}
	period := start.Format("2006-01")
	if _, err = tx.ExecContext(ctx, `INSERT INTO budget_rules(id,tenant,subject,effective_month,recurring,cap) VALUES($1,$2,$3,$4,$5,$6)
		ON CONFLICT(tenant,subject,effective_month,recurring) DO UPDATE SET cap=excluded.cap`,
		uuid.NewString(), i.Tenant, subject, period, recurring, value); err != nil {
		return before, err
	}
	if err = auditMutation(tx, w, i, action, before.Scope, before.Subject, reason,
		auditChange{"limit_micro_cny", before.Limit, limit}, auditField("effective_month", "", period),
		auditField("applies_to", "", applies)); err != nil {
		return before, err
	}
	return readPeriodBudget(ctx, tx, i.Tenant, id, start)
}

func (s *Server) updateBudget(w http.ResponseWriter, r *http.Request, i Identity) error {
	id := r.PathValue("id")
	dept := ""
	if i.DeptAdmin() {
		if err := i.requireDepartmentMember(r.Context(), s.DB, id); err != nil {
			return err
		}
		dept = i.Department
	} else if !i.Admin() && i.Role != "finance" {
		return denied
	}
	relaxed := s.Config.SelfHosted || s.BillingMode() == "metering_only"
	var input struct {
		Limit      json.RawMessage `json:"limit_micro"`
		Legacy     json.RawMessage `json:"limit_micro_cny"`
		Applies    string          `json:"applies_to"`
		Reason     string          `json:"reason"`
		OldVersion int64           `json:"version"`
	}
	if err := decode(w, r, &input); err != nil {
		return err
	}
	originalReason := input.Reason
	input.Reason = strings.TrimSpace(input.Reason)
	if input.Reason == "" && relaxed {
		input.Reason = "管理员调整月度额度"
	}
	if !bounded(input.Reason, 2000) {
		return invalid
	}
	if id != "" && !validUUID(id) {
		return notFound
	}
	if len(input.Limit) == 0 && input.Applies == "" && input.OldVersion > 0 {
		// Older callers used a permanent baseline and supplied the version in
		// the body. Keep the existing operation for deployments that use it.
		var limit *string
		if len(input.Legacy) > 0 && json.Unmarshal(input.Legacy, &limit) != nil {
			return invalid
		}
		return s.updateBudgetBaseline(w, r, i, id, limit, originalReason, input.OldVersion)
	}
	if input.Applies == "" && relaxed {
		input.Applies = currentBudgetPeriod
	}
	if len(input.Legacy) != 0 || input.OldVersion != 0 || !validBudgetScope(input.Applies) {
		return invalid
	}
	limit, value, err := parseBudgetLimit(input.Limit)
	if err != nil {
		return err
	}
	var version int64
	if strings.TrimSpace(r.Header.Get("If-Match")) != "" || !relaxed {
		version, err = matchVersion(r)
		if err != nil {
			return err
		}
	}
	periodID := r.Header.Get("X-YUE-Budget-Period")
	if periodID != "" && !validUUID(periodID) {
		return invalid
	}
	applyFn := func(tx *sql.Tx) (any, error) {
		if i.DeptAdmin() {
			if err := i.requireDepartmentMember(r.Context(), tx, id); err != nil {
				return nil, err
			}
		}
		start := budgetStart(time.Now(), input.Applies, i.billingLocation())
		if periodID != "" {
			scope, subject := "tenant", i.Tenant
			if id != "" {
				scope, subject = "member", id
			}
			if periodID != budgetPeriodID(i.Tenant, scope, subject, start.Format("2006-01")) {
				return nil, staleBudgetVersion
			}
		}
		out, err := s.writeBudgetRule(w, r.Context(), tx, i, id, start, input.Applies, input.Reason, version, limit, value)
		if err != nil {
			return nil, err
		}
		if relaxed {
			if ps, psErr := readDepartmentPoolSummary(r.Context(), tx, i.Tenant, start.Format("2006-01"), dept); psErr == nil {
				out.PoolSummary = &ps
			}
		}
		return out, nil
	}
	if relaxed {
		return s.mutateOptionalIdem(w, r, i, []any{limit, input.Applies, input.Reason, version, periodID}, http.StatusOK, applyFn)
	}
	return s.mutate(w, r, i, []any{limit, input.Applies, input.Reason, version, periodID}, applyFn)
}
