package management

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestBudgetPoliciesThroughInvitationsApprovalAndAdmission(t *testing.T) {
	check := validateDeviceContract(t)
	s := openTestServer(t, Config{Demo: true, Mode: "all", DataDir: t.TempDir()})
	adminCode, outsideCode := protocol.Token(), protocol.Token()
	if err := s.Bootstrap("Budget fixture", "Administrator", adminCode, 1_000_000_000); err != nil {
		t.Fatal(err)
	}
	if err := s.Bootstrap("Other budget tenant", "Outside", outsideCode, 0); err != nil {
		t.Fatal(err)
	}
	h := httptest.NewServer(s.Handler())
	defer h.Close()
	s.Config.PublicURL = h.URL
	client := func(account, code string) *http.Client {
		c := *h.Client()
		c.Jar, _ = cookiejar.New(nil)
		if code != "" {
			requestPreview(t, &c, h.URL, "POST", "/preview/login", "", map[string]string{"account": account, "code": code}, 200, nil)
		}
		return &c
	}
	admin, outside, employee := client("administrator", adminCode), client("outside", outsideCode), client("", "")
	call := func(c *http.Client, method, path string, input any, status int, dst any, headers ...map[string]string) string {
		t.Helper()
		return requestPreviewKey(t, c, h.URL, method, path, "", uuid.NewString(), input, status, dst, headers...)
	}
	const defaultPath = "/api/v1/tenant/member-default-budget"
	const memberPath = "/api/v1/tenant/members"
	const requestPath = "/api/v1/budget-requests"
	var owner struct {
		Tenant string `json:"tenant_id"`
		ID     string `json:"member_id"`
	}
	call(admin, "GET", "/api/v1/me", nil, 200, &owner)
	etag := func(version int64) map[string]string {
		return map[string]string{"If-Match": strconv.Quote(amount(version))}
	}
	changeDefault := func(limit any, version int64, status int) {
		t.Helper()
		call(admin, "PATCH", defaultPath, map[string]any{"limit_micro": limit, "reason": "new joiners"}, status, nil, etag(version))
	}
	changeDefault("40000000", 1, 200)
	changeDefault("70000000", 1, 409)
	var inv invitation
	call(admin, "POST", memberPath+"/invitations", inviteInput{Email: "employee@example.test", Name: "Employee", Roles: []string{"member"}}, 201, &inv)
	changeDefault("70000000", 2, 200)
	var preview importPreview
	call(admin, "POST", memberPath+"/import-previews", map[string]any{"members": []inviteInput{
		{Email: "other@example.test", Name: "Other Employee", Roles: []string{"member"}},
	}}, 200, &preview)
	call(admin, "POST", memberPath+"/imports", map[string]any{"preview_id": preview.ID, "skip_conflicts": false}, 200, nil)
	var invitedCap int64
	if err := s.DB.QueryRow(`SELECT c.cap FROM member_caps c JOIN members m ON m.id=c.member WHERE m.tenant=$1 AND m.name='Other Employee'`, owner.Tenant).Scan(&invitedCap); err != nil || invitedCap != 70_000_000 {
		t.Fatalf("import default: %d, %v", invitedCap, err)
	}
	var link struct {
		URL string `json:"invitation_url"`
	}
	call(admin, "GET", memberPath+"/invitations/"+inv.ID+"/link", nil, 200, &link)
	_, secret, _ := strings.Cut(link.URL, "#invite=")
	call(employee, "POST", "/preview/accept-invite", map[string]string{"invite": secret, "code": protocol.Token()}, 200, nil)
	var self struct {
		ID string `json:"member_id"`
	}
	call(employee, "GET", "/api/v1/me", nil, 200, &self)
	call(employee, "GET", defaultPath, nil, 403, nil)
	call(outside, "GET", memberPath+"/"+self.ID+"/budget", nil, 404, nil)
	myPath := "/api/v1/me/budget"
	memberBudget := memberPath + "/" + self.ID + "/budget"
	load := func(c *http.Client, path string) periodBudget {
		t.Helper()
		var out periodBudget
		check("BudgetSnapshot", call(c, "GET", path, nil, 200, &out))
		return out
	}
	before := load(employee, myPath)
	if before.Limit == nil || *before.Limit != "40000000" || load(admin, myPath).Limit != nil {
		t.Fatal("captured invitation cap or preexisting administrator budget changed")
	}
	set := func(path, scope string, limit any, version int64, status int) string {
		t.Helper()
		return call(admin, "PATCH", path, map[string]any{"limit_micro": limit, "applies_to": scope, "reason": "test limit"}, status, nil, etag(version))
	}
	check("BudgetSnapshot", set(memberBudget, currentBudgetPeriod, "0", before.Version, 200))
	check("BudgetSnapshot", set("/api/v1/tenant/budget", nextBudgetDefault, "800000000", 1, 200))
	after := load(employee, myPath)
	if after.Limit == nil || *after.Limit != "0" || after.PeriodID != before.PeriodID {
		t.Fatalf("current override created another period: %+v", after)
	}
	nextPath := memberBudget + "?applies_to=" + nextBudgetDefault
	next := load(admin, nextPath)
	if next.Limit == nil || *next.Limit != "40000000" || next.PeriodID == after.PeriodID {
		t.Fatalf("next projection: %+v", next)
	}
	var application budgetApplication
	check("BudgetRequest", call(employee, "POST", requestPath, map[string]any{"target_limit_micro": "200000000",
		"applies_to": nextBudgetDefault, "reason": "next month"}, 201, &application))
	if application.Applies != nextBudgetDefault || application.Status != "pending" || application.Period != nil {
		t.Fatalf("submitted request: %+v", application)
	}
	reviewPath := requestPath + "/" + application.ID + "/review"
	staleReview := map[string]any{"decision": "approved", "reason": "verified allocation", "approved_limit_micro": "150000000",
		"budget_if_match": strconv.Quote(amount(next.Version - 1))}
	call(employee, "POST", reviewPath, staleReview, 403, nil, etag(1))
	call(outside, "POST", reviewPath, staleReview, 404, nil, etag(1))
	body := call(admin, "POST", reviewPath, staleReview, 409, nil, etag(1))
	if !strings.Contains(body, "VERSION_CONFLICT") {
		t.Fatalf("unexpected stale approval: %s", body)
	}
	staleReview["budget_if_match"] = strconv.Quote(amount(next.Version))
	key := uuid.NewString()
	for range 2 {
		check("BudgetRequest", requestPreviewKey(t, admin, h.URL, "POST", reviewPath, "", key, staleReview, 200, &application, etag(1)))
	}
	if application.Status != "approved" || application.Version != 2 {
		t.Fatalf("approved application: %+v", application)
	}
	check("BudgetSnapshot", set(memberBudget, currentBudgetPeriod, nil, next.Version+1, 200))
	next = load(admin, nextPath)
	if *next.Limit != "150000000" || load(employee, myPath).Limit != nil {
		t.Fatalf("explicit null must override this month only: %+v", next)
	}

	// Retain independent counters and use the month's policy at the boundary.
	currentStart, nextStart := billingPeriod(time.Now(), Identity{}.billingLocation())
	reserve := func(period time.Time, cost int64) (ledger.Request, error) {
		t.Helper()
		return s.Ledger().Reserve(t.Context(), ledger.Request{Tenant: owner.Tenant, Member: self.ID, Device: uuid.NewString(),
			Route: s.Config.Model, Month: period.Format("2006-01"), Price: s.Config.Price, Reserved: cost}, period, func(*sql.Tx) error { return nil })
	}
	atLastSecond := nextStart.Add(-time.Second)
	priorUse, err := reserve(atLastSecond, 200_000_000)
	if err != nil {
		t.Fatalf("current uncapped rule: %v", err)
	}
	if _, err = reserve(nextStart, 150_000_001); !errors.Is(err, ledger.ErrMember) {
		t.Fatalf("next month's cap did not apply: %v", err)
	}
	newUse, err := reserve(nextStart, 150_000_000)
	if err != nil {
		t.Fatal(err)
	}
	later, err := reserve(nextStart.AddDate(0, 1, 0), 150_000_000)
	if err != nil {
		t.Fatal("recurring cap must continue into subsequent months:", err)
	}
	for _, use := range []ledger.Request{priorUse, newUse, later} {
		var revision, reserved int64
		var period string
		if err = s.DB.QueryRow(`SELECT u.member_budget_version,u.month,p.reserved FROM usage_requests u JOIN periods p
			ON p.tenant=u.tenant AND p.subject=u.member AND p.month=u.month WHERE u.id=$1`, use.ID).Scan(&revision, &period, &reserved); err != nil ||
			revision != next.Version || period != use.Month || reserved != use.Reserved {
			t.Fatalf("period or policy snapshot: %d %s %d %v", revision, period, reserved, err)
		}
	}
	if currentStart.Format("2006-01") != priorUse.Month || newUse.Month != nextStart.Format("2006-01") {
		t.Fatalf("wrong period boundary: %q -> %q", priorUse.Month, newUse.Month)
	}

	var expired budgetApplication
	call(employee, "POST", requestPath, map[string]any{"target_limit_micro": nil, "applies_to": currentBudgetPeriod,
		"reason": "request expires at the month boundary"}, 201, &expired)
	execFixture(t, s.DB, "UPDATE budget_requests SET target_month=$1 WHERE id=$2", currentStart.AddDate(0, -1, 0).Format("2006-01"), expired.ID)
	rejection := map[string]any{"decision": "rejected", "reason": "review"}
	if out := call(admin, "POST", requestPath+"/"+expired.ID+"/review", rejection, 409, nil, etag(1)); !strings.Contains(out, "BUDGET_REQUEST_EXPIRED") {
		t.Fatalf("expired request: %s", out)
	}
	var listing struct {
		Next string `json:"next_cursor"`
	}
	filter := "?limit=1"
	check("BudgetRequestPage", call(admin, "GET", requestPath+filter, nil, 200, &listing))
	if listing.Next == "" {
		t.Fatal("missing request page cursor")
	}
	check("BudgetRequestPage", call(admin, "GET", requestPath+filter+"&cursor="+url.QueryEscape(listing.Next), nil, 200, nil))
	call(outside, "GET", requestPath+filter+"&cursor="+url.QueryEscape(listing.Next), nil, 400, nil)
	var count int
	if err = s.DB.QueryRow("SELECT COUNT(*) FROM audit WHERE tenant=$1 AND target=$2 AND action='budget.review'", owner.Tenant, application.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("approval audit count %d: %v", count, err)
	}
	var payload any
	if err = json.Unmarshal([]byte(call(admin, "GET", "/api/v1/tenant/wallet", nil, 200, nil)), &payload); err != nil ||
		payload.(map[string]any)["posted_balance_micro_cny"] != "1000000000" {
		t.Fatalf("budget operations changed wallet balance: %+v", payload)
	}
}
