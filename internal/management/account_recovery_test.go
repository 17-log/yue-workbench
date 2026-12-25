package management

import (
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

func TestLedgerRecoveryBlocksChargingUntilVerified(t *testing.T) {
	cfg := Config{Mode: "all", Demo: true, Model: "test-model", InputLimit: 120, OutputLimit: 15, DataDir: t.TempDir(),
		Price: ledger.Price{ID: "recovery-fixture", Input: "2.50", Cached: "0.25", Output: "10.00"}}
	s := openTestServer(t, cfg)
	tenant, device, token := setUpUpstreamTenant(t, s, 10000)
	var member string
	if err := s.DB.QueryRow("SELECT member FROM devices WHERE id=$1", device).Scan(&member); err != nil {
		t.Fatal(err)
	}
	otherAdminCode, financeCode, otherFinanceCode := protocol.Token(), protocol.Token(), protocol.Token()
	if err := s.Bootstrap("Independent tenant", "Independent admin", otherAdminCode, 10000); err != nil {
		t.Fatal(err)
	}
	var otherTenant string
	if err := s.DB.QueryRow("SELECT id FROM tenants WHERE id!=$1", tenant).Scan(&otherTenant); err != nil {
		t.Fatal(err)
	}
	if err := s.AddFinance(tenant, "Recovery finance", financeCode); err != nil {
		t.Fatal(err)
	}
	if err := s.AddFinance(otherTenant, "Independent finance", otherFinanceCode); err != nil {
		t.Fatal(err)
	}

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
	finance := login("Recovery finance", financeCode)
	otherFinance := login("Independent finance", otherFinanceCode)
	otherAdmin := login("Independent admin", otherAdminCode)
	const path = "/api/v1/tenant/wallet/reconciliation"
	const gateway = "/gateway/v1/responses"
	call := func(expected int) string {
		t.Helper()
		return requestPreview(t, h.Client(), h.URL, "POST", gateway, token,
			map[string]any{"model": cfg.Model, "input": "isolated fixture", "max_output_tokens": 15}, expected, nil)
	}
	readStatus := func(client *http.Client) accountRecoveryStatus {
		t.Helper()
		var result accountRecoveryStatus
		requestPreview(t, client, h.URL, "GET", path, "", nil, 200, &result)
		return result
	}
	book := s.Ledger()
	reserve := func() ledger.Request {
		t.Helper()
		now := time.Now()
		r, err := book.Reserve(t.Context(), ledger.Request{Tenant: tenant, Member: member, Device: device, Route: cfg.Model,
			Month: billingMonth(time.Now(), Identity{}.billingLocation()), Price: cfg.Price, Reserved: 100}, now, approveMeterFixture)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	call(200)
	unknown, unsent := reserve(), reserve()
	if err := book.DispatchAuthorized(t.Context(), unknown, approveMeterFixture); err != nil {
		t.Fatal(err)
	}
	if err := book.Unknown(t.Context(), unknown.ID); err != nil {
		t.Fatal(err)
	}
	checkCount := func(expected int) {
		t.Helper()
		if count, err := book.Reconcile(t.Context()); err != nil || count != expected {
			t.Fatalf("reconciliation affected %d tenants, expected %d: %v", count, expected, err)
		}
	}
	checkCount(0)
	exec := func(statement string, args ...any) {
		t.Helper()
		if _, err := s.DB.Exec(statement, args...); err != nil {
			t.Fatal(err)
		}
	}

	// Inject inconsistencies into the aggregate projections and add an
	// orphaned sale, which cannot be made valid by matching the wallet alone.
	exec("UPDATE wallets SET posted=posted+10,reserved=reserved-1 WHERE tenant=$1", tenant)
	exec("DELETE FROM periods WHERE tenant=$1 AND subject=$2 AND month=$3", tenant, member, unknown.Month)
	orphan := uuid.NewString()
	exec("INSERT INTO wallet_entries(tenant,source,kind,amount,created) VALUES($1,$2,'usage',-1,$3)", tenant, orphan, time.Now().Unix())
	checkCount(1)
	if blocked := call(503); !strings.Contains(blocked, "ACCOUNT_RECONCILIATION_REQUIRED") {
		t.Fatalf("wrong admission error: %s", blocked)
	}
	if err := book.DispatchAuthorized(t.Context(), unsent, approveMeterFixture); err != ledger.ErrReconciliation {
		t.Fatalf("previous reservation bypassed pause: %v", err)
	}
	frozen := readStatus(finance)
	if !frozen.Paused || !validUUID(frozen.Incident) || frozen.Checks == nil || *frozen.Checks != (ledger.AccountChecks{}) {
		t.Fatalf("unexpected failed checks: %+v %+v", frozen, frozen.Checks)
	}
	if readStatus(otherFinance).Paused {
		t.Fatal("independent tenant was frozen")
	}
	resume := path + "/resume"
	evidence := map[string]string{"incident_id": frozen.Incident, "evidence_sha256": protocol.SHA([]byte("isolated restoration evidence")),
		"reason": "verified restore of fixture data"}
	requestPreview(t, otherAdmin, h.URL, "GET", path, "", nil, 403, nil)
	requestPreview(t, otherAdmin, h.URL, "POST", resume, "", evidence, 403, nil)
	requestPreview(t, otherFinance, h.URL, "POST", resume, "", evidence, 409, nil)
	response := requestPreview(t, finance, h.URL, "POST", resume, "", evidence, 409, nil)
	if !strings.Contains(response, "LEDGER_CHECKS_FAILED") {
		t.Fatalf("faulty ledger was reopened: %s", response)
	}

	// Restore the exact projection and source rows from the pre-injection state.
	exec("DELETE FROM wallet_entries WHERE tenant=$1 AND source=$2", tenant, orphan)
	exec("INSERT INTO periods(tenant,subject,month,spent,reserved) VALUES($1,$2,$3,150,200)", tenant, member, unknown.Month)
	exec("UPDATE wallets SET posted=posted-10,reserved=reserved+1 WHERE tenant=$1", tenant)
	checkCount(1)
	ready := readStatus(finance)
	if !ready.Paused || ready.Incident != frozen.Incident || ready.Checks == nil || !ready.Checks.Passed() {
		t.Fatalf("restored account was not held for review: %+v %+v", ready, ready.Checks)
	}
	call(503)
	operation := uuid.NewString()
	for range 2 {
		requestPreviewKey(t, finance, h.URL, "POST", resume, "", operation, evidence, 200, nil)
	}
	if readStatus(finance).Paused {
		t.Fatal("verified tenant remained paused")
	}
	checkCount(0)
	call(200)
	var posted, held, recoveries, audits int64
	var status, attempt string
	if err := s.DB.QueryRow("SELECT posted,reserved FROM wallets WHERE tenant=$1", tenant).Scan(&posted, &held); err != nil || posted != 9700 || held != 200 {
		t.Fatalf("wallet posted %d held %d err %v", posted, held, err)
	}
	if err := s.DB.QueryRow("SELECT state,provider_attempt_id FROM usage_requests WHERE id=$1", unknown.ID).Scan(&status, &attempt); err != nil ||
		status != "reconciliation_required" || attempt != unknown.Attempt {
		t.Fatalf("original unknown request state=%s attempt=%s err=%v", status, attempt, err)
	}
	if err := s.DB.QueryRow("SELECT COUNT(*) FROM ledger_recoveries WHERE tenant=$1 AND incident_id=$2 AND evidence_sha256=$3", tenant, frozen.Incident, evidence["evidence_sha256"]).
		Scan(&recoveries); err != nil || recoveries != 1 {
		t.Fatalf("review evidence count %d error %v", recoveries, err)
	}
	if err := s.DB.QueryRow("SELECT COUNT(*) FROM audit WHERE tenant=$1 AND target=$2 AND action='wallet.reconcile.resume'", tenant, frozen.Incident).
		Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("audit count %d error %v", audits, err)
	}

	exec("DELETE FROM wallets WHERE tenant=$1", otherTenant)
	exec("UPDATE wallets SET posted=posted+1 WHERE tenant=$1", tenant)
	checkCount(2)
	next, missing := readStatus(finance), readStatus(otherFinance)
	if !next.Paused || next.Incident == frozen.Incident || !missing.Paused || missing.Checks == nil || missing.Checks.Wallet {
		t.Fatalf("new failure %+v missing wallet %+v", next, missing)
	}
	if body := requestPreview(t, finance, h.URL, "POST", resume, "", evidence, 409, nil); !strings.Contains(body, "LEDGER_INCIDENT_CHANGED") {
		t.Fatalf("stale evidence reopened a newer freeze: %s", body)
	}
}
