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

func TestMemberImportsAndInvitations(t *testing.T) {
	s := openTestServer(t, Config{Mode: "all", Demo: true, DataDir: t.TempDir()})
	server := httptest.NewServer(s.Handler())
	defer server.Close()
	s.Config.PublicURL = server.URL
	makePortal := func(tenant string) *http.Client {
		t.Helper()
		code := protocol.Token()
		if err := s.Bootstrap(tenant, tenant+" admin", code, 0); err != nil {
			t.Fatal(err)
		}
		c := *server.Client()
		c.Jar, _ = cookiejar.New(nil)
		requestPreview(t, &c, server.URL, "POST", "/preview/login", "", map[string]string{"account": tenant + " admin", "code": code}, 200, nil)
		return &c
	}
	a, b := makePortal("Import A"), makePortal("Import B")
	const path = "/api/v1/tenant/members"
	person := func(email, name string) inviteInput {
		return inviteInput{Email: email, Name: name, Roles: []string{"member"}}
	}
	var prior, other invitation
	requestPreview(t, a, server.URL, "POST", path+"/invitations", "", person("existing@example.test", "已有成员"), 201, &prior)
	requestPreview(t, b, server.URL, "POST", path+"/invitations", "", person("both@example.test", "企业 B 成员"), 201, &other)
	q := []inviteInput{
		person("existing@example.test", "已有成员"),
		person("BOTH@EXAMPLE.TEST", "同一人加入 A"),
		person("both@example.test", "重复行"),
		person("bad-address", "格式错误"),
		person("noname@example.test", ""),
	}
	var preview importPreview
	requestPreview(t, a, server.URL, "POST", path+"/import-previews", "", map[string]any{"members": q}, 200, &preview)
	if preview.Valid != 1 || preview.Conflicts != 4 || len(preview.Rows) != 5 || preview.Rows[0].Result != "already_exists" ||
		preview.Rows[1].Result != "valid" || preview.Rows[2].Error == nil || *preview.Rows[2].Error != "DUPLICATE_IMPORT_EMAIL" {
		t.Fatalf("unexpected preview %+v", preview)
	}
	withoutSkip := map[string]any{"preview_id": preview.ID, "skip_conflicts": false}
	commit := map[string]any{"preview_id": preview.ID, "skip_conflicts": true}
	requestPreview(t, a, server.URL, "POST", path+"/imports", "", withoutSkip, 409, nil)
	requestPreview(t, b, server.URL, "POST", path+"/imports", "", commit, 404, nil)
	requestPreview(t, a, server.URL, "POST", path+"/imports", "", map[string]any{"preview_id": preview.ID, "skip_conflicts": true, "members": q}, 400, nil)
	key := uuid.NewString()
	var result, replay importResult
	requestPreviewKey(t, a, server.URL, "POST", path+"/imports", "", key, commit, 200, &result)
	requestPreviewKey(t, a, server.URL, "POST", path+"/imports", "", key, commit, 200, &replay)
	requestPreview(t, a, server.URL, "POST", path+"/imports", "", commit, 409, nil)
	if result.Created != 1 || result.Skipped != 4 || len(result.Invitations) != 1 || result.Invitations[0] != replay.Invitations[0] {
		t.Fatalf("created import %+v and replay %+v", result, replay)
	}
	var memberships, users int
	if err := s.DB.QueryRow(`SELECT COUNT(*),COUNT(DISTINCT i.user_id) FROM membership_identities i JOIN users u ON u.id=i.user_id WHERE u.email='both@example.test'`).Scan(&memberships, &users); err != nil || memberships != 2 || users != 1 {
		t.Fatalf("shared user memberships=%d users=%d: %v", memberships, users, err)
	}

	link := func(c *http.Client, id string) string {
		t.Helper()
		var value struct {
			URL string `json:"invitation_url"`
		}
		requestPreview(t, c, server.URL, "GET", path+"/invitations/"+id+"/link", "", nil, 200, &value)
		_, token, ok := strings.Cut(value.URL, "#invite=")
		if !ok || len(token) != 43 {
			t.Fatal("missing invitation token")
		}
		return token
	}
	oldToken := link(a, prior.ID)
	var renewed invitation
	requestPreview(t, a, server.URL, "POST", path+"/invitations", "", person("existing@example.test", "重新邀请成员"), 201, &renewed)
	requestPreview(t, b, server.URL, "GET", path+"/invitations/"+renewed.ID+"/link", "", nil, 404, nil)
	redeem := func(token, code string, status int) {
		t.Helper()
		requestPreview(t, server.Client(), server.URL, "POST", "/preview/accept-invite", "", map[string]string{"invite": token, "code": code}, status, nil)
	}
	var exp invitation
	requestPreview(t, a, server.URL, "POST", path+"/invitations", "", person("expire@example.test", "过期成员"), 201, &exp)
	expToken := link(a, exp.ID)
	if _, err := s.DB.Exec("UPDATE email_invitations SET expires=$1 WHERE id=$2", time.Now().Add(-time.Minute).Unix(), exp.ID); err != nil {
		t.Fatal(err)
	}
	redeem(expToken, protocol.Token(), 404)
	redeem(oldToken, protocol.Token(), 404)
	token := link(a, renewed.ID)
	redeem(token, protocol.Token(), 200)
	redeem(token, protocol.Token(), 404)
	requestPreview(t, a, server.URL, "POST", path+"/invitations", "", person("existing@example.test", "重发已接受邀请"), 409, nil)

	var csv importPreview
	requestPreview(t, a, server.URL, "POST", "/preview/tenant/member-import-csv", "", map[string]string{"csv": "\uFEFFemail,display_name,role\nnew@example.test,\"张,三\",member\nno-name@example.test"}, 200, &csv)
	if csv.Valid != 1 || csv.Conflicts != 1 || len(csv.Rows) != 2 {
		t.Fatalf("csv parse %+v", csv)
	}
}
