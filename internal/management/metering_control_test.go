package management

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func approveMeterFixture(*sql.Tx) error { return nil }

func TestScheduledPriceKeepsFrozenAdmission(t *testing.T) {
	cfg := Config{Mode: "all", Demo: true, Model: "test-model", InputLimit: 120, OutputLimit: 15, DataDir: t.TempDir(),
		Price: ledger.Price{ID: "base", Input: "2.50", Cached: "0.25", Output: "10.00"}}
	s := openTestServer(t, cfg)
	tk, priceCode := protocol.Token(), protocol.Token()
	if err := s.Bootstrap("Pricing fixtures", "Test administrator", tk, 10000); err != nil {
		t.Fatal(err)
	}
	var tenant, member string
	if err := s.DB.QueryRow("SELECT tenant,id FROM members WHERE role='admin'").Scan(&tenant, &member); err != nil {
		t.Fatal(err)
	}
	if err := s.AddPricingOperator(tenant, "Test pricing", priceCode, ""); err != nil {
		t.Fatal(err)
	}
	h := httptest.NewServer(s.Handler())
	defer h.Close()
	s.Config.PublicURL = h.URL
	login := func(account, code string) *http.Client {
		c := *h.Client()
		c.Jar, _ = cookiejar.New(nil)
		requestPreview(t, &c, h.URL, "POST", "/preview/login", "", map[string]string{"account": account, "code": code}, 200, nil)
		return &c
	}
	admin, pricing := login("Test administrator", tk), login("Test pricing", priceCode)
	now := time.Now()
	future := now.Add(time.Minute).UTC().Truncate(time.Microsecond)
	original := ledger.Request{Tenant: tenant, Member: member, Device: uuid.NewString(), Route: cfg.Model, Month: now.Format("2006-01"), Price: cfg.Price, Reserved: 500}
	book := s.Ledger()
	before, err := book.Reserve(t.Context(), original, now, approveMeterFixture)
	if err != nil {
		t.Fatal(err)
	}
	requestPreview(t, admin, h.URL, "GET", "/api/v1/platform/prices", "", nil, 403, nil)
	priceRoute := "/api/v1/platform/prices"
	body := priceFields{Model: makeModelID(cfg.Model), Currency: "CNY", Input: "3.00", Cached: "1.00", Output: "12.00", Adapter: meteringVersion,
		Effective: future.Format(time.RFC3339Nano), Reason: "scheduled synthetic change"}
	requestPreview(t, admin, h.URL, "POST", priceRoute, "", body, 403, nil)
	var published priceRecord
	requestPreview(t, pricing, h.URL, "POST", priceRoute, "", body, 201, &published)
	requestPreview(t, pricing, h.URL, "POST", priceRoute, "", body, 409, nil)
	read := func(at time.Time, want string) ledger.Price {
		t.Helper()
		p, err := s.priceAt(t.Context(), s.DB, at)
		if err != nil || p.ID != want {
			t.Fatalf("price %+v error %v want %s", p, err, want)
		}
		return p
	}
	read(future.Add(-time.Microsecond), cfg.Price.ID)
	current := read(future, published.ID)
	original.Price = current
	after, err := book.Reserve(t.Context(), original, future, approveMeterFixture)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []ledger.Request{before, after} {
		if err = book.Dispatch(t.Context(), r.ID); err != nil {
			t.Fatal(err)
		}
		if err = book.Finish(t.Context(), r.ID, &ledger.Usage{Input: 30, Cached: 5, Output: 8}, false); err != nil {
			t.Fatal(err)
		}
	}
	for _, expect := range []struct {
		request ledger.Request
		amount  int64
	}{{before, 144}, {after, 176}} {
		var got int64
		var id string
		if err = s.DB.QueryRow("SELECT price_id,amount FROM usage_requests WHERE id=$1", expect.request.ID).Scan(&id, &got); err != nil || got != expect.amount || id != expect.request.Price.ID {
			t.Fatalf("frozen price %q charge %d error %v", id, got, err)
		}
	}
}

func TestMeteringSourceReplayAndSettlement(t *testing.T) {
	key := protocol.Token()[:32]
	cfg := Config{Mode: "all", Demo: true, Model: "test-model", MeteringKey: key, MeteringSource: "synthetic-meter", DataDir: t.TempDir(),
		Price: ledger.Price{ID: "base", Input: "2.50", Cached: "0.25", Output: "10.00"}}
	s := openTestServer(t, cfg)
	if err := s.Bootstrap("Meter fixtures", "Meter administrator", protocol.Token(), 10000); err != nil {
		t.Fatal(err)
	}
	var tenant, member string
	if err := s.DB.QueryRow("SELECT tenant,id FROM members WHERE role='admin'").Scan(&tenant, &member); err != nil {
		t.Fatal(err)
	}
	book := s.Ledger()
	makeRequest := func(cap int64) ledger.Request {
		t.Helper()
		q := ledger.Request{Tenant: tenant, Member: member, Device: uuid.NewString(), Route: cfg.Model, Month: billingMonth(time.Now(), Identity{}.billingLocation()), Price: cfg.Price, Reserved: cap}
		r, err := book.Reserve(t.Context(), q, time.Now(), approveMeterFixture)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	first, notSent := makeRequest(100), makeRequest(50)
	if err := book.Dispatch(t.Context(), first.ID); err != nil {
		t.Fatal(err)
	}
	h := httptest.NewServer(s.Handler())
	defer h.Close()
	eventPath := "/internal/v1/usage-events"
	call := func(token, nonce string, at time.Time, body usageEvent, expect int, dst any) {
		t.Helper()
		requestPreviewKey(t, h.Client(), h.URL, "POST", eventPath, token, uuid.NewString(), body, expect, dst,
			map[string]string{"X-Event-Timestamp": at.UTC().Format(time.RFC3339), "X-Event-Nonce": nonce})
	}
	makeEvent := func(r ledger.Request, label string) usageEvent {
		return usageEvent{ID: uuid.NewString(), SourceKey: uuid.NewString(), Request: r.ID, Attempt: r.Attempt, Route: makeModelID(cfg.Model),
			State: label, Observed: protocol.Now(), Adapter: meteringVersion, Evidence: protocol.SHA([]byte("synthetic evidence"))}
	}
	now := time.Now()
	unknown := makeEvent(first, "unknown")
	replayNonce := uuid.NewString()
	call(protocol.Token(), replayNonce, now, unknown, 401, nil)
	call(key, replayNonce, now.Add(-6*time.Minute), unknown, 400, nil)
	bad := unknown
	bad.Attempt = uuid.NewString()
	call(key, replayNonce, now, bad, 404, nil)
	var receipt usageReceipt
	call(key, replayNonce, now, unknown, 200, &receipt)
	if receipt.Settled != nil || receipt.State != "reconciliation_required" {
		t.Fatalf("unknown usage %+v", receipt)
	}
	call(key, replayNonce, now, unknown, 409, nil)
	call(key, uuid.NewString(), now, unknown, 200, &receipt)
	if !receipt.Duplicate {
		t.Fatal("same source event not identified")
	}
	bad = unknown
	bad.Evidence = protocol.SHA([]byte("different evidence"))
	call(key, uuid.NewString(), now, bad, 409, nil)
	release := makeEvent(notSent, "not_dispatched")
	call(key, uuid.NewString(), now, release, 200, &receipt)
	if receipt.State != "released" || receipt.Settled != nil {
		t.Fatalf("not sent %+v", receipt)
	}
	final := makeEvent(first, "final")
	input, cached, output, reasoning := int64(30), int64(5), int64(8), int64(2)
	final.Usage = &certifiedUsage{Input: &input, Cached: &cached, Output: &output, Reasoning: &reasoning}
	excess := int64(40)
	bad = final
	bad.Usage = &certifiedUsage{Input: &input, Cached: &excess, Output: &output, Reasoning: &reasoning}
	call(key, uuid.NewString(), now, bad, 422, nil)
	call(key, uuid.NewString(), now, final, 200, &receipt)
	if receipt.State != "settled" || receipt.Settled == nil || *receipt.Settled != "100" {
		t.Fatalf("approved cap not applied %+v", receipt)
	}
	call(key, uuid.NewString(), now, final, 200, &receipt)
	if !receipt.Duplicate {
		t.Fatal("final duplicate was not recognized")
	}
	inconsistent := makeEvent(first, "final")
	inconsistent.Usage = &certifiedUsage{Input: &input, Cached: &cached, Output: &excess, Reasoning: &reasoning}
	call(key, uuid.NewString(), now, inconsistent, 409, nil)
	var charged, count, reserved, posted int64
	if err := s.DB.QueryRow("SELECT COUNT(*),COALESCE(SUM(amount),0) FROM wallet_entries WHERE tenant=$1 AND kind='usage'", tenant).Scan(&count, &charged); err != nil || count != 1 || charged != -100 {
		t.Fatalf("incorrect original sale count %d amount %d error %v", count, charged, err)
	}
	if err := s.DB.QueryRow("SELECT posted,reserved FROM wallets WHERE tenant=$1", tenant).Scan(&posted, &reserved); err != nil || posted != 9900 || reserved != 0 {
		t.Fatalf("wallet posted %d held %d error %v", posted, reserved, err)
	}
	var outbox int
	if err := s.DB.QueryRow("SELECT COUNT(*) FROM usage_settlement_outbox WHERE request_id=$1 AND state='settled' AND calculated=144", first.ID).
		Scan(&outbox); err != nil || outbox != 1 {
		t.Fatalf("transactional settlement record %d error %v", outbox, err)
	}
	if _, err := book.Reserve(context.Background(), ledger.Request{Tenant: tenant, Member: member, Device: uuid.NewString(), Route: cfg.Model,
		Month: billingMonth(time.Now(), Identity{}.billingLocation()), Price: cfg.Price, Reserved: 5}, time.Now(), approveMeterFixture); err != ledger.ErrPaused {
		t.Fatalf("cost overflow did not pause route: %v", err)
	}
}
