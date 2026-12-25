package management

import (
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestDefaultSkillsFollowPublishedVersionsAndDepartmentAccess(t *testing.T) {
	validate := validateDeviceContract(t)
	s := openTestServer(t, Config{Demo: true, Mode: "all", DataDir: t.TempDir()})
	ownerCode, outsideCode, staffCode := protocol.Token(), protocol.Token(), protocol.Token()
	if err := s.Bootstrap("Default skills tenant", "Owner", ownerCode, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.Bootstrap("Outside skills tenant", "Other owner", outsideCode, 0); err != nil {
		t.Fatal(err)
	}
	h := httptest.NewServer(s.Handler())
	defer h.Close()
	s.Config.PublicURL = h.URL
	login := func(account, code string) (*http.Client, Identity) {
		t.Helper()
		client := *h.Client()
		client.Jar, _ = cookiejar.New(nil)
		requestPreview(t, &client, h.URL, "POST", "/preview/login", "", map[string]string{"account": account, "code": code}, 200, nil)
		var active struct {
			Tenant string `json:"tenant_id"`
			Member string `json:"member_id"`
		}
		requestPreview(t, &client, h.URL, "GET", "/api/v1/me", "", nil, 200, &active)
		return &client, Identity{Tenant: active.Tenant, Member: active.Member}
	}
	admin, owner := login("owner", ownerCode)
	outside, other := login("Other owner", outsideCode)
	deptA, deptB, staffID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	execFixture(t, s.DB, "INSERT INTO departments(id,tenant,name) VALUES($1,$2,'A'),($3,$2,'B')", deptA, owner.Tenant, deptB)
	execFixture(t, s.DB, "INSERT INTO members(id,tenant,name,role,department,login) VALUES($1,$2,'Staff','member',$3,$4)",
		staffID, owner.Tenant, deptA, protocol.SHA([]byte(staffCode)))
	staff, _ := login("Staff", staffCode)
	call := func(c *http.Client, method, path string, input any, status int, target any, headers ...map[string]string) string {
		t.Helper()
		return requestPreviewKey(t, c, h.URL, method, path, "", uuid.NewString(), input, status, target, headers...)
	}
	now := time.Now().Unix()
	seedSkill := func(i Identity, label, department string) string {
		t.Helper()
		id := uuid.NewString()
		execFixture(t, s.DB, `INSERT INTO skills(id,tenant,author,slug,name,summary,department,category,tags,updated_at)
			VALUES($1,$2,$3,$4,$5,'Example directions',$6,'testing','["search-tag","literal%tag"]',$7)`, id, i.Tenant, i.Member, "demo-"+id, label, department, now)
		return id
	}
	seedVersion := func(i Identity, skill, version, status string, signed bool, created int64) string {
		t.Helper()
		id := uuid.NewString()
		var signature []byte
		if signed {
			signature = []byte("synthetic list metadata")
		}
		execFixture(t, s.DB, `INSERT INTO skill_versions(id,skill,author,version,state,manifest,archive,signature,created,published_at)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$9)`, id, skill, i.Member, version, status, []byte("{}"), []byte("catalog selection fixture"), signature, created)
		return id
	}
	shared := seedSkill(owner, "Shared fixture", "")
	old := seedVersion(owner, shared, "1.0.0", "published", true, now-2)
	newer := seedVersion(owner, shared, "2.0.0", "published", true, now-1)
	private := seedSkill(owner, "B only fixture", deptB)
	privateVersion := seedVersion(owner, private, "1.0.0", "published", true, now)
	unsigned := seedVersion(owner, shared, "3.0.0", "draft", false, now)
	foreign := seedVersion(other, seedSkill(other, "Foreign fixture", ""), "1.0.0", "published", true, now)
	for seq := range 22 {
		seedVersion(owner, seedSkill(owner, "Directory fixture "+strconv.Itoa(seq), ""), "1.0.0", "published", true, now)
	}
	const settingsPath = "/api/v1/tenant/default-skills"
	const optionsPath = "/api/v1/tenant/default-skill-options"
	const defaultsPath = "/api/v1/me/default-skills"
	const searchPath = "/api/v1/skills"
	call(staff, "GET", settingsPath, nil, 403, nil)
	call(staff, "GET", optionsPath, nil, 403, nil)
	var candidates struct {
		Items []skillTile `json:"items"`
	}
	call(admin, "GET", optionsPath+"?q=B+only", nil, 200, &candidates)
	if len(candidates.Items) != 1 || candidates.Items[0].VersionID != privateVersion {
		t.Fatalf("administrator could not choose the B department version: %+v", candidates.Items)
	}
	change := func(c *http.Client, version int64, ids []string, status int) defaultSkillSettings {
		t.Helper()
		var setting defaultSkillSettings
		call(c, "PATCH", settingsPath, map[string]any{"skill_version_ids": ids, "reason": "choose for onboarding"}, status, &setting,
			map[string]string{"If-Match": strconv.Quote(strconv.FormatInt(version, 10))})
		return setting
	}
	change(staff, 1, []string{old}, 403)
	change(admin, 1, []string{foreign}, 404)
	change(admin, 1, []string{unsigned}, 404)
	change(admin, 1, []string{old, newer}, 400)
	settings := change(admin, 1, []string{privateVersion, old}, 200)
	if settings.Version != 2 || len(settings.Items) != 2 {
		t.Fatalf("saved settings: %+v", settings)
	}
	change(admin, 1, []string{newer}, 409)
	change(admin, 2, []string{privateVersion, old}, 200)
	readIDs := func(c *http.Client) []string {
		t.Helper()
		var out struct {
			Items []skillTile `json:"items"`
		}
		call(c, "GET", defaultsPath, nil, 200, &out)
		ids := make([]string, 0, len(out.Items))
		for _, item := range out.Items {
			ids = append(ids, item.VersionID)
		}
		return ids
	}
	if ids := readIDs(staff); !slices.Equal(ids, []string{old}) {
		t.Fatalf("visible defaults must keep the pinned version: %v", ids)
	}
	if ids := readIDs(outside); len(ids) != 0 {
		t.Fatalf("other tenant saw defaults: %v", ids)
	}
	device, token := uuid.NewString(), protocol.Token()
	execFixture(t, s.DB, `INSERT INTO devices(id,tenant,member,alias,os,build,arch,agent,token,expires)
		VALUES($1,$2,$3,'Employee laptop','windows','26100.4349','x64',$4,$5,$6)`,
		device, owner.Tenant, staffID, protocol.Version, protocol.SHA([]byte(token)), now+3600)
	policy := func() protocol.DevicePolicy {
		t.Helper()
		var out protocol.DevicePolicy
		raw := requestPreviewKey(t, h.Client(), h.URL, "GET", "/api/v1/devices/"+device+"/policy", token, uuid.NewString(), nil, 200, &out,
			map[string]string{"Accept": "application/json"})
		validate("DevicePolicy", raw)
		return out
	}
	initial := policy()
	if !slices.Equal(initial.Skills, []string{old}) || policy().Revision != initial.Revision {
		t.Fatalf("initial device policy: %+v", initial)
	}
	changed := change(admin, 2, []string{privateVersion, newer}, 200)
	if after := policy(); !slices.Equal(after.Skills, []string{newer}) || after.Revision <= initial.Revision {
		t.Fatalf("pinned version did not update the policy: %+v", after)
	}

	type skillPage struct {
		Items []catalogSkill `json:"items"`
		Next  string         `json:"next_cursor"`
		More  bool           `json:"has_more"`
	}
	query := searchPath + "?q=literal%25tag&category=testing"
	var first, second skillPage
	validate("SkillPage", call(staff, "GET", query, nil, 200, &first))
	if len(first.Items) != 20 || !first.More || first.Next == "" {
		t.Fatalf("first page: %+v", first)
	}
	cursor := "&cursor=" + url.QueryEscape(first.Next)
	validate("SkillPage", call(staff, "GET", query+cursor, nil, 200, &second))
	if len(second.Items) != 3 || second.More || second.Next != "" {
		t.Fatalf("second page: %+v", second)
	}
	seen := map[string]string{}
	for _, skill := range append(first.Items, second.Items...) {
		seen[skill.ID] = *skill.Published
	}
	if len(seen) != 23 || seen[shared] != newer || seen[private] != "" {
		t.Fatalf("catalog pagination or ACL: %+v", seen)
	}
	call(outside, "GET", query+cursor, nil, 400, nil)
	call(staff, "GET", searchPath+"?q=another"+cursor, nil, 400, nil)
	validate("SkillPage", requestPreview(t, h.Client(), h.URL, "GET", query+"&device_id="+device, token, nil, 200, nil))
	requestPreview(t, h.Client(), h.URL, "GET", query+"&device_id="+uuid.NewString(), token, nil, 404, nil)

	execFixture(t, s.DB, "UPDATE members SET department=$1 WHERE id=$2", deptB, staffID)
	if got := readIDs(staff); !slices.Equal(got, []string{privateVersion, newer}) {
		t.Fatalf("new department grants were missing: %v", got)
	}
	if after := policy(); len(after.Skills) != 2 {
		t.Fatalf("device policy did not pick up the new department: %+v", after)
	}
	call(admin, "POST", "/api/v1/skill-versions/"+newer+"/revoke", map[string]string{"reason": "retired version"}, 200, nil,
		map[string]string{"If-Match": `"1"`})
	if got := readIDs(staff); !slices.Equal(got, []string{privateVersion}) {
		t.Fatalf("revoked default remained visible: %v", got)
	}
	if after := policy(); !slices.Equal(after.Skills, []string{privateVersion}) {
		t.Fatalf("device retained the revoked default: %+v", after)
	}
	call(admin, "GET", settingsPath, nil, 200, &settings)
	if settings.Version != changed.Version || settings.Items[1].Available {
		t.Fatalf("stale selection should be visible to admin as unavailable: %+v", settings)
	}
	change(admin, settings.Version, []string{}, 200)
	if got := readIDs(staff); len(got) != 0 {
		t.Fatalf("clear default list returned %v", got)
	}
	raw := call(admin, "GET", "/api/v1/tenant/audit-events?action=organization.default_skills", nil, 200, nil)
	if strings.Count(raw, `"action":"organization.default_skills"`) != 3 {
		t.Fatalf("expected only real changes to be audited: %s", raw)
	}
	var tasks int
	if err := s.DB.QueryRow("SELECT COUNT(*) FROM tasks WHERE tenant=$1", owner.Tenant).Scan(&tasks); err != nil || tasks != 0 {
		t.Fatalf("default setting dispatched an unsolicited installation: %d, %v", tasks, err)
	}
	var demo string
	if err := s.DB.QueryRow(`SELECT v.id FROM skill_versions v JOIN skills s ON s.id=v.skill WHERE s.tenant=$1 AND s.slug=$2`,
		owner.Tenant, protocol.MeetingSkillSlug).Scan(&demo); err != nil {
		t.Fatal(err)
	}
	var task struct {
		ID string `json:"task_id"`
	}
	devicePath := "/api/v1/devices/" + device
	check := call(staff, "POST", devicePath+"/tasks", map[string]any{"action": "install_skill", "reason": "explicit employee installation",
		"payload": map[string]any{"skill_version_id": demo, "expected_current_digest": nil}}, 202, &task,
		map[string]string{"Accept": "application/json"})
	validate("Task", check)
	requestPreview(t, outside, h.URL, "GET", devicePath+"/skill-operations", "", nil, 404, nil)
	operation := call(staff, "GET", devicePath+"/skill-operations", nil, 200, nil)
	if !strings.Contains(operation, task.ID) || !strings.Contains(operation, `"state":"queued"`) || !strings.Contains(operation, `"expires_at"`) {
		t.Fatalf("offline installation progress: %s", operation)
	}
	execFixture(t, s.DB, "UPDATE tasks SET expires=$1 WHERE id=$2", now-1, task.ID)
	operation = call(staff, "GET", devicePath+"/skill-operations", nil, 200, nil)
	if !strings.Contains(operation, `"state":"expired"`) {
		t.Fatalf("expired installation was still pending: %s", operation)
	}

}
