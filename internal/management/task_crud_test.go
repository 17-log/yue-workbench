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

func TestTaskResourcesMatchProvidedContract(t *testing.T) {
	check := validateDeviceContract(t)
	s := openTestServer(t, Config{Mode: "all", Demo: true, DataDir: t.TempDir(), Model: "contract-fixture"})
	code := protocol.Token()
	if err := s.Bootstrap("Task contract", "Employee", code, 0); err != nil {
		t.Fatal(err)
	}
	h := httptest.NewServer(s.Handler())
	defer h.Close()
	s.Config.PublicURL, s.Config.GatewayURL = h.URL, h.URL
	portal := *h.Client()
	portal.Jar, _ = cookiejar.New(nil)
	requestPreview(t, &portal, h.URL, "POST", "/preview/login", "", map[string]string{"account": "employee", "code": code}, 200, nil)
	var tenant, member, skill string
	if err := s.DB.QueryRow("SELECT tenant,id FROM members WHERE role='admin'").Scan(&tenant, &member); err != nil {
		t.Fatal(err)
	}
	if err := s.DB.QueryRow("SELECT id FROM skill_versions ORDER BY id LIMIT 1").Scan(&skill); err != nil {
		t.Fatal(err)
	}
	device, otherID, token, otherToken := uuid.NewString(), uuid.NewString(), protocol.Token(), protocol.Token()
	for id, credential := range map[string]string{device: token, otherID: otherToken} {
		if _, err := s.DB.Exec(`INSERT INTO devices(id,tenant,member,alias,os,build,arch,agent,token,expires)
			VALUES($1,$2,$3,'Employee Windows','windows','26100','x64',$4,$5,$6)`,
			id, tenant, member, protocol.Version, protocol.SHA([]byte(credential)), time.Now().Add(time.Hour).Unix()); err != nil {
			t.Fatal(err)
		}
	}
	path := "/api/v1/devices/" + device + "/tasks"
	strict := map[string]string{"Accept": "application/json"}
	call := func(c *http.Client, method, path, credential, key string, body any, status int, result any, headers ...map[string]string) string {
		t.Helper()
		return requestPreviewKey(t, c, h.URL, method, path, credential, key, body, status, result, append([]map[string]string{strict}, headers...)...)
	}
	type result struct {
		ID      string         `json:"task_id"`
		Device  string         `json:"device_id"`
		State   string         `json:"state"`
		Version int            `json:"version"`
		Payload map[string]any `json:"payload"`
	}
	input := map[string]any{"action": "install_skill", "reason": "approved skill install",
		"expires_in_seconds": 60, "payload": map[string]any{"skill_version_id": skill, "expected_current_digest": nil}}
	check("TaskCreate", j(input))
	key := uuid.NewString()
	var queued result
	first := call(&portal, "POST", path, "", key, input, 202, &queued)
	check("Task", first)
	replayed := call(&portal, "POST", path, "", key, input, 202, nil)
	if first != replayed || queued.Device != device || queued.State != "queued" || queued.Version != 1 {
		t.Fatalf("create replay was not stable: %+v", queued)
	}
	changed := map[string]any{"action": input["action"], "payload": input["payload"], "reason": "different request"}
	call(&portal, "POST", path, "", key, changed, 409, nil)
	changed["expires_in_seconds"] = 30
	call(&portal, "POST", path, "", uuid.NewString(), changed, 400, nil)
	call(&portal, "POST", path, "", uuid.NewString(), map[string]any{"action": "install_skill", "reason": "missing expected digest",
		"payload": map[string]string{"skill_version_id": skill}}, 400, nil)
	call(h.Client(), "POST", path, token, uuid.NewString(), input, 401, nil)

	detail := "/api/v1/tasks/" + queued.ID
	check("Task", call(h.Client(), "GET", detail, token, uuid.NewString(), nil, 200, nil))
	call(h.Client(), "GET", detail, otherToken, uuid.NewString(), nil, 404, nil)
	cancel := map[string]string{"reason": "employee no longer needs this skill"}
	call(&portal, "POST", detail+"/cancel", "", uuid.NewString(), cancel, 400, nil)
	call(&portal, "POST", detail+"/cancel", "", uuid.NewString(), cancel, 409, nil, map[string]string{"If-Match": `"9"`})
	cancelKey := uuid.NewString()
	var stopped result
	canceled := call(&portal, "POST", detail+"/cancel", "", cancelKey, cancel, 202, &stopped, map[string]string{"If-Match": `"1"`})
	check("Task", canceled)
	if stopped.State != "canceled" || stopped.Version != 2 ||
		canceled != call(&portal, "POST", detail+"/cancel", "", cancelKey, cancel, 202, nil, map[string]string{"If-Match": `"1"`}) {
		t.Fatalf("cancel did not preserve its receipt: %+v", stopped)
	}
	req, err := http.NewRequest("GET", h.URL+detail, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := h.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("ETag") != `"2"` {
		t.Fatalf("detail did not return current ETag: %d %v", resp.StatusCode, resp.Header)
	}

	var next result
	check("Task", call(&portal, "POST", path, "", uuid.NewString(), input, 202, &next))
	requestPreview(t, &portal, h.URL, "POST", path, "", map[string]any{"action": "validate_sample", "reason": "legacy fixture", "payload": map[string]string{}}, 200, nil)
	var page struct {
		Items  []result `json:"items"`
		Cursor string   `json:"next_cursor"`
		More   bool     `json:"has_more"`
	}
	check("TaskPage", call(h.Client(), "GET", path+"?limit=1", token, uuid.NewString(), nil, 200, &page))
	if len(page.Items) != 1 || page.Items[0].ID != next.ID || !page.More || page.Cursor == "" {
		t.Fatalf("task page: %+v", page)
	}
	check("TaskPage", call(h.Client(), "GET", path+"?cursor="+page.Cursor, token, uuid.NewString(), nil, 200, &page))
	if len(page.Items) != 1 || page.Items[0].ID != queued.ID || page.More {
		t.Fatalf("following task page: %+v", page)
	}
	check("TaskPage", call(&portal, "GET", path+"?state=canceled", "", uuid.NewString(), nil, 200, &page))
	if len(page.Items) != 1 || page.Items[0].State != "canceled" {
		t.Fatalf("invalid state filter: %+v", page)
	}
	call(h.Client(), "GET", path, otherToken, uuid.NewString(), nil, 404, nil)
	badPath := strings.Replace(path, device, otherID, 1)
	call(&portal, "GET", badPath+"?cursor="+next.ID, "", uuid.NewString(), nil, 404, nil)
	requestPreview(t, h.Client(), h.URL, "POST", path+"/lease", token, nil, 409, nil)
}

func TestArtifactDeliveryMatchesTheLeasedAction(t *testing.T) {
	release := releaseRecord{manifest: protocol.ReleaseManifest{
		Spec: protocol.ReleaseSpec{ConfigArtifact: "config", Dependencies: []string{"dependency"}},
		Runtimes: []protocol.ReleaseRuntime{
			{OS: "windows", Arch: "x64", Artifact: protocol.Artifact{ID: "windows"}},
			{OS: "macos", Arch: "arm64", Artifact: protocol.Artifact{ID: "macos"}},
		},
	}}
	for _, task := range []struct {
		action, scope string
		allowed       map[string]bool
	}{
		{"install_client", "", map[string]bool{"windows": true, "dependency": true}},
		{"apply_config", "", map[string]bool{"config": true}},
		{"apply_release", "", map[string]bool{"config": true, "windows": true, "dependency": true}},
		{"rollback_managed_state", "configuration", map[string]bool{"config": true}},
		{"rollback_managed_state", "skills", nil},
		{"probe", "", nil},
	} {
		lease := leasedRelease{releaseRecord: release, device: deploymentTarget{os: "windows", arch: "x64"}, action: task.action, scope: task.scope}
		for _, id := range []string{"config", "dependency", "windows", "macos", "unknown"} {
			if lease.deliverable(id) != task.allowed[id] {
				t.Fatalf("%s %s returned unexpected artifact access for %s", task.action, task.scope, id)
			}
		}
	}
}
