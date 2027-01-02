package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Use normal HTTP requests and handlers without requiring a listening port.
type handlerTransport struct{ http.Handler }

func (h handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec.Result(), nil
}

func writeTestFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestOfficeToolsExcludedFromAllClients(t *testing.T) {
	a, home := newDirectTestAgent(t)
	disabled := false
	tool := DirectMCPConnector{
		Kind: "CLI_TOOL", Preset: "dingtalk_cli", Slug: "ding", AuthMode: "per_user",
		InstallHint: "install", AuthCommand: "login", DocsURL: "https://example.org", Proxied: true, Transport: "stdio", Command: "dws",
	}
	c := tool.ToDescriptor()
	if !tool.IsCLITool() || !c.IsCLITool() || c.Kind != tool.Kind || c.Preset != tool.Preset || c.AuthMode != tool.AuthMode ||
		c.InstallHint != tool.InstallHint || c.AuthCommand != tool.AuthCommand || c.DocsURL != tool.DocsURL || !c.Proxied {
		t.Fatalf("lost metadata: %+v", c)
	}
	boot := DirectBootstrapData{
		CLITools: []DirectMCPConnector{tool, {Slug: "off", Enabled: &disabled}},
		MCPConnectors: []DirectMCPConnector{
			{Slug: "legacy", Preset: tool.Preset, Command: "dws", Transport: "stdio"},
			{Slug: "ding", Kind: "cli_tool", Command: "node", Transport: "stdio"},
			{Slug: "real-server", Command: "npx", Transport: "stdio"},
		},
	}
	var session DirectSession
	applyBootstrapToSession(&session, boot, "")
	if len(session.EnabledCLITools()) != 1 || len(session.EnabledConnectorDescriptors()) != 1 {
		t.Fatalf("deduplication failed: %+v", session)
	}
	connectors := session.EnabledConnectorDescriptors()
	for _, cmd := range []string{"npx", "uvx", "node"} {
		if isCLIToolConnector("mcp", "", "stdio", cmd) {
			t.Errorf("real stdio %s filtered", cmd)
		}
	}
	for _, cmd := range []string{"dws", "lark", "lark-cli", "feishu", "feishu-cli", "wecom-cli"} {
		cc := ConnectorDescriptor{Slug: "office-" + cmd, Transport: "StDiO", Command: cmd}
		if !cc.IsCLITool() || codexMCPServerTable(cc, nil) != nil || isCLIToolConnector("", "", "http", cmd) {
			t.Errorf("bad classification %s", cmd)
		}
		connectors = append(connectors, cc)
	}
	for _, preset := range []string{"dingtalk_cli", "feishu_cli", "wecom_cli", ""} {
		cc := ConnectorDescriptor{Slug: "office-" + preset, Preset: preset, Command: "node", Transport: "stdio"}
		if preset == "" {
			cc.Kind = "CLI_TOOL"
		}
		if !cc.IsCLITool() {
			t.Fatal(cc)
		}
		connectors = append(connectors, cc)
	}
	creds := SyncCredentials{GatewayURL: "https://ai.example.com/v1", APIKey: "key", Connectors: connectors}
	profiles := buildSixClientProfiles(creds.GatewayURL, "org", "", "", nil, "key", connectors, nil)
	if len(profiles) != 7 || len(SupportedClientIDs) != 7 {
		t.Fatal("missing client")
	}
	for _, id := range SupportedClientIDs {
		t.Run(id, func(t *testing.T) {
			profile := profiles[id]
			export := profile.ConfigSnippet + profile.MCPSnippet
			if strings.Contains(export, "office-") || !strings.Contains(export, "npx") {
				t.Fatalf("export: %s", export)
			}
			if _, err := a.ApplyClientSyncWithCredentials(context.Background(), id, creds); err != nil {
				t.Fatal(err)
			}
			var config []byte
			for _, path := range a.pathsForClient(home, id).configFiles {
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				config = append(config, raw...)
			}
			if bytes.Contains(config, []byte("office-")) || !bytes.Contains(config, []byte("npx")) {
				t.Fatalf("wrote bad MCP: %s", config)
			}
			if got := a.loadMultiClientLedger().Clients[id].SyncedMCPKeys; !slices.Equal(got, []string{"real-server"}) {
				t.Fatal(got)
			}
		})
	}
}

func TestOfficeProbeUsesTenantAndRealCredentials(t *testing.T) {
	a, home := newDirectTestAgent(t)
	g := LocalGUI{agent: a}
	ctx := context.Background()
	items := g.probeLocalConnectors(ctx)
	if len(items) != 1 || items[0].Preset != "dingtalk_cli" || items[0].ServerBound {
		t.Fatalf("logged out: %+v", items)
	}
	t.Setenv("PATH", filepath.Join(home, ".local", "bin"))
	for _, name := range []string{"dws", "lark-cli", "wecom-cli"} {
		path := filepath.Join(home, ".local", "bin", name)
		writeTestFile(t, path, []byte("test"))
		if err := os.Chmod(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	boot := DirectBootstrapData{}
	var rows []map[string]any
	a.Client.Transport = handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/client/bootstrap":
			_ = json.NewEncoder(w).Encode(boot)
		case "/api/v1/client/connector-status":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": rows})
		default:
			t.Errorf("unexpected call %s", r.URL)
		}
	})}
	if _, err := a.DirectConnectWithKey(ctx, "https://ai.example.org", false, "yue_sk_unit_test"); err != nil {
		t.Fatal(err)
	}
	if got := g.probeLocalConnectors(ctx); len(got) != 1 || got[0].Preset != "dingtalk_cli" {
		t.Fatal(got)
	}
	boot.CLITools = []DirectMCPConnector{{Preset: "dingtalk_cli", Slug: "ding", Command: "dws", Proxied: true}}
	boot.MCPConnectors = []DirectMCPConnector{{Preset: "dingtalk_cli", Command: "dws", Slug: "old", Transport: "stdio"}}
	rows = []map[string]any{{"slug": "ding", "preset": "dingtalk_cli", "status": "ready", "connector_id": "123"}}
	if _, err := a.DirectBootstrap(ctx); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".dws")
	if err := os.MkdirAll(filepath.Join(dir, "cache"), 0700); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(dir, ".DS_Store"), []byte("token: ignored"))
	writeTestFile(t, filepath.Join(dir, "random.log"), []byte("token: ignored"))
	writeTestFile(t, filepath.Join(home, "real.json"), []byte(`{"token":"symlink"}`))
	if err := os.Symlink(filepath.Join(home, "real.json"), filepath.Join(dir, "credentials.json")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		raw   string
		ready bool
	}{
		{"", false}, {"{}", false}, {"[]", false}, {`{"access_token":""}`, false}, {`{"token":"","profile":"A"}`, false},
		{`{"ok":false,"nested":[0,null,""]}`, false}, {`"value"`, false}, {`{"ok":true}`, true},
		{`{"access_token":"tok_123"}`, true}, {`[{"refresh_token":"tok"}]`, true}, {`{"token":"","api_key":"valid"}`, true},
	} {
		writeTestFile(t, filepath.Join(dir, "profile.json"), []byte(tc.raw))
		got := g.probeLocalConnectors(ctx)
		if len(got) != 1 || got[0].ConnectorID != "123" || got[0].InstallHint != "npm install -g dingtalk-workspace-cli" ||
			got[0].AuthCommand != "dws auth login" || !got[0].Proxied || got[0].DocsURL == "" || !got[0].Installed ||
			(tc.ready && got[0].Status != "ready") || (!tc.ready && got[0].Status != "needs_auth") {
			t.Errorf("profile %s: %+v", tc.raw, got)
		}
	}
	boot.CLITools = []DirectMCPConnector{{Preset: "feishu_cli", Slug: "fly", InstallHint: "custom install"}}
	boot.MCPConnectors = nil
	rows = []map[string]any{{"slug": "corp", "command": "wecom-cli", "transport": "stdio"}}
	if _, err := a.DirectBootstrap(ctx); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(home, ".lark-cli", "profile.yaml"), []byte("# key: ignored\ntoken: ''\n"))
	writeTestFile(t, filepath.Join(home, ".config", "wecom-cli", "config.toml"), []byte("token = \"ok\"\n"))
	got := g.probeLocalConnectors(ctx)
	if len(got) != 2 || got[0].Command != "lark-cli" || got[0].Status != "needs_auth" || got[0].InstallHint != "custom install" ||
		got[1].Preset != "wecom_cli" || got[1].Status != "ready" {
		t.Fatal(got)
	}
	writeTestFile(t, filepath.Join(home, ".lark-cli", "account"), []byte("user: abc"))
	if got := g.probeLocalConnectors(ctx); got[0].Status != "ready" {
		t.Fatal(got)
	}
}

func TestMaskedConnectorEnvRoundTrip(t *testing.T) {
	for secret, want := range map[string]string{"sk-12345678901234": "sk-***1234", "secret123456": "se***3456", "abc": "****", "1234": "****", "12345": "***45", "12345678": "***78"} {
		if got := maskSecretValue(secret); got != want {
			t.Errorf("mask=%s, want=%s", got, want)
		}
	}
	a, _ := newDirectTestAgent(t)
	const secret = "secret123456"
	a.Client.Transport = handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := DirectMCPConnector{Slug: "private", Transport: "http", Endpoint: "https://example.org", Headers: map[string]string{"Authorization": secret}}
		_ = json.NewEncoder(w).Encode(DirectBootstrapData{MCPConnectors: []DirectMCPConnector{c}, CLITools: []DirectMCPConnector{c}})
	})}
	if _, err := a.DirectConnectWithKey(context.Background(), "https://ai.example.org", false, "yue_sk_unit_secret"); err != nil {
		t.Fatal(err)
	}
	if err := a.SaveConnectorEnv(map[string]map[string]string{"real": {"KEY": secret}}); err != nil {
		t.Fatal(err)
	}
	g := LocalGUI{agent: a, token: "gui-private-token"}
	h := g.Handler()
	for _, path := range []string{"/api/state", "/api/clients", "/api/connector-env"} {
		r := httptest.NewRequest("GET", path, nil)
		if path == "/api/connector-env" {
			r = httptest.NewRequest("POST", path, strings.NewReader(`{"connector_env":{"real":{"KEY":"se***3456","NEW":"new-value"}}}`))
		}
		r.Header.Set("X-YUE-GUI-Token", g.token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		raw := rec.Body.String()
		if rec.Code != 200 || strings.Contains(raw, secret) || strings.Contains(raw, g.token) || (r.Method == "GET" && !strings.Contains(raw, "se***3456")) {
			t.Fatalf("unexpected response for %s", path)
		}
	}
	if s, err := a.LoadDirectSession(); err != nil || s.MCPConnectors[0].Headers["Authorization"] != secret {
		t.Fatal("viewing state removed sync credentials")
	}
	if got := a.LoadConnectorEnv()["real"]; got["KEY"] != secret || got["NEW"] != "new-value" {
		t.Fatal("secret was overwritten")
	}
}
