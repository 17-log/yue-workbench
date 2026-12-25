package management

import (
	"archive/zip"
	"bytes"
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

func TestTenantProvisioningSuspensionAndExports(t *testing.T) {
	s := openTestServer(t, Config{Mode: "all", Demo: true, Model: "synthetic", DataDir: t.TempDir(), Price: ledger.Price{ID: "fixture", Input: "2.50", Cached: "0.25", Output: "10.00"}})
	if err := s.Bootstrap("Platform foundation", "Foundation admin", protocol.Token(), 0); err != nil {
		t.Fatal(err)
	}
	var foundation, foundationAdmin string
	if err := s.DB.QueryRow("SELECT tenant,id FROM members WHERE name='Foundation admin'").Scan(&foundation, &foundationAdmin); err != nil {
		t.Fatal(err)
	}
	if err := s.AddTenantOperator(foundation, "Provisioner", protocol.Token(), ""); err != nil {
		t.Fatal(err)
	}
	var operatorID string
	if err := s.DB.QueryRow("SELECT id FROM members WHERE tenant=$1 AND role='platform'", foundation).Scan(&operatorID); err != nil {
		t.Fatal(err)
	}
	// Provider integration is exercised separately. Here we issue a test session
	// for each pre-authenticated principal through the production cookie format.
	s.oidc = &loginOIDC{}
	h := httptest.NewServer(s.Handler())
	defer h.Close()
	s.Config.PublicURL = h.URL
	to, err := url.Parse(h.URL)
	if err != nil {
		t.Fatal(err)
	}
	portal := func(id string) *http.Client {
		t.Helper()
		client := *h.Client()
		client.Jar, _ = cookiejar.New(nil)
		w := httptest.NewRecorder()
		if err := s.setPortalSession(w, t.Context(), id, "oidc"); err != nil {
			t.Fatal(err)
		}
		client.Jar.SetCookies(to, w.Result().Cookies())
		return &client
	}
	operator, unprivileged := portal(operatorID), portal(foundationAdmin)
	api := func(client *http.Client, method, path string, input any, want int, out any) string {
		t.Helper()
		return requestPreview(t, client, h.URL, method, path, "", input, want, out)
	}
	platform := "/api/v1/platform/tenants"
	api(unprivileged, "GET", platform, nil, 403, nil)
	tenantInput := map[string]string{"name": "Customer fixture", "timezone": "America/Los_Angeles", "admin_email": "customer@example.test", "service_plan_reference": "synthetic", "service_region": "US West"}
	var tenant tenantContext
	api(operator, "POST", platform, tenantInput, 201, &tenant)
	api(operator, "POST", platform, tenantInput, 409, nil)
	if tenant.Timezone != "America/Los_Angeles" {
		t.Fatal(tenant)
	}
	settingsPath := platform + "/" + tenant.ID + "/settings"
	api(unprivileged, "GET", settingsPath, nil, 403, nil)
	var settings tenantSettings
	api(operator, "GET", settingsPath, nil, 200, &settings)
	if settings.TimezoneLocked || settings.Region != "US West" || settings.Plan != "synthetic" {
		t.Fatal(settings)
	}
	patchSettings := func(zone string, version int64, status int) string {
		t.Helper()
		return requestPreviewKey(t, operator, h.URL, "PATCH", settingsPath, "", uuid.NewString(),
			map[string]string{"timezone": zone, "service_region": "US East", "service_plan_reference": "synthetic v2", "reason": "settings fixture"}, status, &settings,
			map[string]string{"If-Match": strconv.Quote(strconv.FormatInt(version, 10))})
	}
	patchSettings("Local", 1, 400)
	patchSettings("America/New_York", 2, 409)
	patchSettings("America/New_York", 1, 200)
	if settings.Version != 2 || settings.Timezone != "America/New_York" || settings.Region != "US East" {
		t.Fatal(settings)
	}

	var createdMember string
	var balance int64
	if err = s.DB.QueryRow("SELECT posted FROM wallets WHERE tenant=$1", tenant.ID).Scan(&balance); err != nil || balance != 0 {
		t.Fatalf("provisioned wallet %d error %v", balance, err)
	}
	if err = s.DB.QueryRow("SELECT id FROM members WHERE tenant=$1 AND role='admin' AND active=0", tenant.ID).Scan(&createdMember); err != nil {
		t.Fatal(err)
	}
	api(operator, "GET", platform+"/"+tenant.ID+"/initial-invitation", nil, 200, nil)
	api(operator, "GET", "/api/v1/tenant/wallet", nil, 403, nil)
	var first struct {
		Items []tenantContext
		More  bool   `json:"has_more"`
		Next  string `json:"next_cursor"`
	}
	api(operator, "GET", platform+"?limit=1", nil, 200, &first)
	if len(first.Items) != 1 || !first.More || first.Next == "" {
		t.Fatalf("bad tenant page %+v", first)
	}
	api(operator, "GET", platform+"?limit=1&cursor="+first.Next, nil, 200, nil)
	if _, err = s.DB.Exec("UPDATE members SET active=1,name='=potential spreadsheet formula' WHERE id=$1", createdMember); err != nil {
		t.Fatal(err)
	}
	customer := portal(createdMember)
	deviceID, deviceToken, modelToken := uuid.NewString(), protocol.Token(), protocol.Token()
	expire := time.Now().Add(time.Hour).Unix()
	if _, err = s.DB.Exec(`INSERT INTO devices(id,tenant,member,alias,os,build,arch,agent,token,expires)
		VALUES($1,$2,$3,'test device','windows','26100.4349','x64',$4,$5,$6)`, deviceID, tenant.ID, createdMember, protocol.Version, protocol.SHA([]byte(deviceToken)), expire); err != nil {
		t.Fatal(err)
	}
	if _, err = s.DB.Exec("INSERT INTO model_credentials(token,device,expires) VALUES($1,$2,$3)", protocol.SHA([]byte(modelToken)), deviceID, expire); err != nil {
		t.Fatal(err)
	}
	var me struct {
		Timezone string `json:"tenant_timezone"`
		Region   string `json:"service_region"`
	}
	api(customer, "GET", "/api/v1/me", nil, 200, &me)
	if me.Timezone != settings.Timezone || me.Region != settings.Region {
		t.Fatal(me)
	}
	var budget periodBudget
	api(customer, "GET", "/api/v1/tenant/budget", nil, 200, &budget)
	if budget.Zone != me.Timezone {
		t.Fatal(budget)
	}
	var got struct {
		Timezone string `json:"timezone"`
		Start    string `json:"start_at"`
		End      string `json:"end_at"`
	}
	expectRange := func(path, start, end string) {
		t.Helper()
		api(customer, "GET", path, nil, 200, &got)
		if got.Timezone != me.Timezone || got.Start != start || got.End != end {
			t.Fatal(got)
		}
	}
	expectRange("/api/v1/tenant/monthly-bills/2025-03", "2025-03-01T05:00:00Z", "2025-04-01T04:00:00Z")
	expectRange("/api/v1/tenant/usage/summary?start_date=2025-03-09&end_date=2025-03-09",
		"2025-03-09T05:00:00Z", "2025-03-10T04:00:00Z")
	api(customer, "GET", "/api/v1/tenant/usage?start_date=2025-03-09&start_at=2025-03-09T05:00:00Z", nil, 400, nil)
	credit, err := s.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer credit.Rollback()
	if err = ledger.Credit(credit, tenant.ID, "settings-fixture", 1000000); err != nil {
		t.Fatal(err)
	}
	if err = credit.Commit(); err != nil {
		t.Fatal(err)
	}
	modelCall := map[string]any{"model": "synthetic", "input": "test", "stream": true}
	requestPreview(t, h.Client(), h.URL, "POST", "/gateway/v1/responses", modelToken, modelCall, 200, nil)
	var admitted int64
	var requestMonth string
	if err = s.DB.QueryRow("SELECT month,created FROM usage_requests WHERE tenant=$1", tenant.ID).Scan(&requestMonth, &admitted); err != nil {
		t.Fatal(err)
	}
	zone, err := loadBillingLocation(settings.Timezone)
	if err != nil || requestMonth != billingMonth(time.Unix(admitted, 0), zone) {
		t.Fatalf("admitted month %q at %d: %v", requestMonth, admitted, err)
	}
	if raw := patchSettings("UTC", 2, 409); !strings.Contains(raw, "BILLING_TIMEZONE_LOCKED") {
		t.Fatal(raw)
	}
	api(operator, "GET", settingsPath, nil, 200, &settings)
	if !settings.TimezoneLocked || settings.Version != 2 {
		t.Fatal(settings)
	}
	var queued struct {
		Task string `json:"task_id"`
	}
	api(customer, "POST", "/api/v1/devices/"+deviceID+"/tasks", map[string]any{"action": "probe", "reason": "fixture", "payload": map[string]string{}}, 200, &queued)
	change := func(status string, version int64, expected int) {
		t.Helper()
		requestPreviewKey(t, operator, h.URL, "PATCH", platform+"/"+tenant.ID, "", uuid.NewString(), map[string]string{"status": status, "reason": "synthetic verification"},
			expected, &tenant, map[string]string{"If-Match": strconv.Quote(strconv.FormatInt(version, 10))})
	}
	change("suspended", 2, 200)
	if tenant.Status != "suspended" {
		t.Fatal(tenant)
	}
	requestPreview(t, h.Client(), h.URL, "POST", "/api/v1/devices/"+deviceID+"/tasks/lease", deviceToken, nil, 401, nil)
	errorBody := requestPreview(t, h.Client(), h.URL, "POST", "/gateway/v1/responses", modelToken, modelCall, 403, nil)
	if !strings.Contains(errorBody, "TENANT_SUSPENDED") {
		t.Fatal("missing paused-tenant reason")
	}
	api(customer, "GET", "/api/v1/tenant/wallet", nil, 200, nil)
	api(customer, "POST", "/api/v1/devices/"+deviceID+"/tasks", map[string]any{"action": "probe", "reason": "fixture", "payload": map[string]string{}}, 403, nil)
	var task string
	if err = s.DB.QueryRow("SELECT status FROM tasks WHERE id=$1", queued.Task).Scan(&task); err != nil || task != "canceled" {
		t.Fatalf("paused task %q error %v", task, err)
	}
	exports := "/api/v1/tenant/exports"
	var report struct {
		ID, Status string
		URL        string `json:"download_url"`
	}
	api(customer, "POST", exports, map[string]any{"kind": "members", "start_at": nil, "end_at": nil}, 202, &report)
	if report.Status != "ready" || !strings.HasPrefix(report.URL, h.URL+"/tenant-export/") {
		t.Fatal(report)
	}
	fileURL := strings.TrimPrefix(report.URL, h.URL)
	api(unprivileged, "GET", exports+"/"+report.ID, nil, 404, nil)
	api(unprivileged, "GET", fileURL, nil, 403, nil)
	csv := api(customer, "GET", fileURL, nil, 200, nil)
	if !strings.Contains(csv, "'=potential spreadsheet formula") || strings.Contains(csv, "Foundation admin") {
		t.Fatal("export contains unexpected rows")
	}
	dataID := report.ID
	api(customer, "POST", exports, map[string]any{"kind": "skills", "start_at": nil, "end_at": nil}, 202, &report)
	data := []byte(api(customer, "GET", strings.TrimPrefix(report.URL, h.URL), nil, 200, nil))
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil || len(archive.File) != 6 {
		t.Fatalf("invalid skill export %v", err)
	}
	if _, err = s.DB.Exec("UPDATE tenant_exports SET expires=1 WHERE id=$1", dataID); err != nil {
		t.Fatal(err)
	}
	api(customer, "GET", exports+"/"+dataID, nil, 200, &report)
	if report.Status != "expired" {
		t.Fatal(report)
	}
	api(customer, "GET", fileURL, nil, 404, nil)
	change("active", 3, 200)
	api(customer, "GET", "/api/v1/devices", nil, 200, nil)
	change("closed", 4, 200)
	if tenant.Status != "closed" {
		t.Fatal(tenant)
	}
	api(customer, "GET", "/api/v1/tenant/usage", nil, 200, nil)
	change("active", 5, 409)
}
