package management

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestPreviewTenantDeviceSkillAndLedger(t *testing.T) {
	server := openTestServer(t, Config{Mode: "all", Demo: true, DataDir: t.TempDir(), Model: "yue-demo-text", InputLimit: 8192, OutputLimit: 1024,
		Price: ledger.Price{ID: "test", Input: "2.50", Cached: "0.25", Output: "10.00"}})
	var err error
	passA, passB := protocol.Token(), protocol.Token()
	for _, data := range []struct{ name, code string }{{"Alpha", passA}, {"Beta", passB}} {
		if err = server.Bootstrap(data.name, data.name, data.code, 10_000_000); err != nil {
			t.Fatal(err)
		}
	}
	httpServer := httptest.NewServer(server.Handler())
	defer httpServer.Close()
	server.Config.PublicURL, server.Config.GatewayURL = httpServer.URL, httpServer.URL
	anonymous := httpServer.Client()
	makePortal := func(account, code string) *http.Client {
		t.Helper()
		c := *anonymous
		c.Jar, _ = cookiejar.New(nil)
		requestPreview(t, &c, httpServer.URL, "POST", "/preview/login", "", map[string]string{"account": account, "code": code}, 200, nil)
		return &c
	}
	alpha, beta := makePortal("alpha", passA), makePortal("beta", passB)
	verifier := protocol.Token()
	var a protocol.DeviceAuthorization
	requestPreview(t, anonymous, httpServer.URL, "POST", "/api/v1/device-authorizations", "", map[string]string{
		"device_alias": "Test device", "os": "windows", "os_build": "26100", "arch": "x64", "agent_version": protocol.Version, "code_challenge": protocol.Challenge(verifier), "code_challenge_method": "S256",
	}, 201, &a)
	requestPreview(t, anonymous, httpServer.URL, "POST", "/api/v1/device-authorizations/confirm", "", map[string]string{"authorization_id": a.ID, "user_code": a.UserCode, "decision": "approve"}, 401, nil)
	requestPreview(t, alpha, httpServer.URL, "POST", "/api/v1/device-authorizations/confirm", "", map[string]string{"authorization_id": a.ID, "user_code": "00000000", "decision": "approve"}, 400, nil)
	requestPreview(t, alpha, httpServer.URL, "POST", "/api/v1/device-authorizations/confirm", "", map[string]string{"authorization_id": a.ID, "user_code": a.UserCode, "decision": "approve"}, 200, nil)
	var device protocol.DeviceToken
	requestPreview(t, anonymous, httpServer.URL, "POST", "/api/v1/device-authorizations/token", "", map[string]string{"device_code": a.DeviceCode, "code_verifier": protocol.Token()}, 401, nil)
	requestPreview(t, anonymous, httpServer.URL, "POST", "/api/v1/device-authorizations/token", "", map[string]string{"device_code": a.DeviceCode, "code_verifier": verifier}, 200, &device)
	p := "/api/v1/devices/" + device.Device
	requestPreview(t, beta, httpServer.URL, "GET", p+"/tasks", "", nil, 404, nil)
	var alphaSkills struct {
		Items []struct {
			ID      string `json:"skill_id"`
			Version string `json:"skill_version_id"`
		}
	}
	requestPreviewKey(t, alpha, httpServer.URL, "GET", "/api/v1/skills", "", uuid.NewString(), nil, 200, &alphaSkills, map[string]string{"Accept": skillDirectoryMedia})
	var betaSkills struct {
		Items []struct {
			Version string `json:"skill_version_id"`
		}
	}
	requestPreviewKey(t, beta, httpServer.URL, "GET", "/api/v1/skills", "", uuid.NewString(), nil, 200, &betaSkills, map[string]string{"Accept": skillDirectoryMedia})
	skill := alphaSkills.Items[0].Version
	requestPreview(t, anonymous, httpServer.URL, "GET", "/preview/device-skills/"+betaSkills.Items[0].Version, device.Token, nil, 404, nil)
	var packageData struct {
		Manifest struct {
			Digest string `json:"archive_sha256"`
		}
	}
	requestPreview(t, anonymous, httpServer.URL, "GET", "/preview/device-skills/"+skill, device.Token, nil, 200, &packageData)
	requestPreview(t, alpha, httpServer.URL, "GET", p, "", nil, 200, nil)
	requestPreview(t, beta, httpServer.URL, "GET", p, "", nil, 404, nil)
	create := map[string]any{"action": "install_skill", "reason": "test workflow", "payload": map[string]string{"skill_version_id": skill}}
	var task struct {
		ID string `json:"task_id"`
	}
	requestPreview(t, alpha, httpServer.URL, "POST", p+"/tasks", "", create, 200, &task)
	installTicketPath := "/api/v1/skill-versions/" + skill + "/download-ticket"
	ticketBody := map[string]string{"purpose": "install", "device_id": device.Device, "task_id": task.ID}
	requestPreview(t, anonymous, httpServer.URL, "POST", installTicketPath, device.Token, ticketBody, 409, nil)
	var signed protocol.Lease
	requestPreview(t, anonymous, httpServer.URL, "POST", p+"/tasks/lease", device.Token, nil, 200, &signed)
	var lease protocol.Task
	if err = json.Unmarshal(signed.Task, &lease); err != nil || lease.ID != task.ID {
		t.Fatalf("lease payload has wrong task: %v", err)
	}
	var ticket protocol.DownloadTicket
	requestPreview(t, anonymous, httpServer.URL, "POST", installTicketPath+"?generation=2", device.Token, ticketBody, 409, nil)
	requestPreview(t, anonymous, httpServer.URL, "POST", installTicketPath, device.Token, ticketBody, 200, &ticket)
	if ticket.Artifact != skill || ticket.Digest != packageData.Manifest.Digest || !strings.HasPrefix(ticket.Archive, httpServer.URL+"/skill-download/") {
		t.Fatalf("unexpected install ticket %+v", ticket)
	}
	installArchive := strings.TrimPrefix(ticket.Archive, httpServer.URL)
	requestPreview(t, alpha, httpServer.URL, "GET", installArchive, "", nil, 404, nil)
	content := requestPreview(t, anonymous, httpServer.URL, "GET", installArchive, device.Token, nil, 200, nil)
	if protocol.SHA([]byte(content)) != ticket.Digest {
		t.Fatal("skill archive differs from ticket hash")
	}
	requestPreview(t, anonymous, httpServer.URL, "GET", strings.TrimPrefix(ticket.Manifest, httpServer.URL), device.Token, nil, 200, nil)
	requestPreview(t, anonymous, httpServer.URL, "GET", strings.TrimPrefix(ticket.Signature, httpServer.URL), device.Token, nil, 200, nil)
	running := map[string]any{"lease_generation": lease.Generation, "event_id": uuid.NewString(), "state": "running", "stage": "running", "error_code": ""}
	requestPreview(t, anonymous, httpServer.URL, "POST", "/api/v1/tasks/"+task.ID+"/events", device.Token, running, 200, nil)
	event := map[string]any{"lease_generation": lease.Generation, "event_id": uuid.NewString(), "state": "succeeded", "stage": "completed", "error_code": ""}
	requestPreview(t, anonymous, httpServer.URL, "POST", "/api/v1/tasks/"+task.ID+"/events", device.Token, event, 200, nil)
	requestPreview(t, anonymous, httpServer.URL, "POST", "/api/v1/tasks/"+task.ID+"/events", device.Token, event, 200, nil)
	requestPreview(t, anonymous, httpServer.URL, "GET", installArchive, device.Token, nil, 409, nil)
	exportInput := map[string]string{"purpose": "export", "reason": "authorized source review"}
	requestPreview(t, beta, httpServer.URL, "POST", installTicketPath, "", exportInput, 404, nil)
	requestPreview(t, alpha, httpServer.URL, "POST", installTicketPath, "", exportInput, 200, &ticket)
	exportArchive := strings.TrimPrefix(ticket.Archive, httpServer.URL)
	requestPreview(t, beta, httpServer.URL, "GET", exportArchive, "", nil, 404, nil)
	requestPreview(t, alpha, httpServer.URL, "GET", exportArchive, "", nil, 200, nil)
	taskPath := "/api/v1/tasks/" + task.ID
	requestPreview(t, alpha, httpServer.URL, "GET", taskPath, "", nil, 200, nil)
	requestPreview(t, beta, httpServer.URL, "GET", taskPath, "", nil, 404, nil)
	var events struct {
		Items []struct{ State string }
		More  bool   `json:"has_more"`
		Next  string `json:"next_cursor"`
	}
	requestPreview(t, alpha, httpServer.URL, "GET", taskPath+"/events?limit=1", "", nil, 200, &events)
	if len(events.Items) != 1 || events.Items[0].State != "running" || !events.More || events.Next == "" {
		t.Fatalf("first events page %+v", events)
	}
	requestPreview(t, alpha, httpServer.URL, "GET", taskPath+"/events?limit=1&cursor="+events.Next, "", nil, 200, &events)
	if len(events.Items) != 1 || events.Items[0].State != "succeeded" || events.More {
		t.Fatalf("second events page %+v", events)
	}
	requestPreview(t, beta, httpServer.URL, "GET", taskPath+"/events", "", nil, 404, nil)
	baseTime := time.Now().UTC().Truncate(time.Microsecond)
	record := protocol.InstallationObservation{Device: device.Device, Skill: alphaSkills.Items[0].ID, Observed: &skill, Digest: &packageData.Manifest.Digest,
		Discovered: "unknown", Smoke: "unknown", Evidence: "none"}
	inventory := protocol.InventoryInput{ObservedAt: baseTime.Format(time.RFC3339Nano), Skills: []protocol.InstallationObservation{record}}
	requestPreview(t, anonymous, httpServer.URL, "POST", p+"/inventory", device.Token, inventory, 200, nil)
	requestPreview(t, anonymous, httpServer.URL, "POST", p+"/inventory", device.Token, inventory, 200, nil)
	if body := requestPreview(t, alpha, httpServer.URL, "GET", p+"/installations", "", nil, 200, nil); !strings.Contains(body, "observed_digest") {
		t.Fatal("observed state missing")
	}
	inventory.ObservedAt = baseTime.Add(-time.Microsecond).Format(time.RFC3339Nano)
	requestPreview(t, anonymous, httpServer.URL, "POST", p+"/inventory", device.Token, inventory, 409, nil)
	inventory.ObservedAt = baseTime.Add(time.Microsecond).Format(time.RFC3339Nano)
	tampered := record
	digest := strings.Repeat("0", 64)
	tampered.Digest = &digest
	inventory.Skills = []protocol.InstallationObservation{tampered}
	requestPreview(t, anonymous, httpServer.URL, "POST", p+"/inventory", device.Token, inventory, 409, nil)
	inventory.Skills = []protocol.InstallationObservation{}
	requestPreview(t, anonymous, httpServer.URL, "POST", p+"/inventory", device.Token, inventory, 200, nil)
	if body := requestPreview(t, alpha, httpServer.URL, "GET", p+"/installations", "", nil, 200, nil); !strings.Contains(body, "observation_missing") {
		t.Fatal("missing skill still recorded as present")
	}
	requestPreview(t, anonymous, httpServer.URL, "GET", "/api/v1/me", device.Token, nil, 401, nil)
	var model protocol.DeviceToken
	requestPreview(t, anonymous, httpServer.URL, "POST", p+"/model-credentials", device.Token, nil, 200, &model)
	requestPreview(t, anonymous, httpServer.URL, "POST", "/gateway/v1/responses", device.Token, map[string]any{}, 401, nil)
	body := map[string]any{"model": "yue-demo-text", "input": "YUE_SAMPLE_TOOL", "stream": true, "tools": []any{map[string]string{"name": "yue_verify", "type": "function"}}}
	sse := requestPreview(t, anonymous, httpServer.URL, "POST", "/gateway/v1/responses", model.Token, body, 200, nil)
	if !strings.Contains(sse, "response.completed") || !strings.Contains(sse, "function_call") {
		t.Fatal("missing final SSE or tool call")
	}
	var tenant string
	if err = server.DB.QueryRow("SELECT tenant FROM devices WHERE id=$1", device.Device).Scan(&tenant); err != nil {
		t.Fatal(err)
	}
	var wallet int64
	if err = server.DB.QueryRow("SELECT posted FROM wallets WHERE tenant=$1", tenant).Scan(&wallet); err != nil || wallet != 9_999_850 {
		t.Fatalf("wallet %d: %v", wallet, err)
	}
	var summary struct {
		Settled  string `json:"settled_micro"`
		Requests int    `json:"request_count"`
	}
	requestPreview(t, alpha, httpServer.URL, "GET", "/api/v1/tenant/usage/summary", "", nil, 200, &summary)
	if summary.Settled != "150" || summary.Requests != 1 {
		t.Fatalf("usage summary %+v", summary)
	}
	requestPreview(t, beta, httpServer.URL, "GET", "/api/v1/tenant/usage/summary?member_id="+lease.Member, "", nil, 404, nil)
	var budget struct {
		Used   string `json:"used_micro"`
		Period string `json:"period_id"`
	}
	requestPreview(t, alpha, httpServer.URL, "GET", "/api/v1/tenant/budget", "", nil, 200, &budget)
	if budget.Used != "150" || !validUUID(budget.Period) {
		t.Fatalf("budget snapshot %+v", budget)
	}
	requestPreview(t, alpha, httpServer.URL, "GET", "/api/v1/tenant/members/"+lease.Member+"/budget", "", nil, 200, &budget)
	requestPreview(t, beta, httpServer.URL, "GET", "/api/v1/tenant/members/"+lease.Member+"/budget", "", nil, 404, nil)

	financeCode := protocol.Token()
	if err = server.AddFinance(tenant, "Finance", financeCode); err != nil {
		t.Fatal(err)
	}
	finance := makePortal("Finance", financeCode)
	var topup struct {
		ID string `json:"topup_id"`
	}
	requestPreview(t, alpha, httpServer.URL, "POST", "/api/v1/tenant/topups", "", map[string]string{"amount_micro_cny": "100000", "reference": "synthetic transfer"}, 200, &topup)
	topupRoute := "/api/v1/platform/topups/" + topup.ID + "/confirm"
	payment := map[string]string{"external_bank_ref": "SYNTHETIC-BANK-TEST"}
	requestPreview(t, alpha, httpServer.URL, "POST", topupRoute, "", payment, 403, nil)
	requestPreview(t, beta, httpServer.URL, "POST", topupRoute, "", payment, 403, nil)
	requestPreview(t, finance, httpServer.URL, "POST", topupRoute, "", payment, 200, nil)
	requestPreview(t, finance, httpServer.URL, "POST", topupRoute, "", payment, 200, nil)
	if err = server.DB.QueryRow("SELECT posted FROM wallets WHERE tenant=$1", tenant).Scan(&wallet); err != nil || wallet != 10_099_850 {
		t.Fatalf("finance credit replay %d: %v", wallet, err)
	}
	requestPreview(t, alpha, httpServer.URL, "POST", "/api/v1/skill-versions/"+skill+"/revoke", "", map[string]string{"reason": "撤销测试"}, 200, nil)
	requestPreview(t, anonymous, httpServer.URL, "GET", "/preview/device-skills/"+skill, device.Token, nil, 404, nil)
	requestPreview(t, anonymous, httpServer.URL, "POST", p+"/skill-activation-check", device.Token, map[string]string{"skill_version_id": skill, "archive_sha256": lease.Digest}, 404, nil)
	requestPreviewKey(t, alpha, httpServer.URL, "POST", p+"/revoke", "", uuid.NewString(),
		map[string]string{"reason": "cleanup"}, 200, nil, map[string]string{"If-Match": `"1"`})
	requestPreview(t, anonymous, httpServer.URL, "POST", "/gateway/v1/responses", model.Token, body, 401, nil)
}
func requestPreview(t *testing.T, c *http.Client, origin, method, path, token string, data any, status int, dst any) string {
	t.Helper()
	return requestPreviewKey(t, c, origin, method, path, token, uuid.NewString(), data, status, dst)
}

func requestPreviewKey(t *testing.T, c *http.Client, origin, method, path, token, key string, data any, status int, dst any, headers ...map[string]string) string {
	t.Helper()
	var body io.Reader
	if data != nil {
		raw, _ := json.Marshal(data)
		body = bytes.NewReader(raw)
	}
	r, err := http.NewRequest(method, origin+path, body)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Origin", origin)
	if (strings.HasPrefix(r.URL.Path, "/api/v1/devices/") && strings.HasSuffix(r.URL.Path, "/tasks")) ||
		(strings.HasPrefix(r.URL.Path, "/api/v1/tasks/") && (strings.Count(r.URL.Path, "/") == 4 || strings.HasSuffix(r.URL.Path, "/cancel"))) {
		r.Header.Set("Accept", protocol.LegacyDeviceMediaType)
	}
	r.Header.Set("Idempotency-Key", key)
	if c.Jar != nil && method != "GET" {
		for _, cookie := range c.Jar.Cookies(r.URL) {
			if cookie.Name == "yue_session" {
				r.Header.Set("X-CSRF-Token", sessionCSRF(cookie.Value))
			}
		}
	}
	if data != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	for _, set := range headers {
		for header, value := range set {
			r.Header.Set(header, value)
		}
	}

	x, err := c.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer x.Body.Close()
	b, err := io.ReadAll(x.Body)
	if err != nil {
		t.Fatal(err)
	}
	if x.StatusCode != status {
		t.Fatalf("%s %s: status %d, expected %d: %s", method, path, x.StatusCode, status, b)
	}
	if dst != nil {
		if err = json.Unmarshal(b, dst); err != nil {
			t.Fatal(err)
		}
	}
	return string(b)
}

func TestSkillSchemaStillMatchesPackage(t *testing.T) {
	a, err := os.ReadFile("../../testdata/contracts/skill-manifest.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile("../skillpack/skill-manifest.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatal("embedded skill schema differs from the supplied contract")
	}
}
