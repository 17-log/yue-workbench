package management

import (
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestDeviceUnlinkOnlyWithdrawsItsOwnEnrollment(t *testing.T) {
	s := openTestServer(t, Config{Demo: true, Mode: "all", DataDir: t.TempDir()})
	h := httptest.NewServer(s.Handler())
	defer h.Close()
	type enrollment struct{ device, token, model, task string }
	create := func(name string, expiry int64) enrollment {
		t.Helper()
		if err := s.Bootstrap(name, name, protocol.Token(), 0); err != nil {
			t.Fatal(err)
		}
		var tenant, member string
		if err := s.DB.QueryRow(`SELECT tenant,id FROM members WHERE name=$1 AND role='admin'`, name).Scan(&tenant, &member); err != nil {
			t.Fatal(err)
		}
		e := enrollment{uuid.NewString(), protocol.Token(), protocol.Token(), uuid.NewString()}
		if _, err := s.DB.Exec(`INSERT INTO devices(id,tenant,member,alias,os,build,arch,agent,token,expires)
			VALUES($1,$2,$3,$4,'windows','26100','x64',$5,$6,$7)`, e.device, tenant, member, name, protocol.Version, protocol.SHA([]byte(e.token)), expiry); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec("INSERT INTO model_credentials(token,device,expires) VALUES($1,$2,$3)", protocol.SHA([]byte(e.model)), e.device, time.Now().Add(time.Hour).Unix()); err != nil {
			t.Fatal(err)
		}
		if _, err := s.DB.Exec(`INSERT INTO tasks(id,tenant,member,device,creator,action,skill,status,created,expires)
			VALUES($1,$2,$3,$4,$3,'probe','','queued',$5,$6)`, e.task, tenant, member, e.device, time.Now().Unix(), time.Now().Add(time.Hour).Unix()); err != nil {
			t.Fatal(err)
		}
		return e
	}
	a := create("Former enterprise", time.Now().Add(-time.Hour).Unix())
	b := create("Current enterprise", time.Now().Add(time.Hour).Unix())
	path := "/api/v1/devices/" + a.device + "/unlink"
	for _, token := range []string{b.token, a.model, ""} {
		requestPreview(t, h.Client(), h.URL, "POST", path, token, nil, 401, nil)
	}
	for range 2 {
		requestPreview(t, h.Client(), h.URL, "POST", path, a.token, nil, 204, nil)
	}
	var canceled string
	var auditCount, remaining int
	if err := s.DB.QueryRow(`SELECT (SELECT status FROM tasks WHERE id=$1),
		(SELECT COUNT(*) FROM audit WHERE target=$2 AND action='device.revoke' AND actor_type='device'),
		(SELECT COUNT(*) FROM model_credentials WHERE device=$2)`, a.task, a.device).Scan(&canceled, &auditCount, &remaining); err != nil || canceled != "canceled" || auditCount != 1 || remaining != 0 {
		t.Fatalf("withdrawal was incomplete: %q, audits=%d, credentials=%d, %v", canceled, auditCount, remaining, err)
	}
	requestPreview(t, h.Client(), h.URL, "GET", "/gateway/v1/models", a.model, nil, 401, nil)
	requestPreview(t, h.Client(), h.URL, "GET", "/api/v1/devices/"+b.device+"/runtime-policy", b.token, nil, 200, nil)
}

func TestDeviceDirectoryContractAndScope(t *testing.T) {
	check := validateDeviceContract(t)
	s := openTestServer(t, Config{Demo: true, Mode: "all", DataDir: t.TempDir()})
	adminCode, memberCode, outsiderCode := protocol.Token(), protocol.Token(), protocol.Token()
	if err := s.Bootstrap("Directory tenant", "Test administrator", adminCode, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.Bootstrap("Other tenant", "Other administrator", outsiderCode, 0); err != nil {
		t.Fatal(err)
	}
	h := httptest.NewServer(s.Handler())
	defer h.Close()
	s.Config.PublicURL, s.Config.GatewayURL = h.URL, h.URL
	login := func(account, code string) (*http.Client, Identity) {
		t.Helper()
		client := *h.Client()
		client.Jar, _ = cookiejar.New(nil)
		requestPreview(t, &client, h.URL, "POST", "/preview/login", "", map[string]string{"account": account, "code": code}, 200, nil)
		var me struct {
			Tenant string `json:"tenant_id"`
			Member string `json:"member_id"`
		}
		requestPreview(t, &client, h.URL, "GET", "/api/v1/me", "", nil, 200, &me)
		return &client, Identity{Tenant: me.Tenant, Member: me.Member}
	}
	admin, a := login("Test administrator", adminCode)
	outside, b := login("Other administrator", outsiderCode)
	employeeID, userID := uuid.NewString(), uuid.NewString()
	execFixture(t, s.DB, "INSERT INTO members(id,tenant,name,role,login) VALUES($1,$2,'员工 Example','member',$3)",
		employeeID, a.Tenant, protocol.SHA([]byte(memberCode)))
	employee, _ := login("员工 Example", memberCode)
	execFixture(t, s.DB, "INSERT INTO users(id,email) VALUES($1,'team.member@example.test')", userID)
	execFixture(t, s.DB, "INSERT INTO membership_identities(tenant,user_id,member) VALUES($1,$2,$3)", a.Tenant, userID, employeeID)

	now := time.Now().Unix()
	seed := func(tenant, member, alias string, last, expiry int64, revoked int) (string, string) {
		t.Helper()
		id, deviceToken := uuid.NewString(), protocol.Token()
		execFixture(t, s.DB, `INSERT INTO devices(id,tenant,member,alias,os,build,arch,agent,token,expires,heartbeat,revoked)
			VALUES($1,$2,$3,$4,'windows','26100.4349','x64',$5,$6,$7,$8,$9)`, id, tenant, member, alias,
			protocol.Version, protocol.SHA([]byte(deviceToken)), expiry, last, revoked)
		return id, deviceToken
	}
	own, _ := seed(a.Tenant, a.Member, "Administrator Windows", now-600, now+7200, 0)
	current, currentToken := seed(a.Tenant, employeeID, "Employee 100% laptop", now-10, now+7200, 0)
	old, _ := seed(a.Tenant, employeeID, "Employee expired laptop", now-20, now-1, 0)
	revoked, _ := seed(a.Tenant, employeeID, "Employee revoked laptop", now-30, now+7200, 1)
	foreign, _ := seed(b.Tenant, b.Member, "Employee 100% laptop", now-10, now+7200, 0)

	const base = "/api/v1/devices"
	type row struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Online bool   `json:"online"`
	}
	type page struct {
		Items []row   `json:"items"`
		Next  *string `json:"next_cursor"`
		More  bool    `json:"has_more"`
	}
	get := func(c *http.Client, query string) page {
		t.Helper()
		var result page
		check("DevicePage", requestPreview(t, c, h.URL, "GET", base+query, "", nil, 200, &result))
		return result
	}
	first := get(admin, "?limit=2")
	if !first.More || first.Next == nil || len(first.Items) != 2 {
		t.Fatalf("first page: %+v", first)
	}
	query := "?limit=2&cursor=" + url.QueryEscape(*first.Next)
	second := get(admin, query)
	seen := map[string]row{}
	for _, d := range append(first.Items, second.Items...) {
		seen[d.ID] = d
	}
	if second.More || second.Next != nil || len(seen) != 4 || !seen[current].Online ||
		seen[revoked].Status != "revoked" || seen[old].Status != "revoked" || seen[own].Online || seen[foreign].ID != "" {
		t.Fatalf("paging or status: %+v", seen)
	}
	requestPreview(t, outside, h.URL, "GET", base+query, "", nil, 400, nil)
	requestPreview(t, admin, h.URL, "GET", base+query+"&online=true", "", nil, 400, nil)
	requestPreview(t, admin, h.URL, "GET", base+query+"wrong", "", nil, 400, nil)
	requestPreview(t, admin, h.URL, "GET", base+"?online=yes", "", nil, 400, nil)
	result := get(admin, "?scope=me&active=true")
	if len(result.Items) != 1 || result.Items[0].ID != own {
		t.Fatalf("personal scope: %+v", result.Items)
	}
	result = get(employee, "?active=true")
	if len(result.Items) != 1 || result.Items[0].ID != current {
		t.Fatalf("active employee scope: %+v", result.Items)
	}
	if result = get(employee, "?member_id="+a.Member); len(result.Items) != 0 {
		t.Fatalf("other member visible: %+v", result.Items)
	}
	if result = get(outside, "?member_id="+employeeID); len(result.Items) != 0 {
		t.Fatalf("other tenant visible: %+v", result.Items)
	}
	for _, query := range []string{"?q=100%25", "?online=true", "?member_id=" + employeeID + "&online=true&q=TEAM.MEMBER%40", "?q=" + current} {
		if items := get(admin, query).Items; len(items) != 1 || items[0].ID != current {
			t.Fatalf("filter %s returned %+v", query, items)
		}
	}
	if items := get(admin, "?online=false").Items; len(items) != 3 {
		t.Fatalf("non-online filter: %+v", items)
	}

	path := base + "/" + current
	revoke := path + "/revoke"
	reason := map[string]string{"reason": "Replacement employee computer"}
	header := map[string]string{"If-Match": `"1"`}
	check("Device", requestPreview(t, admin, h.URL, "GET", path, "", nil, 200, nil))
	requestPreview(t, outside, h.URL, "GET", path, "", nil, 404, nil)
	requestPreview(t, admin, h.URL, "POST", revoke, "", reason, 400, nil)
	requestPreviewKey(t, outside, h.URL, "POST", revoke, "", uuid.NewString(), reason, 404, nil, header)
	requestPreviewKey(t, employee, h.URL, "POST", base+"/"+own+"/revoke", "", uuid.NewString(), reason, 404, nil, header)
	modelToken := protocol.Token()
	execFixture(t, s.DB, "INSERT INTO model_credentials(token,device,expires) VALUES($1,$2,$3)", protocol.SHA([]byte(modelToken)), current, now+300)
	key := uuid.NewString()
	for range 2 {
		var d row
		check("Device", requestPreviewKey(t, admin, h.URL, "POST", revoke, "", key, reason, 200, &d, header))
		if d.ID != current || d.Status != "revoked" || d.Online {
			t.Fatalf("revoked device: %+v", d)
		}
	}
	if body := requestPreviewKey(t, admin, h.URL, "POST", revoke, "", uuid.NewString(), reason, 409, nil, header); !strings.Contains(body, `"VERSION_CONFLICT"`) {
		t.Fatalf("stale device version error: %s", body)
	}
	requestPreview(t, h.Client(), h.URL, "POST", path+"/model-credentials", currentToken, map[string]any{}, 401, nil)
	var count int
	if err := s.DB.QueryRow("SELECT COUNT(*) FROM model_credentials WHERE device=$1", current).Scan(&count); err != nil || count != 0 {
		t.Fatalf("model credentials retained: %d, %v", count, err)
	}
	if err := s.DB.QueryRow("SELECT COUNT(*) FROM audit WHERE tenant=$1 AND target=$2 AND action='device.revoke'", a.Tenant, current).Scan(&count); err != nil || count != 1 {
		t.Fatalf("revocation audit: %d, %v", count, err)
	}
	if items := get(admin, "?online=true").Items; len(items) != 0 {
		t.Fatalf("revoked device still online: %+v", items)
	}
}
