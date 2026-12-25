package management

import (
	"context"
	"encoding/csv"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestMonthlyBillRetainsClosedUsageAndLateCorrections(t *testing.T) {
	cfg := Config{Mode: "all", Demo: true, DataDir: t.TempDir(), Model: "monthly-fixture",
		Price: ledger.Price{ID: "monthly-rates", Input: "2.50", Cached: "0.25", Output: "10.00"}}
	s := openTestServer(t, cfg)
	adminCode, financeCode, employeeCode, outsiderCode := protocol.Token(), protocol.Token(), protocol.Token(), protocol.Token()
	if err := s.Bootstrap("Monthly statements", "Statement admin", adminCode, 1000000); err != nil {
		t.Fatal(err)
	}
	var tenant, employee string
	if err := s.DB.QueryRow("SELECT tenant,id FROM members WHERE role='admin'").Scan(&tenant, &employee); err != nil {
		t.Fatal(err)
	}
	if err := s.AddFinance(tenant, "Statement finance", financeCode); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec("INSERT INTO members(id,tenant,name,role,login) VALUES($1,$2,'Employee','member',$3)",
		uuid.NewString(), tenant, protocol.SHA([]byte(employeeCode))); err != nil {
		t.Fatal(err)
	}
	if err := s.Bootstrap("Outside company", "Outside admin", outsiderCode, 0); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	current, _ := billingPeriod(now, Identity{}.billingLocation())
	start := current.AddDate(0, -1, 0)
	month := start.Format("2006-01")
	book := s.Ledger()
	prepare := func(state string, u ledger.Usage) ledger.Request {
		t.Helper()
		r := ledger.Request{Tenant: tenant, Member: employee, MemberName: "Frozen name", DepartmentName: "Frozen department",
			Device: uuid.NewString(), Month: month, Route: cfg.Model, Price: cfg.Price, Reserved: 450}
		r, err := book.Reserve(t.Context(), r, start.Add(time.Minute), approveMeterFixture)
		if err != nil {
			t.Fatal(err)
		}
		if err = book.DispatchAuthorized(t.Context(), r, approveMeterFixture); err != nil {
			t.Fatal(err)
		}
		if state == "settled" {
			err = book.Finish(t.Context(), r.ID, &u, false)
		} else {
			err = book.Unknown(t.Context(), r.ID)
		}
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	paid := prepare("settled", ledger.Usage{Input: 30, Cached: 5, Output: 8, Reasoning: 2})
	waiting := prepare("reconciliation_required", ledger.Usage{})
	for range 51 {
		prepare("settled", ledger.Usage{})
	}
	manual := prepare("reconciliation_required", ledger.Usage{})

	h := httptest.NewServer(s.Handler())
	defer h.Close()
	s.Config.PublicURL = h.URL
	login := func(account, code string) *http.Client {
		t.Helper()
		c := *h.Client()
		c.Jar, _ = cookiejar.New(nil)
		requestPreview(t, &c, h.URL, "POST", "/preview/login", "", map[string]string{"account": account, "code": code}, 200, nil)
		return &c
	}
	admin := login("Statement admin", adminCode)
	finance := login("Statement finance", financeCode)
	member := login("Employee", employeeCode)
	outsider := login("Outside admin", outsiderCode)
	requestPreview(t, finance, h.URL, "POST", "/api/v1/tenant/billing-reviews/"+manual.ID+"/resolve", "", map[string]string{
		"charge_micro_cny": "0", "reason": "reviewed unknown usage", "evidence_sha256": protocol.SHA([]byte("monthly fixture")),
	}, 200, nil)
	adjust := func(source, amount, reason string) string {
		t.Helper()
		var result struct {
			ID string `json:"adjustment_id"`
		}
		requestPreview(t, finance, h.URL, "POST", "/api/v1/platform/adjustments", "", map[string]string{
			"correction_of": source, "reason": reason, "signed_amount_micro_cny": amount,
		}, 200, &result)
		return result.ID
	}
	refund := adjust(paid.ID, "25", "initial statement refund")
	const base = "/api/v1/tenant/monthly-bills/"
	path := base + month
	type overview struct {
		Live     monthlyBillTotals    `json:"live_totals"`
		Changed  bool                 `json:"has_changes"`
		Ended    bool                 `json:"period_ended"`
		Versions []monthlyBillVersion `json:"versions"`
	}
	type detail struct {
		Bill   monthlyBillVersion `json:"bill"`
		Totals monthlyBillTotals  `json:"totals"`
		Items  []map[string]any   `json:"items"`
		Cursor *string            `json:"next_cursor"`
	}
	read := func() overview {
		t.Helper()
		var report overview
		requestPreview(t, admin, h.URL, "GET", path, "", nil, 200, &report)
		return report
	}
	publish := func(c *http.Client, p, action string, expected int64, status int, key string) monthlyBillVersion {
		t.Helper()
		var result monthlyBillVersion
		if key == "" {
			key = uuid.NewString()
		}
		requestPreviewKey(t, c, h.URL, "POST", p+"/versions", "", key, map[string]any{
			"action": action, "expected_version": expected, "reason": "reviewed fixture evidence",
		}, status, &result)
		return result
	}
	getVersion := func(p string) (detail, string) {
		t.Helper()
		var version detail
		body := requestPreview(t, admin, h.URL, "GET", p, "", nil, 200, &version)
		return version, body
	}
	check := func(v monthlyBillTotals, original, refund, net, pending string, count int64) {
		t.Helper()
		if v.Original != original || v.Adjustment != refund || v.Net != net || v.PendingHold != pending || v.Pending != count {
			t.Fatalf("unexpected monthly amounts: %+v", v)
		}
	}
	requestPreview(t, member, h.URL, "GET", path, "", nil, 403, nil)
	requestPreview(t, outsider, h.URL, "GET", path+"/versions/1", "", nil, 404, nil)
	publish(admin, path, "draft", 0, 403, "")
	publish(finance, path, "close", 0, 409, "")
	requestPreview(t, finance, h.URL, "GET", base+"9999-01", "", nil, 400, nil)
	initial := read()
	if !initial.Ended || len(initial.Versions) != 0 {
		t.Fatalf("unexpected overview %+v", initial)
	}
	check(initial.Live, "144", "25", "119", "450", 1)

	currentPath := base + current.Format("2006-01")
	publish(finance, currentPath, "draft", 0, 201, "")
	publish(finance, currentPath, "close", 1, 409, "")
	op := uuid.NewString()
	draft := publish(finance, path, "draft", 0, 201, op)
	retry := publish(finance, path, "draft", 0, 201, op)
	if draft.ID != retry.ID || draft.Status != "draft" || draft.Version != 1 {
		t.Fatalf("draft replay: %+v %+v", draft, retry)
	}
	if _, err := s.DB.Exec("INSERT INTO ledger_incidents(tenant,first_seen,incident_id) VALUES($1,$2,$3)", tenant, now.Unix(), uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	publish(finance, path, "close", 1, 409, "")
	if _, err := s.DB.Exec("DELETE FROM ledger_incidents WHERE tenant=$1", tenant); err != nil {
		t.Fatal(err)
	}

	closed := publish(finance, path, "close", 1, 201, "")
	if closed.Version != 2 || closed.Status != "closed" || closed.Previous == nil || *closed.Previous != draft.ID {
		t.Fatalf("closed snapshot: %+v", closed)
	}
	publish(finance, path, "draft", 2, 409, "")
	oldPath := path + "/versions/2"
	before, oldJSON := getVersion(oldPath + "?section=pending")
	check(before.Totals, "144", "25", "119", "450", 1)
	if len(before.Items) != 1 || before.Items[0]["request_id"] != waiting.ID || before.Items[0]["original_charge_micro"] != nil {
		t.Fatalf("pending usage must be separate: %+v", before)
	}
	charges, _ := getVersion(oldPath)
	if len(charges.Items) != 50 || charges.Cursor == nil {
		t.Fatalf("page size %d", len(charges.Items))
	}
	nextURL := oldPath + "?cursor=" + url.QueryEscape(*charges.Cursor)
	next, _ := getVersion(nextURL)
	if len(next.Items) != 3 || next.Cursor != nil {
		t.Fatalf("last page %+v", next)
	}
	requestPreview(t, admin, h.URL, "GET", nextURL+"&section=pending", "", nil, 400, nil)
	requestPreview(t, finance, h.URL, "GET", nextURL, "", nil, 400, nil)
	oldCSV := requestPreview(t, finance, h.URL, "GET", oldPath+"/download?section=pending", "", nil, 200, nil)

	// Exact subsequent usage and chained adjustments change the live month
	// but the first published bill, including its pending CSV, stays intact.
	if err := book.Finish(context.Background(), waiting.ID, &ledger.Usage{Input: 10, Output: 8}, false); err != nil {
		t.Fatal(err)
	}
	late := read()
	if !late.Changed || len(late.Versions) != 2 {
		t.Fatalf("late outcome not surfaced: %+v", late)
	}
	check(late.Live, "249", "25", "224", "0", 0)
	publish(finance, path, "draft", 2, 201, "")
	reversal := adjust(refund, "-5", "=CSV escape fixture")
	stale := requestPreview(t, finance, h.URL, "POST", path+"/versions", "", map[string]any{"action": "close", "expected_version": 3, "reason": "stale review"}, 409, nil)
	if !strings.Contains(stale, "BILL_DRAFT_STALE") {
		t.Fatalf("stale draft accepted: %s", stale)
	}
	publish(finance, path, "draft", 3, 201, "")
	final := publish(finance, path, "close", 4, 201, "")
	if final.Version != 5 || final.Status != "closed" {
		t.Fatalf("revised snapshot: %+v", final)
	}
	latest := read()
	if latest.Changed || len(latest.Versions) != 5 {
		t.Fatalf("incorrect revision chain: %+v", latest)
	}
	check(latest.Live, "249", "20", "229", "0", 0)
	newPath := path + "/versions/5"
	corrections, _ := getVersion(newPath + "?section=corrections")
	if len(corrections.Items) != 2 || corrections.Items[0]["adjustment_id"] != reversal || corrections.Items[0]["correction_of"] != refund {
		t.Fatalf("correction provenance %+v", corrections.Items)
	}
	check(corrections.Totals, "249", "20", "229", "0", 0)
	csvBody := requestPreview(t, finance, h.URL, "GET", newPath+"/download?section=corrections", "", nil, 200, nil)
	rows, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(csvBody, "\uFEFF"))).ReadAll()
	if err != nil || len(rows) != 3 {
		t.Fatalf("CSV %s, error %v", csvBody, err)
	}
	data := rows[1]
	if data[slices.Index(rows[0], "signed_amount_micro")] != "-5" || data[slices.Index(rows[0], "reason")] != "'=CSV escape fixture" {
		t.Fatalf("unsafe or inaccurate correction CSV %v", data)
	}
	_, original := getVersion(oldPath + "?section=pending")
	if original != oldJSON || requestPreview(t, finance, h.URL, "GET", oldPath+"/download?section=pending", "", nil, 200, nil) != oldCSV {
		t.Fatal("late activity mutated the closed monthly bill")
	}
	if err = book.Finish(t.Context(), manual.ID, &ledger.Usage{Input: 10, Output: 1}, false); err != nil {
		t.Fatal(err)
	}
	observed := read()
	if !observed.Changed {
		t.Fatal("late measurement for a manually reviewed request was not surfaced")
	}
	check(observed.Live, "249", "20", "229", "0", 0)
	publish(finance, path, "draft", 5, 201, "")
	publish(finance, path, "close", 6, 201, "")
	revised, _ := getVersion(path + "/versions/7")
	check(revised.Totals, "249", "20", "229", "0", 0)
	if row := revised.Items[0]; row["request_id"] != manual.ID || row["original_charge_micro"] != "0" || row["late_observed_charge_micro"] != "35" {
		t.Fatalf("late certification overwrote the historical reviewed charge: %+v", row)
	}
	if bad, err := book.Reconcile(t.Context()); err != nil || bad != 0 {
		t.Fatalf("monthly snapshots altered ledger: %d paused, error %v", bad, err)
	}
}
