package ledger

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

var ErrReconciliation = errors.New("ACCOUNT_RECONCILIATION_REQUIRED")

const financeSchema = `
CREATE TABLE IF NOT EXISTS ledger_incidents(tenant TEXT PRIMARY KEY, first_seen INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS bank_postings(reference TEXT PRIMARY KEY, tenant TEXT NOT NULL, topup TEXT NOT NULL UNIQUE, amount INTEGER NOT NULL, posted INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS adjustments(id TEXT PRIMARY KEY, tenant TEXT NOT NULL, correction TEXT NOT NULL, amount INTEGER NOT NULL, reason TEXT NOT NULL, created INTEGER NOT NULL);
`

// Sweep separates never-dispatched reservations from ambiguously executed ones.
func (l Ledger) Sweep(ctx context.Context, at time.Time) error {
	rows, err := l.DB.QueryContext(ctx, "SELECT id,state FROM usage_requests WHERE state IN ('reserved','dispatched') AND created<$1 LIMIT 100", at.Add(-30*time.Minute).Unix())
	if err != nil {
		return err
	}
	var requests []struct{ id, state string }
	for rows.Next() {
		var r struct{ id, state string }
		if err = rows.Scan(&r.id, &r.state); err != nil {
			rows.Close()
			return err
		}
		requests = append(requests, r)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, r := range requests {
		if r.state == "reserved" {
			if err = l.Finish(ctx, r.id, nil, true); err != nil {
				return err
			}
		} else if err = l.Unknown(ctx, r.id); err != nil {
			return err
		}
	}
	return nil
}

func Adjust(tx *sql.Tx, tenant, id, correction, reason string, amount int64) error {
	if amount == 0 || correction == "" || reason == "" {
		return errors.New("invalid wallet adjustment")
	}
	var source string
	if err := tx.QueryRow("SELECT source FROM wallet_entries WHERE tenant=$1 AND source=$2", tenant, correction).Scan(&source); err != nil {
		return err
	}
	return applyAdjustment(context.Background(), tx, tenant, id, correction, reason, amount)
}

const ManualAdjustmentCorrection = "manual_adjustment"

// AdjustBalance records a manual change independent of any prior posting.
// The caller must roll back the transaction on error.
func AdjustBalance(ctx context.Context, tx *sql.Tx, tenant, id, reason string, delta int64) error {
	if tenant == "" || id == "" || strings.TrimSpace(reason) == "" || delta == 0 {
		return errors.New("invalid wallet adjustment")
	}
	var kind string
	var amount int64
	err := tx.QueryRowContext(ctx, "SELECT kind,amount FROM wallet_entries WHERE tenant=$1 AND source=$2", tenant, id).Scan(&kind, &amount)
	if err == nil {
		if kind == "adjustment" && amount == delta {
			return nil
		}
		return ErrConflict
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return applyAdjustment(ctx, tx, tenant, id, ManualAdjustmentCorrection, reason, delta)
}

func applyAdjustment(ctx context.Context, tx *sql.Tx, tenant, id, correction, reason string, amount int64) error {
	if amount > 0 {
		r, err := tx.ExecContext(ctx, "UPDATE wallets SET posted=posted+$1 WHERE tenant=$2 AND posted<=$3", amount, tenant, int64(1<<63-1)-amount)
		if err != nil {
			return err
		}
		n, err := r.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("credit exceeds wallet range")
		}
	} else {
		if amount == (-1 << 63) {
			return ErrWallet
		}
		r, err := tx.ExecContext(ctx, "UPDATE wallets SET posted=posted+$1 WHERE tenant=$2 AND posted-reserved>=$3", amount, tenant, -amount)
		if err != nil {
			return err
		}
		n, err := r.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrWallet
		}
	}
	now := time.Now().Unix()
	if _, err := tx.ExecContext(ctx, "INSERT INTO adjustments(id,tenant,correction,amount,reason,created) VALUES($1,$2,$3,$4,$5,$6)", id, tenant, correction, amount, reason, now); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO wallet_entries(tenant,source,kind,amount,created) VALUES($1,$2,'adjustment',$3,$4)", tenant, id, amount, now)
	return err
}
