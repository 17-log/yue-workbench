package management

import (
	"context"
	"database/sql"
	"errors"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/google/uuid"
)

const monthlyBillSchema = `
CREATE TABLE monthly_bill_versions(
	id TEXT PRIMARY KEY, tenant TEXT NOT NULL REFERENCES tenants(id), month TEXT NOT NULL,
	version INTEGER NOT NULL, status TEXT NOT NULL CHECK(status IN ('draft','closed')),
	previous TEXT REFERENCES monthly_bill_versions(id), actor TEXT NOT NULL, reason TEXT NOT NULL, created INTEGER NOT NULL,
	UNIQUE(tenant,month,version)
);
CREATE TABLE monthly_bill_lines(
	bill TEXT NOT NULL REFERENCES monthly_bill_versions(id), id TEXT NOT NULL, member TEXT NOT NULL, device TEXT NOT NULL,
	member_name TEXT NOT NULL, department_name TEXT NOT NULL, route TEXT NOT NULL, price_id TEXT NOT NULL, state TEXT NOT NULL,
	created INTEGER NOT NULL, admission_order INTEGER NOT NULL, settled_at INTEGER, reserved INTEGER NOT NULL, amount INTEGER,
	input_tokens INTEGER, cached_tokens INTEGER, output_tokens INTEGER, reasoning_tokens INTEGER,
	late_amount INTEGER, late_at INTEGER, PRIMARY KEY(bill,id)
);
CREATE INDEX monthly_bill_lines_order ON monthly_bill_lines(bill,created,admission_order);
CREATE TABLE monthly_bill_corrections(
	bill TEXT NOT NULL, request_id TEXT NOT NULL, id TEXT NOT NULL, correction TEXT NOT NULL, amount INTEGER NOT NULL,
	reason TEXT NOT NULL, created INTEGER NOT NULL, posting_order INTEGER NOT NULL,
	PRIMARY KEY(bill,id), FOREIGN KEY(bill,request_id) REFERENCES monthly_bill_lines(bill,id)
);
CREATE INDEX monthly_bill_corrections_by_request ON monthly_bill_corrections(bill,request_id);
CREATE INDEX usage_by_month ON usage_requests(tenant,month);
`

const monthlyLineColumns = `id,member,device,member_name,department_name,route,price_id,state,created,admission_order,settled_at,reserved,amount,
	input_tokens,cached_tokens,output_tokens,reasoning_tokens,late_amount,late_at`
const monthlyCorrectionColumns = `request_id,id,correction,amount,reason,created,posting_order`
const monthlyPending = `state IN ('received','reserved','dispatched','pending_usage','reconciliation_required')`

// These sets are also the source for draft copies and drift detection.
const monthlyCurrent = `WITH RECURSIVE selected AS (
	SELECT u.id,u.member,u.device,u.member_name,u.department_name,u.route,u.price_id,u.state,u.created,u.rowid AS admission_order,COALESCE(o.created,e.created) AS settled_at,
		u.reserved,u.amount,u.input_tokens,u.cached_tokens,u.output_tokens,u.reasoning_tokens,
		lo.calculated AS late_amount,lo.created AS late_at` + usageStatementFrom + `
	LEFT JOIN usage_late_observations lo ON lo.request_id=u.id
	WHERE u.tenant=$1 AND u.month=$2
), ` + correctionLinks + `, posted_corrections AS (
	SELECT l.root AS request_id,a.id,a.correction,a.amount,a.reason,a.created,e.rowid AS posting_order
	FROM links l JOIN adjustments a ON a.tenant=$1 AND a.id=l.id
	JOIN wallet_entries e ON e.tenant=$1 AND e.source=a.id AND e.kind='adjustment' AND e.amount=a.amount
	WHERE l.id<>l.root
) `

const monthlySaved = `WITH selected AS (SELECT * FROM monthly_bill_lines WHERE bill=$1),
	posted_corrections AS (SELECT * FROM monthly_bill_corrections WHERE bill=$1) `

const monthlyTotalsSQL = `SELECT
	COALESCE(CAST(SUM(CASE WHEN state='settled' THEN amount ELSE 0 END) AS TEXT),'0'),
	COALESCE((SELECT CAST(SUM(amount) AS TEXT) FROM posted_corrections),'0'),
	COALESCE(CAST(SUM(CASE WHEN ` + monthlyPending + ` THEN reserved ELSE 0 END) AS TEXT),'0'),
	COUNT(*),COUNT(CASE WHEN ` + monthlyPending + ` THEN 1 END),(SELECT COUNT(*) FROM posted_corrections)
	FROM selected`

type monthlyBillVersion struct {
	ID       string  `json:"bill_id"`
	Month    string  `json:"month"`
	Version  int64   `json:"version"`
	Status   string  `json:"status"`
	Previous *string `json:"previous_bill_id"`
	Actor    string  `json:"actor_id"`
	Reason   string  `json:"reason"`
	Created  string  `json:"created_at"`
}

type monthlyBillTotals struct {
	Original    string `json:"original_charge_micro"`
	Adjustment  string `json:"adjustment_micro"`
	Net         string `json:"net_charge_micro"`
	PendingHold string `json:"pending_reserved_micro"`
	Requests    int64  `json:"request_count"`
	Pending     int64  `json:"pending_count"`
	Corrections int64  `json:"correction_count"`
}

func readMonthlyTotals(ctx context.Context, tx *sql.Tx, cte string, args ...any) (monthlyBillTotals, error) {
	var t monthlyBillTotals
	err := tx.QueryRowContext(ctx, cte+monthlyTotalsSQL, args...).
		Scan(&t.Original, &t.Adjustment, &t.PendingHold, &t.Requests, &t.Pending, &t.Corrections)
	if err != nil {
		return t, err
	}
	t.Net, err = subtractMicro(t.Original, t.Adjustment)
	return t, err
}

func subtractMicro(charge, correction string) (string, error) {
	a, aOK := new(big.Int).SetString(charge, 10)
	b, bOK := new(big.Int).SetString(correction, 10)
	if !aOK || !bOK {
		return "", errors.New("invalid integer money in statement")
	}
	return a.Sub(a, b).String(), nil
}

func statementMonth(raw string, now time.Time, zone *time.Location) (time.Time, time.Time, error) {
	date, err := time.Parse("2006-01", raw)
	if err != nil || date.Year() < 1 || date.Format("2006-01") != raw {
		return time.Time{}, time.Time{}, invalid
	}
	start := monthBoundary(date.Year(), date.Month(), zone)
	if start.After(now) {
		return time.Time{}, time.Time{}, invalid
	}
	return start, monthBoundary(date.Year(), date.Month()+1, zone), nil
}

const monthVersionColumns = `id,month,version,status,previous,actor,reason,created`

func readMonthVersion(row interface{ Scan(...any) error }) (monthlyBillVersion, error) {
	var v monthlyBillVersion
	var created int64
	err := row.Scan(&v.ID, &v.Month, &v.Version, &v.Status, &v.Previous, &v.Actor, &v.Reason, &created)
	if err == nil {
		v.Created = at(created)
	}
	return v, err
}

func monthlyBillChanged(ctx context.Context, tx *sql.Tx, tenant, month, bill string) (bool, error) {
	var changed bool
	err := tx.QueryRowContext(ctx, monthlyCurrent+`, archived_lines AS (
		SELECT `+monthlyLineColumns+` FROM monthly_bill_lines WHERE bill=$3
	), archived_corrections AS (
		SELECT `+monthlyCorrectionColumns+` FROM monthly_bill_corrections WHERE bill=$3
	)
	SELECT EXISTS(SELECT `+monthlyLineColumns+` FROM selected EXCEPT SELECT * FROM archived_lines)
		OR EXISTS(SELECT * FROM archived_lines EXCEPT SELECT `+monthlyLineColumns+` FROM selected)
		OR EXISTS(SELECT `+monthlyCorrectionColumns+` FROM posted_corrections EXCEPT SELECT * FROM archived_corrections)
		OR EXISTS(SELECT * FROM archived_corrections EXCEPT SELECT `+monthlyCorrectionColumns+` FROM posted_corrections)`,
		tenant, month, bill).Scan(&changed)
	return changed, err
}

func (s *Server) monthlyBill(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !tenantUsageAccess(i) {
		return denied
	}
	month := r.PathValue("month")
	now := time.Now()
	start, end, err := statementMonth(month, now, i.billingLocation())
	if err != nil {
		return err
	}
	ctx := r.Context()
	tx, err := s.usageReadTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT `+monthVersionColumns+` FROM monthly_bill_versions
		WHERE tenant=$1 AND month=$2 ORDER BY version DESC`, i.Tenant, month)
	if err != nil {
		return err
	}
	versions := make([]monthlyBillVersion, 0)
	for rows.Next() {
		v, err := readMonthVersion(rows)
		if err != nil {
			rows.Close()
			return err
		}
		versions = append(versions, v)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	totals, err := readMonthlyTotals(ctx, tx, monthlyCurrent, i.Tenant, month)
	if err != nil {
		return err
	}
	changed := false
	if len(versions) > 0 {
		changed, err = monthlyBillChanged(ctx, tx, i.Tenant, month, versions[0].ID)
		if err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	respond(w, http.StatusOK, map[string]any{
		"month": month, "timezone": i.billingLocation().String(), "start_at": at(start.Unix()), "end_at": at(end.Unix()),
		"period_ended": !now.Before(end), "has_changes": changed, "live_totals": totals, "versions": versions,
	})
	return nil
}

func (s *Server) publishMonthlyBill(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !s.canManageFinance(i) {
		return denied
	}
	var q struct {
		Action   string `json:"action"`
		Expected *int64 `json:"expected_version"`
		Reason   string `json:"reason"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	q.Reason = strings.TrimSpace(q.Reason)
	if s.Config.SelfHosted {
		if q.Reason == "" {
			q.Reason = "自部署月度账单结转"
		}
		if q.Action == "" {
			q.Action = "draft"
		}
	}
	if (!s.Config.SelfHosted && q.Expected == nil) || (q.Expected != nil && *q.Expected < 0) || !bounded(q.Reason, 1000) || (q.Action != "draft" && q.Action != "close") {
		return invalid
	}
	month := r.PathValue("month")
	return s.mutateStatus(w, r, i, q, http.StatusCreated, func(tx *sql.Tx) (any, error) {
		ctx := r.Context()
		now := time.Now()
		_, end, err := statementMonth(month, now, i.billingLocation())
		if err != nil {
			return nil, err
		}
		previous, err := readMonthVersion(tx.QueryRowContext(ctx, `SELECT `+monthVersionColumns+`
			FROM monthly_bill_versions WHERE tenant=$1 AND month=$2 ORDER BY version DESC LIMIT 1`, i.Tenant, month))
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if q.Expected != nil && previous.Version != *q.Expected {
			return nil, fault{409, "BILL_VERSION_CHANGED", "账单版本已变化，请刷新核对"}
		}
		if q.Action == "close" {
			if now.Before(end) {
				return nil, fault{409, "BILL_PERIOD_OPEN", "本期尚未结束，可以先生成暂结版本"}
			}
			if previous.Status != "draft" {
				return nil, fault{409, "BILL_DRAFT_REQUIRED", "请先生成并核对暂结版本"}
			}
			var paused bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM ledger_incidents WHERE tenant=$1)", i.Tenant).Scan(&paused); err != nil {
				return nil, err
			}
			checks, err := ledger.CheckAccountInTx(ctx, tx, i.Tenant)
			if err != nil {
				return nil, err
			}
			if paused || !checks.Passed() {
				return nil, fault{409, "BILL_LEDGER_REVIEW_REQUIRED", "账本需通过对账才可关账"}
			}
		}
		if previous.ID != "" {
			changed, err := monthlyBillChanged(ctx, tx, i.Tenant, month, previous.ID)
			if err != nil {
				return nil, err
			}
			if changed && q.Action == "close" {
				return nil, fault{409, "BILL_DRAFT_STALE", "本期账务已变化，请重新暂结后核对"}
			}
			if !changed && q.Action == "draft" {
				return nil, fault{409, "BILL_UNCHANGED", "本期账务没有新变化"}
			}
		}
		version := monthlyBillVersion{ID: uuid.NewString(), Month: month, Version: previous.Version + 1,
			Status: "draft", Actor: i.Member, Reason: q.Reason, Created: at(now.Unix())}
		if previous.ID != "" {
			version.Previous = &previous.ID
		}
		if q.Action == "close" {
			version.Status = "closed"
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO monthly_bill_versions(id,tenant,month,version,status,previous,actor,reason,created)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, version.ID, i.Tenant, month, version.Version, version.Status, version.Previous,
			version.Actor, version.Reason, now.Unix()); err != nil {
			return nil, err
		}
		if err = captureMonthlyBill(ctx, tx, version, i.Tenant); err != nil {
			return nil, err
		}
		return version, audit(tx, i, "wallet.monthly_bill."+q.Action, version.ID, q.Reason)
	})
}

func captureMonthlyBill(ctx context.Context, tx *sql.Tx, v monthlyBillVersion, tenant string) error {
	cte := monthlyCurrent
	args := []any{tenant, v.Month, v.ID}
	key := "$3"
	if v.Status == "closed" {
		cte = monthlySaved
		args = []any{*v.Previous, v.ID}
		key = "$2"
	}
	if _, err := tx.ExecContext(ctx, cte+`INSERT INTO monthly_bill_lines(bill,`+monthlyLineColumns+`)
		SELECT `+key+`,`+monthlyLineColumns+` FROM selected`, args...); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, cte+`INSERT INTO monthly_bill_corrections(bill,`+monthlyCorrectionColumns+`)
		SELECT `+key+`,`+monthlyCorrectionColumns+` FROM posted_corrections`, args...)
	return err
}
