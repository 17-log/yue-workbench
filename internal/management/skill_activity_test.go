package management

import (
	"encoding/csv"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestSkillGuideAndActivityAreTenantScopedAndIndependent(t *testing.T) {
	s := openTestServer(t, Config{Mode: "all", Demo: true, Model: "fixture", DataDir: t.TempDir()})
	server := httptest.NewServer(s.Handler())
	defer server.Close()
	s.Config.PublicURL, s.Config.GatewayURL = server.URL, server.URL
	loginTenant := func(name string) (*http.Client, string, string, string) {
		t.Helper()
		code := protocol.Token()
		if err := s.Bootstrap(name, name, code, 1_000_000); err != nil {
			t.Fatal(err)
		}
		c := *server.Client()
		c.Jar, _ = cookiejar.New(nil)
		requestPreview(t, &c, server.URL, "POST", "/preview/login", "", map[string]string{"account": name, "code": code}, 200, nil)
		var tenant, member, version string
		if err := s.DB.QueryRow(`SELECT m.tenant,m.id,v.id FROM members m JOIN skills s ON s.tenant=m.tenant
			JOIN skill_versions v ON v.skill=s.id WHERE m.role='admin' AND m.name=$1 AND s.slug=$2`, name, protocol.MeetingSkillSlug).
			Scan(&tenant, &member, &version); err != nil {
			t.Fatal(err)
		}
		return &c, tenant, member, version
	}
	a, tenant, member, version := loginTenant("Activity A")
	b, _, _, outside := loginTenant("Activity B")
	call := func(c *http.Client, verb, path string, body any, status int, dst any) string {
		t.Helper()
		return requestPreview(t, c, server.URL, verb, path, "", body, status, dst)
	}
	vpath, xpath := "/api/v1/skill-versions/"+version, "/api/v1/skill-versions/"+outside
	call(a, "GET", xpath+"/guide", nil, 404, nil)
	call(a, "POST", xpath+"/activity", map[string]string{"kind": skillDetail}, 404, nil)

	// Confirm guides for pre-migration signed system packages remain available.
	if _, err := s.DB.Exec("UPDATE skill_versions SET guide_json='' WHERE id=$1", version); err != nil {
		t.Fatal(err)
	}
	var guide struct{ Guide *skillpack.Guide }
	call(a, "GET", vpath+"/guide", nil, 200, &guide)
	if guide.Guide == nil || !strings.Contains(guide.Guide.Example, "$"+protocol.MeetingSkillSlug) ||
		guide.Guide.SampleInput == "" || guide.Guide.Output == "" || guide.Guide.Troubleshoot == "" {
		t.Fatalf("incomplete guide %+v", guide)
	}
	for _, kind := range []string{skillView, skillDetail, exampleCopied} {
		for range 2 {
			call(a, "POST", vpath+"/activity", map[string]string{"kind": kind}, 200, nil)
		}
	}
	for _, category := range []string{"guide", "output"} {
		call(a, "POST", vpath+"/activity", map[string]string{"kind": feedbackSubmitted, "feedback": category}, 200, nil)
	}
	call(a, "POST", vpath+"/activity", map[string]string{"kind": samplePassed}, 400, nil)
	call(a, "POST", vpath+"/activity", map[string]string{"kind": feedbackSubmitted, "feedback": "private_text"}, 400, nil)
	call(b, "POST", xpath+"/activity", map[string]string{"kind": exampleCopied}, 200, nil)

	device := uuid.NewString()
	if _, err := s.DB.Exec(`INSERT INTO devices(id,tenant,member,alias,os,build,arch,agent,token,expires)
		VALUES($1,$2,$3,'Activity device','windows','26100','x64',$4,$5,$6)`,
		device, tenant, member, protocol.Version, protocol.SHA([]byte(protocol.Token())), time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	call(a, "POST", "/api/v1/devices/"+device+"/tasks", map[string]any{
		"action": "install_skill", "reason": "evidence fixture", "payload": map[string]string{"skill_version_id": version},
	}, 200, nil)
	stats := "/api/v1/tenant/skill-activity"
	var page struct {
		Items  []skillStatistic
		Cursor *string `json:"next_cursor"`
	}
	call(a, "GET", stats+"?days=7", nil, 200, &page)
	csvText := call(a, "GET", stats+"/export?days=7", nil, 200, nil)
	cells, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(csvText, "\uFEFF"))).ReadAll()
	if err != nil || len(page.Items) != 2 || len(cells) != len(page.Items)+1 {
		t.Fatalf("aggregate data or export shape %+v %v", page, err)
	}
	for index, entry := range page.Items {
		for kind, count := range entry.Counts {
			col := slices.Index(cells[0], kind)
			if col == -1 || cells[index+1][col] != "1" || count != 1 {
				t.Fatalf("CSV differs for %s or was not deduplicated: %+v", kind, entry)
			}
		}
	}
	var statsForMeeting *skillStatistic
	for j := range page.Items {
		if page.Items[j].Counts[skillView] == 1 {
			statsForMeeting = &page.Items[j]
		}
	}
	if statsForMeeting == nil || len(statsForMeeting.Counts) != 5 ||
		statsForMeeting.Counts[installRequested] != 1 || statsForMeeting.Counts[exampleCopied] != 1 ||
		statsForMeeting.Counts[feedbackSubmitted] != 1 || statsForMeeting.Feedback["output"] != 1 ||
		len(statsForMeeting.Feedback) != 1 || statsForMeeting.Counts[samplePassed] != 0 {
		t.Fatalf("unexpected aggregated browser or task activity: %+v", page)
	}
	call(a, "GET", stats+"?limit=1", nil, 200, &page)
	if len(page.Items) != 1 || page.Cursor == nil {
		t.Fatalf("expected cursor: %+v", page)
	}
	foreignCursor := *page.Cursor
	call(b, "GET", stats+"?cursor="+foreignCursor, nil, 404, nil)
	call(a, "GET", stats+"?cursor="+foreignCursor, nil, 200, &page)
	if len(page.Items) != 1 || page.Cursor != nil {
		t.Fatalf("expected terminal page: %+v", page)
	}
	if _, err := s.DB.Exec(`UPDATE skills SET department=$1 WHERE tenant=$2 AND slug=$3`, uuid.NewString(), tenant, protocol.MeetingSkillSlug); err != nil {
		t.Fatal(err)
	}
	call(a, "GET", vpath+"/guide", nil, 404, nil)
	call(a, "POST", vpath+"/activity", map[string]string{"kind": skillDetail}, 404, nil)
	page.Items = nil
	call(a, "GET", stats, nil, 200, &page)
	if len(page.Items) != 1 || len(page.Items[0].Counts) != 0 {
		t.Fatalf("invisible department leaked: %+v", page)
	}

	var draft struct {
		Version string `json:"skill_version_id"`
	}
	call(a, "POST", "/preview/drafts", map[string]string{"display_name": "Clean Skill", "slug": "clean-skill", "summary": "Clean skill without metadata.yue_*", "version": "1.0.0",
		"skill_markdown": "---\nname: clean-skill\ndescription: clean skill without yue metadata\n---\n\n# Synthetic fixture\n"}, 200, &draft)
	var submitted struct {
		State string `json:"state"`
	}
	call(a, "POST", "/api/v1/skill-versions/"+draft.Version+"/submit", map[string]string{"reason": "clean SKILL.md should submit without SKILL_GUIDE_REQUIRED"}, 200, &submitted)
	if submitted.State != "submitted" {
		t.Fatalf("expected submitted state for clean SKILL.md, got %+v", submitted)
	}
}
