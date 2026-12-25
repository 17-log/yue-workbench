package management

import (
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
)

func budgetPeriodID(tenant, scope, subject, month string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("YUE/budget/"+tenant+"/"+scope+"/"+subject+"/"+month)).String()
}

func (s *Server) budgetSnapshot(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() && !i.DeptAdmin() {
		return denied
	}
	var db queryer = s.DB
	if i.DeptAdmin() {
		tx, err := s.usageReadTx(r.Context())
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err = i.requireDepartmentMember(r.Context(), tx, r.PathValue("id")); err != nil {
			return err
		}
		db = tx
	}
	applies := r.URL.Query().Get("applies_to")
	if applies != "" && !validBudgetScope(applies) {
		return invalid
	}
	out, err := readPeriodBudget(r.Context(), db, i.Tenant, r.PathValue("id"), budgetStart(time.Now(), applies, i.billingLocation()))
	if err != nil {
		return err
	}
	respondMutation(w, 200, j(out))
	return nil
}

func (s *Server) myBudget(w http.ResponseWriter, r *http.Request, i Identity) error {
	applies := r.URL.Query().Get("applies_to")
	if applies != "" && !validBudgetScope(applies) {
		return invalid
	}
	start := budgetStart(time.Now(), applies, i.billingLocation())
	out, err := readPeriodBudget(r.Context(), s.DB, i.Tenant, i.Member, start)
	if err != nil {
		return err
	}
	w.Header().Add("Vary", "Accept")
	if r.Header.Get("Accept") == legacyBudgetMedia {
		respond(w, 200, map[string]any{"month": start.Format("2006-01"), "timezone": i.billingLocation().String(), "limit_micro_cny": out.Limit,
			"settled_micro_cny": out.Used, "reserved_micro_cny": out.Reserved, "remaining_micro_cny": out.Remaining})
	} else {
		respondMutation(w, 200, j(out))
	}
	return nil
}

func queryTime(raw string, fallback time.Time) (time.Time, error) {
	if raw == "" {
		return fallback, nil
	}
	value, err := time.Parse(time.RFC3339, raw)
	if err != nil || !strings.HasSuffix(raw, "Z") {
		return time.Time{}, invalid
	}
	return value, nil
}

func (s *Server) usageSummary(w http.ResponseWriter, r *http.Request, i Identity) error {
	q := r.URL.Query()
	zone := i.billingLocation()
	start, end := billingPeriod(time.Now(), zone)
	startInput, err := usageTimeInput(q, "start", zone)
	if err != nil {
		return err
	}
	endInput, err := usageTimeInput(q, "end", zone)
	if err != nil {
		return err
	}
	start, err = queryTime(startInput, start)
	if err != nil {
		return err
	}
	end, err = queryTime(endInput, end)
	if err != nil || !end.After(start) || end.Sub(start) > 366*24*time.Hour {
		return invalid
	}
	member := q.Get("member_id")
	tenantView := tenantUsageAccess(i)
	if member != "" && !validUUID(member) {
		return invalid
	}
	if !tenantView {
		if member != "" && member != i.Member {
			return notFound
		}
		member = i.Member
	} else if member != "" {
		var found string
		if err = s.DB.QueryRowContext(r.Context(), "SELECT id FROM members WHERE tenant=$1 AND id=$2", i.Tenant, member).Scan(&found); err != nil {
			return err
		}
	}
	// The ledger records whole seconds. Include just the recorded seconds
	// at or after the start and strictly before the end of the interval.
	since, until := start.Unix(), end.Unix()
	if start.Nanosecond() != 0 {
		since++
	}
	if end.Nanosecond() != 0 {
		until++
	}
	var settled, reserved, adjusted, count, reconciliation int64
	if err = s.DB.QueryRowContext(r.Context(), `SELECT COALESCE(SUM(CASE WHEN state='settled' THEN amount ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN state IN ('reserved','dispatched','reconciliation_required') THEN reserved ELSE 0 END),0),
		COUNT(*),COUNT(CASE WHEN state='reconciliation_required' THEN 1 END)
		FROM usage_requests WHERE tenant=$1 AND created>=$2 AND created<$3 AND ($4='' OR member=$4)`,
		i.Tenant, since, until, member).Scan(&settled, &reserved, &count, &reconciliation); err != nil {
		return err
	}
	if member == "" {
		if err = s.DB.QueryRowContext(r.Context(), "SELECT COALESCE(SUM(amount),0) FROM wallet_entries WHERE tenant=$1 AND kind='adjustment' AND created>=$2 AND created<$3",
			i.Tenant, since, until).Scan(&adjusted); err != nil {
			return err
		}
	}
	respond(w, 200, map[string]any{"settled_micro": amount(settled), "reserved_micro": amount(reserved), "adjustment_micro": amount(adjusted),
		"request_count": count, "pending_reconciliation_count": reconciliation, "start_at": start.UTC().Format(time.RFC3339Nano),
		"end_at": end.UTC().Format(time.RFC3339Nano), "timezone": i.billingLocation().String()})
	return nil
}
