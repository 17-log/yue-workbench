package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	syncatomic "sync/atomic"
	"testing"

	"github.com/17-log/yue-workbench/internal/management"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
	"github.com/pelletier/go-toml/v2"
)

type waveAE2EEnv struct {
	srv        *management.Server
	httpSrv    *httptest.Server
	admin      *http.Client
	adminCSRF  string
	tamperFlag syncatomic.Bool
}

func newWaveAE2EEnv(t *testing.T) *waveAE2EEnv {
	t.Helper()
	env := &waveAE2EEnv{}
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if env.tamperFlag.Load() && strings.HasPrefix(r.URL.Path, "/api/v1/client/skills/") && strings.HasSuffix(r.URL.Path, "/bundle.zip") {
			rec := httptest.NewRecorder()
			env.srv.Handler().ServeHTTP(rec, r)
			for k, vals := range rec.Header() {
				for _, v := range vals {
					w.Header().Add(k, v)
				}
			}
			tampered := append(slices.Clone(rec.Body.Bytes()), []byte("tampered-byte")...)
			// Forge SHA-256 header too so only real Ed25519 verification catches the tampering.
			w.Header().Set("X-YUE-Skill-SHA256", protocol.SHA(tampered))
			w.WriteHeader(rec.Code)
			_, _ = w.Write(tampered)
			return
		}
		env.srv.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(h.Close)
	env.httpSrv = h

	srv, err := management.Open(management.Config{
		PublicURL:    h.URL,
		GatewayURL:   h.URL,
		DataDir:      filepath.Join(t.TempDir(), "data"),
		Mode:         "all",
		SelfHosted:   true,
		SeedSkills:   "none",
		AllowLANHTTP: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	env.srv = srv

	adminCode := protocol.Token()
	if err := srv.Bootstrap("WaveA 联合验收企业", "平台管理员", adminCode, 100_000_000); err != nil {
		t.Fatal(err)
	}
	env.admin, env.adminCSRF = env.loginPortal(t, "admin", adminCode)
	return env
}

func (e *waveAE2EEnv) loginPortal(t *testing.T, account, code string) (*http.Client, string) {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar}
	payload := map[string]string{"account": account, "code": code}
	e.portalCall(t, client, "", http.MethodPost, "/preview/login", payload, http.StatusOK, nil)
	var out struct {
		CSRF string `json:"csrf_token"`
	}
	e.portalCall(t, client, "", http.MethodGet, "/api/v1/me", nil, http.StatusOK, &out)
	if out.CSRF == "" {
		t.Fatal("empty csrf token from /api/v1/me")
	}
	return client, out.CSRF
}

func (e *waveAE2EEnv) portalCall(t *testing.T, client *http.Client, csrf, method, relPath string, body any, wantStatus int, out any) string {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, e.httpSrv.URL+relPath, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if method != http.MethodGet && method != http.MethodHead {
		req.Header.Set("Origin", e.httpSrv.URL)
		req.Header.Set("Idempotency-Key", uuid.NewString())
		if csrf != "" {
			req.Header.Set("X-YUE-CSRF", csrf)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s failed: %v", method, relPath, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != wantStatus {
		t.Fatalf("%s %s status=%d want=%d body=%s", method, relPath, resp.StatusCode, wantStatus, string(raw))
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatalf("%s %s decode failed: %v body=%s", method, relPath, err, string(raw))
		}
	}
	return string(raw)
}

func (e *waveAE2EEnv) createDept(t *testing.T, name string) string {
	t.Helper()
	var dept struct {
		ID string `json:"id"`
	}
	e.portalCall(t, e.admin, e.adminCSRF, http.MethodPost, "/api/v1/tenant/departments", map[string]any{
		"name":                name,
		"default_limit_micro": 50_000_000,
	}, http.StatusCreated, &dept)
	return dept.ID
}

func (e *waveAE2EEnv) createMember(t *testing.T, name, username, role, deptID, password string) (memberID string, client *http.Client, csrf string) {
	t.Helper()
	var inv struct {
		ID string `json:"id"`
	}
	e.portalCall(t, e.admin, e.adminCSRF, http.MethodPost, "/api/v1/tenant/members/invitations", map[string]any{
		"display_name":  name,
		"email":         username + "@example.com",
		"username":      username,
		"roles":         []string{role},
		"department_id": deptID,
	}, http.StatusCreated, &inv)

	var link struct {
		URL string `json:"invitation_url"`
	}
	e.portalCall(t, e.admin, e.adminCSRF, http.MethodGet, "/api/v1/tenant/members/invitations/"+inv.ID+"/link", nil, http.StatusOK, &link)
	_, inviteTok, ok := strings.Cut(link.URL, "#invite=")
	if !ok || inviteTok == "" {
		t.Fatalf("unexpected invitation_url: %q", link.URL)
	}
	e.portalCall(t, http.DefaultClient, "", http.MethodPost, "/api/v1/accept-invite", map[string]string{
		"token":    inviteTok,
		"code":     password,
		"username": username,
	}, http.StatusOK, nil)

	client, csrf = e.loginPortal(t, username, password)
	var me struct {
		MemberID string `json:"member_id"`
	}
	e.portalCall(t, client, csrf, http.MethodGet, "/api/v1/me", nil, http.StatusOK, &me)
	return me.MemberID, client, csrf
}

func (e *waveAE2EEnv) createPAT(t *testing.T, client *http.Client, csrf, name string) string {
	t.Helper()
	var key struct {
		Token string `json:"token"`
	}
	e.portalCall(t, client, csrf, http.MethodPost, "/api/v1/me/api-keys", map[string]any{
		"name": name,
	}, http.StatusCreated, &key)
	if !strings.HasPrefix(key.Token, "yue_sk_") {
		t.Fatalf("unexpected personal api key: %q", key.Token)
	}
	return key.Token
}

func TestWaveAE2ESignedSkillBootstrapAndTamperDetection(t *testing.T) {
	ctx := context.Background()
	env := newWaveAE2EEnv(t)
	deptID := env.createDept(t, "研发中心")
	memberID, memClient, memCSRF := env.createMember(t, "林小满", "linxm", "member", deptID, "Pass2026!lin")
	pat := env.createPAT(t, memClient, memCSRF, "desktop")

	// Publish one default skill and one optional skill through live A1 quick-publish.
	var defaultSkill, optionalSkill struct {
		SkillID   string `json:"skill_id"`
		VersionID string `json:"skill_version_id"`
		Slug      string `json:"slug"`
		State     string `json:"state"`
		Sig       string `json:"ed25519_sig"`
	}
	env.portalCall(t, env.admin, env.adminCSRF, http.MethodPost, "/api/v1/skills/quick-publish", map[string]any{
		"display_name": "周报整理助手",
		"slug":         "weekly-brief",
		"summary":      "自动整理本周项目进展",
		"skill_md":     "---\nname: weekly-brief\ndescription: 自动整理本周项目进展\n---\n\n# 周报整理助手\n\n1. 汇总本周产出\n2. 标出风险项\n",
		"is_default":   true,
	}, http.StatusOK, &defaultSkill)
	if defaultSkill.State != "published" || defaultSkill.Sig == "" {
		t.Fatalf("expected signed published default skill, got %+v", defaultSkill)
	}

	env.portalCall(t, env.admin, env.adminCSRF, http.MethodPost, "/api/v1/skills/quick-publish", map[string]any{
		"display_name": "SQL 审查助手",
		"slug":         "sql-review",
		"summary":      "审查慢查询与索引设计",
		"skill_md":     "---\nname: sql-review\ndescription: 审查慢查询与索引设计\n---\n\n# SQL 审查助手\n\n1. 检查全表扫描\n",
		"is_default":   false,
	}, http.StatusOK, &optionalSkill)
	if optionalSkill.State != "published" || optionalSkill.Sig == "" {
		t.Fatalf("expected signed published optional skill, got %+v", optionalSkill)
	}

	// Connect live A3 Agent against live A1 management.Server.
	a, home := newDirectTestAgent(t)
	sess, err := a.DirectConnectWithKey(ctx, env.httpSrv.URL, true, pat)
	if err != nil {
		t.Fatalf("DirectConnectWithKey failed: %v", err)
	}
	if sess.SigningPublicKeyB64 == "" || sess.SigningKeyID == "" || len(sess.SigningPublicKeysB64) == 0 {
		t.Fatalf("expected real Ed25519 signing keys from /api/v1/client/bootstrap, got %+v", sess)
	}
	if sess.SkillsCount != 2 {
		t.Fatalf("skills_count=%d want=2", sess.SkillsCount)
	}

	// Default DirectSyncAllSkills verifies real Ed25519 signatures and syncs ONLY is_default skills.
	sum, err := a.DirectSyncAllSkills(ctx, []string{"codex", "claude_code"})
	if err != nil {
		t.Fatalf("DirectSyncAllSkills failed: %v", err)
	}
	if sum.Installed != 1 || sum.Updated != 0 {
		t.Fatalf("expected 1 default skill installed, got %+v", sum)
	}
	if _, err := os.Stat(filepath.Join(home, ".codex", "skills", "weekly-brief", "agents", "openai.yaml")); err != nil {
		t.Fatalf("codex should receive agents/openai.yaml: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude", "skills", "weekly-brief", "agents", "openai.yaml")); !os.IsNotExist(err) {
		t.Fatalf("claude_code must NOT receive agents/openai.yaml: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".codex", "skills", "sql-review")); !os.IsNotExist(err) {
		t.Fatalf("non-default skill should not be auto-synced by DirectSyncAllSkills")
	}

	// Verify A1 -> A2 onboarding-status seam reflects desktop skill installation via member_skill_installs.
	var myOb struct {
		SkillInstalled bool `json:"skill_installed"`
	}
	env.portalCall(t, memClient, memCSRF, http.MethodGet, "/api/v1/me/onboarding-status", nil, http.StatusOK, &myOb)
	if !myOb.SkillInstalled {
		t.Fatal("expected /api/v1/me/onboarding-status skill_installed=true after DirectSyncAllSkills")
	}
	var teamOb struct {
		Items []struct {
			MemberID       string `json:"member_id"`
			SkillInstalled bool   `json:"skill_installed"`
		} `json:"items"`
	}
	env.portalCall(t, env.admin, env.adminCSRF, http.MethodGet, "/api/v1/tenant/onboarding-status", nil, http.StatusOK, &teamOb)
	foundMemberInstalled := false
	for _, it := range teamOb.Items {
		if it.MemberID == memberID && it.SkillInstalled {
			foundMemberInstalled = true
		}
	}
	if !foundMemberInstalled {
		t.Fatalf("expected /api/v1/tenant/onboarding-status to report skill_installed=true for %s: %+v", memberID, teamOb.Items)
	}

	// Explicit DirectInstallSkill succeeds on real Ed25519 signed bundle.
	res, err := a.DirectInstallSkill(ctx, "sql-review", []string{"codex"})
	if err != nil {
		t.Fatalf("DirectInstallSkill failed: %v", err)
	}
	if res.Slug != "sql-review" || len(res.Paths) != 1 {
		t.Fatalf("unexpected install result: %+v", res)
	}

	// Tampered bundle MUST fail with SKILL_SIGNATURE_INVALID and never write to target dir.
	env.tamperFlag.Store(true)
	defer env.tamperFlag.Store(false)
	_, err = a.DirectInstallSkill(ctx, "sql-review", []string{"claude_code"})
	if err == nil || !strings.Contains(err.Error(), "SKILL_SIGNATURE_INVALID") {
		t.Fatalf("expected SKILL_SIGNATURE_INVALID on tampered bundle, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(home, ".claude", "skills", "sql-review")); !os.IsNotExist(statErr) {
		t.Fatalf("tampered skill must not be installed to target dir")
	}
}

func TestWaveAE2EOfficeCLISeparationProxiedMCPAndOffboarding(t *testing.T) {
	ctx := context.Background()
	const corpSecret = "corp-upstream-secret-token-999"
	const corpHeader = "corp-tenant-x-secret-xyz"
	var upstreamHits syncatomic.Int32
	var seenPATLeak syncatomic.Bool

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+corpSecret || r.Header.Get("X-Corp-Key") != corpHeader {
			http.Error(w, "missing corporate upstream auth", http.StatusUnauthorized)
			return
		}
		if strings.Contains(r.Header.Get("Authorization"), "yue_sk_") || strings.Contains(r.Header.Get("X-Api-Key"), "yue_sk_") {
			seenPATLeak.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"erp_query"}]}}`)
	}))
	defer upstream.Close()

	env := newWaveAE2EEnv(t)
	deptID := env.createDept(t, "供应链")
	memberID, memClient, memCSRF := env.createMember(t, "陈晓", "chenx", "member", deptID, "Pass2026!chen")
	pat := env.createPAT(t, memClient, memCSRF, "codex-agent")

	// Configure dingtalk_cli (kind=cli_tool) + shared HTTP MCP with corporate secrets.
	env.portalCall(t, env.admin, env.adminCSRF, http.MethodPost, "/api/v1/tenant/connectors", map[string]any{
		"preset": "dingtalk_cli",
	}, http.StatusCreated, nil)
	env.portalCall(t, env.admin, env.adminCSRF, http.MethodPost, "/api/v1/tenant/connectors", map[string]any{
		"slug":         "erp-mcp",
		"name":         "ERP MCP",
		"summary":      "共享 ERP 数据工具",
		"transport":    "streamable_http",
		"auth_mode":    "shared",
		"endpoint_url": upstream.URL + "/mcp",
		"headers": map[string]string{
			"Authorization": "Bearer " + corpSecret,
			"X-Corp-Key":    corpHeader,
		},
	}, http.StatusCreated, nil)

	// Connect live A3 Agent and run DirectBootstrap.
	a, home := newDirectTestAgent(t)
	if _, err := a.DirectConnectWithKey(ctx, env.httpSrv.URL, true, pat); err != nil {
		t.Fatalf("DirectConnectWithKey failed: %v", err)
	}
	sess, err := a.DirectBootstrap(ctx)
	if err != nil {
		t.Fatalf("DirectBootstrap failed: %v", err)
	}
	if len(sess.CLITools) != 1 || sess.CLITools[0].Kind != "cli_tool" || sess.CLITools[0].Preset != "dingtalk_cli" || sess.CLITools[0].AuthCommand != "dws auth login" {
		t.Fatalf("expected dingtalk_cli in cli_tools[], got %+v", sess.CLITools)
	}
	if len(sess.MCPConnectors) != 1 || sess.MCPConnectors[0].Slug != "erp-mcp" || !sess.MCPConnectors[0].Proxied {
		t.Fatalf("expected proxied erp-mcp only in mcp_connectors[], got %+v", sess.MCPConnectors)
	}
	wantProxyURL := env.httpSrv.URL + "/gateway/mcp/erp-mcp"
	if sess.MCPConnectors[0].EffectiveEndpoint() != wantProxyURL {
		t.Fatalf("endpoint=%q want=%q", sess.MCPConnectors[0].EffectiveEndpoint(), wantProxyURL)
	}

	// Verify neither corporate secrets nor raw caller PAT are persisted in direct_session.json.
	rawSession, err := os.ReadFile(a.directSessionFile())
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{corpSecret, corpHeader, upstream.URL, pat} {
		if strings.Contains(string(rawSession), forbidden) {
			t.Fatalf("forbidden secret %q leaked into direct_session.json", forbidden)
		}
	}

	// Sync Codex client and inspect generated ~/.codex/config.toml.
	if _, err := a.DirectSyncClients(ctx, []string{"codex"}, "", true); err != nil {
		t.Fatalf("DirectSyncClients(codex) failed: %v", err)
	}
	tomlBytes, err := os.ReadFile(filepath.Join(home, ".codex", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	tomlText := string(tomlBytes)
	if strings.Contains(tomlText, corpSecret) || strings.Contains(tomlText, corpHeader) || strings.Contains(tomlText, upstream.URL) {
		t.Fatalf("corporate upstream secret/URL leaked into ~/.codex/config.toml:\n%s", tomlText)
	}
	var cfg map[string]any
	if err := toml.Unmarshal(tomlBytes, &cfg); err != nil {
		t.Fatalf("invalid codex config.toml: %v", err)
	}
	mcpServers, _ := cfg["mcp_servers"].(map[string]any)
	if _, hasCLI := mcpServers["dingtalk-cli"]; hasCLI {
		t.Fatalf("dingtalk_cli must NOT be written into Codex [mcp_servers.*]: %+v", mcpServers)
	}
	erpTbl, ok := mcpServers["erp-mcp"].(map[string]any)
	if !ok {
		t.Fatalf("expected [mcp_servers.erp-mcp] in codex config.toml, got %+v", mcpServers)
	}
	if erpTbl["url"] != wantProxyURL {
		t.Fatalf("codex erp-mcp url=%v want=%q", erpTbl["url"], wantProxyURL)
	}
	hdrs, _ := erpTbl["http_headers"].(map[string]any)
	authHdr, _ := hdrs["Authorization"].(string)
	if authHdr != "Bearer "+pat {
		t.Fatalf("codex erp-mcp Authorization=%q want=%q", authHdr, "Bearer "+pat)
	}

	// Call the proxied MCP URL directly using the exact url + headers written to Codex config.toml.
	callMCP := func() *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, erpTbl["url"].(string), strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", authHdr)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	resp := callMCP()
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "erp_query") {
		t.Fatalf("proxied MCP call failed: status=%d body=%s", resp.StatusCode, string(body))
	}
	if upstreamHits.Load() != 1 || seenPATLeak.Load() {
		t.Fatalf("unexpected upstream state: hits=%d patLeak=%v", upstreamHits.Load(), seenPATLeak.Load())
	}

	// Offboard member -> proxied MCP MUST immediately reject with 401 and NOT hit upstream.
	env.portalCall(t, env.admin, env.adminCSRF, http.MethodPatch, "/api/v1/tenant/members/"+memberID, map[string]any{
		"active": false,
	}, http.StatusOK, nil)
	resp2 := callMCP()
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 after member offboarding, got %d", resp2.StatusCode)
	}
	if upstreamHits.Load() != 1 {
		t.Fatalf("offboarded member request reached upstream: hits=%d", upstreamHits.Load())
	}
}

func TestWaveAE2EDeptAdminSkillsAndCSP(t *testing.T) {
	env := newWaveAE2EEnv(t)

	// Verify portal CSP connect-src still cleanly permits the local companion bridge.
	healthResp, err := http.Get(env.httpSrv.URL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	healthResp.Body.Close()
	csp := healthResp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "connect-src 'self' http://127.0.0.1:18789 http://localhost:18789") {
		t.Fatalf("portal CSP missing local companion bridge connect-src: %q", csp)
	}

	deptA := env.createDept(t, "产品部")
	deptB := env.createDept(t, "财务部")
	_, deptAdminA, csrfAdminA := env.createMember(t, "产品主管", "pmlead", "dept_admin", deptA, "Pass2026!lead")
	_, memberA, csrfA := env.createMember(t, "产品专员", "pmuser", "member", deptA, "Pass2026!pm")
	_, memberB, csrfB := env.createMember(t, "财务专员", "finuser", "member", deptB, "Pass2026!fin")

	// Disable direct member publish so submissions route to review queue.
	env.portalCall(t, env.admin, env.adminCSRF, http.MethodPatch, "/api/v1/tenant/skill-policy", map[string]any{
		"allow_member_direct_publish": false,
		"reason":                      "开启审核流程验证部门主管权限",
	}, http.StatusOK, nil)

	type quickPubResp struct {
		SkillID   string `json:"skill_id"`
		VersionID string `json:"skill_version_id"`
		State     string `json:"state"`
		Slug      string `json:"slug"`
	}
	// memberA submits prompt-only deptA skill + scripted deptA skill.
	var deptAPrompt, deptAScript, deptBPrompt, tenantWide, deptAdminOwn quickPubResp
	env.portalCall(t, memberA, csrfA, http.MethodPost, "/api/v1/skills/quick-publish", map[string]any{
		"display_name": "需求评审模板",
		"slug":         "prd-review",
		"summary":      "产品部需求评审清单",
		"visibility":   "department",
		"skill_md":     "---\nname: prd-review\ndescription: 产品部需求评审清单\n---\n\n# 需求评审\n\n1. 核对目标用户\n",
	}, http.StatusOK, &deptAPrompt)
	env.portalCall(t, memberA, csrfA, http.MethodPost, "/api/v1/skills/quick-publish", map[string]any{
		"display_name": "产品数据脚本",
		"slug":         "prd-script",
		"summary":      "带脚本的统计工具",
		"visibility":   "department",
		"skill_md":     "---\nname: prd-script\ndescription: 带脚本的统计工具\n---\n\n# 脚本工具\n",
		"files":        map[string]string{"scripts/run.py": "print('hello')\n"},
	}, http.StatusOK, &deptAScript)
	// memberB submits prompt-only deptB skill.
	env.portalCall(t, memberB, csrfB, http.MethodPost, "/api/v1/skills/quick-publish", map[string]any{
		"display_name": "报销初审清单",
		"slug":         "expense-check",
		"summary":      "财务部报销初审",
		"visibility":   "department",
		"skill_md":     "---\nname: expense-check\ndescription: 财务部报销初审\n---\n\n# 报销初审\n",
	}, http.StatusOK, &deptBPrompt)
	// memberA also submits a tenant-wide skill.
	env.portalCall(t, memberA, csrfA, http.MethodPost, "/api/v1/skills/quick-publish", map[string]any{
		"display_name": "全员通用写作规范",
		"slug":         "company-style",
		"summary":      "全公司文档规范",
		"visibility":   "tenant",
		"skill_md":     "---\nname: company-style\ndescription: 全公司文档规范\n---\n\n# 写作规范\n",
	}, http.StatusOK, &tenantWide)
	// deptAdminA can author skills (SkillAuthor includes dept_admin), scoped to own dept, never deptB.
	env.portalCall(t, deptAdminA, csrfAdminA, http.MethodPost, "/api/v1/skills/quick-publish", map[string]any{
		"display_name": "产品主管自建规范",
		"slug":         "pm-lead-guide",
		"summary":      "产品部内部手册",
		"visibility":   "department",
		"skill_md":     "---\nname: pm-lead-guide\ndescription: 产品部内部手册\n---\n\n# 内部手册\n",
	}, http.StatusOK, &deptAdminOwn)
	env.portalCall(t, deptAdminA, csrfAdminA, http.MethodPost, "/api/v1/skills/quick-publish", map[string]any{
		"display_name":  "跨部门越权测试",
		"slug":          "cross-dept-nope-" + uuid.NewString()[:8],
		"summary":       "不应允许写到财务部",
		"department_id": deptB,
		"skill_md":      "---\nname: cross-dept-nope\ndescription: nope\n---\n\n# nope\n",
	}, http.StatusNotFound, nil)

	// deptAdminA's review queue (/preview/drafts) shows ONLY own + deptA skills, NEVER deptB or tenant-wide!
	var drafts struct {
		Items []struct {
			VersionID string `json:"skill_version_id"`
			Slug      string `json:"slug"`
		} `json:"items"`
	}
	env.portalCall(t, deptAdminA, csrfAdminA, http.MethodGet, "/preview/drafts", nil, http.StatusOK, &drafts)
	seen := map[string]bool{}
	for _, item := range drafts.Items {
		seen[item.VersionID] = true
	}
	if !seen[deptAPrompt.VersionID] || !seen[deptAScript.VersionID] || !seen[deptAdminOwn.VersionID] {
		t.Fatalf("dept_admin missing own/deptA skills in /preview/drafts: %+v", drafts.Items)
	}
	if seen[deptBPrompt.VersionID] || seen[tenantWide.VersionID] {
		t.Fatalf("dept_admin leaked deptB or tenant-wide skills in /preview/drafts: %+v", drafts.Items)
	}

	// deptAdminA CAN approve & publish memberA's prompt-only deptA skill.
	env.portalCall(t, deptAdminA, csrfAdminA, http.MethodPost, "/api/v1/skill-versions/"+deptAPrompt.VersionID+"/review", map[string]string{
		"decision": "approved",
		"reason":   "产品部审核通过",
	}, http.StatusOK, nil)
	env.portalCall(t, deptAdminA, csrfAdminA, http.MethodPost, "/api/v1/skill-versions/"+deptAPrompt.VersionID+"/publish", map[string]string{
		"reason": "发布至产品部",
	}, http.StatusOK, nil)

	// deptAdminA CAN update metadata of own-dept skill, but CANNOT widen visibility to tenant.
	var skillMeta struct {
		Version int64 `json:"version"`
	}
	env.portalCall(t, deptAdminA, csrfAdminA, http.MethodGet, "/api/v1/skills/"+deptAPrompt.SkillID, nil, http.StatusOK, &skillMeta)
	patchSkill := func(body any, want int) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPatch, env.httpSrv.URL+"/api/v1/skills/"+deptAPrompt.SkillID, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", env.httpSrv.URL)
		req.Header.Set("X-YUE-CSRF", csrfAdminA)
		req.Header.Set("If-Match", `"`+strconv.FormatInt(skillMeta.Version, 10)+`"`)
		req.Header.Set("Idempotency-Key", uuid.NewString())
		resp, err := deptAdminA.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		respBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("PATCH /api/v1/skills status=%d want=%d body=%s", resp.StatusCode, want, string(respBody))
		}
		if want == http.StatusOK {
			_ = json.Unmarshal(respBody, &skillMeta)
		}
	}
	patchSkill(map[string]any{"summary": "产品部需求评审清单（已修订）"}, http.StatusOK)
	patchSkill(map[string]any{"visibility": map[string]any{"scope": "tenant"}}, http.StatusForbidden)

	// deptAdminA CANNOT approve scripted deptA skill (admin-only supply-chain gate -> 403).
	env.portalCall(t, deptAdminA, csrfAdminA, http.MethodPost, "/api/v1/skill-versions/"+deptAScript.VersionID+"/review", map[string]string{
		"decision": "approved",
	}, http.StatusForbidden, nil)
	// deptAdminA CANNOT self-approve own skill (-> 403).
	env.portalCall(t, deptAdminA, csrfAdminA, http.MethodPost, "/api/v1/skill-versions/"+deptAdminOwn.VersionID+"/review", map[string]string{
		"decision": "approved",
	}, http.StatusForbidden, nil)
	// deptAdminA CANNOT review deptB skill or tenant-wide skill (-> 404).
	env.portalCall(t, deptAdminA, csrfAdminA, http.MethodPost, "/api/v1/skill-versions/"+deptBPrompt.VersionID+"/review", map[string]string{
		"decision": "approved",
	}, http.StatusNotFound, nil)
	env.portalCall(t, deptAdminA, csrfAdminA, http.MethodPost, "/api/v1/skill-versions/"+tenantWide.VersionID+"/review", map[string]string{
		"decision": "approved",
	}, http.StatusNotFound, nil)
}
