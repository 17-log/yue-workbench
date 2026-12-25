package management

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/17-log/yue-workbench/protocol"
)

func TestSkillMarkerScanAndPublish(t *testing.T) {
	md := skillpack.InjectSkillMarker("---\nname: demo\ndescription: example\n---\n# Demo", "demo", "1.0.0")
	if findings, err := scanSkillContentDetailed(t.Context(), "SKILL.md", []byte(md)); err != nil || len(findings) > 0 {
		t.Fatal(err, findings)
	}
	if report := analyzeSkillFilesRisk(map[string][]byte{"SKILL.md": []byte(md)}); report.RiskLevel != "low" || len(report.RiskFindings) != 0 {
		t.Fatal(report)
	}
	// "curl" in any other hidden directive would trigger the scanner.
	curl := skillpack.InjectSkillMarker("# Guide", "curl-guide", "1.2.0")
	if report := analyzeSkillFilesRisk(map[string][]byte{"SKILL.md": []byte(curl)}); len(report.RiskFindings) != 0 {
		t.Fatal(report)
	}
	a := newSkillTestAPI(t)
	pub := a.publish(t, a.admin, map[string]any{"name": "Demo", "slug": "demo", "version": "1.1.0", "skill_md": md})
	var archive []byte
	if err := a.server.DB.QueryRow("SELECT archive FROM skill_versions WHERE id=$1", pub.VersionID).Scan(&archive); err != nil {
		t.Fatal(err)
	}
	_, _, marked, err := inspectSkillZipPreview(archive)
	if err != nil || strings.Count(marked, "yue:skill=") != 1 || !strings.Contains(marked, "\n---\n<!-- yue:skill=demo@1.1.0 -->\n") {
		t.Fatalf("published Markdown %q, %v", marked, err)
	}
	var preview struct {
		MD string `json:"skill_md"`
	}
	requestPreview(t, a.member, a.origin, "GET", "/api/v1/skills/"+pub.VersionID+"/readme", "", nil, 200, &preview)
	if preview.MD != skillpack.StripSkillMarker(marked) {
		t.Fatalf("preview: %q", preview.MD)
	}
}

func TestDetectSkillMarker(t *testing.T) {
	const plain = "<!-- yue:skill=demo-v2@1.0.0-rc_1 -->"
	const escaped = `\u003c!-- yue:skill=demo-v2@1.0.0-rc_1 --\u003e`
	const prefix = `{"input":"hello `
	detect := func(body string) string {
		t.Helper()
		slug, version, key := detectSkillMarker("tenant", "user", []byte(body))
		if slug != "demo-v2" || version != "1.0.0-rc_1" {
			t.Fatalf("%s: %s@%s", body, slug, version)
		}
		return key
	}
	expected := protocol.SHA([]byte("tenant|user|demo-v2|1.0.0-rc_1|" + prefix))[:32]
	if detect(prefix+plain) != expected || detect(prefix+escaped+" next turn") != expected || detect("another "+plain) == expected {
		t.Fatal("invocation prefix mismatch")
	}
	if detect(prefix+plain+" turn2 "+escaped) != detect(prefix+plain) {
		t.Fatal("re-quoting the same skill must preserve the invocation key")
	}
	const other = "<!-- yue:skill=other@1 -->"
	if detect(plain+other+escaped) != protocol.SHA([]byte("tenant|user|demo-v2|1.0.0-rc_1|"))[:32] {
		t.Fatal("last occurrence must win")
	}
	const earlier = "<!-- yue:skill=demo-v2@1 --><!-- yue:skill=other@1.0.0-rc_1 -->"
	if detect(earlier+escaped+plain) != protocol.SHA([]byte("tenant|user|demo-v2|1.0.0-rc_1|" + earlier))[:32] {
		t.Fatal("the first matching marker must have both the chosen slug and version")
	}
	for _, body := range []string{"normal prompt", "<!-- yue:skill=INVALID@1 -->", "<!-- yue:skill=demo@" + strings.Repeat("x", 33) + " -->"} {
		if slug, version, key := detectSkillMarker("tenant", "user", []byte(body)); slug+version+key != "" {
			t.Fatal(slug, version, key)
		}
	}
}

func TestGatewaySkillMarkerTrace(t *testing.T) {
	e := newA2Env(t)
	e.channel("a2", "测试模型", "official", 1)
	token := e.key(e.admin)
	e.s.upstreamHTTP = &http.Client{Transport: capacityTransport(func(r *http.Request) (*http.Response, error) {
		return a2Upstream(200, a2Completion), nil
	})}
	for _, tc := range []struct{ path, body string }{
		{"/v1/responses", `{"model":"a2","input":"<!-- yue:skill=report@1.2 -->","max_output_tokens":100}`},
		{"/v1/chat/completions", `{"model":"a2","messages":[{"role":"user","content":"\u003c!-- yue:skill=report@1.2 --\u003e"}],"max_tokens":100}`},
		{"/v1/messages", `{"model":"a2","messages":[{"role":"user","content":"<!-- yue:skill=report@1.2 -->"}],"max_tokens":100}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			req := httptest.NewRequest("POST", tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			e.h.ServeHTTP(w, req)
			if w.Code != 200 {
				t.Fatalf("%d %s", w.Code, w.Body.String())
			}
			id := w.Header().Get("X-YUE-Request-ID")
			var state, slug, version, key string
			if err := e.s.DB.QueryRow("SELECT state,skill_slug,skill_version,skill_invocation_key FROM usage_requests WHERE id=$1", id).Scan(&state, &slug, &version, &key); err != nil {
				t.Fatal(err)
			}
			_, _, want := detectSkillMarker(e.tenant, e.admin, []byte(tc.body))
			if state != "settled" || slug != "report" || version != "1.2" || key != want {
				t.Fatal(state, slug, version, key)
			}
			var trace map[string]any
			e.call(e.admin, "GET", "/api/v1/tenant/usage/"+id, nil, 200, &trace)
			if trace["skill_slug"] != slug || trace["skill_version"] != version || trace["skill_invocation_key"] != nil {
				t.Fatal(trace)
			}
		})
	}
	var list struct{ Items []map[string]any }
	e.call(e.admin, "GET", "/api/v1/tenant/usage", nil, 200, &list)
	if len(list.Items) != 3 {
		t.Fatal(list)
	}
	for _, row := range list.Items {
		if row["skill_slug"] != "report" || row["skill_version"] != "1.2" {
			t.Fatal(row)
		}
	}
}

func TestSkillMarkerUploadedPackage(t *testing.T) {
	a := newSkillTestAPI(t)
	src := a.publish(t, a.admin, map[string]any{"name": "Upload", "summary": "Review the upload", "slug": "upload"})
	md := "---\nname: upload\ndescription: Example\n---\n# Upload\n"
	manifest, archive, err := skillpack.BuildWithExtraFiles(a.tenant, src.ID, src.Slug, src.Name, "Review the upload", "2.0.0", md, map[string][]byte{"references/notes.md": []byte("Notes")}, skillpack.InspectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var created struct {
		Version catalogVersion `json:"skill_version"`
		Upload  uploadInfo
	}
	requestPreview(t, a.admin, a.origin, "POST", "/api/v1/skills/"+src.ID+"/versions", "", map[string]any{"manifest": json.RawMessage(manifest), "change_notes": "v2"}, 201, &created)
	req, err := http.NewRequest("PUT", created.Upload.URL, bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	res, err := a.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 204 {
		t.Fatal(res.StatusCode)
	}
	requestPreview(t, a.admin, a.origin, "POST", "/api/v1/uploads/"+created.Upload.ID+"/complete", "", map[string]any{"actual_sha256": protocol.SHA(archive), "size_bytes": len(archive)}, 202, nil)
	path := "/api/v1/skill-versions/" + created.Version.ID
	requestPreview(t, a.admin, a.origin, "POST", path+"/submit", "", map[string]string{"reason": "review"}, 200, nil)
	var submitted catalogVersion
	requestPreview(t, a.admin, a.origin, "GET", path, "", nil, 200, &submitted)
	requestPreview(t, a.admin, a.origin, "POST", path+"/review", "", map[string]string{"reason": "reviewed", "decision": "approved"}, 200, nil)
	requestPreview(t, a.admin, a.origin, "POST", path+"/publish", "", map[string]string{"reason": "publish"}, 200, nil)
	var signature []byte
	if err := a.server.DB.QueryRow("SELECT archive,signature FROM skill_versions WHERE id=$1", created.Version.ID).Scan(&archive, &signature); err != nil {
		t.Fatal(err)
	}
	m, err := skillpack.Verify(submitted.Manifest, signature, archive, a.server.signer.PublicKey(), a.tenant)
	if err != nil || len(m.Files) != 2 || m.Files[1].Digest != protocol.SHA([]byte("Notes")) {
		t.Fatal(err, m.Files)
	}
	_, _, got, err := inspectSkillZipPreview(archive)
	if err != nil || got != skillpack.InjectSkillMarker(md, "upload", "2.0.0") {
		t.Fatal(err, got)
	}
}
