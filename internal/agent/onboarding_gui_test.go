package agent

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	syncatomic "sync/atomic"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

func TestOnboardingImportAndLocalGUIGuards(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))

	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rootB64 := base64.StdEncoding.EncodeToString(pub)
	profile := protocol.OnboardingProfile{
		Schema:      protocol.OnboardingSchema,
		PortalURL:   "https://ai.example.test",
		GatewayURL:  "https://ai.example.test/gateway/v1",
		TenantName:  "示例企业",
		TrustRoot:   rootB64,
		GeneratedAt: protocol.Now(),
	}
	token, err := profile.EncodeToken()
	if err != nil {
		t.Fatal(err)
	}

	a, err := Open(t.TempDir(), &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	// Reject plain HTTP without AllowHTTP flag.
	bad := `{"schema":"yue.onboarding.v1","portal_url":"http://10.0.0.5:8780","generated_at":"2026-12-01T00:00:00Z"}`
	if _, err := a.ImportOnboarding([]byte(bad)); err == nil {
		t.Fatal("expected HTTP onboarding without allow_http to be rejected")
	}

	// Import valid yue1: token via LocalGUI handler with strict token/origin checks.
	g := &LocalGUI{agent: a, token: "local-secret-token", origin: "http://127.0.0.1:19999"}
	handler := g.Handler()

	// 1. Missing local token -> 401
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/state", nil)
	handler.ServeHTTP(rec, req)
	if rec.Code != 401 {
		t.Fatalf("expected 401 without local token, got %d", rec.Code)
	}

	// 2. Cross-origin request even with token -> 403
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/state", nil)
	req.Header.Set("X-YUE-GUI-Token", "local-secret-token")
	req.Header.Set("Origin", "https://evil.example")
	handler.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("expected 403 for cross-origin request, got %d", rec.Code)
	}

	// 3. Valid POST /api/direct/import-onboard with yue1: token -> 200 and pins profile
	body, _ := json.Marshal(map[string]string{"content": token})
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/api/direct/import-onboard", bytes.NewReader(body))
	req.Header.Set("X-YUE-GUI-Token", "local-secret-token")
	req.Header.Set("Origin", "http://127.0.0.1:19999")
	handler.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected 200 on valid import, got %d: %s", rec.Code, rec.Body.String())
	}
	if a.State.TrustRoot != rootB64 || a.State.ImportedProfile == nil || a.State.ImportedProfile.TenantName != "示例企业" {
		t.Fatalf("unexpected imported state: %+v", a.State)
	}

	// 4. GET /api/state returns discovered profile for auto-fill.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/state", nil)
	req.Header.Set("X-YUE-GUI-Token", "local-secret-token")
	handler.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected 200 on /api/state, got %d", rec.Code)
	}
	var stateResp struct {
		LoggedIn   bool           `json:"logged_in"`
		Discovered map[string]any `json:"discovered"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &stateResp); err != nil {
		t.Fatal(err)
	}
	if stateResp.LoggedIn || stateResp.Discovered["portal_url"] != "https://ai.example.test" {
		t.Fatalf("unexpected state response: %+v", stateResp)
	}

	// 5. Modular assets /, /gui.css, /gui.js, /mark.svg serve with strict CSP & zero inline handlers/styles.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	jsRec := httptest.NewRecorder()
	handler.ServeHTTP(jsRec, httptest.NewRequest("GET", "/gui.js", nil))
	if rec.Code != 200 || jsRec.Code != 200 ||
		!bytes.Contains(rec.Body.Bytes(), []byte("YUE 本地助手")) ||
		!bytes.Contains(rec.Body.Bytes(), []byte(`/gui.css`)) ||
		!bytes.Contains(rec.Body.Bytes(), []byte(`/gui.js`)) ||
		!bytes.Contains(rec.Body.Bytes(), []byte(`/mark.svg`)) ||
		!bytes.Contains(jsRec.Body.Bytes(), []byte("已自动识别企业配置")) ||
		!bytes.Contains(jsRec.Body.Bytes(), []byte(`id="allowHttp"`)) ||
		!bytes.Contains(jsRec.Body.Bytes(), []byte("xattr -cr")) {
		t.Fatalf("expected modular CC-Switch embedded assets on / and /gui.js, got html=%d js=%d", rec.Code, jsRec.Code)
	}
}

func TestLocalGUIStrictCSPAndZeroInlineAssets(t *testing.T) {
	a, err := Open(t.TempDir(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	g := &LocalGUI{agent: a, token: "csp-check-token", origin: "http://127.0.0.1:21111"}
	h := g.Handler()

	expectedCSP := "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:"
	routes := map[string]string{
		"/":         "text/html",
		"/gui.css":  "text/css",
		"/gui.js":   "application/javascript",
		"/mark.svg": "image/svg+xml",
	}

	bodies := map[string]string{}
	for route, wantCT := range routes {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, route, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s returned %d, want 200", route, rec.Code)
		}
		if rec.Body.Len() == 0 {
			t.Fatalf("GET %s returned empty body", route)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, wantCT) {
			t.Fatalf("GET %s Content-Type = %q, want substring %q", route, ct, wantCT)
		}
		if csp := rec.Header().Get("Content-Security-Policy"); csp != expectedCSP {
			t.Fatalf("GET %s Content-Security-Policy = %q, want %q", route, csp, expectedCSP)
		}
		if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("GET %s missing nosniff header", route)
		}
		if rec.Header().Get("X-Frame-Options") != "DENY" {
			t.Fatalf("GET %s missing X-Frame-Options DENY", route)
		}
		bodies[route] = rec.Body.String()
	}

	html := bodies["/"]
	js := bodies["/gui.js"]
	css := bodies["/gui.css"]

	// index.html must not contain inline <style> or inline <script> blocks or external URLs.
	if strings.Contains(strings.ToLower(html), "<style") {
		t.Fatal("gui_assets/index.html must not contain inline <style> tags")
	}
	if regexp.MustCompile(`(?is)<script(?:\s+[^>]*)?>\s*[^<\s]`).MatchString(html) {
		t.Fatal("gui_assets/index.html must not contain inline <script> code")
	}
	if strings.Contains(html, "http://") || strings.Contains(html, "https://") {
		t.Fatal("gui_assets/index.html must not reference external CDN URLs")
	}

	// Zero inline event handlers and zero inline style= attributes across index.html AND gui.js!
	inlineHandlerRe := regexp.MustCompile(`(?i)\bon(click|change|submit|input|keydown|keyup|load|error|focus|blur|dragover|dragleave|drop)\s*=`)
	inlineStyleRe := regexp.MustCompile(`(?i)\bstyle\s*=\s*["']`)
	for name, src := range map[string]string{"index.html": html, "gui.js": js} {
		if loc := inlineHandlerRe.FindString(src); loc != "" {
			t.Fatalf("%s contains CSP-forbidden inline event handler: %q", name, loc)
		}
		if loc := inlineStyleRe.FindString(src); loc != "" {
			t.Fatalf("%s contains CSP-forbidden inline style attribute: %q", name, loc)
		}
	}

	// Zero window.confirm() / native confirm() calls in gui.js (must use .modal confirmation).
	if regexp.MustCompile(`\b(?:window\.)?confirm\s*\(`).MatchString(js) {
		t.Fatal("gui.js must not call native window.confirm(); use .modal confirmation dialog")
	}

	// Zero internal/legacy leaked strings.
	legacyInternalID := "l" + "xm"
	if regexp.MustCompile(`\b` + legacyInternalID + `\b`).MatchString(html + "\n" + js) {
		t.Fatal("desktop GUI assets must not contain internal legacy account placeholder")
	}

	if strings.Contains(js, "企业技能商店") || strings.Contains(js, "团队中心") {
		t.Error("old skill labels")
	}
	if !regexp.MustCompile(`(?s)\.toast\s*\{[^}]*top: 68px;[^}]*right: 20px;[^}]*bottom: auto;`).MatchString(css) {
		t.Error("toast is not top right")
	}
	// Verify Dark Slate + Light Pine/Ivory theme tokens in gui.css.
	for _, token := range []string{`[data-theme="dark"]`, "--pine:", "--gold:", ".readiness-strip", ".install-ready-box", ".progress-fill"} {
		if !strings.Contains(css, token) {
			t.Fatalf("gui.css missing required theme/layout token %q", token)
		}
	}

	// Verify 3-Tab Skill Center, readiness strip, and provenance anchors in gui.js.
	for _, anchor := range []string{
		"浏览技能", "上传我的技能", "我的下载", "技能中心", "<1ms", "申请提额", "浏览器登录并配对", "开发者详情", "如 Codex 正在运行，新开会话即可使用",
		"一键复制登录命令", "刷新授权状态", "Request Budget", "Sign In via Browser (OIDC/SSO)", "If Codex is running, open a new session to use this skill",
		"/#keys?action=request-budget", "gemini_cli", "params.get(\"tab\")", "renderInstallGuide", "skillBadge",
		"/api/skills/local", "/api/skills/push", "/api/connectors/status",
		"模型入口", "模型渠道", "办公工具", "已装技能",
		"存在本地同名冲突", "source_label", "授权资料已接通", "yue1:",
	} {
		if !strings.Contains(js, anchor) {
			t.Fatalf("gui.js missing required Wave 2B feature anchor %q", anchor)
		}
	}
}

func TestLocalGUISkillsLocalPushAndConnectorStatus(t *testing.T) {
	ctx := context.Background()
	const apiKey = "yue_sk_gui_wave2b_9876"

	var pushedMultipart bool
	var putConnectorCalled bool
	var pushShouldFail422 syncatomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+apiKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v1/client/bootstrap":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tenant":        map[string]any{"id": "t1", "name": "Demo Team"},
				"user":          map[string]any{"id": "u1", "username": "zhou", "display_name": "小周", "role": "member"},
				"key":           map[string]any{"id": "k1", "prefix": "yue_sk_...9876"},
				"portal_url":    "http://" + r.Host,
				"gateway_url":   "http://" + r.Host + "/gateway/v1",
				"default_model": "deepseek-chat",
				"models": []map[string]any{
					{"id": "deepseek-chat", "display_name": "DeepSeek V3", "healthy": true, "provider_type": "deepseek", "source_kind": "official", "source_label": "DeepSeek · 官方渠道"},
				},
				"mcp_connectors": []map[string]any{
					{
						"id":        "conn-dws",
						"slug":      "dingtalk-cli",
						"name":      "钉钉办公 CLI (dws)",
						"kind":      "cli_tool",
						"preset":    "dingtalk_cli",
						"auth_mode": "per_user",
						"transport": "stdio",
						"command":   "dws",
						"enabled":   true,
					},
				},
			})
		case "/api/v1/client/skills":
			_ = json.NewEncoder(w).Encode(map[string]any{"skills": []any{}})
		case "/api/v1/client/skills/push":
			pushedMultipart = strings.Contains(r.Header.Get("Content-Type"), "multipart/form-data")
			if pushShouldFail422.Load() {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code":    "SKILL_SECRET_DETECTED",
					"message": "检测到疑似密钥或令牌，请脱敏后再上传",
					"details": map[string]any{
						"findings": []map[string]any{
							{"file": "scripts/run.sh", "line": 7, "rule_id": "generic-api-key"},
							{"file": "SKILL.md", "line": 14, "rule_id": "openai-api-key"},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"skill_id":         "sk-morning",
				"version_id":       "ver-morning-1",
				"skill_version_id": "ver-morning-1",
				"slug":             "ke-hu-chen-hui",
				"name":             "客户晨会",
				"display_name":     "客户晨会",
				"summary":          "每日早会前整理重点客户",
				"version":          "1.0.0",
				"state":            "published",
				"has_openai_yaml":  true,
				"files":            []string{"SKILL.md", "agents/openai.yaml"},
			})
		case "/api/v1/client/connector-status":
			if r.Method == http.MethodGet {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]any{
						{
							"connector_id": "conn-dws",
							"slug":         "dingtalk-cli",
							"name":         "钉钉办公 CLI (dws)",
							"kind":         "cli_tool",
							"preset":       "dingtalk_cli",
							"auth_mode":    "per_user",
							"transport":    "stdio",
							"command":      "dws",
							"status":       "unknown",
							"detail":       "",
						},
					},
				})
				return
			}
			if r.Method == http.MethodPut {
				putConnectorCalled = true
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]any{
						{
							"connector_id": "conn-dws",
							"slug":         "dingtalk-cli",
							"status":       "ready",
							"updated_at":   protocol.Now(),
						},
					},
				})
				return
			}
			w.WriteHeader(http.StatusMethodNotAllowed)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	a, home := newDirectTestAgent(t)
	if _, err := a.DirectConnectWithKey(ctx, srv.URL, false, apiKey); err != nil {
		t.Fatal(err)
	}

	// Create a local Chinese-named skill under ~/.codex/skills/客户晨会
	cnSkillDir := filepath.Join(home, ".codex", "skills", "客户晨会")
	if err := os.MkdirAll(cnSkillDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cnSkillDir, "SKILL.md"), []byte("---\nname: 客户晨会\ndescription: 整理今日重点客户跟进清单\n---\n\n# 客户晨会\n\n步骤一：拉取跟进记录\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Installed executable and a profile alone do not establish authorization.
	localBin := filepath.Join(home, ".local", "bin")
	writeOfficeFixture(t, localBin, "dws")
	t.Setenv("PATH", localBin)
	if err := os.MkdirAll(filepath.Join(home, ".dws"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".dws", "profile.json"), []byte(`{"ok":true}`), 0o600); err != nil {
		t.Fatal(err)
	}

	checks := 0
	a.office.read = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		checks++
		return mockOfficeResponse(t, name, args, true)
	}
	g := &LocalGUI{agent: a, token: "gui-wave2b-tok", origin: "http://127.0.0.1:29901"}
	h := g.Handler()

	doReq := func(method, path string, body any) *httptest.ResponseRecorder {
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, path, rdr)
		req.Header.Set("X-YUE-GUI-Token", "gui-wave2b-tok")
		req.Header.Set("Origin", "http://127.0.0.1:29901")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. GET /api/skills/local discovers Chinese folder in ~/.codex/skills
	locRec := doReq(http.MethodGet, "/api/skills/local", nil)
	if locRec.Code != http.StatusOK {
		t.Fatalf("GET /api/skills/local failed: %d %s", locRec.Code, locRec.Body.String())
	}
	var locOut struct {
		OK    bool                   `json:"ok"`
		Items []LocalDiscoveredSkill `json:"items"`
	}
	if err := json.Unmarshal(locRec.Body.Bytes(), &locOut); err != nil {
		t.Fatal(err)
	}
	if len(locOut.Items) != 1 || locOut.Items[0].FolderName != "客户晨会" || locOut.Items[0].Source != "codex" {
		t.Fatalf("unexpected local skills result: %+v", locOut.Items)
	}

	// 2. POST /api/skills/push succeeds and returns published metadata + has_openai_yaml
	pushRec := doReq(http.MethodPost, "/api/skills/push", map[string]any{
		"path":         cnSkillDir,
		"display_name": "客户晨会",
		"summary":      "每日早会前整理重点客户",
		"scenario":     "早会前 9 点",
		"connectors":   []string{"dingtalk-cli"},
	})
	if pushRec.Code != http.StatusOK || !pushedMultipart {
		t.Fatalf("POST /api/skills/push failed: %d multipart=%v body=%s", pushRec.Code, pushedMultipart, pushRec.Body.String())
	}
	var pushOut struct {
		OK            bool   `json:"ok"`
		SkillID       string `json:"skill_id"`
		VersionID     string `json:"version_id"`
		Slug          string `json:"slug"`
		DisplayName   string `json:"display_name"`
		State         string `json:"state"`
		HasOpenAIYAML bool   `json:"has_openai_yaml"`
	}
	if err := json.Unmarshal(pushRec.Body.Bytes(), &pushOut); err != nil {
		t.Fatal(err)
	}
	if !pushOut.OK || pushOut.Slug != "ke-hu-chen-hui" || pushOut.DisplayName != "客户晨会" || pushOut.State != "published" || !pushOut.HasOpenAIYAML {
		t.Fatalf("unexpected push response: %+v", pushOut)
	}

	// 3. POST /api/skills/push returns HTTP 422 with structured redacted Gitleaks findings
	pushShouldFail422.Store(true)
	failRec := doReq(http.MethodPost, "/api/skills/push", map[string]any{"path": cnSkillDir})
	if failRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on secret finding, got %d: %s", failRec.Code, failRec.Body.String())
	}
	var failOut struct {
		OK       bool                  `json:"ok"`
		Code     string                `json:"code"`
		Findings []RedactedPushFinding `json:"findings"`
	}
	if err := json.Unmarshal(failRec.Body.Bytes(), &failOut); err != nil {
		t.Fatal(err)
	}
	if failOut.OK || failOut.Code != "SKILL_SECRET_DETECTED" || len(failOut.Findings) != 2 ||
		failOut.Findings[0].File != "scripts/run.sh" || failOut.Findings[0].Line != 7 || failOut.Findings[0].RuleID != "generic-api-key" {
		t.Fatalf("unexpected structured 422 findings: %+v (raw=%s)", failOut, failRec.Body.String())
	}

	// 4. GET /api/connectors/status passively detects dws without running it.
	connGet := doReq(http.MethodGet, "/api/connectors/status", nil)
	if connGet.Code != http.StatusOK {
		t.Fatalf("GET /api/connectors/status failed: %d %s", connGet.Code, connGet.Body.String())
	}
	var connOut struct {
		OK         bool                   `json:"ok"`
		ReadyCount int                    `json:"ready_count"`
		Items      []LocalConnectorStatus `json:"items"`
	}
	if err := json.Unmarshal(connGet.Body.Bytes(), &connOut); err != nil {
		t.Fatal(err)
	}
	foundDWS := false
	for _, it := range connOut.Items {
		if it.Slug == "dingtalk-cli" {
			foundDWS = true
			if !it.Installed || it.Status != "unknown" || it.AuthReady || it.AuthState != "unverified" {
				t.Fatalf("expected dingtalk-cli installed but unverified, got %+v", it)
			}
		}
	}
	if !foundDWS || connOut.ReadyCount != 0 || len(connOut.Items) != 3 || connOut.Items[0].InstallHint == "" || connOut.Items[0].AuthCommand != "dws auth login" {
		t.Fatalf("expected unverified dingtalk-cli in connector status: %+v", connOut)
	}

	// 5. Only an explicit verification can report a signed-in account.
	if checks != 0 {
		t.Fatal("passive GUI status executed a CLI")
	}
	// The GUI must not sync an unrelated executable's identity. Keep an
	// extensionless fallback for discovery even on Windows.
	writeTestFile(t, filepath.Join(localBin, "dws"), []byte("placeholder"))
	t.Setenv("PATH", t.TempDir())
	mismatch := doReq(http.MethodPost, "/api/connectors/status", map[string]any{"verify": true})
	if mismatch.Code != http.StatusOK || checks != 0 || !strings.Contains(mismatch.Body.String(), `"auth_state":"command_mismatch"`) {
		t.Fatalf("expected off-PATH command to be skipped: %s", mismatch.Body)
	}
	t.Setenv("PATH", localBin)
	putConnectorCalled = false
	connPost := doReq(http.MethodPost, "/api/connectors/status", map[string]any{"verify": true})
	if err := json.Unmarshal(connPost.Body.Bytes(), &connOut); err != nil {
		t.Fatal(err)
	}
	if checks == 0 || connOut.ReadyCount < 1 || !connOut.Items[0].AuthReady || strings.Contains(connPost.Body.String(), "private-") {
		t.Fatalf("expected confirmed and sanitized office status: %s", connPost.Body)
	}
	if connPost.Code != http.StatusOK || !putConnectorCalled || !strings.Contains(connPost.Body.String(), `"synced":true`) {
		t.Fatalf("POST /api/connectors/status failed: %d put=%v body=%s", connPost.Code, putConnectorCalled, connPost.Body.String())
	}
}

func TestGUIDirectLoginEnforcesAllowHTTPOverNonLoopback(t *testing.T) {
	if localEnvironment().Result != "candidate" {
		t.Skip("needs a compatible user session")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))

	const remotePortal = "http://198.51.100.10:8780"
	const apiKey = "yue_sk_http_gui_demo"

	var loginCalls syncatomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/client/login":
			loginCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"api_key":     apiKey,
				"key_id":      "k-demo",
				"key_prefix":  "yue_sk_...demo",
				"user":        map[string]any{"id": "u1", "username": "alice", "display_name": "Alice Chen"},
				"tenant":      map[string]any{"id": "t1", "name": "公网IP自部署企业"},
				"portal_url":  remotePortal,
				"gateway_url": remotePortal + "/gateway/v1",
			})
		case "/api/v1/client/bootstrap":
			if r.Header.Get("Authorization") != "Bearer "+apiKey {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tenant":        map[string]any{"id": "t1", "name": "公网IP自部署企业"},
				"user":          map[string]any{"id": "u1", "username": "alice", "display_name": "Alice Chen"},
				"key":           map[string]any{"id": "k-demo", "prefix": "yue_sk_...demo"},
				"portal_url":    remotePortal,
				"gateway_url":   remotePortal + "/gateway/v1",
				"quota":         map[string]any{"unlimited": true},
				"default_model": "demo-work",
				"models":        []map[string]any{{"id": "demo-work", "healthy": true}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	t.Cleanup(tr.CloseIdleConnections)

	a, err := Open(t.TempDir(), &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	a.Client = &http.Client{
		Timeout:   10 * time.Second,
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	g := &LocalGUI{agent: a, token: "tok-http-direct", origin: "http://127.0.0.1:28891"}
	h := g.Handler()

	// Case 1: Non-loopback HTTP login without allow_http MUST fail with SERVER_TLS_REQUIRED and zero network calls.
	strictBody, _ := json.Marshal(map[string]any{
		"portal_url": remotePortal,
		"account":    "alice",
		"password":   "secret",
		"allow_http": false,
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/direct/login", bytes.NewReader(strictBody))
	req.Header.Set("X-YUE-GUI-Token", "tok-http-direct")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "SERVER_TLS_REQUIRED") {
		t.Fatalf("expected 400 SERVER_TLS_REQUIRED without allow_http, got %d: %s", rec.Code, rec.Body.String())
	}
	if loginCalls.Load() != 0 {
		t.Fatalf("expected zero network calls when allow_http=false, got %d", loginCalls.Load())
	}

	// Case 2: Non-loopback HTTP login WITH allow_http=true succeeds cleanly!
	allowBody, _ := json.Marshal(map[string]any{
		"portal_url": remotePortal,
		"account":    "alice",
		"password":   "secret",
		"allow_http": true,
	})
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest("POST", "/api/direct/login", bytes.NewReader(allowBody))
	req2.Header.Set("X-YUE-GUI-Token", "tok-http-direct")
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), `"logged_in":true`) {
		t.Fatalf("expected 200 logged_in=true with allow_http=true, got %d: %s", rec2.Code, rec2.Body.String())
	}
	if loginCalls.Load() != 1 {
		t.Fatalf("expected 1 login call, got %d", loginCalls.Load())
	}
}
