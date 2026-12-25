package management

import (
	"database/sql"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestBillingReviewAndRouteRevalidation(t *testing.T) {
	meteringKey := protocol.Token()
	cfg := Config{Mode: "all", Demo: true, Model: "test-model", InputLimit: 120, OutputLimit: 15,
		DataDir: t.TempDir(), MeteringSource: "isolated-provider", MeteringKey: meteringKey,
		Price: ledger.Price{ID: "base", Input: "2.50", Cached: "0.25", Output: "10.00"}}
	s := openTestServer(t, cfg)
	tenant, device, token := setUpUpstreamTenant(t, s, 10000)
	var member string
	if err := s.DB.QueryRow("SELECT member FROM devices WHERE id=$1", device).Scan(&member); err != nil {
		t.Fatal(err)
	}
	otherAdmin := protocol.Token()
	if err := s.Bootstrap("Second tenant", "Separate admin", otherAdmin, 0); err != nil {
		t.Fatal(err)
	}
	var otherTenant string
	if err := s.DB.QueryRow("SELECT id FROM tenants WHERE id!=$1", tenant).Scan(&otherTenant); err != nil {
		t.Fatal(err)
	}
	financeCode, pricingCode, otherFinanceCode := protocol.Token(), protocol.Token(), protocol.Token()
	if err := s.AddFinance(tenant, "Review finance", financeCode); err != nil {
		t.Fatal(err)
	}
	if err := s.AddFinance(otherTenant, "Separate finance", otherFinanceCode); err != nil {
		t.Fatal(err)
	}
	if err := s.AddPricingOperator(tenant, "Review pricing", pricingCode, ""); err != nil {
		t.Fatal(err)
	}
	book := s.Ledger()
	prepare := func() ledger.Request {
		t.Helper()
		q := ledger.Request{Tenant: tenant, Device: device, Member: member, MemberName: "fixture employee", Month: "2026-01",
			Route: cfg.Model, Price: cfg.Price, Reserved: 100, InputLimit: 120, OutputLimit: 15}
		admitted, err := book.Reserve(t.Context(), q, time.Now(), approveMeterFixture)
		if err != nil {
			t.Fatal(err)
		}
		if err = book.DispatchAuthorized(t.Context(), admitted, approveMeterFixture); err != nil {
			t.Fatal(err)
		}
		return admitted
	}
	first, second, warning := prepare(), prepare(), prepare()

	h := httptest.NewServer(s.Handler())
	defer h.Close()
	s.Config.PublicURL = h.URL
	login := func(account, code string) *http.Client {
		t.Helper()
		client := *h.Client()
		client.Jar, _ = cookiejar.New(nil)
		requestPreview(t, &client, h.URL, "POST", "/preview/login", "", map[string]string{"account": account, "code": code}, 200, nil)
		return &client
	}
	finance := login("Review finance", financeCode)
	pricing := login("Review pricing", pricingCode)
	otherFinance := login("Separate finance", otherFinanceCode)
	admin := login("Separate admin", otherAdmin)
	const route = "/api/v1/platform/billing-route"
	const queue = "/api/v1/tenant/billing-reviews"
	const response = "/gateway/v1/responses"
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := s.DB.Exec(statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	request := func(client *http.Client, method, path string, payload any, status int, dst any) string {
		t.Helper()
		return requestPreview(t, client, h.URL, method, path, "", payload, status, dst)
	}

	if err := book.PauseUnknown(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	var current struct {
		ID          string `json:"pause_id"`
		Digest      string `json:"route_sha256"`
		Outstanding int    `json:"pending_review_count"`
		Count       int    `json:"incident_count"`
		Paused      bool   `json:"paused"`
	}
	request(pricing, "GET", route, nil, 200, &current)
	if !current.Paused || !validUUID(current.ID) || current.Outstanding != 1 {
		t.Fatalf("unexpected first pause: %+v", current)
	}
	reviewInput := map[string]string{"pause_id": current.ID, "price_version_id": "base", "route_sha256": current.Digest,
		"evidence_sha256": protocol.SHA([]byte("fixture recertification evidence")), "reason": "isolated TLS route evidence"}
	request(finance, "POST", route+"/revalidate", reviewInput, 403, nil)
	request(pricing, "GET", queue, nil, 403, nil)
	pending := request(pricing, "POST", route+"/revalidate", reviewInput, 409, nil)
	if !strings.Contains(pending, "ROUTE_REVIEW_PENDING") {
		t.Fatalf("unexpected unfinished route review: %s", pending)
	}
	if err := book.PauseUnknown(t.Context(), second); err != nil {
		t.Fatal(err)
	}
	if err := book.Unknown(t.Context(), warning.ID); err != nil {
		t.Fatal(err)
	}
	// Advance just the two queued timestamps to test automatic escalation.
	now := time.Now()
	exec("UPDATE usage_settlement_outbox SET created=$1 WHERE request_id=$2 AND state='reconciliation_required'", now.Add(-25*time.Hour).Unix(), first.ID)
	exec("UPDATE usage_settlement_outbox SET created=$1 WHERE request_id=$2 AND state='reconciliation_required'", now.Add(-11*time.Minute).Unix(), warning.ID)
	ages, err := book.ReviewBacklog(t.Context(), now)
	if err != nil || ages.Warning != 1 || ages.Escalated != 1 {
		t.Fatalf("backlog %+v, error %v", ages, err)
	}
	request(pricing, "GET", route, nil, 200, &current)
	if current.ID == reviewInput["pause_id"] || current.Outstanding != 2 || current.Count != 2 {
		t.Fatalf("unexpected combined incidents: %+v", current)
	}
	if stale := request(pricing, "POST", route+"/revalidate", reviewInput, 409, nil); !strings.Contains(stale, "ROUTE_PAUSE_CHANGED") {
		t.Fatalf("superseded report accepted: %s", stale)
	}
	reviewInput["pause_id"] = current.ID
	incidentListing := request(pricing, "GET", route+"/incidents", nil, 200, nil)
	if !strings.Contains(incidentListing, first.ID) || !strings.Contains(incidentListing, second.ID) {
		t.Fatalf("missing active route incidents: %s", incidentListing)
	}

	var listed struct {
		Items []struct {
			Request  string `json:"request_id"`
			Priority string `json:"priority"`
		}
	}
	request(finance, "GET", queue, nil, 200, &listed)
	if len(listed.Items) != 3 || listed.Items[0].Request != first.ID || listed.Items[0].Priority != "escalated" || listed.Items[1].Priority != "warning" {
		t.Fatalf("unexpected tenant review queue: %+v", listed)
	}
	request(otherFinance, "GET", queue, nil, 200, &listed)
	if len(listed.Items) != 0 {
		t.Fatalf("cross-tenant disclosure: %+v", listed)
	}
	manual := map[string]string{"charge_micro_cny": "101", "reason": "controlled exception review",
		"evidence_sha256": protocol.SHA([]byte("provider investigation report"))}
	closeFirst := queue + "/" + first.ID + "/resolve"
	request(admin, "POST", closeFirst, manual, 403, nil)
	request(otherFinance, "POST", closeFirst, manual, 404, nil)
	request(finance, "POST", closeFirst, manual, 422, nil)
	// Finance can close historical requests while inference is disabled.
	exec("UPDATE tenants SET status='suspended',active=0 WHERE id=$1", tenant)
	request(finance, "GET", queue, nil, 200, nil)
	manual["charge_micro_cny"] = "70"
	operation := uuid.NewString()
	for range 2 {
		requestPreviewKey(t, finance, h.URL, "POST", closeFirst, "", operation, manual, 200, nil)
	}
	request(finance, "POST", closeFirst, manual, 409, nil)
	manual["charge_micro_cny"] = "0"
	request(finance, "POST", queue+"/"+second.ID+"/resolve", manual, 200, nil)
	exec("UPDATE tenants SET status='active',active=1 WHERE id=$1", tenant)
	var charged int64
	var originalUsage sql.NullInt64
	if err = s.DB.QueryRow("SELECT amount,input_tokens FROM usage_requests WHERE id=$1", first.ID).Scan(&charged, &originalUsage); err != nil || charged != 70 || originalUsage.Valid {
		t.Fatalf("manual charge %d observed usage %+v error %v", charged, originalUsage, err)
	}
	var spent, reserved int64
	if err = s.DB.QueryRow("SELECT spent,reserved FROM periods WHERE tenant=$1 AND subject=$2 AND month='2026-01'", tenant, member).
		Scan(&spent, &reserved); err != nil || spent != 70 || reserved != 100 {
		t.Fatalf("period after review %d %d %v", spent, reserved, err)
	}

	// Late certified usage is a linked observation. The original charge and
	// period remain eligible only for the regular audited adjustment workflow.
	input, cached, output := int64(10), int64(0), int64(1)
	outcome := usageEvent{ID: uuid.NewString(), SourceKey: uuid.NewString(), Request: first.ID, Attempt: first.Attempt, Route: makeModelID(cfg.Model),
		State: "final", Observed: protocol.Now(), Adapter: meteringVersion, Evidence: manual["evidence_sha256"],
		Usage: &certifiedUsage{Input: &input, Cached: &cached, Output: &output}}
	var receipt usageReceipt
	meter := func(expect int) {
		t.Helper()
		requestPreviewKey(t, h.Client(), h.URL, "POST", "/internal/v1/usage-events", meteringKey, uuid.NewString(), outcome, expect, &receipt,
			map[string]string{"X-Event-Timestamp": time.Now().UTC().Format(time.RFC3339), "X-Event-Nonce": uuid.NewString()})
	}
	meter(200)
	if receipt.Settled == nil || *receipt.Settled != "70" {
		t.Fatalf("late event altered charge: %+v", receipt)
	}
	meter(200)
	if !receipt.Duplicate {
		t.Fatal("duplicate late event was not identified")
	}
	outcome.ID, outcome.SourceKey = uuid.NewString(), uuid.NewString()
	output++
	meter(409)
	reviewed := request(finance, "GET", queue+"?status=reviewed&request_id="+first.ID, nil, 200, nil)
	for _, field := range []string{`"observed_amount_micro_cny":"35"`, `"charge_micro_cny":"70"`, `"input_tokens":10`} {
		if !strings.Contains(reviewed, field) {
			t.Fatalf("manual review missing %s in %s", field, reviewed)
		}
	}

	exec("INSERT INTO ledger_incidents(tenant,first_seen) VALUES($1,$2)", tenant, now.Unix())
	request(pricing, "POST", route+"/revalidate", reviewInput, 409, nil)
	exec("DELETE FROM ledger_incidents WHERE tenant=$1", tenant)
	reviewInput["price_version_id"] = "obsolete"
	request(pricing, "POST", route+"/revalidate", reviewInput, 409, nil)
	reviewInput["price_version_id"] = "base"
	reviewInput["route_sha256"] = protocol.SHA([]byte("changed route"))
	request(pricing, "POST", route+"/revalidate", reviewInput, 409, nil)
	reviewInput["route_sha256"] = current.Digest
	restoration := uuid.NewString()
	for range 2 {
		requestPreviewKey(t, pricing, h.URL, "POST", route+"/revalidate", "", restoration, reviewInput, 200, nil)
	}
	request(pricing, "POST", route+"/revalidate", reviewInput, 409, nil)
	request(pricing, "GET", route, nil, 200, &current)
	if current.Paused || current.Count != 0 || current.Outstanding != 0 {
		t.Fatalf("route did not reopen: %+v", current)
	}
	var reviewedIncidents int
	if err = s.DB.QueryRow("SELECT COUNT(*) FROM route_pause_events e JOIN route_reviews r ON r.id=e.review WHERE r.trigger=$1", reviewInput["pause_id"]).
		Scan(&reviewedIncidents); err != nil || reviewedIncidents != 2 {
		t.Fatalf("recertification evidence lost incidents %d %v", reviewedIncidents, err)
	}
	requestPreview(t, h.Client(), h.URL, "POST", response, token, map[string]any{"model": cfg.Model, "input": "fixture", "max_output_tokens": 15}, 200, nil)
	if bad, err := book.Reconcile(t.Context()); err != nil || bad != 0 {
		t.Fatalf("reconciliation count %d err %v", bad, err)
	}
}
