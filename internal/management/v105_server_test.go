package management

import (
	"bytes"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/docs"
	"github.com/17-log/yue-workbench/protocol"
)

func TestV105BootstrapQuotaNeverFailsOpen(t *testing.T) {
	e := newCLIEnv(t)
	// A role change after authentication can cause readPeriodBudget to return sql.ErrNoRows.
	ac, err := e.s.authClientAPIKey(t.Context(), e.token)
	if err != nil {
		t.Fatal(err)
	}
	e.exec("UPDATE members SET role='finance' WHERE id=$1", e.user)
	missing := httptest.NewRecorder()
	if err := e.s.clientDirectBootstrap(missing, httptest.NewRequest("GET", clientBase+"bootstrap", nil), ac); err != nil ||
		strings.Contains(missing.Body.String(), `"quota":`) || !strings.Contains(missing.Body.String(), `"quota_error":"BUDGET_UNAVAILABLE"`) {
		t.Fatalf("missing budget row was not handled: %v", err)
	}
	e.exec("UPDATE members SET role='member' WHERE id=$1", e.user)
	limited := v104Key(e.a2Env, e.user, "profile:read")
	e.exec("ALTER TABLE member_caps RENAME TO unavailable_caps")
	var out map[string]any
	w := e.call("", "GET", clientBase+"bootstrap", nil, 200, &out, "Authorization", "Bearer "+e.token)
	if _, ok := out["quota"]; ok || out["quota_error"] != "BUDGET_UNAVAILABLE" || strings.Contains(w.Body.String(), `"unlimited":true`) {
		t.Fatal("budget read failure did not suppress quota")
	}
	// A profile-only request must not depend on any of these tables.
	e.exec("ALTER TABLE enterprise_connectors RENAME TO unavailable_connectors")
	e.exec("ALTER TABLE skills RENAME TO unavailable_skills")
	if got := v104Get(e.a2Env, limited.Token, "bootstrap"); got["quota_error"] != nil {
		t.Fatal("unrequested budget was read")
	}
	skills := v104Key(e.a2Env, e.user, "skills:read")
	v104JSON(e.a2Env, "", "GET", clientBase+"bootstrap", skills.Token, nil, 503, "SERVICE_UNAVAILABLE")
}

func TestV105ClientSkillsPagingCompleteAndSlugFilter(t *testing.T) {
	t.Setenv("YUE_SEED_SKILLS", "none")
	e := newCLIEnv(t)
	for i := 1; i <= 205; i++ {
		e.skill(fmt.Sprintf("skill-%03d", i), "目录", "", 206-i)
	}
	e.exec("INSERT INTO skill_pipeline_meta(skill_version,risk_level) SELECT id,'low' FROM skill_versions")
	page := func(query string, count int, complete bool, previous string) ([]any, string) {
		t.Helper()
		var out map[string]any
		w := e.call("", "GET", clientBase+"skills?"+query, nil, 200, &out, "Authorization", "Bearer "+e.token, "If-None-Match", previous)
		items, ok := out["skills"].([]any)
		if !ok || len(items) != count || out["complete"] != complete {
			t.Fatalf("%s: array=%v count=%d complete=%v", query, ok, len(items), out["complete"])
		}
		if next, found := out["next_offset"]; found == complete || !complete && next != float64(200) {
			t.Fatalf("%s: next_offset=%v", query, next)
		}
		tag := w.Header().Get("ETag")
		if tag == "" || tag == previous {
			t.Fatalf("incorrect ETag for %s: %s", query, tag)
		}
		return items, tag
	}
	first, tag := page("limit=200", 200, false, "")
	last, _ := page("offset=200", 5, true, tag)
	if first[199].(map[string]any)["slug"] != "skill-200" || last[0].(map[string]any)["slug"] != "skill-201" {
		t.Fatal("unexpected page boundary")
	}
	hit, _ := page("slug=skill-203", 1, true, "")
	if hit[0].(map[string]any)["slug"] != "skill-203" {
		t.Fatal("wrong exact slug")
	}
	page("slug=missing", 0, true, "")
	for _, bad := range []string{"Bad_Slug", strings.Repeat("a", 65)} {
		v104JSON(e.a2Env, "", "GET", clientBase+"skills?slug="+bad, e.token, nil, 400, "INVALID_REQUEST")
	}
	// The first 200 items stay identical when the last five are archived.
	e.exec("UPDATE skills SET archived=1 WHERE slug>'skill-200'")
	page("limit=200", 200, true, tag)
}

func TestV105ClientLoginAccountThrottle(t *testing.T) {
	e := newA2Env(t)
	for n := 1; n <= 16; n++ {
		body := `{"account":"LoginTest","password":"wrong"}`
		if n%2 == 0 {
			body = `{"code":"logintest:wrong"}`
		}
		r := httptest.NewRequest("POST", clientBase+"login", strings.NewReader(body))
		r.RemoteAddr = fmt.Sprintf("192.0.2.%d:1234", n)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		e.h.ServeHTTP(w, r)
		if n < 16 && w.Code != 401 || n == 16 && (w.Code != 429 || !strings.Contains(w.Body.String(), `"code":"RATE_LIMIT"`)) {
			t.Fatalf("attempt %d: %d %s", n, w.Code, w.Body)
		}
	}
	v104JSON(e, "", "POST", "/api/v1/session", "", map[string]string{"account": " LOGINTEST ", "password": "wrong"}, 429, "RATE_LIMIT")
	v104JSON(e, "", "POST", "/api/v1/session", "", map[string]string{"account": "other", "password": "wrong"}, 401, "INVALID_CREDENTIALS")
}

func TestV105ClientSetupPostBodyNoQueryToken(t *testing.T) {
	e := newA2Env(t)
	e.channel("work", "工作模型", "official", 1)
	e.call(e.admin, "POST", "/api/v1/tenant/connectors", connectorInput{Slug: "remote", Name: "Remote",
		EndpointURL: "https://mcp.example.com", Headers: map[string]string{"Authorization": "Bearer shared"}}, 201, nil)
	const path = "/api/v1/me/client-setup"
	mcp := v104JSON(e, e.admin, "GET", "/api/v1/me/mcp-config?token=yue_sk_x", "", nil, 200, "")
	if strings.Contains(j(mcp), "yue_sk_x") || !strings.Contains(j(mcp), "YOUR_YUE_API_KEY") {
		t.Fatal("MCP GET must use the placeholder")
	}
	for _, endpoint := range []string{path, "/api/v1/client-setup"} {
		get := v104JSON(e, e.admin, "GET", endpoint+"?token=yue_sk_x&model=work", "", nil, 200, "")
		shell := get["clients"].(map[string]any)["codex"].(map[string]any)["shell"].(string)
		if strings.Contains(j(get), "yue_sk_x") || !strings.Contains(shell, "<YOUR_YUE_API_KEY>") || get["recommended_model"] != "work" {
			t.Fatal("GET must ignore query tokens and keep model selection")
		}
	}
	input := map[string]string{"token": " yue_sk_body ", "model": "work"}
	post := v104JSON(e, e.admin, "POST", path+"?token=yue_sk_query", "", input, 200, "")
	if !strings.Contains(post["mcp_json"].(string), "Bearer yue_sk_body") || strings.Contains(j(post), "yue_sk_query") || post["recommended_model"] != "work" {
		t.Fatal("POST did not use the body")
	}
	e.call(e.admin, "POST", path, input, 403, nil)
	v104JSON(e, e.admin, "POST", path, "", input, 403, "FORBIDDEN", "Origin", "https://other.example")
	v104JSON(e, e.admin, "POST", path, "", map[string]string{"extra": "x"}, 400, "INVALID_REQUEST")
	for _, bad := range []string{"key", "yue_sk_x\ny", "yue_sk_x\ry", "yue_sk_\"", "yue_sk_'", "yue_sk_\\", "yue_sk_" + strings.Repeat("x", 194)} {
		if setupToken(bad) != "<YOUR_YUE_API_KEY>" {
			t.Fatal("unsafe setup token accepted")
		}
	}
}

func TestV105OpsCannotFlipProxyFailover(t *testing.T) {
	e := newA2Env(t)
	ops := e.member("运维", "ops", "")
	const path = "/api/v1/tenant/guardrails"
	on, off := map[string]bool{"allow_proxy_failover": true}, map[string]bool{"allow_proxy_failover": false}
	e.call(ops, "PUT", path, on, 403, nil)
	e.call(ops, "PUT", path, off, 200, nil)
	e.call(e.admin, "PUT", path, on, 200, nil)
	e.call(ops, "PUT", path, off, 403, nil)
	e.call(ops, "PUT", path, on, 200, nil)
	e.call(ops, "PUT", path, map[string]int{"rpm_limit": 30}, 200, nil)
	var saved tenantGuardrails
	e.call(ops, "GET", path, nil, 200, &saved)
	if !saved.AllowProxyFailover || saved.RPMLimit != 30 {
		t.Fatal(saved)
	}
}

func TestV105EmptyScopesRejected(t *testing.T) {
	e := newCLIEnv(t)
	secret := protocol.Token()
	e.exec("UPDATE members SET username='scopetest',password_hash=$1 WHERE id=$2", memberPasswordHash(e.user, secret), e.user)
	login := map[string]any{"username": "scopetest", "password": secret}
	device := map[string]any{"client_name": "YUE CLI", "os": "linux", "arch": "x64", "code_challenge": protocol.Challenge(protocol.Token()), "code_challenge_method": "S256"}
	for path, input := range map[string]map[string]any{clientBase + "login": login, cliLoginPath: device} {
		input["scopes"] = []string{}
		out := v104JSON(e.a2Env, "", "POST", path, "", input, 400, "INVALID_SCOPE")
		if j(out["details"]) != `{"unknown":[]}` {
			t.Fatal(out["details"])
		}
		delete(input, "scopes")
	}
	direct := v104JSON(e.a2Env, "", "POST", clientBase+"login", "", login, 200, "")
	a := beginV104Login(e.a2Env)
	a.confirm(e.user, a.code, "approve", 200, "")
	for _, out := range []map[string]any{direct, a.poll(200, "")} {
		if out["scope_mode"] != "full" || j(out["scopes"]) != memberScopesJSON {
			t.Fatal("omitting scopes must keep full access")
		}
	}
}

func TestV105CLIReleaseHashCache(t *testing.T) {
	e := newCLIEnv(t)
	data, m := setupV104Release(e)
	before := cliHashComputations.Load()
	e.call("", "GET", linuxDownload, nil, 200, nil, "Authorization", "Bearer "+e.token)
	e.call("", "GET", "/downloads/cli/yue-linux-x64", nil, 200, nil)
	if n := cliHashComputations.Load() - before; n != 1 {
		t.Fatalf("two downloads computed %d hashes", n)
	}
	dir, name := e.s.Config.CLIReleaseDir, m.Assets[0].File
	data[0] ^= 1
	writeV104File(t, dir, name, data)
	stamp := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(dir, name), stamp, stamp); err != nil {
		t.Fatal(err)
	}
	v104JSON(e.a2Env, "", "GET", linuxDownload, e.token, nil, 409, "CLI_RELEASE_MISMATCH")
	v104JSON(e.a2Env, "", "GET", "/downloads/cli/yue-linux-x64", "", nil, 409, "CLI_RELEASE_MISMATCH")
	if n := cliHashComputations.Load() - before; n != 2 {
		t.Fatalf("mtime change should cause a single recomputation, got %d hashes", n)
	}
}

func TestV105PublicCLIInstallAndDownloads(t *testing.T) {
	e := newCLIEnv(t)
	const base = "/downloads/cli/"
	const sums = base + "SHA256SUMS.txt"
	const linux = base + "yue-linux-x64"
	const install = "/cli-install.md"
	const guide = "/cli-guide.md"
	get := func(path string, status int) *httptest.ResponseRecorder {
		t.Helper()
		w := e.call("", "GET", path, nil, status, nil)
		if status == 200 && strings.HasSuffix(path, ".md") && (w.Header().Get("Content-Type") != "text/markdown; charset=utf-8" ||
			w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("X-Content-Type-Options") != "nosniff") {
			t.Fatal(w.Header())
		}
		return w
	}
	if body := get(install, 200).Body.String(); !strings.Contains(body, "| — | 管理员尚未发布 CLI 安装包 | — |") || !strings.Contains(body, "未发布") {
		t.Fatal("missing unpublished state")
	}
	get(sums, 404)
	get(linux, 404)
	if !bytes.Equal(get(guide, 200).Body.Bytes(), docs.CLIGuide) {
		t.Fatal("guide differs from embedded bytes")
	}
	data, m := setupV104Release(e)
	dir := e.s.Config.CLIReleaseDir
	sum := protocol.SHA(data)
	if err := os.Rename(filepath.Join(dir, m.Assets[0].File), filepath.Join(dir, "custom-x64")); err != nil {
		t.Fatal(err)
	}
	get(linux, 404)
	m.Assets[0].File = "custom-x64"
	arm := []byte("linux-arm64")
	m.Assets = append(m.Assets, cliReleaseAsset{OS: "linux", Arch: "arm64", File: "custom-arm", Size: int64(len(arm)), SHA256: protocol.SHA(arm)})
	writeV104File(t, dir, "custom-arm", arm)
	writeV104File(t, dir, "cli-release.json", []byte(j(m)))
	e.s.Config.SelfHosted, e.s.Config.Demo = false, false
	e.s.Config.BrandName = "公司\r\n工作台"
	e.h = e.s.Handler()
	for _, portal := range []string{"http://work.example", "https://work.example"} {
		e.s.Config.PublicURL = portal + "///"
		body := get(install, 200).Body.String()
		rows := "| Linux x64 | `yue-linux-x64` | `" + sum + "` |\n| Linux arm64 | `yue-linux-arm64` | `" + protocol.SHA(arm) + "` |"
		if !strings.Contains(body, rows) || !strings.Contains(body, portal+sums) || !strings.Contains(body, "公司工作台") ||
			!strings.Contains(body, m.Version) || strings.Contains(body, "{{") || strings.Count(body, "\n") > 90 ||
			strings.Contains(body, "--allow-http") != strings.HasPrefix(portal, "http://") {
			t.Fatalf("incorrect install instructions for %s", portal)
		}
	}
	w := get(linux, 200)
	if !bytes.Equal(w.Body.Bytes(), data) || w.Header().Get("X-YUE-CLI-SHA256") != sum ||
		w.Header().Get("Content-Disposition") != "attachment; filename=yue-linux-x64" {
		t.Fatal(w.Header())
	}
	w = get(sums, 200)
	if w.Header().Get("Content-Type") != "text/plain; charset=utf-8" || w.Body.String() != protocol.SHA(arm)+"  yue-linux-arm64\n"+sum+"  yue-linux-x64\n" {
		t.Fatal(w.Header(), w.Body)
	}
	for _, name := range []string{"../x", "%2e%2e%2fx", "yue-linux-x64.sig", "YUE-Workbench-Windows-x64-Setup.exe", "custom-x64", "yue-macos-x64"} {
		get(base+name, 404)
	}
	e.s.Config.Mode = "gateway"
	e.h = e.s.Handler()
	for _, path := range []string{install, guide, sums, linux} {
		get(path, 404)
	}
}

func TestV105SkillsSearchNaturalQuery(t *testing.T) {
	t.Setenv("YUE_SEED_SKILLS", "none")
	e := newCLIEnv(t)
	e.skill("followup", "客户跟进", "", 3)
	e.skill("morning", "客户晨会纪要", "", 1)
	e.skill("meetings", "晨会记录", "", 2)
	e.exec(`INSERT INTO skill_pipeline_meta(skill_version,required_connectors_json) VALUES('v-morning','["crm"]')`)
	search := func(query, match string, total int, first string) {
		t.Helper()
		var got struct {
			Match string
			Total int
			Items []clientSkillHit
		}
		e.get("skills/search?q="+url.QueryEscape(query), 200, &got)
		if got.Match != match || got.Total != total || len(got.Items) != total || got.Items[0].Slug != first {
			t.Fatalf("%q: %+v", query, got)
		}
		if first == "morning" && j(got.Items[0].RequiredConnectors) != `["crm"]` {
			t.Fatal("missing connector metadata")
		}
	}
	search("客户晨会 SOP", "any", 1, "morning")
	search("客户 晨会 SOP", "any", 3, "morning")
	search("客户 晨会", "all", 1, "morning")
	search("", "all", 3, "followup")
	e.search("q="+url.QueryEscape("客户晨会 SOP")+"&category=missing", 0)
}
