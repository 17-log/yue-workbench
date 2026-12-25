package management

import (
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestTenantAuditRecordsChangesAndScopesHistory(t *testing.T) {
	check := validateDeviceContract(t)
	s := openTestServer(t, Config{Demo: true, Mode: "all", DataDir: t.TempDir(), Model: "audit-fixture"})
	h := httptest.NewServer(s.Handler())
	defer h.Close()
	s.Config.PublicURL = h.URL
	createTenant := func(name string) (*http.Client, string, string) {
		t.Helper()
		code := protocol.Token()
		if err := s.Bootstrap(name, name, code, 25000); err != nil {
			t.Fatal(err)
		}
		c := *h.Client()
		c.Jar, _ = cookiejar.New(nil)
		requestPreview(t, &c, h.URL, "POST", "/preview/login", "", map[string]string{"account": name, "code": code}, 200, nil)
		var id struct {
			Tenant string `json:"tenant_id"`
			Member string `json:"member_id"`
		}
		requestPreview(t, &c, h.URL, "GET", "/api/v1/me", "", nil, 200, &id)
		return &c, id.Tenant, id.Member
	}
	a, tenant, actor := createTenant("Audit tenant A")
	b, otherTenant, otherActor := createTenant("Audit tenant B")
	call := func(c *http.Client, verb, path string, data any, code int, dst any) string {
		t.Helper()
		return requestPreview(t, c, h.URL, verb, path, "", data, code, dst)
	}
	employee, device := uuid.NewString(), uuid.NewString()
	if _, err := s.DB.Exec("INSERT INTO members(id,tenant,name,role) VALUES($1,$2,'Audit employee','member')", employee, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO devices(id,tenant,member,alias,os,build,arch,agent,token,expires)
		VALUES($1,$2,$3,'Audit device','windows','26100','x64',$4,$5,$6)`,
		device, tenant, employee, protocol.Version, protocol.Token(), time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	root := "/api/v1/tenant/audit-events"
	q := map[string]any{"limit_micro_cny": "9007199254740993", "version": 1, "reason": "employee limit approved"}
	key := uuid.NewString()
	for range 2 {
		requestPreviewKey(t, a, h.URL, "PATCH", "/api/v1/tenant/members/"+employee+"/budget", "", key, q, 200, nil)
	}
	call(a, "PATCH", "/api/v1/tenant/model-grants", map[string]any{"allowed": false, "reason": "pause the model"}, 200, nil)
	requestPreviewKey(t, a, h.URL, "POST", "/api/v1/devices/"+device+"/revoke", "", uuid.NewString(),
		map[string]string{"reason": "retired laptop"}, 200, nil, map[string]string{"If-Match": `"1"`})
	call(a, "PATCH", "/api/v1/tenant/members/"+employee, map[string]any{"active": false, "reason": "employee departure"}, 200, nil)
	call(b, "PATCH", "/api/v1/tenant/model-grants", map[string]any{"allowed": false, "reason": "other tenant only"}, 200, nil)
	for _, path := range []string{"/api/v1/platform/topups/" + uuid.NewString() + "/confirm", "/api/v1/platform/prices", "/api/v1/platform/adjustments", "/api/v1/platform/billing-route/revalidate"} {
		call(a, "POST", path, map[string]string{"private_attempt_body": "must not be audited"}, 403, nil)
	}
	var page auditPage
	check("AuditEventPage", call(a, "GET", root+"?actor_id="+actor+"&limit=2", nil, 200, &page))
	if len(page.Items) != 2 || page.Cursor == nil || !page.HasMore {
		t.Fatalf("audit first page: %+v", page)
	}
	var following auditPage
	call(a, "GET", root+"?actor_id="+actor+"&limit=2&cursor="+*page.Cursor, nil, 200, &following)
	if len(following.Items) != 2 || (following.Items[0].ID == page.Items[0].ID || following.Items[0].ID == page.Items[1].ID) {
		t.Fatalf("audit cursor repeated entries: %+v", following)
	}
	call(a, "GET", root+"?limit=101", nil, 400, nil)
	call(a, "GET", root+"?start_at=2026-02-30T00:00:00Z", nil, 400, nil)
	call(a, "GET", root+"?end_at=1970-01-01T00:00:00Z", nil, 200, &page)
	if len(page.Items) != 0 {
		t.Fatalf("unexpected audit events before 1970: %+v", page)
	}
	call(b, "GET", root+"?actor_id="+otherActor, nil, 200, &page)
	if len(page.Items) != 1 || page.Items[0].ObjectID != otherTenant {
		t.Fatalf("other tenant audit: %+v", page)
	}
	call(a, "GET", root+"?cursor="+page.Items[0].ID, nil, 404, nil)
	call(a, "GET", root+"?actor_id="+otherActor, nil, 200, &page)
	if len(page.Items) != 0 {
		t.Fatalf("found another tenant's actor: %+v", page)
	}

	want := map[string]auditChange{
		"budget.member": auditField("limit_micro_cny", "", "9007199254740993"),
		"model.grant":   auditBool("allowed", true, false),
		"member.update": auditBool("active", true, false),
		"device.revoke": auditBool("revoked", false, true),
	}
	body := call(a, "GET", root, nil, 200, &page)
	check("AuditEventPage", body)
	denials := 0
	for _, e := range page.Items {
		if !validUUID(e.Trace) || e.Actor != actor || e.ActorType != "user" || e.Reason == nil {
			t.Fatalf("missing audit context: %+v", e)
		}
		if e.Action == "permission.denied" {
			denials++
			continue
		}
		expected, ok := want[e.Action]
		if !ok || len(e.Changes) != 1 || j(e.Changes[0]) != j(expected) {
			t.Fatalf("missing or incorrect change: %+v", e)
		}
		delete(want, e.Action)
	}
	if len(want) != 0 || denials != 4 || strings.Contains(body, "private_attempt_body") {
		t.Fatalf("audit coverage %v denials %d", want, denials)
	}
	var posted int64
	if err := s.DB.QueryRow("SELECT posted FROM wallets WHERE tenant=$1", tenant).Scan(&posted); err != nil || posted != 25000 {
		t.Fatalf("admin audit operations changed posted funds to %d: %v", posted, err)
	}

	// Legacy details are preserved internally. The allow-listed view omits them.
	if _, err := s.DB.Exec("INSERT INTO audit(id,tenant,actor,action,target,detail,created) VALUES($1,$2,$3,'legacy.audit','tenant',$4,$5)",
		uuid.NewString(), tenant, actor, "legacy private text", time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	exports := "/api/v1/tenant/exports"
	var report struct {
		ID  string `json:"id"`
		URL string `json:"download_url"`
	}
	call(a, "POST", exports, map[string]any{"kind": "audit", "start_at": nil, "end_at": nil}, 202, &report)
	path := strings.TrimPrefix(report.URL, h.URL)
	call(b, "GET", path, nil, 403, nil)
	csv := call(a, "GET", path, nil, 200, nil)
	if !strings.Contains(csv, "changes") || !strings.Contains(csv, "9007199254740993") ||
		strings.Contains(csv, "legacy private text") || strings.Contains(csv, "other tenant only") || strings.Contains(csv, "must not be audited") {
		t.Fatal("audit export did not match the allowed scope or fields")
	}
}
