package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestV106OfficeCLIPresetsCanonicalContract(t *testing.T) {
	for _, tc := range []struct{ preset, cmd, pkg, dir, auth string }{
		{"feishu_cli", "lark-cli", "@larksuite/cli", ".lark", "lark-cli auth login"},
		{"dingtalk_cli", "dws", "dingtalk-workspace-cli", ".dws", "dws auth login"},
		{"wecom_cli", "wecom-cli", "@wecom/cli", ".wecom-cli", "wecom-cli auth init"},
	} {
		t.Run(tc.preset, func(t *testing.T) {
			install, auth := "npm install -g "+tc.pkg, tc.auth
			c := LocalConnectorStatus{Preset: tc.preset}
			applyOfficeDefaults(&c)
			for _, got := range []LocalConnectorStatus{officeDefaults[tc.preset], c} {
				if got.Preset != tc.preset || got.Command != tc.cmd || got.Package != tc.pkg || got.InstallHint != install || got.AuthCommand != auth {
					t.Fatalf("unexpected preset %+v", got)
				}
			}
			a, _ := newWaveCatalog(t)
			writeTestFile(t, filepath.Join(a.HomeDir, tc.dir, "auth.json"), []byte(`{"token":"test"}`))
			a.office.lookPath = func(name string) (string, error) {
				if name == "npm" {
					return name, nil
				}
				return "", os.ErrNotExist
			}
			var calls []string
			a.office.read = func(_ context.Context, name string, args ...string) ([]byte, error) {
				return mockOfficeResponse(t, name, args, true)
			}
			a.office.run = func(_ context.Context, _ bool, name string, args ...string) (string, error) {
				calls = append(calls, name+" "+strings.Join(args, " "))
				return "", nil
			}
			const path = "/api/office-cli/setup"
			id := waveGUI(t, a, "POST", path, fmt.Sprintf(`{"preset":" %s "}`, strings.ToUpper(tc.preset)), 202)["job_id"].(string)
			waitWave(t, func() bool { return waveGUI(t, a, "GET", path+"?job="+id, "", 200)["done"] == true })
			a.office.mu.Lock()
			defer a.office.mu.Unlock()
			if a.office.latest[tc.preset] != id || a.office.jobs[id].State != "done" || !slices.Equal(calls, []string{install}) {
				t.Fatal(calls, a.office.jobs)
			}
		})
	}
}

func TestV106DirectLogoutScrubsSyncedTokensAndBackups(t *testing.T) {
	const token = "yue_sk_v106_revoked_token_9876543210"
	a, home := newDirectTestAgent(t)
	t.Setenv("YUE_SKILL_SYNC_INTERVAL", "off")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	ctx := context.Background()
	a.Client.Transport = handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("missing authentication")
		}
		json.NewEncoder(w).Encode(DirectBootstrapData{DefaultModel: "demo"})
	})}
	read := func(p string) string {
		t.Helper()
		b, e := os.ReadFile(p)
		if e != nil {
			t.Fatal(e)
		}
		return string(b)
	}
	codex := filepath.Join(home, ".codex", "config.toml")
	settings := filepath.Join(home, ".claude", "settings.json")
	claude := filepath.Join(home, ".claude.json")
	cursor := filepath.Join(home, ".cursor", "mcp.json")
	originals := map[string]string{
		codex: `# personal comment
[model_providers.personal]
name = "private provider"
[mcp_servers.mine]
command = "local-tool"
`,
		settings: `{"theme":"dark","env":{"PERSONAL":"keep-me"}}`,
		claude:   `{"projects":{"project-a":{}},"mcpServers":{"mine":{"command":"private-claude"}}}`,
		cursor:   `{"mcpServers":{"mine":{"command":"private-cursor"}}}`,
	}
	for p, s := range originals {
		writeTestFile(t, p, []byte(s))
	}
	personal := []string{codex + ".bak", settings + ".personal.bak", cursor + ".orig"}
	for _, p := range personal {
		writeTestFile(t, p, []byte("personal "+token))
	}
	if _, err := a.DirectConnectWithKey(ctx, "https://work.example.org", false, token); err != nil {
		t.Fatal(err)
	}
	creds := SyncCredentials{GatewayURL: "https://work.example.org/gateway/v1", APIKey: token, Model: "demo", SkipSkillSync: true, Connectors: hydrateProxiedConnectorHeaders([]ConnectorDescriptor{{Slug: "team", Proxied: true, Transport: "http", EndpointURL: "https://work.example.org/mcp"}}, token)}
	ids := []string{"codex", "claude_code", "cursor"}
	for range 2 {
		for _, id := range ids {
			if _, err := a.ApplyClientSyncWithCredentials(ctx, id, creds); err != nil {
				t.Fatal(err)
			}
		}
	}
	before, err := a.readMultiClientLedger()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		for _, f := range before.Clients[id].Files {
			if len(f.ResyncBackups) != 1 || !strings.Contains(read(f.ResyncBackups[0]), token) || !strings.Contains(read(f.Path), token) {
				t.Fatal("missing synced credential", f.Path)
			}
		}
	}
	writeTestFile(t, codex, []byte("# later comment\nuser_choice = true\n"+read(codex)))
	writeTestFile(t, settings, []byte(strings.Replace(read(settings), "{", `{"later":9007199254740993,`, 1)))
	writeTestFile(t, cursor+".yue.bak", []byte(token))
	if err := a.DirectLogout(); err != nil {
		t.Fatal(err)
	}
	if a.HasDirectSession() {
		t.Fatal("still logged in")
	}
	after, err := a.readMultiClientLedger()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		rec := after.Clients[id]
		if rec == nil || rec.Applied || len(rec.Files) != len(before.Clients[id].Files) {
			t.Fatal(id, rec)
		}
		for i, f := range rec.Files {
			old := before.Clients[id].Files[i]
			if f.BackupPath != old.BackupPath || read(old.BackupPath) != originals[f.Path] || len(f.ResyncBackups) != 0 || !fileMissing(old.ResyncBackups[0]) {
				t.Errorf("incorrect backup state %+v", f)
			}
		}
	}
	for p, want := range map[string][]string{
		codex:    {"# personal comment", "model_providers.personal", "private provider", "mcp_servers.mine", "local-tool", "# later comment", "user_choice = true"},
		settings: {"dark", "PERSONAL", "keep-me", "later", "9007199254740993"},
		claude:   {"project-a", "mine", "private-claude"}, cursor: {"mine", "private-cursor"},
	} {
		got := read(p)
		for _, s := range want {
			if !strings.Contains(got, s) {
				t.Errorf("%s lost %s", p, s)
			}
		}
		if strings.Contains(got, token) {
			t.Error("live secret", p)
		}
		entries, err := os.ReadDir(filepath.Dir(p))
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			candidate := filepath.Join(filepath.Dir(p), entry.Name())
			if strings.HasPrefix(candidate, p+".yue.") && strings.HasSuffix(candidate, ".bak") && strings.Contains(read(candidate), token) {
				t.Error("backup secret", candidate)
			}
		}
	}
	for _, p := range personal {
		if read(p) != "personal "+token {
			t.Error("personal backup changed", p)
		}
	}
}

func TestV106LogoutWithoutLedger(t *testing.T) {
	a, home := newDirectTestAgent(t)
	t.Setenv("APPDATA", home)
	configs := map[string]string{
		"qwen_code":     `{"OPENAI_API_KEY":"yue_sk_abcdef123","env":{"OPENAI_API_KEY":"yue_sk_abcdef123","OTHER":"personal"}}`,
		"gemini_cli":    `{"env":{"GEMINI_API_KEY":"yue_sk_abcdef123","OPENAI_API_KEY":"yue_sk_abcdef123","OTHER":"personal"}}`,
		"opencode":      `{"provider":{"yue":{"options":{"apiKey":"yue_sk_abcdef123"}}},"mcp":{"mine":{"environment":{"KEY":"Bearer yue_sk_abcdef123","OTHER":"personal"}}}}`,
		"cherry_studio": `{"provider":{"apiKey":"yue_sk_abcdef123","name":"personal"}}`,
	}
	path := func(id string) string { return a.pathsForClient(home, id).configFiles[0] }
	for id, raw := range configs {
		writeTestFile(t, path(id), []byte(raw))
	}
	writeTestFile(t, path("cursor"), []byte("invalid unrelated JSON"))
	if err := a.scrubDirectLogoutCredentials("", "yue_sk_abcdef****"); err != nil {
		t.Fatal(err)
	}
	for id := range configs {
		b, err := os.ReadFile(path(id))
		if err != nil || !json.Valid(b) || strings.Contains(string(b), "yue_sk_") || !strings.Contains(string(b), "personal") {
			t.Errorf("incorrect cleanup for %s: %v", id, err)
		}
	}
	if !fileMissing(a.multiClientLedgerPath()) {
		t.Fatal("created ledger during logout")
	}
}
