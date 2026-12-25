package management

import (
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestOrganizationConsoleScopesDirectoryAndVersionedSettings(t *testing.T) {
	s := openTestServer(t, Config{Demo: true, Mode: "all", DataDir: t.TempDir(), Model: "console"})
	h := httptest.NewServer(s.Handler())
	defer h.Close()
	s.Config.PublicURL = h.URL

	call := func(client *http.Client, verb, path string, data any, code int, out any) {
		t.Helper()
		requestPreview(t, client, h.URL, verb, path, "", data, code, out)
	}
	login := func(account, code string) *http.Client {
		t.Helper()
		client := *h.Client()
		client.Jar, _ = cookiejar.New(nil)
		call(&client, "POST", "/preview/login", map[string]string{"account": account, "code": code}, 200, nil)
		return &client
	}
	const organizationPath = "/api/v1/tenant/organization"
	const directoryPath = "/api/v1/tenant/member-directory"
	makeTenant := func(name string) (*http.Client, organizationSettings) {
		t.Helper()
		code := protocol.Token()
		if err := s.Bootstrap(name, name+" 管理员", code, 250_000_000); err != nil {
			t.Fatal(err)
		}
		client := login(name+" 管理员", code)
		var org organizationSettings
		call(client, "GET", organizationPath, nil, 200, &org)
		return client, org
	}
	admin, org := makeTenant("组织甲")
	other, orgB := makeTenant("组织乙")
	dept, employeeCode := uuid.NewString(), protocol.Token()
	if _, err := s.DB.Exec("INSERT INTO departments(id,tenant,name) VALUES($1,$2,'运营')", dept, org.ID); err != nil {
		t.Fatal(err)
	}
	for index := range 22 {
		id, name := uuid.NewString(), fmt.Sprintf("员工%02d", index)
		var login any
		if index == 0 {
			name = "员工_00"
			login = protocol.SHA([]byte(employeeCode))
		}
		if _, err := s.DB.Exec("INSERT INTO members(id,tenant,name,role,department,login) VALUES($1,$2,$3,'member',$4,$5)",
			id, org.ID, name, dept, login); err != nil {
			t.Fatal(err)
		}
	}
	employee := login("员工_00", employeeCode)
	call(employee, "GET", directoryPath, nil, 403, nil)
	call(employee, "GET", organizationPath, nil, 403, nil)
	call(employee, "GET", organizationPath+"/login", nil, 403, nil)
	call(employee, "PATCH", organizationPath, map[string]string{"name": "forbidden"}, 403, nil)

	var result struct {
		Items []struct {
			Name string `json:"display_name"`
		} `json:"items"`
		Total   int `json:"total"`
		Active  int `json:"active"`
		Matched int `json:"matched"`
		Page    int `json:"page"`
	}
	call(admin, "GET", directoryPath+"?department="+dept+"&role=member&page=2", nil, 200, &result)
	if result.Total != 23 || result.Active != 23 || result.Matched != 22 || result.Page != 2 || len(result.Items) != 2 {
		t.Fatalf("filtered directory %#v", result)
	}
	call(admin, "GET", directoryPath+"?q="+url.QueryEscape("_"), nil, 200, &result)
	if result.Matched != 1 || len(result.Items) != 1 || result.Items[0].Name != "员工_00" {
		t.Fatalf("literal search %#v", result)
	}
	call(other, "GET", directoryPath+"?department="+dept, nil, 200, &result)
	if result.Total != 1 || result.Matched != 0 || len(result.Items) != 0 {
		t.Fatalf("tenant scope %#v", result)
	}
	call(admin, "GET", directoryPath+"?role=finance", nil, 400, nil)

	settings := map[string]any{"name": "组织甲 · 新名称", "contact_email": "Help@Example.com", "reason": "更新联系信息", "version": org.Version}
	var edited organizationSettings
	call(admin, "PATCH", organizationPath, settings, 200, &edited)
	if edited.ID != org.ID || edited.Version != org.Version+1 || edited.ContactEmail != "help@example.com" {
		t.Fatalf("saved settings %+v", edited)
	}
	call(admin, "PATCH", organizationPath, settings, 409, nil)
	call(other, "GET", organizationPath, nil, 200, &orgB)
	if orgB.Name != "组织乙" || orgB.ContactEmail != "" {
		t.Fatalf("another tenant changed %+v", orgB)
	}
	var audit auditPage
	call(admin, "GET", "/api/v1/tenant/audit-events?action=organization.update", nil, 200, &audit)
	if len(audit.Items) != 1 || len(audit.Items[0].Changes) != 2 || audit.Items[0].ObjectID != org.ID {
		t.Fatalf("settings audit %+v", audit)
	}
	var sso struct {
		Enabled  bool   `json:"oidc_enabled"`
		Callback string `json:"callback_url"`
	}
	call(admin, "GET", organizationPath+"/login", nil, 200, &sso)
	if sso.Enabled || sso.Callback != h.URL+"/auth/oidc/callback" {
		t.Fatalf("SSO status %+v", sso)
	}
}
