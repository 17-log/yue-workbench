package management

import (
	"net/http/cookiejar"
	"net/http/httptest"
	"testing"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestDepartmentVersionAndMemberReferences(t *testing.T) {
	s := openTestServer(t, Config{Mode: "all", Demo: true, DataDir: t.TempDir()})
	p := httptest.NewServer(s.Handler())
	defer p.Close()
	s.Config.PublicURL = p.URL
	code := protocol.Token()
	if err := s.Bootstrap("Departments", "部门管理员", code, 0); err != nil {
		t.Fatal(err)
	}
	c := *p.Client()
	c.Jar, _ = cookiejar.New(nil)
	requestPreview(t, &c, p.URL, "POST", "/preview/login", "", map[string]string{"account": "admin", "code": code}, 200, nil)
	const route = "/api/v1/tenant/departments"
	var d department
	requestPreview(t, &c, p.URL, "POST", route, "", departmentInput{Name: "部门甲"}, 201, &d)
	ver1 := map[string]string{"If-Match": `"1"`}
	ver2 := map[string]string{"If-Match": `"2"`}
	requestPreview(t, &c, p.URL, "PATCH", route+"/"+d.ID, "", departmentInput{Name: "部门乙"}, 400, nil)
	requestPreviewKey(t, &c, p.URL, "PATCH", route+"/"+d.ID, "", uuid.NewString(), departmentInput{Name: "部门乙"}, 200, &d, ver1)
	if d.Version != 2 || d.Name != "部门乙" {
		t.Fatalf("department %+v", d)
	}
	requestPreviewKey(t, &c, p.URL, "PATCH", route+"/"+d.ID, "", uuid.NewString(), departmentInput{Name: "过期修改"}, 409, nil, ver1)

	var inv invitation
	requestPreview(t, &c, p.URL, "POST", "/api/v1/tenant/members/invitations", "",
		inviteInput{Email: "department-member@example.test", Name: "成员", Department: &d.ID, Roles: []string{"member"}}, 201, &inv)
	requestPreviewKey(t, &c, p.URL, "DELETE", route+"/"+d.ID, "", uuid.NewString(), nil, 409, nil, ver2)
	var member string
	if err := s.DB.QueryRow("SELECT member FROM email_invitations WHERE id=$1", inv.ID).Scan(&member); err != nil {
		t.Fatal(err)
	}
	requestPreview(t, &c, p.URL, "PATCH", "/api/v1/tenant/members/"+member, "", map[string]string{"department_id": "", "reason": "验收迁移"}, 200, nil)
	key := uuid.NewString()
	requestPreviewKey(t, &c, p.URL, "DELETE", route+"/"+d.ID, "", key, nil, 204, nil, ver2)
	requestPreviewKey(t, &c, p.URL, "DELETE", route+"/"+d.ID, "", key, nil, 204, nil, ver2)
	requestPreviewKey(t, &c, p.URL, "DELETE", route+"/"+d.ID, "", uuid.NewString(), nil, 404, nil, ver2)
}
