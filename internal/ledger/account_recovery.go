package ledger

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
)

const AccountRecoverySchema = `
ALTER TABLE ledger_incidents ADD COLUMN incident_id TEXT NOT NULL DEFAULT '';
UPDATE ledger_incidents SET incident_id=tenant WHERE incident_id='';
CREATE TABLE ledger_recoveries(
	incident_id TEXT PRIMARY KEY, tenant TEXT NOT NULL, first_seen INTEGER NOT NULL,
	actor TEXT NOT NULL, evidence_sha256 TEXT NOT NULL, reason TEXT NOT NULL, restored INTEGER NOT NULL
);
CREATE INDEX ledger_recoveries_by_tenant ON ledger_recoveries(tenant,restored);
`

type AccountChecks struct {
	Wallet       bool `json:"wallet_matches"`
	Reservations bool `json:"reservations_match"`
	Periods      bool `json:"periods_match"`
	Settlements  bool `json:"settlements_match"`
}

func (v AccountChecks) Passed() bool {
	return v.Wallet && v.Reservations && v.Periods && v.Settlements
}

type AccountIncident struct {
	ID        string
	FirstSeen int64
}

func ReadAccountIncident(ctx context.Context, tx *sql.Tx, tenant string) (AccountIncident, error) {
	var incident AccountIncident
	err := tx.QueryRowContext(ctx, "SELECT incident_id,first_seen FROM ledger_incidents WHERE tenant=$1", tenant).
		Scan(&incident.ID, &incident.FirstSeen)
	if errors.Is(err, sql.ErrNoRows) {
		return incident, nil
	}
	return incident, err
}

// CheckAccountInTx recomputes projections from posted entries and the frozen
// admission periods. The caller holds the same tenant lock as billing writes.
func CheckAccountInTx(ctx context.Context, tx *sql.Tx, tenant string) (AccountChecks, error) {
	var v AccountChecks
	err := tx.QueryRowContext(ctx, `
WITH usage AS (
	SELECT id,member,month,state,reserved,amount FROM usage_requests WHERE tenant=$1
), member_periods AS (
	SELECT member AS subject,month,
		SUM(CASE WHEN state='settled' THEN amount ELSE 0 END) AS spent,
		SUM(CASE WHEN state IN ('reserved','dispatched','reconciliation_required') THEN reserved ELSE 0 END) AS held
	FROM usage GROUP BY member,month
), expected_periods AS (
	SELECT subject,month,COALESCE(spent,0) AS spent,held FROM member_periods
	UNION ALL
	SELECT 'tenant',month,COALESCE(SUM(spent),0),SUM(held) FROM member_periods GROUP BY month
), balances AS (
	SELECT
		COALESCE((SELECT SUM(e.amount) FROM wallet_entries e WHERE e.tenant=$1),0) AS posted,
		COALESCE((SELECT SUM(held) FROM member_periods),0) AS reserved
)
SELECT
	EXISTS(SELECT 1 FROM wallets w,balances b WHERE w.tenant=$1 AND w.posted=b.posted),
	EXISTS(SELECT 1 FROM wallets w,balances b WHERE w.tenant=$1 AND w.reserved=b.reserved),
	NOT EXISTS (
		SELECT 1 FROM expected_periods x LEFT JOIN periods p ON p.tenant=$1 AND p.subject=x.subject AND p.month=x.month
		WHERE p.subject IS NULL OR p.spent<>x.spent OR p.reserved<>x.held
	) AND NOT EXISTS (
		SELECT 1 FROM periods p LEFT JOIN expected_periods x ON p.subject=x.subject AND p.month=x.month
		WHERE p.tenant=$1 AND x.subject IS NULL AND (p.spent<>0 OR p.reserved<>0)
	),
	NOT EXISTS (
		SELECT 1 FROM usage u LEFT JOIN wallet_entries e ON e.tenant=$1 AND e.source=u.id
		LEFT JOIN usage_manual_resolutions d ON d.request_id=u.id
		WHERE u.state NOT IN ('reserved','dispatched','reconciliation_required','settled','released')
		   OR (u.state='settled' AND (u.amount IS NULL OR u.amount<0 OR u.amount>u.reserved
		       OR ((u.amount>0 OR d.request_id IS NOT NULL) AND e.source IS NULL)
		       OR (e.source IS NOT NULL AND (e.kind<>'usage' OR e.amount<>-u.amount))))
		   OR (u.state='released' AND COALESCE(u.amount,0)<>0)
		   OR (u.state IN ('reserved','dispatched','reconciliation_required') AND u.amount IS NOT NULL)
		   OR (d.request_id IS NOT NULL AND (u.state<>'settled' OR d.charge<>u.amount))
	) AND NOT EXISTS (
		SELECT 1 FROM wallet_entries e LEFT JOIN usage u ON u.id=e.source
		WHERE e.tenant=$1 AND e.kind='usage' AND (u.id IS NULL OR u.state<>'settled')
	)`, tenant).Scan(&v.Wallet, &v.Reservations, &v.Periods, &v.Settlements)
	return v, err
}

// Reconcile freezes tenants whose current accounting projections disagree.
// Each detection is committed under the admission lock. A passing background
// scan preserves previous freezes for explicit, evidence-backed recovery.
func (l Ledger) Reconcile(ctx context.Context) (int, error) {
	rows, err := l.DB.QueryContext(ctx, "SELECT id FROM tenants ORDER BY id")
	if err != nil {
		return 0, err
	}
	var tenants []string
	for rows.Next() {
		var tenant string
		if err = rows.Scan(&tenant); err != nil {
			rows.Close()
			return 0, err
		}
		tenants = append(tenants, tenant)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return 0, err
	}
	var unavailable error
	for _, tenant := range tenants {
		err = l.checkAndFreeze(ctx, tenant)
		if err != nil {
			unavailable = errors.Join(unavailable, err)
			if ctx.Err() != nil {
				return 0, unavailable
			}
		}
	}
	var paused int
	err = l.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM ledger_incidents").Scan(&paused)
	return paused, errors.Join(unavailable, err)
}

func (l Ledger) checkAndFreeze(ctx context.Context, tenant string) error {
	tx, err := l.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = l.Dialect.Lock(ctx, tx, "tenant", tenant); err != nil {
		return err
	}
	checks, checkErr := CheckAccountInTx(ctx, tx, tenant)
	if checkErr != nil {
		slog.Warn("ledger reconciliation check failed transiently; not freezing tenant", "tenant", tenant, "error", checkErr)
		return checkErr
	}
	if !checks.Passed() {
		_, err = tx.ExecContext(ctx, `INSERT INTO ledger_incidents(tenant,first_seen,incident_id) VALUES($1,$2,$3)
			ON CONFLICT(tenant) DO NOTHING`, tenant, time.Now().Unix(), uuid.NewString())
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

type AccountRecovery struct {
	Tenant, Incident, Actor, Evidence, Reason string
}

// RestoreAccountInTx closes the requested freeze in the transaction that
// rechecks accounting. Settlement and admission records are left intact.
func RestoreAccountInTx(ctx context.Context, tx *sql.Tx, recovery AccountRecovery, now time.Time) error {
	incident, err := ReadAccountIncident(ctx, tx, recovery.Tenant)
	if err != nil {
		return err
	}
	if incident.ID == "" || incident.ID != recovery.Incident {
		return ErrConflict
	}
	checks, err := CheckAccountInTx(ctx, tx, recovery.Tenant)
	if err != nil {
		return err
	}
	if !checks.Passed() {
		return ErrReconciliation
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO ledger_recoveries(incident_id,tenant,first_seen,actor,evidence_sha256,reason,restored)
		VALUES($1,$2,$3,$4,$5,$6,$7)`, recovery.Incident, recovery.Tenant, incident.FirstSeen, recovery.Actor, recovery.Evidence, recovery.Reason, now.Unix())
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, "DELETE FROM ledger_incidents WHERE tenant=$1 AND incident_id=$2", recovery.Tenant, recovery.Incident)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		return ErrConflict
	}
	return err
}
