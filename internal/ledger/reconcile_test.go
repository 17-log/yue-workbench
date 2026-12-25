package ledger

import (
	"database/sql"
	"errors"
	"math"
	"testing"
)

func TestAdjustBalance(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err = db.Exec(Schema + OutcomeSchema + ReviewSchema + AccountRecoverySchema + `
 CREATE TABLE tenants(id TEXT PRIMARY KEY);
 INSERT INTO tenants VALUES('t');
 INSERT INTO wallets(tenant) VALUES('t');`); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, correction := range []string{"", "missing"} {
		if Adjust(tx, "t", "bad", correction, "reason", 1) == nil {
			t.Fatal("accepted invalid correction", correction)
		}
	}
	for _, tc := range []struct {
		tenant, id, reason string
		amount             int64
	}{{"", "id", "reason", 1}, {"t", "", "reason", 1}, {"t", "id", " ", 1}, {"t", "id", "reason", 0}} {
		if err := AdjustBalance(ctx, tx, tc.tenant, tc.id, tc.reason, tc.amount); err == nil || err.Error() != "invalid wallet adjustment" {
			t.Fatal(tc, err)
		}
	}
	check := func(id string, delta int64, want error) {
		t.Helper()
		if err := AdjustBalance(ctx, tx, "t", id, "reason", delta); !errors.Is(err, want) {
			t.Fatalf("%s %d: %v, want %v", id, delta, err, want)
		}
	}
	check("credit", 100, nil)
	check("credit", 100, nil)
	check("credit", 101, ErrConflict)
	if err := AdjustBalance(ctx, tx, "t", "overflow", "reason", math.MaxInt64); err == nil || err.Error() != "credit exceeds wallet range" {
		t.Fatal(err)
	}
	if _, err = tx.Exec("UPDATE wallets SET reserved=40"); err != nil {
		t.Fatal(err)
	}
	check("min", math.MinInt64, ErrWallet)
	check("excess", -61, ErrWallet)
	check("debit", -60, nil)
	check("debit", -60, nil)
	check("debit", -59, ErrConflict)
	var posted, reserved, total, count int64
	if err = tx.QueryRow("SELECT posted,reserved,(SELECT SUM(amount) FROM wallet_entries),(SELECT COUNT(*) FROM adjustments) FROM wallets").Scan(&posted, &reserved, &total, &count); err != nil || posted != 40 || reserved != 40 || total != posted || count != 2 {
		t.Fatal(posted, reserved, total, count, err)
	}
	// Release the synthetic hold before reconciling against the empty usage table.
	if _, err = tx.Exec("UPDATE wallets SET reserved=0"); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if n, err := (Ledger{DB: db}).Reconcile(ctx); n != 0 || err != nil {
		t.Fatal(n, err)
	}
}
