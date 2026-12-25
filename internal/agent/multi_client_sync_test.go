package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
	"github.com/pelletier/go-toml/v2"
)

func TestMultiClientSyncAllSevenClientsBackupMergeAndRestore(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	stateDir := t.TempDir()
	tenantID := uuid.NewString()

	a := &Agent{
		Dir:     stateDir,
		HomeDir: home,
		Output:  io.Discard,
		State: State{
			Device:          uuid.NewString(),
			Tenant:          tenantID,
			Member:          uuid.NewString(),
			Portal:          "https://ai.example.com",
			ApprovedGateway: "https://ai.example.com/gateway/v1",
			DefaultModel:    "deepseek-chat",
			SelfHosted:      true,
		},
	}

	// Stage 2 enterprise skills in tenant workspace (.agents/skills/<slug>/SKILL.md).
	for _, sk := range []struct {
		slug string
		body string
	}{
		{"yue-meeting-notes", "# 企业会议纪要技能\n输出规范纪要。\n"},
		{"shared-skill", "# 企业版共享技能\n企业标准版本。\n"},
	} {
		skDir := filepath.Join(a.workspace(), ".agents", "skills", sk.slug)
		if err := os.MkdirAll(skDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(skDir, "SKILL.md"), []byte(sk.body), 0600); err != nil {
			t.Fatal(err)
		}
	}

	// Stage personal stdio connector env value.
	if err := a.SaveConnectorEnv(map[string]map[string]string{
		"dingtalk-cli": {"DINGTALK_TOKEN": "personal-dt-secret"},
	}); err != nil {
		t.Fatal(err)
	}

	// Pre-populate existing personal configurations for all local tools to verify non-destructive merge & byte-exact restore!
	origClaudeSettings := []byte("{\n  \"permissions\": {\n    \"allow\": [\"Bash(git status)\"]\n  },\n  \"env\": {\n    \"CUSTOM_FLAG\": \"1\"\n  }\n}\n")
	origClaudeJSON := []byte("{\n  \"numStartups\": 42,\n  \"mcpServers\": {\n    \"my-local\": {\n      \"type\": \"stdio\",\n      \"command\": \"node\"\n    }\n  }\n}\n")
	origPersonalSkill := []byte("# 员工旧版同名技能\n保留备份。\n")
	origCodexTOML := []byte("check_for_update_on_startup = false\n\n[model_providers.personal]\nname = 'Personal'\nbase_url = 'https://personal.invalid/v1'\n\n[mcp_servers.personal]\ncommand = 'my-mcp'\n")
	origQwenJSON := []byte("{\n  \"theme\": \"dark\",\n  \"mcpServers\": {\n    \"local-qwen\": {\n      \"command\": \"uvx\"\n    }\n  }\n}\n")
	origOpenCodeJSON := []byte("{\n  \"provider\": {\n    \"ollama\": {\n      \"name\": \"Local Ollama\"\n    }\n  },\n  \"mcp\": {\n    \"personal-mcp\": {\n      \"type\": \"local\",\n      \"command\": [\"echo\"],\n      \"enabled\": true\n    }\n  }\n}\n")
	origCursorMCP := []byte("{\n  \"mcpServers\": {\n    \"cursor-local\": {\n      \"command\": \"npx\"\n    }\n  }\n}\n")

	mustWrite := func(rel string, data []byte) string {
		t.Helper()
		full := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, data, 0600); err != nil {
			t.Fatal(err)
		}
		return full
	}

	claudeSettingsPath := mustWrite(".claude/settings.json", origClaudeSettings)
	claudeJSONPath := mustWrite(".claude.json", origClaudeJSON)
	personalSkillPath := mustWrite(".claude/skills/shared-skill/SKILL.md", origPersonalSkill)
	codexTOMLPath := mustWrite(".codex/config.toml", origCodexTOML)
	qwenSettingsPath := mustWrite(".qwen/settings.json", origQwenJSON)
	openCodePath := mustWrite(".config/opencode/opencode.json", origOpenCodeJSON)
	origGemini := []byte(`{"theme":"dark","env":{"USER_KEY":"keep"},"mcpServers":{"mine":{"command":"node"}}}`)
	geminiPath := mustWrite(".gemini/settings.json", origGemini)
	cursorMCPPath := mustWrite(".cursor/mcp.json", origCursorMCP)
	cherryPaths := a.pathsForClient(home, "cherry_studio")
	if err := os.MkdirAll(cherryPaths.detectDirs[0], 0700); err != nil {
		t.Fatal(err)
	}

	connectors := []ConnectorDescriptor{
		{
			ID:          uuid.NewString(),
			Slug:        "crm-http",
			Name:        "企业 CRM",
			Transport:   "streamable_http",
			EndpointURL: "https://mcp.example.com/crm",
			Headers:     map[string]string{"Authorization": "Bearer crm-tok"},
		},
		{
			ID:          uuid.NewString(),
			Slug:        "wiki-sse",
			Name:        "知识库 SSE",
			Transport:   "sse",
			EndpointURL: "https://mcp.example.com/sse",
		},
		{
			ID:        uuid.NewString(),
			Slug:      "dingtalk-cli",
			Name:      "钉钉助手",
			Transport: "stdio",
			Command:   "npx",
			Args:      []string{"-y", "@corp/dingtalk-mcp"},
			EnvKeys:   []string{"DINGTALK_TOKEN", "UNSET_ENV_KEY"},
		},
	}
	a.State.CachedConnectors = connectors

	// 1. Inspect before apply: all 7 detected, none connected.
	ovBefore, err := a.InspectMultiClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ovBefore.Clients) != 7 {
		t.Fatalf("expected 7 clients, got %d", len(ovBefore.Clients))
	}
	for _, st := range ovBefore.Clients {
		if !st.Detected {
			t.Fatalf("expected client %s to be detected", st.ID)
		}
		if st.Connected {
			t.Fatalf("expected client %s to be unconnected before apply", st.ID)
		}
	}

	creds := SyncCredentials{
		GatewayURL:       "https://ai.example.com/gateway/v1",
		AnthropicBaseURL: "https://ai.example.com/gateway",
		APIKey:           "yue_sk_test_enterprise_token_1234567890",
		TenantName:       "星火数智",
		Model:            "deepseek-chat",
		Models:           []string{"deepseek-chat", "qwen3-coder-plus", "claude-sonnet-4-5"},
		Connectors:       connectors,
		Skills:           a.ListEnterpriseSkills(),
	}

	// 2. Apply all 7 clients!
	for _, id := range SupportedClientIDs {
		st, err := a.ApplyClientSyncWithCredentials(ctx, id, creds)
		if err != nil {
			t.Fatalf("apply %s failed: %v", id, err)
		}
		if !st.Connected || !st.HasBackup {
			t.Fatalf("expected %s connected & has_backup after apply, got %+v", id, st)
		}
	}

	// Verify Claude Code: ANTHROPIC_BASE_URL = <origin>/gateway, preserved hooks/permissions, normalized http MCP, synced skills + .yue.bak on colliding skill.
	var claudeSettings map[string]any
	if err := readJSON(claudeSettingsPath, &claudeSettings); err != nil {
		t.Fatal(err)
	}
	claudeEnv := claudeSettings["env"].(map[string]any)
	if claudeEnv["ANTHROPIC_BASE_URL"] != "https://ai.example.com/gateway" ||
		claudeEnv["ANTHROPIC_AUTH_TOKEN"] != creds.APIKey ||
		claudeEnv["ANTHROPIC_MODEL"] != "deepseek-chat" ||
		claudeEnv["CUSTOM_FLAG"] != "1" ||
		claudeSettings["permissions"] == nil {
		t.Fatalf("unexpected claude settings.json: %+v", claudeSettings)
	}
	var claudeRoot map[string]any
	if err := readJSON(claudeJSONPath, &claudeRoot); err != nil {
		t.Fatal(err)
	}
	claudeMCP := claudeRoot["mcpServers"].(map[string]any)
	crmClaude := claudeMCP["crm-http"].(map[string]any)
	if crmClaude["type"] != "http" || crmClaude["url"] != "https://mcp.example.com/crm" || claudeMCP["my-local"] == nil {
		t.Fatalf("unexpected claude.json mcpServers: %+v", claudeMCP)
	}
	if b, err := os.ReadFile(filepath.Join(home, ".claude/skills/yue-meeting-notes/SKILL.md")); err != nil || !strings.Contains(string(b), "企业会议纪要") {
		t.Fatalf("missing synced claude skill: %v", err)
	}
	if b, err := os.ReadFile(personalSkillPath); err != nil || !strings.Contains(string(b), "企业标准版本") {
		t.Fatalf("expected enterprise shared-skill to replace active skill: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(home, ".claude/skills/shared-skill.yue.bak")); !os.IsNotExist(err) {
		t.Fatal("colliding personal skill backup must NOT pollute ~/.claude/skills/ with .yue.bak")
	}

	// Verify Codex: valid TOML, [model_providers.yue], [mcp_servers.*] normalized to url/http_headers & command/args/env/env_vars, skills in both ~/.codex/skills and ~/.agents/skills.
	codexRaw, err := os.ReadFile(codexTOMLPath)
	if err != nil {
		t.Fatal(err)
	}
	var codexDoc map[string]any
	if err := toml.Unmarshal(codexRaw, &codexDoc); err != nil {
		t.Fatalf("codex config.toml corrupted: %v\n%s", err, codexRaw)
	}
	if codexDoc["model_provider"] != "yue" || codexDoc["model"] != "deepseek-chat" {
		t.Fatalf("unexpected codex root fields: %+v", codexDoc)
	}
	codexProvs := codexDoc["model_providers"].(map[string]any)
	if codexProvs["personal"] == nil || codexProvs["yue"] == nil {
		t.Fatalf("codex providers missing personal or yue: %+v", codexProvs)
	}
	codexMCP := codexDoc["mcp_servers"].(map[string]any)
	crmCodex := codexMCP["crm-http"].(map[string]any)
	dtCodex := codexMCP["dingtalk-cli"].(map[string]any)
	if crmCodex["url"] != "https://mcp.example.com/crm" || crmCodex["type"] != nil || codexMCP["personal"] == nil {
		t.Fatalf("unexpected codex crm-http MCP entry: %+v", crmCodex)
	}
	if dtCodex["command"] != "npx" || dtCodex["env"].(map[string]any)["DINGTALK_TOKEN"] != "personal-dt-secret" {
		t.Fatalf("unexpected codex stdio MCP entry: %+v", dtCodex)
	}
	// Single canonical Codex skills root: ~/.codex/skills ONLY (no duplicate in ~/.agents/skills).
	if _, err := os.Stat(filepath.Join(home, ".codex/skills/yue-meeting-notes/SKILL.md")); err != nil {
		t.Fatalf("expected skill synced to ~/.codex/skills: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".codex/skills/yue-meeting-notes/agents/openai.yaml")); err != nil {
		t.Fatalf("expected agents/openai.yaml materialized in ~/.codex/skills: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(home, ".agents/skills/yue-meeting-notes")); !os.IsNotExist(err) {
		t.Fatal("unexpected duplicate Codex skill written to ~/.agents/skills")
	}

	// Verify Qwen Code: OPENAI_BASE_URL, OPENAI_API_KEY, OPENAI_MODEL, mcpServers.httpUrl, preserved theme, synced ~/.qwen/skills.
	var qwenDoc map[string]any
	if err := readJSON(qwenSettingsPath, &qwenDoc); err != nil {
		t.Fatal(err)
	}
	if qwenDoc["OPENAI_BASE_URL"] != creds.GatewayURL || qwenDoc[" theme"] != nil || qwenDoc["theme"] != "dark" {
		t.Fatalf("unexpected qwen settings: %+v", qwenDoc)
	}
	qwenCRM := qwenDoc["mcpServers"].(map[string]any)["crm-http"].(map[string]any)
	if qwenCRM["httpUrl"] != "https://mcp.example.com/crm" {
		t.Fatalf("expected Qwen httpUrl field, got %+v", qwenCRM)
	}
	if _, err := os.Stat(filepath.Join(home, ".qwen/skills/yue-meeting-notes/SKILL.md")); err != nil {
		t.Fatalf("expected skill synced to ~/.qwen/skills: %v", err)
	}

	// Verify OpenCode: provider.yue + models + mcp remote/local, preserved ollama.
	var ocDoc map[string]any
	if err := readJSON(openCodePath, &ocDoc); err != nil {
		t.Fatal(err)
	}
	ocProvs := ocDoc["provider"].(map[string]any)
	if ocProvs["ollama"] == nil || ocProvs["yue"] == nil || ocDoc["model"] != "yue/deepseek-chat" {
		t.Fatalf("unexpected opencode config: %+v", ocDoc)
	}
	ocMCP := ocDoc["mcp"].(map[string]any)
	if ocMCP["crm-http"].(map[string]any)["type"] != "remote" || ocMCP["dingtalk-cli"].(map[string]any)["type"] != "local" || ocMCP["personal-mcp"] == nil {
		t.Fatalf("unexpected opencode mcp: %+v", ocMCP)
	}

	// Verify Cursor: streamable_http normalized to url without "type": "streamable_http", personal entry preserved.
	var curDoc map[string]any
	if err := readJSON(cursorMCPPath, &curDoc); err != nil {
		t.Fatal(err)
	}
	curCRM := curDoc["mcpServers"].(map[string]any)["crm-http"].(map[string]any)
	if curCRM["url"] != "https://mcp.example.com/crm" || curCRM["type"] != nil || curDoc["mcpServers"].(map[string]any)["cursor-local"] == nil {
		t.Fatalf("unexpected cursor mcp.json: %+v", curDoc)
	}

	var gemini map[string]any
	if err := readJSON(geminiPath, &gemini); err != nil {
		t.Fatal(err)
	}
	env := gemini["env"].(map[string]any)
	if gemini["theme"] != "dark" || env["USER_KEY"] != "keep" || env["GEMINI_API_KEY"] != creds.APIKey || env["OPENAI_API_KEY"] != creds.APIKey ||
		env["GEMINI_API_BASE_URL"] != creds.GatewayURL || env["OPENAI_BASE_URL"] != creds.GatewayURL || env["GEMINI_MODEL"] != creds.Model ||
		gemini["mcpServers"].(map[string]any)["mine"] == nil || a.readConfiguredClientModel(home, "gemini_cli") != creds.Model {
		t.Fatalf("Gemini settings not merged: %+v", gemini)
	}
	// Re-apply with a different model. The original backup must remain intact.
	creds2 := creds
	creds2.Model = "qwen3-coder-plus"
	for _, id := range SupportedClientIDs {
		if _, err := a.ApplyClientSyncWithCredentials(ctx, id, creds2); err != nil {
			t.Fatalf("second apply %s failed: %v", id, err)
		}
	}

	// 4. Restore all 7 clients and verify byte-exact original files & personal skill restoration!
	for _, id := range SupportedClientIDs {
		restored, st, err := a.RestoreClientSync(ctx, id)
		if err != nil || !restored || st.Connected || st.HasBackup {
			t.Fatalf("restore %s: restored=%v status=%+v err=%v", id, restored, st, err)
		}
	}

	checkExact := func(path string, want []byte) {
		t.Helper()
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("file %s not restored byte-for-byte:\ngot:  %q\nwant: %q\nerr:  %v", path, got, want, err)
		}
		if _, err := os.Lstat(path + ".yue.bak"); !os.IsNotExist(err) {
			t.Fatalf("backup %s.yue.bak still exists after restore", path)
		}
	}
	checkExact(claudeSettingsPath, origClaudeSettings)
	checkExact(claudeJSONPath, origClaudeJSON)
	checkExact(personalSkillPath, origPersonalSkill)
	checkExact(codexTOMLPath, origCodexTOML)
	checkExact(qwenSettingsPath, origQwenJSON)
	checkExact(openCodePath, origOpenCodeJSON)
	checkExact(cursorMCPPath, origCursorMCP)
	checkExact(geminiPath, origGemini)

	if _, err := os.Lstat(filepath.Join(home, ".claude/skills/yue-meeting-notes")); !os.IsNotExist(err) {
		t.Fatal("expected YUE-only skill to be removed on restore")
	}
	if _, err := os.Lstat(cherryPaths.configFiles[0]); !os.IsNotExist(err) {
		t.Fatal("expected newly created Cherry Studio profile to be removed on restore")
	}
}

func TestSelfHostedCodexGateAndEnterpriseMCPInjection(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	tenantID := uuid.NewString()

	a := &Agent{
		Dir:    filepath.Join(base, "agent"),
		Output: io.Discard,
		Prompt: func(string) bool { return true },
		State: State{
			Device:          uuid.NewString(),
			Tenant:          tenantID,
			Member:          uuid.NewString(),
			DeviceExpiry:    time.Now().Add(time.Hour),
			ModelExpiry:     time.Now().Add(time.Hour),
			ApprovedGateway: "https://enterprise.example/gateway/v1",
			DefaultModel:    "deepseek-chat",
			SelfHosted:      true,
		},
	}
	if err := os.MkdirAll(a.codexHome(), 0700); err != nil {
		t.Fatal(err)
	}

	// 1. Verify non-Demo, non-SelfHosted still requires approved release, while SelfHosted passes gate.
	strictPolicy := Policy{RuntimePolicy: protocol.RuntimePolicy{Demo: false, SelfHosted: false}}
	err := a.apply(ctx, protocol.Task{Action: "install_client"}, strictPolicy, nil, "tok", func() error { return nil }, func(string) error { return nil })
	if err == nil || err.Error() != "APPROVED_RELEASE_REQUIRED" {
		t.Fatalf("expected APPROVED_RELEASE_REQUIRED when neither Demo nor SelfHosted, got %v", err)
	}

	// 2. Verify managed Codex config.toml injects enterprise MCP connectors without clobbering personal [mcp_servers.personal] and cleans up cleanly.
	cfgFile := filepath.Join(a.codexHome(), "config.toml")
	personalTOML := []byte("[mcp_servers.personal]\ncommand = 'keep-me'\n")
	if err := os.WriteFile(cfgFile, personalTOML, 0600); err != nil {
		t.Fatal(err)
	}

	connectors := []ConnectorDescriptor{
		{
			Slug:        "corp-search",
			Transport:   "streamable_http",
			EndpointURL: "https://mcp.enterprise.example/search",
			Headers:     map[string]string{"X-Org": "yue"},
		},
		{
			Slug:      "local-git",
			Transport: "stdio",
			Command:   "uvx",
			Args:      []string{"mcp-server-git"},
			EnvKeys:   []string{"GIT_TOKEN"},
		},
	}
	a.State.CachedConnectors = connectors
	if err := a.save(); err != nil {
		t.Fatal(err)
	}

	shPolicy := Policy{
		RuntimePolicy: protocol.RuntimePolicy{
			Model:      "deepseek-chat",
			Gateway:    "https://enterprise.example/gateway/v1",
			SelfHosted: true,
		},
		Connectors: connectors,
	}
	if err := a.configure(shPolicy, func() error { return nil }); err != nil {
		t.Fatalf("self-hosted configure failed: %v", err)
	}
	appliedManaged, err := os.ReadFile(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := decodeConfig(appliedManaged)
	if err != nil {
		t.Fatal(err)
	}
	mcpMap := doc["mcp_servers"].(map[string]any)
	if mcpMap["personal"] == nil || mcpMap["corp-search"] == nil || mcpMap["local-git"] == nil {
		t.Fatalf("expected personal + 2 enterprise MCP servers in managed config.toml, got %+v", mcpMap)
	}
	if mcpMap["corp-search"].(map[string]any)["url"] != "https://mcp.enterprise.example/search" {
		t.Fatalf("unexpected corp-search table: %+v", mcpMap["corp-search"])
	}

	// Remove one enterprise connector and re-configure -> stale enterprise connector removed, personal kept!
	shPolicy.Connectors = connectors[:1]
	if err := a.configure(shPolicy, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	afterShrink, _ := os.ReadFile(cfgFile)
	docShrink, _ := decodeConfig(afterShrink)
	mcpShrink := docShrink["mcp_servers"].(map[string]any)
	if mcpShrink["local-git"] != nil || mcpShrink["corp-search"] == nil || mcpShrink["personal"] == nil {
		t.Fatalf("expected stale enterprise MCP to be removed while keeping personal: %+v", mcpShrink)
	}

	// 3. Verify ConfigureDesktop & RestoreDesktop inject enterprise MCP connectors and restore original bytes!
	desktopTarget := filepath.Join(base, "user-codex", "config.toml")
	if err := os.MkdirAll(filepath.Dir(desktopTarget), 0700); err != nil {
		t.Fatal(err)
	}
	origDesktop := []byte("# 个人注释保留\n[mcp_servers.user_tool]\ncommand = 'user-bin'\n")
	if err := os.WriteFile(desktopTarget, origDesktop, 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.ConfigureDesktop(ctx, desktopTarget); err != nil {
		t.Fatalf("ConfigureDesktop with MCP connectors failed: %v", err)
	}
	desktopConfigured, err := os.ReadFile(desktopTarget)
	if err != nil {
		t.Fatal(err)
	}
	desktopDoc, err := decodeConfig(desktopConfigured)
	if err != nil {
		t.Fatalf("desktop TOML invalid: %v\n%s", err, desktopConfigured)
	}
	desktopMCP := desktopDoc["mcp_servers"].(map[string]any)
	if desktopMCP["user_tool"] == nil || desktopMCP["corp-search"] == nil || desktopMCP["local-git"] == nil {
		t.Fatalf("expected user_tool + enterprise MCP connectors in desktop config.toml, got %+v", desktopMCP)
	}

	restored, err := a.RestoreDesktop(ctx, desktopTarget, true)
	if err != nil || !restored {
		t.Fatalf("RestoreDesktop failed: restored=%v err=%v", restored, err)
	}
	desktopRestored, err := os.ReadFile(desktopTarget)
	if err != nil || !bytes.Equal(desktopRestored, origDesktop) {
		t.Fatalf("RestoreDesktop did not restore exact personal TOML:\ngot:  %q\nwant: %q", desktopRestored, origDesktop)
	}
}

func TestLocalGUIMultiClientEndpoints(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0700); err != nil {
		t.Fatal(err)
	}
	a := &Agent{
		Dir:     t.TempDir(),
		HomeDir: home,
		Output:  io.Discard,
		State: State{
			Device:          uuid.NewString(),
			Tenant:          uuid.NewString(),
			Member:          uuid.NewString(),
			Portal:          "https://ai.example.com",
			ApprovedGateway: "https://ai.example.com/gateway/v1",
		},
	}
	g := &LocalGUI{agent: a, token: "gui-tok", origin: "http://127.0.0.1:29999"}
	h := g.Handler()

	// 1. Save stdio connector env via POST /api/connector-env
	envPayload, _ := json.Marshal(map[string]any{
		"connector_env": map[string]map[string]string{
			"feishu-mcp": {"FEISHU_APP_SECRET": "sec-123"},
		},
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/connector-env", bytes.NewReader(envPayload))
	req.Header.Set("X-YUE-Local-Token", "gui-tok")
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("POST /api/connector-env failed: %d %s", rec.Code, rec.Body.String())
	}

	// 2. GET /api/clients inspects all 7 tools and detects Claude Code
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("GET", "/api/clients", nil)
	req.Header.Set("X-YUE-Local-Token", "gui-tok")
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("GET /api/clients failed: %d %s", rec.Code, rec.Body.String())
	}
	var ov MultiClientOverview
	if err := json.Unmarshal(rec.Body.Bytes(), &ov); err != nil {
		t.Fatal(err)
	}
	if ov.AnthropicBaseURL != "https://ai.example.com/gateway" || len(ov.Clients) != 7 || !ov.Clients[0].Detected {
		t.Fatalf("unexpected GET /api/clients payload: %+v", ov)
	}
}

func TestMultiClientTargetFilesAndCursorConnection(t *testing.T) {
	a, home := newDirectTestAgent(t)
	ctx := context.Background()
	const gateway = "https://ai.example.org/v1"
	const slug = "daily"
	skill := EnterpriseSkillSummary{Slug: slug, Name: "Daily", Dir: t.TempDir()}
	writeTestFile(t, filepath.Join(skill.Dir, "SKILL.md"), []byte("# Shared instructions\n"))
	writeTestFile(t, filepath.Join(skill.Dir, "agents", "openai.yaml"), []byte("custom"))
	creds := SyncCredentials{GatewayURL: gateway, APIKey: "test", Skills: []EnterpriseSkillSummary{skill}}
	path := filepath.Join(home, ".cursor", "mcp.json")
	rule := filepath.Join(home, ".cursor", "rules", slug+".mdc")
	writeTestFile(t, path, []byte(`{"mcpServers":{"mine":{"command":"npx"}}}`))
	a.State.CachedConnectors = []ConnectorDescriptor{{Kind: "cli_tool", Command: "dws", Slug: "ding", Transport: "stdio"}}
	record := &syncClientRecord{Applied: true}
	if a.checkClientConnected(home, "cursor", gateway, "", record) {
		t.Fatal("empty ledger counted as connected")
	}
	record.SyncedMCPKeys = []string{"missing"}
	if a.checkClientConnected(home, "cursor", gateway, "", record) {
		t.Fatal("absent ledger entry counted as connected")
	}
	for _, clientID := range allDirectSkillTargetIDs {
		st, err := a.ApplyClientSyncWithCredentials(ctx, clientID, creds)
		if err != nil || !st.Connected {
			t.Fatalf("sync %s: %+v %v", clientID, st, err)
		}
		root := a.pathsForClient(home, clientID).skillRoots[0]
		yaml, err := os.ReadFile(filepath.Join(root, slug, "agents", "openai.yaml"))
		if clientID == "codex" {
			if err != nil || string(yaml) != "custom" {
				t.Errorf("Codex lost supplied YAML: %s %v", yaml, err)
			}
		} else if !os.IsNotExist(err) {
			t.Errorf("Codex interface copied to %s", clientID)
		}
	}
	checkCursorRule(t, rule, slug)
	if _, _, err := a.RestoreClientSync(ctx, "cursor"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(rule); !os.IsNotExist(err) {
		t.Fatal("managed rule survived restore")
	}
	if _, err := a.ApplyClientSyncWithCredentials(ctx, "cursor", creds); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, rule, []byte("personal\n"))
	if _, _, err := a.RestoreClientSync(ctx, "cursor"); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(rule); err != nil || string(got) != "personal\n" {
		t.Fatal("removed personal rule")
	}
	session := DirectSession{PortalURL: "https://ai.example.org", KeyRef: "test", MCPConnectors: []DirectMCPConnector{
		{Slug: "corp", Command: "npx", Transport: "stdio"}, {Slug: "legacy", Command: "dws", Transport: "stdio"},
	}}
	if err := a.SaveDirectSession(session); err != nil {
		t.Fatal(err)
	}
	if a.checkClientConnected(home, "cursor", gateway, "", nil) {
		t.Fatal("personal MCP counted as YUE")
	}
	writeTestFile(t, path, []byte(`{"mcpServers":{"corp":{"command":"npx"}}}`))
	if !a.checkClientConnected(home, "cursor", gateway, "", nil) {
		t.Fatal("real MCP missing")
	}
}

func TestConfigBackupHistoryAndRecovery(t *testing.T) {
	a, home := newDirectTestAgent(t)
	path := filepath.Join(home, ".gemini", "settings.json")
	original := []byte(" {\"theme\":\"light\"} \n")
	writeTestFile(t, path, original)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		_, err := a.ApplyClientSyncWithCredentials(ctx, "gemini_cli", SyncCredentials{GatewayURL: "https://gateway/v1", APIKey: "secret", Model: []string{"first", "second", "third"}[i]})
		if err != nil {
			t.Fatal(err)
		}
	}
	files, err := filepath.Glob(path + ".yue.*.bak")
	if err != nil || len(files) != 3 {
		t.Fatalf("backup files %v: %v", files, err)
	}
	rec := a.loadMultiClientLedger().Clients["gemini_cli"]
	if len(rec.Files) != 1 || rec.Files[0].BackupPath != firstConfigBackup(path) {
		t.Fatalf("lost original: %+v", rec)
	}
	for _, name := range files {
		if !regexp.MustCompile(`settings\.json\.yue\.[0-9]{8}-[0-9]{6}(-[1-9][0-9]*)?\.bak$`).MatchString(name) {
			t.Errorf("bad backup: %s", name)
		}
	}
	if ok, _, err := a.RestoreClientSync(ctx, "gemini_cli"); !ok || err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, original) {
		t.Fatalf("not original: %s", got)
	}
	for _, suffix := range []string{".yue.bak", ".yue.20261224-123456.bak", ".yue.20261224-123456-2.bak"} {
		writeTestFile(t, path+suffix, original)
		writeTestFile(t, path, []byte("{}"))
		st := a.inspectSingleClient(ctx, home, "gemini_cli", "", "", nil)
		if !st.HasBackup {
			t.Fatalf("missed backup %s", suffix)
		}
		if ok, _, err := a.RestoreClientSync(ctx, "gemini_cli"); !ok || err != nil {
			t.Fatalf("restore %s: %v", suffix, err)
		}
		if got, _ := os.ReadFile(path); !bytes.Equal(got, original) {
			t.Fatalf("not original: %s", got)
		}
	}
}
