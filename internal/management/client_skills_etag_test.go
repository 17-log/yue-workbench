package management

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

func TestSkillDirectoryLazyRiskBackfill(t *testing.T) {
	a := newSkillTestAPI(t)
	for _, slug := range []string{"first", "second"} {
		a.publish(t, a.admin, map[string]any{"name": slug, "slug": slug, "skill_md": "# Brief"})
	}
	if _, err := a.server.DB.Exec("DELETE FROM skill_pipeline_meta"); err != nil {
		t.Fatal(err)
	}
	if err := a.server.Close(); err != nil {
		t.Fatal(err)
	}
	before := skillArchiveReads.Load()
	s, err := Open(a.server.Config)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if skillArchiveReads.Load() != before {
		t.Fatal("startup read legacy archives")
	}
	f := skillDirectoryFilter{Tenant: a.tenant, Member: a.memberID, Tiles: true, Sort: "latest", Query: "first"}
	for _, risk := range []string{"", "low", "low"} {
		f.RiskLevel = risk
		page, err := s.skillDirectoryPage(t.Context(), f, skillDirectoryCursor{}, 10, 0)
		if err != nil || len(page) != 1 || page[0].tile.Slug != "first" {
			t.Fatalf("risk %q: got %d results, err %v", risk, len(page), err)
		}
		want := int64(0)
		if risk != "" {
			want = 1
		}
		if got := skillArchiveReads.Load() - before; got != want {
			t.Fatalf("risk %q: got %d cumulative archive reads, want %d", risk, got, want)
		}
	}
}

func TestClientSkillsETag(t *testing.T) {
	a := newSkillTestAPI(t)
	publish := func(version string) skillPublishResult {
		return a.publish(t, a.admin, map[string]any{"name": "Summary", "slug": "summary", "version": version, "skill_md": "# Brief"})
	}
	first := publish("1.0.0")
	format := regexp.MustCompile(`^W/"ys1-[0-9a-f]{32}"$`)
	get := func(query, match string, status int) string {
		t.Helper()
		req, err := http.NewRequest("GET", a.origin+"/api/v1/client/skills"+query, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+a.token)
		if match != "" {
			req.Header.Set("If-None-Match", match)
		}
		before, reads := skillEnrichmentCalls.Load(), skillArchiveReads.Load()
		res, err := a.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		tag := res.Header.Get("ETag")
		if err != nil || res.StatusCode != status || !format.MatchString(tag) || res.Header.Get("Cache-Control") != "private, no-cache" {
			t.Fatalf("GET %s: %v, status %d headers %v body %s", query, err, res.StatusCode, res.Header, body)
		}
		if status == 304 {
			if len(body) != 0 || skillEnrichmentCalls.Load() != before || skillArchiveReads.Load() != reads {
				t.Fatalf("304 wrote %d bytes or loaded enrichment/archives", len(body))
			}
		} else {
			var list struct{ Skills []clientDirectSkillView }
			if tag == match || skillEnrichmentCalls.Load() == before || json.Unmarshal(body, &list) != nil || len(list.Skills) != 1 || strings.Contains(list.Skills[0].SkillMD, "yue:skill=") {
				t.Fatalf("unexpected 200 response, tag %q: %s", tag, body)
			}
		}
		return tag
	}
	tag := get("", "", 200)
	for _, match := range []string{tag, `"other", ` + strings.TrimPrefix(tag, "W/"), "*"} {
		if got := get("?sort=latest&limit=200&offset=0", match, 304); got != tag {
			t.Fatalf("got %s, want %s", got, tag)
		}
	}
	filtered := get("?risk_level=low", tag, 200)
	get("?risk_level=low", filtered, 304)
	next := publish("1.0.1")
	if next.ID != first.ID || next.VersionID == first.VersionID {
		t.Fatal("expected a new version of the same skill")
	}
	tag = get("", tag, 200)
	requestPreview(t, a.admin, a.origin, "PUT", "/api/v1/tenant/default-skills/summary", "", map[string]bool{"is_default": true}, 200, nil)
	tag = get("", tag, 200)
	requestPreview(t, a.client, a.origin, "POST", "/api/v1/client/skills/activity", a.token, map[string]string{"skill_id": next.ID, "action": "install"}, 200, nil)
	tag = get("", tag, 200)
	if _, err := a.server.DB.Exec(`INSERT INTO member_skill_installs(tenant, member, skill, skill_version, slug, target, installed, updated_at)
		SELECT tenant,author,id,$1,slug,'codex',1,1 FROM skills WHERE id=$2`, next.VersionID, next.ID); err != nil {
		t.Fatal(err)
	}
	get("", tag, 304)
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	a.server.trust.Previous = []string{base64.StdEncoding.EncodeToString(pub)}
	get("", tag, 200)
}
