package management

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/17-log/yue-workbench/protocol"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
)

type fixtureAccount struct {
	Wallet struct {
		Posted    int64 `json:"posted_balance_micro_cny"`
		Reserved  int64 `json:"reserved_micro_cny"`
		Available int64 `json:"available_micro_cny"`
	}
	Tenant map[string]fixturePeriod `json:"tenant_months"`
	Member map[string]fixturePeriod `json:"member_months"`
}
type fixturePeriod struct {
	Limit     *int64 `json:"limit_micro_cny"`
	Settled   int64  `json:"settled_micro_cny"`
	Reserved  int64  `json:"reserved_micro_cny"`
	Remaining *int64 `json:"remaining_micro_cny"`
}
type fixtureUsage struct {
	Input     *int64 `json:"input_tokens_total"`
	Cached    *int64 `json:"input_cached_tokens"`
	Output    *int64 `json:"output_tokens_total"`
	Reasoning *int64 `json:"output_reasoning_tokens_subset"`
}

func (u fixtureUsage) usage() *ledger.Usage {
	if u.Input == nil || u.Cached == nil || u.Output == nil {
		return nil
	}
	x := ledger.Usage{Input: *u.Input, Cached: *u.Cached, Output: *u.Output}
	if u.Reasoning != nil {
		x.Reasoning = *u.Reasoning
	}
	return &x
}

type fixtureRequest struct {
	ID     string `json:"request_id"`
	Price  string `json:"price_version_id"`
	Amount int64  `json:"reservation_micro_cny"`
}
type fixtureCase struct {
	ID, Title string
	Given     struct {
		Accounting    fixtureAccount
		RequestState  string `json:"request_state"`
		Period        string `json:"request_budget_period"`
		ExistingKey   string `json:"existing_idempotency_key"`
		ExistingBody  string `json:"existing_payload_fingerprint"`
		BudgetVersion int    `json:"current_budget_version"`
		Original      string `json:"original_wallet_entry_id"`
		CreditID      string `json:"wallet_credit_entry_id"`
		fixtureRequest
		Requests []fixtureRequest
	}
	Operation struct {
		Type       string
		Usage      fixtureUsage
		UsageEach  fixtureUsage `json:"usage_each"`
		Each       int64        `json:"required_reservation_each_micro_cny"`
		Reserve    int64        `json:"required_reservation_micro_cny"`
		Count      int          `json:"request_count"`
		Repeat     int          `json:"repeat_count"`
		Key        string       `json:"idempotency_key"`
		Digest     string       `json:"payload_fingerprint"`
		Credit     int64        `json:"amount_micro_cny"`
		Bank       string       `json:"external_bank_ref"`
		Cap        int64        `json:"new_limit_micro_cny"`
		Adjustment int64        `json:"signed_amount_micro_cny"`
	}
	Expected struct {
		After      fixtureAccount `json:"accounting_after"`
		State      string         `json:"request_state"`
		Code       string         `json:"error_code"`
		Charge     *int64         `json:"customer_charge_micro_cny"`
		Calculated *int64         `json:"calculated_sales_amount_micro_cny"`
		Debits     int            `json:"new_sales_debit_entries"`
		Admitted   int            `json:"admitted_count"`
		Rejection  string         `json:"rejection_code"`
	}
}

func TestBillingFixtures(t *testing.T) {
	path := filepath.Join("..", "..", "testdata", "contracts", "billing_test_vectors.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var source struct {
		Prices map[string]struct {
			Input  string `json:"input_uncached"`
			Cached string `json:"input_cached"`
			Output string `json:"output_total"`
		} `json:"price_versions"`
		Cases []fixtureCase
	}
	if err = json.Unmarshal(b, &source); err != nil {
		t.Fatal(err)
	}
	if len(source.Cases) != 28 {
		t.Fatal("expected all 28 billing fixtures")
	}
	price := func(id string) ledger.Price {
		v := source.Prices[id]
		return ledger.Price{ID: id, Input: v.Input, Cached: v.Cached, Output: v.Output}
	}
	for _, c := range source.Cases {
		t.Run(c.ID, func(t *testing.T) {
			s := openTestServer(t, Config{DataDir: t.TempDir(), Mode: "gateway"})
			db := s.DB
			ctx := context.Background()
			l := s.Ledger()
			var err error
			const month = "2026-11"
			at := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
			before := c.Given.Accounting
			execFixture(t, db, "INSERT INTO wallets(tenant,posted,reserved,cap) VALUES('T',$1,$2,$3)", before.Wallet.Posted, before.Wallet.Reserved, before.Tenant[month].Limit)
			execFixture(t, db, "INSERT INTO member_caps(tenant,member,cap) VALUES('T','M',$1)", before.Member[month].Limit)
			for _, s := range []struct {
				subject string
				periods map[string]fixturePeriod
			}{{"tenant", before.Tenant}, {"M", before.Member}} {
				for m, p := range s.periods {
					execFixture(t, db, "INSERT INTO periods VALUES('T',$1,$2,$3,$4)", s.subject, m, p.Settled, p.Reserved)
				}
			}
			seed := func(id, period, state string, v fixtureRequest, key, digest string) {
				p := price(v.Price)
				execFixture(t, db, `INSERT INTO usage_requests(id,tenant,member,device,route,month,price_id,input_price,cached_price,output_price,reserved,state,created,idem,body_digest)
VALUES($1,'T','M','D','model',$2,$3,$4,$5,$6,$7,$8, $9,NULLIF($10,''),$11)`, id, period, p.ID, p.Input, p.Cached, p.Output, v.Amount, state, at.Unix(), key, digest)
			}
			pass := func(*sql.Tx) error { return nil }
			newR := func(amt int64) ledger.Request {
				return ledger.Request{Tenant: "T", Member: "M", Device: "D", Route: "model", Month: month, Price: price("price_text_v1"), Reserved: amt}
			}
			op := c.Operation
			switch op.Type {
			case "SETTLE_TRUSTED_USAGE", "REPLAY_USAGE_EVENT", "SETTLE_USAGE", "OBSERVE_UNCERTAIN_USAGE":
				period := c.Given.Period
				if period == "" {
					period = month
				}
				seed("R", period, "dispatched", c.Given.fixtureRequest, "", "")
				if op.Type == "OBSERVE_UNCERTAIN_USAGE" {
					if err = l.Sweep(ctx, at.Add(25*time.Hour)); err != nil {
						t.Fatal(err)
					}
				} else {
					for n := 0; n < max(op.Repeat, 1); n++ {
						err = l.Finish(ctx, "R", op.Usage.usage(), false)
						if op.Type == "SETTLE_USAGE" {
							if !errors.Is(err, ledger.ErrUsage) {
								t.Fatalf("invalid usage was accepted: %v", err)
							}
							if err = l.Unknown(ctx, "R"); err != nil {
								t.Fatal(err)
							}
						} else if err != nil {
							t.Fatal(err)
						}
					}
				}
				var state string
				var charge, calculated sql.NullInt64
				if err = db.QueryRow("SELECT state,amount,calculated FROM usage_requests WHERE id='R'").Scan(&state, &charge, &calculated); err != nil {
					t.Fatal(err)
				}
				if state != strings.ToLower(c.Expected.State) {
					t.Fatalf("state %s != %s", state, c.Expected.State)
				}
				if c.Expected.Charge != nil && (!charge.Valid || charge.Int64 != *c.Expected.Charge) {
					t.Fatalf("charge %v != %v", charge, *c.Expected.Charge)
				}
				if c.Expected.Calculated != nil && calculated.Int64 != *c.Expected.Calculated {
					t.Fatalf("calculated %v", calculated)
				}
				if c.ID == "BILL-020" {
					var request string
					if err = db.QueryRow("SELECT request FROM route_pauses WHERE route='model'").Scan(&request); err != nil || request != "R" {
						t.Fatalf("route did not pause: %v", err)
					}
				}
			case "ADMIT_CONCURRENT":
				var wg sync.WaitGroup
				results := make(chan error, op.Count)
				for n := 0; n < op.Count; n++ {
					wg.Go(func() {
						r := newR(op.Each)
						r.Device = strconv.Itoa(n)
						req, err := l.Reserve(ctx, r, at, pass)
						if err == nil {
							err = l.Dispatch(ctx, req.ID)
						}
						results <- err
					})
				}
				wg.Wait()
				close(results)
				var count int
				for err = range results {
					if err == nil {
						count++
					} else if err.Error() != c.Expected.Rejection {
						t.Fatal(err)
					}
				}
				if count != c.Expected.Admitted {
					t.Fatalf("admitted %d, expected %d", count, c.Expected.Admitted)
				}
			case "REPLAY_ADMISSION":
				r := newR(op.Reserve)
				r.Key, r.Digest = op.Key, op.Digest
				id := ""
				for n := 0; n < op.Repeat; n++ {
					result, e := l.Reserve(ctx, r, at, pass)
					if n == 0 {
						if e != nil {
							t.Fatal(e)
						}
						id = result.ID
						if e = l.Dispatch(ctx, id); e != nil {
							t.Fatal(e)
						}
					} else if result.ID != id || !errors.Is(e, ledger.ErrInProgress) {
						t.Fatalf("replay %q, %v", result.ID, e)
					}
				}
			case "ADMIT":
				r := newR(op.Reserve)
				r.Key, r.Digest = op.Key, op.Digest
				switch c.ID {
				case "BILL-015":
					seed("existing", month, "reserved", fixtureRequest{Price: "price_text_v1", Amount: op.Reserve}, c.Given.ExistingKey, c.Given.ExistingBody)
					if _, err = l.Reserve(ctx, r, at, pass); !errors.Is(err, ledger.ErrConflict) {
						t.Fatal(err)
					}
				case "BILL-018":
					if _, err = l.Reserve(ctx, r, at, pass); !errors.Is(err, ledger.ErrTenant) {
						t.Fatal(err)
					}
				case "BILL-019":
					// No matching credential represents a revoked credential removed from the credential store.
					var inactive error
					_, err = l.Reserve(ctx, r, at, func(tx *sql.Tx) error {
						_, inactive = authDevice(ctx, tx, "model", "synthetic-revoked")
						return inactive
					})
					if !errors.Is(err, sql.ErrNoRows) {
						t.Fatal(err)
					}
				case "BILL-023":
					// Close an independent handle to the authoritative database, never falling back to cached balances.
					closed, e := sql.Open("sqlite", filepath.Join(t.TempDir(), "closed.db"))
					if e != nil {
						t.Fatal(e)
					}
					closed.Close()
					if request, e := (ledger.Ledger{DB: closed}).Reserve(ctx, r, at, pass); e == nil || request.ID != "" {
						t.Fatalf("admitted unavailable DB: %v", e)
					}
				case "BILL-024":
					if _, err = l.Reserve(ctx, r, at, pass); !errors.Is(err, ledger.ErrMember) {
						t.Fatal(err)
					}
				case "BILL-025":
					if _, err = l.Reserve(ctx, r, at, pass); err != nil {
						t.Fatal(err)
					}
				case "BILL-026":
					seedModelIdentity(t, db, at)
					s.Config.Model = "model"
					req := httptest.NewRequest("POST", "/gateway/v1/responses", bytes.NewBufferString(`{"model":"model","input":"fixture"}`))
					req.Header.Set("Authorization", "Bearer "+testModelToken)
					w := httptest.NewRecorder()
					s.gateway(w, req)
					if w.Code != http.StatusServiceUnavailable {
						t.Fatalf("uncertified model %d", w.Code)
					}
				default:
					t.Fatal("unhandled admission fixture")
				}
			case "SETTLE_TWO_REQUESTS":
				for _, r := range c.Given.Requests {
					seed(r.ID, month, "dispatched", r, "", "")
					if err = l.Finish(ctx, r.ID, op.UsageEach.usage(), false); err != nil {
						t.Fatal(err)
					}
				}
			case "REPLAY_CONFIRM_TOPUP":
				for n := 0; n < op.Repeat; n++ {
					tx, e := db.Begin()
					if e != nil {
						t.Fatal(e)
					}
					if e = ledger.Credit(tx, "T", op.Bank, op.Credit); e != nil {
						tx.Rollback()
						t.Fatal(e)
					}
					if e = tx.Commit(); e != nil {
						t.Fatal(e)
					}
				}
			case "UPDATE_MEMBER_LIMIT":
				seedModelIdentity(t, db, at)
				execFixture(t, db, "UPDATE member_caps SET version=$1 WHERE tenant='T' AND member='M'", c.Given.BudgetVersion)
				tx, e := db.Begin()
				if e != nil {
					t.Fatal(e)
				}
				if _, e = setMemberCap(tx, "T", "M", op.Cap, int64(c.Given.BudgetVersion)); e != nil {
					tx.Rollback()
					t.Fatal(e)
				}
				if e = tx.Commit(); e != nil {
					t.Fatal(e)
				}
				var cap int64
				var version int
				if e = db.QueryRow("SELECT cap,version FROM member_caps WHERE tenant='T' AND member='M'").Scan(&cap, &version); e != nil || cap != op.Cap || version != c.Given.BudgetVersion+1 {
					t.Fatalf("cap %v version %v err %v", cap, version, e)
				}
			case "POST_COMPENSATION", "POST_NEGATIVE_ADJUSTMENT":
				source := c.Given.Original
				if source == "" {
					source = c.Given.CreditID
				}
				execFixture(t, db, "INSERT INTO wallet_entries(tenant,source,kind,amount,created) VALUES('T',$1,'credit',1,0)", source)
				tx, e := db.Begin()
				if e != nil {
					t.Fatal(e)
				}
				e = ledger.Adjust(tx, "T", "ADJUST", source, "fixture", op.Adjustment)
				if op.Adjustment < 0 {
					tx.Rollback()
					if !errors.Is(e, ledger.ErrWallet) {
						t.Fatal(e)
					}
				} else if e != nil {
					tx.Rollback()
					t.Fatal(e)
				} else if e = tx.Commit(); e != nil {
					t.Fatal(e)
				}
			default:
				t.Fatalf("missing fixture case %s", op.Type)
			}
			after := c.Expected.After
			var posted, reserved int64
			if err = db.QueryRow("SELECT posted,reserved FROM wallets WHERE tenant='T'").Scan(&posted, &reserved); err != nil {
				t.Fatal(err)
			}
			if posted != after.Wallet.Posted || reserved != after.Wallet.Reserved || posted-reserved != after.Wallet.Available {
				t.Fatalf("wallet %d, %d != %+v", posted, reserved, after.Wallet)
			}
			for _, s := range []struct {
				Subject string
				Months  map[string]fixturePeriod
			}{{"tenant", after.Tenant}, {"M", after.Member}} {
				for period, p := range s.Months {
					var spent, res int64
					if err = db.QueryRow("SELECT spent,reserved FROM periods WHERE tenant='T' AND subject=$1 AND month=$2", s.Subject, period).Scan(&spent, &res); err != nil {
						t.Fatal(err)
					}
					if spent != p.Settled || res != p.Reserved {
						t.Fatalf("%s %s period %d,%d expected %+v", s.Subject, period, spent, res, p)
					}
				}
			}
			var debits int
			if err = db.QueryRow("SELECT COUNT(*) FROM wallet_entries WHERE kind='usage'").Scan(&debits); err != nil {
				t.Fatal(err)
			}
			if debits != c.Expected.Debits {
				t.Fatalf("%d sales debits, want %d", debits, c.Expected.Debits)
			}
		})
	}
}
func execFixture(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

const testModelToken = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

func seedModelIdentity(t *testing.T, db *sql.DB, at time.Time) {
	t.Helper()
	execFixture(t, db, "INSERT INTO tenants(id,name) VALUES('T','tenant')")
	execFixture(t, db, "INSERT INTO members(id,tenant,name,role) VALUES('M','T','member','member')")
	exp := time.Now().Add(time.Hour).Unix()
	execFixture(t, db, "INSERT INTO devices(id,tenant,member,alias,os,build,arch,agent,token,expires) VALUES('D','T','M','test','windows','0','x64','0','hash',$1)", exp)
	execFixture(t, db, "INSERT INTO model_credentials VALUES($1,'D',$2)", protocol.SHA([]byte(testModelToken)), exp)
}
