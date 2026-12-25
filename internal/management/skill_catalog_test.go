package management

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestCatalogArchiveApprovalAndDepartmentScope(t *testing.T) {
	s := openTestServer(t, Config{Mode: "all", Demo: true, DataDir: t.TempDir()})
	h := httptest.NewServer(s.Handler())
	defer h.Close()
	s.Config.PublicURL = h.URL
	adminCode := protocol.Token()
	if err := s.Bootstrap("Catalog company", "Catalog administrator", adminCode, 0); err != nil {
		t.Fatal(err)
	}
	var tenant string
	if err := s.DB.QueryRow("SELECT id FROM tenants WHERE name='Catalog company'").Scan(&tenant); err != nil {
		t.Fatal(err)
	}
	login := func(account, code string) *http.Client {
		client := *h.Client()
		client.Jar, _ = cookiejar.New(nil)
		requestPreview(t, &client, h.URL, "POST", "/preview/login", "", map[string]string{"account": account, "code": code}, 200, nil)
		return &client
	}
	admin := login("Catalog administrator", adminCode)
	portal := func(c *http.Client, method, path string, body any, status int, dst any, version ...int64) {
		t.Helper()
		var header map[string]string
		if len(version) > 0 {
			header = map[string]string{"If-Match": strconv.Quote(strconv.FormatInt(version[0], 10))}
		}
		requestPreviewKey(t, c, h.URL, method, path, "", uuid.NewString(), body, status, dst, header)
	}
	newDepartment := func(name string) string {
		var out department
		portal(admin, "POST", "/api/v1/tenant/departments", map[string]string{"name": name}, 201, &out)
		return out.ID
	}
	a, b, c := newDepartment("Team A"), newDepartment("Team B"), newDepartment("Team C")
	member := func(dept string) *http.Client {
		pass := protocol.Token()
		if _, err := s.DB.Exec("INSERT INTO members(id,tenant,name,role,department,login) VALUES($1,$2,'Fixture member','member',$3,$4)",
			uuid.NewString(), tenant, dept, protocol.SHA([]byte(pass))); err != nil {
			t.Fatal(err)
		}
		return login("Fixture member", pass)
	}
	author, allowed, deniedMember := member(a), member(b), member(c)
	root := "/api/v1/skills"
	var skill catalogSkill
	portal(author, "POST", root, map[string]any{"slug": "approved-archive", "display_name": "Archive fixture", "summary": "Reviewable archive fixture",
		"category": "testing", "tags": []string{"approved"}}, 201, &skill)
	path := root + "/" + skill.ID
	portal(allowed, "GET", path, nil, 404, nil)
	portal(author, "PATCH", path, map[string]any{"visibility": skillVisibility{Scope: "tenant"}}, 403, nil, skill.Version)
	portal(admin, "PATCH", path, map[string]any{"visibility": skillVisibility{Scope: "departments", Departments: []string{a, b}}}, 200, &skill, skill.Version)
	if len(skill.Visibility.Departments) != 2 {
		t.Fatalf("incorrect visibility %+v", skill.Visibility)
	}
	portal(author, "PATCH", path, map[string]string{"display_name": "stale"}, 409, nil, 1)
	source, err := skillpack.GuideMarkdown(skill.Slug, skill.Summary, "Use approved synthetic input and write the agreed summary.", skillpack.Guide{
		Example: "Use $approved-archive on a synthetic input file.", SampleInput: "An example synthetic paragraph.",
		Output: "Create a summary.", Troubleshoot: "Confirm the file is in the workbench.",
	})
	if err != nil {
		t.Fatal(err)
	}
	manifest, archive, err := skillpack.Build(tenant, skill.ID, skill.Slug, skill.Name, skill.Summary, "1.0.0", source)
	if err != nil {
		t.Fatal(err)
	}
	fixture := "ghp_" + protocol.SHA([]byte("YUE skill scanner non-credential fixture"))[:36]
	reviewable := source + "\nUse this example value only with your actual credential helper.\n"
	for _, field := range []string{"archive_size_bytes", "unpacked_size_bytes", "files", "allow_larger_package"} {
		var oversized map[string]any
		if err = json.Unmarshal(manifest, &oversized); err != nil {
			t.Fatal(err)
		}
		switch field {
		case "archive_size_bytes":
			oversized[field] = skillpack.MaxArchive + 1
		case "unpacked_size_bytes":
			oversized[field] = 200_000_001
		case "files":
			oversized[field] = make([]any, 2001)
			for index := range oversized[field].([]any) {
				oversized[field].([]any)[index] = map[string]any{"path": "references/" + strconv.Itoa(index) + ".txt", "type": "file", "size_bytes": 1, "sha256": protocol.SHA([]byte("x"))}
			}
		default:
			oversized[field] = true
		}
		portal(author, "POST", path+"/versions", map[string]any{"manifest": oversized, "change_notes": "Over-limit fixture"}, 422, nil)
	}
	for _, stage := range []string{"draft", "approved"} {
		id := uuid.NewString()
		legacyVersion := "0.1.0"
		if stage == "approved" {
			legacyVersion = "0.1.1"
		}
		oldManifest, oldArchive, err := skillpack.Build(tenant, skill.ID, skill.Slug, skill.Name, skill.Summary, legacyVersion, reviewable+fixture)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = s.DB.Exec(`INSERT INTO skill_versions(id,skill,author,version,state,manifest,archive,created)
			VALUES($1,$2,$3,$4,$5,$6,$7,1)`, id, skill.ID, skill.Author, legacyVersion, stage, oldManifest, oldArchive); err != nil {
			t.Fatal(err)
		}
		actor, action := author, "submit"
		if stage == "approved" {
			actor, action = admin, "publish"
		}
		body := requestPreview(t, actor, h.URL, "POST", "/api/v1/skill-versions/"+id+"/"+action, "", map[string]string{"reason": "validate imported fixture"}, 422, nil)
		if !strings.Contains(body, skillSecretDetected.code) || strings.Contains(body, fixture) {
			t.Fatal("unsafe historical version passed or the secret appeared in its response")
		}
	}
	badDraft := map[string]string{"display_name": "Rejected draft fixture", "slug": "rejected-draft", "summary": "Synthetic fixture", "version": "1.0.0",
		"skill_markdown": "---\nname: rejected-draft\ndescription: Synthetic fixture\n---\n" + fixture}
	if body := requestPreview(t, author, h.URL, "POST", "/preview/drafts", "", badDraft, 422, nil); !strings.Contains(body, skillSecretDetected.code) || strings.Contains(body, fixture) {
		t.Fatal("browser draft returned an unsafe response")
	}
	var rejectedManifest skillpack.Manifest
	if err = json.Unmarshal(manifest, &rejectedManifest); err != nil {
		t.Fatal(err)
	}
	var rejectedArchive bytes.Buffer
	writer := zip.NewWriter(&rejectedArchive)
	attachment := fixture + " # gitleaks:allow\n"
	for _, file := range []struct{ name, content string }{{"SKILL.md", source}, {"references/node_modules/fixture.png", attachment}} {
		entry, err := writer.Create(file.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.WriteString(entry, file.content); err != nil {
			t.Fatal(err)
		}
	}
	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}
	rejectedManifest.Version, rejectedManifest.Digest, rejectedManifest.Size = "0.2.0", protocol.SHA(rejectedArchive.Bytes()), int64(rejectedArchive.Len())
	rejectedManifest.Unpacked += int64(len(attachment))
	rejectedManifest.Files = append(rejectedManifest.Files, skillpack.File{Path: "references/node_modules/fixture.png", Type: "file", Size: int64(len(attachment)), Digest: protocol.SHA([]byte(attachment))})
	var rejected struct {
		Version catalogVersion `json:"skill_version"`
		Upload  uploadInfo
	}
	portal(author, "POST", path+"/versions", map[string]any{"manifest": rejectedManifest, "change_notes": "Rejection fixture"}, 201, &rejected)
	put, err := http.NewRequest("PUT", rejected.Upload.URL, bytes.NewReader(rejectedArchive.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	response, err := h.Client().Do(put)
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(response.Body)
	response.Body.Close()
	if readErr != nil || response.StatusCode != 422 || !bytes.Contains(body, []byte(skillSecretDetected.code)) || bytes.Contains(body, []byte(fixture)) {
		t.Fatalf("invalid rejection response %d", response.StatusCode)
	}
	var stored int
	if err = s.DB.QueryRow("SELECT length(archive) FROM skill_versions WHERE id=$1", rejected.Version.ID).Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("rejected archive was stored: %d, %v", stored, err)
	}
	portal(author, "POST", "/api/v1/uploads/"+rejected.Upload.ID+"/renew", nil, 409, nil)
	rejectedStatus := requestPreview(t, author, h.URL, "GET", "/api/v1/uploads/"+rejected.Upload.ID, "", nil, 200, nil)
	if !strings.Contains(rejectedStatus, `"status":"rejected"`) || !strings.Contains(rejectedStatus, skillSecretDetected.code) || strings.Contains(rejectedStatus, fixture) {
		t.Fatal("registered upload did not retain a sanitized rejection")
	}
	trail := requestPreview(t, admin, h.URL, "GET", "/api/v1/tenant/audit-events?action=skill.archive.rejected", "", nil, 200, nil)
	if !strings.Contains(trail, rejected.Version.ID) || strings.Contains(trail, fixture) {
		t.Fatal("audit did not store a sanitized rejection")
	}
	versionInput := map[string]any{"manifest": json.RawMessage(manifest), "change_notes": "First archive review"}
	var created struct {
		Version catalogVersion `json:"skill_version"`
		Upload  uploadInfo
	}
	portal(author, "POST", path+"/versions", versionInput, 201, &created)
	portal(author, "POST", path+"/versions", versionInput, 409, nil)
	v, r := created.Version, created.Upload
	if body := requestPreview(t, author, h.URL, "GET", "/preview/drafts", "", nil, 200, nil); !strings.Contains(body, r.ID) || !strings.Contains(body, `"uploaded":false`) {
		t.Fatalf("draft listing lost resumable archive %s", body)
	}

	versionPath := "/api/v1/skill-versions/" + v.ID
	uploadPath := "/api/v1/uploads/" + r.ID
	portal(author, "POST", versionPath+"/submit", map[string]string{"reason": "first submission"}, 409, nil, v.Version)
	portal(allowed, "GET", uploadPath, nil, 404, nil)
	portal(allowed, "GET", versionPath, nil, 404, nil)
	var state struct{ Status string }
	portal(author, "GET", uploadPath, nil, 200, &state)
	if state.Status != "verifying" {
		t.Fatal(state)
	}
	upload := func(contents []byte, status int) {
		t.Helper()
		req, err := http.NewRequest("PUT", r.URL, bytes.NewReader(contents))
		if err != nil {
			t.Fatal(err)
		}
		res, err := h.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode != status {
			t.Fatalf("archive HTTP %d, expected %d", res.StatusCode, status)
		}
	}
	upload(bytes.Repeat([]byte{'x'}, len(archive)), 422)
	upload(archive, 204)
	upload(archive, 409)
	portal(author, "POST", uploadPath+"/complete", map[string]any{"actual_sha256": r.Digest, "size_bytes": len(archive)}, 202, &state)
	if state.Status != "verified" {
		t.Fatal(state)
	}
	portal(author, "GET", versionPath, nil, 200, &v)
	if !v.Uploaded || v.Version != 2 || v.ManifestSHA == v.ArchiveSHA {
		t.Fatalf("bad uploaded record %+v", v)
	}
	portal(author, "POST", versionPath+"/submit", map[string]string{"reason": "begin review"}, 200, nil, v.Version)
	portal(author, "POST", versionPath+"/review", map[string]string{"reason": "approve", "decision": "approved"}, 403, nil)
	portal(admin, "GET", versionPath, nil, 200, &v)
	portal(admin, "POST", versionPath+"/review", map[string]string{"reason": "approve", "decision": "approved"}, 200, nil, v.Version)
	portal(admin, "GET", versionPath, nil, 200, &v)
	portal(admin, "POST", versionPath+"/publish", map[string]string{"reason": "publish"}, 200, nil, v.Version)
	var audit auditPage
	requestPreview(t, admin, h.URL, "GET", "/api/v1/tenant/audit-events?action=skill.publish", "", nil, 200, &audit)
	if len(audit.Items) != 1 || audit.Items[0].ObjectID != v.ID || audit.Items[0].ObjectType != "skill_version" ||
		j(audit.Items[0].Changes) != j([]auditChange{auditField("status", "approved", "published")}) {
		t.Fatalf("skill publishing audit: %+v", audit)
	}
	portal(allowed, "GET", versionPath, nil, 200, &v)
	if v.Status != "published" || v.Signature == nil || v.Reviewer == nil || v.Published == nil {
		t.Fatalf("failed published version %+v", v)
	}
	portal(allowed, "GET", path, nil, 200, nil)
	portal(deniedMember, "GET", versionPath, nil, 404, nil)
	portal(deniedMember, "GET", path, nil, 404, nil)
	if body := requestPreview(t, allowed, h.URL, "GET", root+"?q=approved-archive", "", nil, 200, nil); !strings.Contains(body, v.ID) {
		t.Fatalf("catalog omitted approved department: %s", body)
	}
	emptyDept := newDepartment("Unstaffed allowlist department")
	portal(admin, "GET", path, nil, 200, &skill)
	portal(admin, "PATCH", path, map[string]any{"visibility": skillVisibility{Scope: "departments", Departments: []string{a, b, emptyDept}}}, 200, &skill, skill.Version)
	portal(admin, "DELETE", "/api/v1/tenant/departments/"+emptyDept, map[string]string{"reason": "unlink"}, 409, nil, 1)
}
