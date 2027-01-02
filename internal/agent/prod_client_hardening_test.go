package agent

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/pelletier/go-toml/v2"
)

// The CLI opens its own Agent. Exercise that path with a shared in-memory
// portal, checking the version even for downloads and best-effort requests.
type hardeningPortal struct {
	*waveCatalog
	boot    DirectBootstrapData
	denied  string
	catalog *skillCatalog
	seen    map[string]int
}

func hardeningFixture(t *testing.T) (*cliFixture, *hardeningPortal) {
	t.Helper()
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	t.Setenv("YUE_NO_META_SKILL", "")
	t.Setenv("YUE_NO_CLI_ALLOWLIST", "")
	t.Setenv(bridgePortEnvVar, "0")
	t.Setenv("YUE_SKILL_SYNC_INTERVAL", "off")
	a, c := newWaveCatalog(t)
	t.Setenv("USERPROFILE", a.HomeDir)
	p := &hardeningPortal{waveCatalog: c, seen: map[string]int{}, boot: DirectBootstrapData{
		DefaultModel: "demo", Models: []DirectModel{{ID: "demo"}},
		MCPConnectors: []DirectMCPConnector{{Slug: "team", Name: "Team", Endpoint: "https://work.example.org/mcp", Proxied: true}},
	}}
	old := makeAgentHTTPClient
	makeAgentHTTPClient = func() *http.Client {
		return &http.Client{Transport: handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path := r.URL.Path
			if r.Header.Get("X-YUE-Client-Version") != protocol.ProductVersion {
				t.Errorf("%s missing client version", path)
			}
			p.seen[path]++
			if p.denied == path {
				w.WriteHeader(401)
				return
			}
			switch path {
			case "/api/v1/client/bootstrap":
				json.NewEncoder(w).Encode(p.boot)
			case "/api/v1/client/skills":
				if p.catalog != nil {
					json.NewEncoder(w).Encode(p.catalog)
					return
				}
				c.ServeHTTP(w, r)
			case "/api/v1/client/skills/push", "/api/v1/client/connectors", "/test-call":
				io.WriteString(w, `{}`)
			case "/gateway/v1/models":
				io.WriteString(w, `{"data":[{"id":"demo"}]}`)
			case "/api/v1/client/budget":
				io.WriteString(w, `{"unlimited":true}`)
			default:
				c.ServeHTTP(w, r)
			}
		})}}
	}
	a.Client = makeAgentHTTPClient()
	t.Cleanup(func() { makeAgentHTTPClient = old; a.DirectLogout(); a.Close() })
	f := &cliFixture{a: a, home: a.HomeDir}
	f.json(t, 0, "--state-dir", a.Dir, "login", "--portal", waveOrigin, "--api-key", waveKey, "--json")
	return f, p
}

func requireAbsent(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("expected removed %s, got %v", path, err)
		}
	}
}

func TestProdSignatureTrust(t *testing.T) {
	f, p := hardeningFixture(t)
	a := f.a
	old := protocol.EmbeddedTrustRoot
	defer func() { protocol.EmbeddedTrustRoot = old }()
	key, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	attacker, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	pin := base64.StdEncoding.EncodeToString(key)
	injected := base64.StdEncoding.EncodeToString(attacker)
	sk := DirectRemoteSkill{ID: "weekly", Slug: "weekly", Version: "1", SHA256: protocol.SHA(p.archives[1])}
	session, err := a.LoadDirectSession()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []string{"single", "list", "embedded", "catalog", "skill", "injected-skill", "injected-catalog"} {
		t.Run(tc, func(t *testing.T) {
			s := session
			protocol.EmbeddedTrustRoot = ""
			p.catalog = &skillCatalog{Skills: []DirectRemoteSkill{sk}}
			switch tc {
			case "single":
				s.SigningPublicKeyB64 = pin
			case "list":
				s.SigningPublicKeysB64 = []string{" ", pin, " " + pin + " "}
			case "embedded":
				protocol.EmbeddedTrustRoot = " " + pin + " "
			case "catalog":
				p.catalog.SigningPublicKeysB64 = []string{pin}
			case "skill":
				p.catalog.Skills[0].SigningPublicKeyB64 = pin
			default:
				s.SigningPublicKeyB64 = pin
				if tc == "injected-skill" {
					p.catalog.Skills[0].SigningPublicKeyB64 = injected
				} else {
					p.catalog.SigningPublicKeysB64 = []string{injected}
				}
				p.catalog.Skills[0].Ed25519Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(priv, p.archives[1]))
			}
			if err := a.SaveDirectSession(s); err != nil {
				t.Fatal(err)
			}
			if _, err := a.DirectBootstrap(t.Context()); err != nil {
				t.Fatal(err)
			}
			if _, err := a.DirectInstallSkill(t.Context(), "weekly", []string{"codex"}); !errors.Is(err, errSkillSignature) {
				t.Fatalf("expected SKILL_SIGNATURE_INVALID, got %v", err)
			}
			requireAbsent(t, waveDir(a))
		})
	}
}

func TestProdSyncAuth(t *testing.T) {
	for _, path := range []string{"/api/v1/client/bootstrap", "/api/v1/client/skills", "/api/v1/client/skills/weekly/bundle.zip"} {
		t.Run(path, func(t *testing.T) {
			f, p := hardeningFixture(t)
			before := waveRead(t, f.a.directSessionFile())
			codex := filepath.Join(f.home, ".codex/config.toml")
			writeTestFile(t, codex, []byte("# original"))
			p.denied = path
			got := f.json(t, 2, "sync", "--clients", "codex,claude_code,cursor", "--model", "new", "--mcp=false", "--json")
			if got["code"] != "UNAUTHORIZED" {
				t.Fatal(got)
			}
			if strings.HasSuffix(path, "bootstrap") {
				if waveRead(t, codex) != "# original" || waveRead(t, f.a.directSessionFile()) != before {
					t.Fatal("revoked PAT mutated local files")
				}
				requireAbsent(t, filepath.Join(f.home, ".claude/settings.json"), filepath.Join(f.home, ".cursor/mcp.json"), f.a.multiClientLedgerPath())
			}
		})
	}
}

func TestProdCleanupAndUnlink(t *testing.T) {
	for _, mode := range []string{"cleanup", "missing-backup", "unlink", "unlink-no-key"} {
		t.Run(mode, func(t *testing.T) {
			f, _ := hardeningFixture(t)
			a, home := f.a, f.home
			a.HomeDir = ""
			f.home = ""
			files := map[string]string{
				".codex/config.toml":             "# personal\ncustom = true\n[mcp_servers.personal]\ncommand='keep'\n",
				".claude/settings.json":          `{"custom":"personal","permissions":{"allow":["Read(*)","Bash(yue status:*)"]}}`,
				".claude.json":                   `{"mcpServers":{"personal":{"command":"keep"}}}`,
				".cursor/mcp.json":               `{"mcpServers":{"personal":{"command":"keep"}}}`,
				".qwen/settings.json":            `{"env":{"personal":"keep"}}`,
				".config/opencode/opencode.json": `{"provider":{"personal":{"name":"keep"}}}`,
				".gemini/settings.json":          `{"env":{"personal":"keep"}}`,
			}
			for path, body := range files {
				writeTestFile(t, filepath.Join(home, path), []byte(body))
			}
			for range 2 {
				f.json(t, 0, "sync", "--clients", "codex,claude_code,cursor,qwen_code,opencode,gemini_cli", "--json")
			}
			missing := mode == "missing-backup" || mode == "unlink-no-key"
			ledger := a.loadMultiClientLedger()
			if missing {
				for _, rec := range ledger.Clients {
					for _, file := range rec.Files {
						if err := os.Remove(file.BackupPath); err != nil {
							t.Fatal(err)
						}
					}
				}
			}
			cred := filepath.Join(a.Dir, "credentials.json")
			if runtime.GOOS == "linux" && !strings.Contains(waveRead(t, cred), waveKey) {
				t.Fatal("missing fallback credential")
			}
			requireAbsent(t, filepath.Join(home, "xdg/YueWorkbench/credentials.json"))
			if mode == "unlink-no-key" {
				s, err := a.LoadDirectSession()
				if err != nil {
					t.Fatal(err)
				}
				if err := a.deleteToken(s.KeyRef, directAPIKeyKind); err != nil {
					t.Fatal(err)
				}
			}
			skill := filepath.Join(home, ".cursor/skills/weekly/SKILL.md")
			meta := filepath.Join(home, ".codex/skills", metaSkillSlug)
			rule := filepath.Join(home, ".cursor/rules/weekly.mdc")
			for _, path := range []string{skill, rule, meta, codexRulesPath(home)} {
				if _, err := os.Stat(path); err != nil {
					t.Fatal(err)
				}
			}
			if strings.HasPrefix(mode, "unlink") {
				if got := f.json(t, 0, "unlink", "--json"); got["unlinked"] != true {
					t.Fatal(got)
				}
				if _, err := os.Stat(skill); err != nil {
					t.Fatal(err)
				}
			} else {
				writeTestFile(t, skill, []byte("my edit"))
				writeTestFile(t, filepath.Join(home, ".claude/skills/broken", directSkillMetaFile), []byte("{"))
				res := f.json(t, 4, "cleanup", "--confirm-clean-managed", "--json")
				result := res["result"].(cliObject)
				if res["code"] != "CLEANUP_RETAINED" || result["Bound"] != true || result["Credentials"] != true || result["Config"].(float64) < 8 || result["Retained"].(float64) != 2 || result["Skills"].(float64) != 12 {
					t.Fatal(res)
				}
				if waveRead(t, skill) != "my edit" || !strings.Contains(waveRead(t, rule), cursorRuleMarker("weekly")) {
					t.Fatal("lost local edit or cursor rule")
				}
				requireAbsent(t, meta, filepath.Join(home, ".codex/skills/weekly"), filepath.Join(home, ".claude/skills/weekly"))
			}
			requireAbsent(t, a.directSessionFile(), cred, codexRulesPath(home))
			for rel, orig := range files {
				path := filepath.Join(home, rel)
				body := waveRead(t, path)
				if !strings.Contains(body, "personal") || strings.Contains(body, "yue_sk_") || strings.Contains(body, "team") || strings.Contains(body, "yue skills") || (!missing && body != orig) {
					t.Errorf("failed to restore %s", rel)
				}
				if rel == ".claude/settings.json" && !strings.Contains(body, "Bash(yue status:*)") {
					t.Fatal("removed pre-existing grant")
				}
				if backups, _ := filepath.Glob(path + ".yue.*bak"); len(backups) != 0 {
					t.Fatal(backups)
				}
			}
		})
	}
}

func TestProdRestoreAndCount(t *testing.T) {
	f, p := hardeningFixture(t)
	root := codexSkillsDir(f.home)
	personal := filepath.Join(root, "personal", "SKILL.md")
	collision := filepath.Join(root, "weekly", "SKILL.md")
	writeTestFile(t, personal, []byte("mine"))
	writeTestFile(t, collision, []byte("original"))
	if _, err := f.a.DirectInstallSkill(t.Context(), "weekly", []string{"codex"}); err != nil {
		t.Fatal(err)
	}
	p.catalog = &skillCatalog{Skills: []DirectRemoteSkill{
		{ID: "weekly", Slug: "weekly", Version: "1", IsDefault: true},
		{ID: "weekly", Slug: "another", Version: "1", IsDefault: true},
		{ID: "weekly", Slug: "edited", Version: "1", IsDefault: true},
	}}
	for _, args := range [][]string{{"sync", "codex", "--json"}, {"sync", "codex", "--json"}, {"clients", "--json"}, {"status", "--json"}} {
		data := f.json(t, 0, args...)
		found := false
		for _, row := range data["clients"].([]any) {
			client := row.(cliObject)
			if client["id"] == "codex" {
				found = true
				if client["synced_skills"] != float64(4) {
					t.Fatal(args, client)
				}
			}
		}
		if !found {
			t.Fatal("codex missing")
		}
	}
	ledger := f.a.loadMultiClientLedger()
	if len(ledger.Clients["codex"].SkillDirs) != 4 {
		t.Fatal("ledger incomplete")
	}
	ledger.Clients["codex"].SkillDirs = nil
	if err := f.a.saveMultiClientLedger(ledger); err != nil {
		t.Fatal(err)
	}
	edited := filepath.Join(root, "edited", "SKILL.md")
	writeTestFile(t, edited, []byte("edit"))
	stage := f.a.stagedSkill("codex", "another")
	writeTestFile(t, filepath.Join(stage, "SKILL.md"), []byte("staged"))
	f.json(t, 0, "restore", "codex", "--json")
	requireAbsent(t, filepath.Join(root, metaSkillSlug), filepath.Join(root, "another"), stage)
	if waveRead(t, personal) != "mine" || waveRead(t, collision) != "original" || waveRead(t, edited) != "edit" {
		t.Fatal("personal skill or edit lost")
	}
}

func TestProdCodexComments(t *testing.T) {
	const head = `# top header comment
'model' = "old" # inline comment
custom = """
[mcp_servers.team]
# text, not a comment
"""
`
	const tail = `# personal provider comment
[model_providers.personal]
name = 'personal' # name comment
[mcp_servers.personal]
command = "keep" # trailing comment
`
	for name, extra := range map[string]string{
		"plain": "",
		"parent": `[model_providers]
"yue" = {name="obsolete"}
[mcp_servers]
team = {command="old"}
`,
		"dotted": `model_providers . 'yue'.name = 'old'
mcp_servers.team.command = 'old'
`,
		"quoted": `[ "model_providers" . 'yue' . http_headers ]
Authorization = '''
[mcp_servers.personal]
'''
[mcp_servers."team".env]
FOO='obsolete'
`,
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := hardeningFixture(t)
			path := filepath.Join(f.home, ".codex/config.toml")
			writeTestFile(t, path, []byte(head+extra+tail))
			for i, model := range []string{"first", `second"model`} {
				f.json(t, 0, "sync", "codex", "--model", model, fmt.Sprintf("--mcp=%t", i == 0), "--json")
				body := waveRead(t, path)
				for _, comment := range []string{"# top header comment", "# inline comment", tail, "# text, not a comment"} {
					if !strings.Contains(body, comment) {
						t.Errorf("lost %q on pass %d", comment, i)
					}
				}
				var doc cliObject
				if err := toml.Unmarshal([]byte(body), &doc); err != nil {
					t.Fatal(err)
				}
				provider := doc["model_providers"].(cliObject)["yue"].(cliObject)
				mcp := doc["mcp_servers"].(cliObject)
				if doc["model"] != model || doc["model_provider"] != "yue" || provider["http_headers"].(cliObject)["Authorization"] != "Bearer "+waveKey || provider["wire_api"] != "responses" || mcp["personal"] == nil || (mcp["team"] != nil) != (i == 0) {
					t.Fatalf("incorrect TOML on pass %d", i)
				}
			}
		})
	}
}

func TestProdVersionAdvisoryAndHeaders(t *testing.T) {
	f, p := hardeningFixture(t)
	a := f.a
	a.State.Portal = waveOrigin
	if _, err := a.callAccept(t.Context(), "GET", "/test-call", waveKey, "application/json", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	f.json(t, 0, "sync", "codex", "--json")
	writeTestFile(t, filepath.Join(f.home, "local", "SKILL.md"), []byte("# Local"))
	if _, err := a.DirectPushLocalSkill(t.Context(), filepath.Join(f.home, "local"), DirectPushSkillOptions{Slug: "local"}); err != nil {
		t.Fatal(err)
	}
	before := waveRead(t, a.directSessionFile())
	p.boot.ServerVersion = "9.1.0"
	p.boot.LatestClientVersion = "2.0.0"
	p.boot.DownloadURL = "https://work.example.org/download"
	for minVersion, code := range map[string]string{"9.0.0": "CLIENT_VERSION_UNSUPPORTED", "": "CLIENT_UPDATE_AVAILABLE"} {
		p.boot.MinClientVersion = minVersion
		for _, cmd := range []string{"doctor", "status"} {
			for _, flag := range []string{"--json", "--compact"} {
				result := f.json(t, 0, cmd, flag)
				advice, ok := result["version_advisory"].(cliObject)
				if !ok || advice["code"] != code || advice["severity"] != "warn" || advice["download_url"] != p.boot.DownloadURL {
					t.Fatal(result)
				}
				if cmd == "doctor" && flag == "--json" {
					if result["server"].(cliObject)["server_version"] != p.boot.ServerVersion || !strings.Contains(fmt.Sprint(result["issues"]), code) {
						t.Fatal(result)
					}
				}
			}
			human := f.run(t, 0, cmd)
			if !strings.Contains(human, p.boot.DownloadURL) || !strings.Contains(human, "升级") {
				t.Fatal(human)
			}
		}
	}
	if before != waveRead(t, a.directSessionFile()) {
		t.Fatal("read-only command wrote session")
	}
	for _, path := range []string{"/test-call", "/gateway/v1/models", "/api/v1/client/bootstrap", "/api/v1/client/skills", "/api/v1/client/skills/weekly/bundle.zip", "/api/v1/client/skills/activity", "/api/v1/client/skills/push"} {
		if p.seen[path] == 0 {
			t.Errorf("request not exercised %s", path)
		}
	}
	if compareSemVer("v1.10.0", "1.9.0") <= 0 || compareSemVer("1.0.0-rc.1", "1.0.0") >= 0 || safeDownloadURL("javascript:unsafe") != "" {
		t.Fatal("version or URL validation")
	}
}

func TestProdResolve(t *testing.T) {
	for _, mode := range []string{"--keep-local", "--use-company", "--fork-local"} {
		t.Run(mode, func(t *testing.T) {
			f, p := hardeningFixture(t)
			a := f.a
			waveSync(t, a)
			file := filepath.Join(waveDir(a), "SKILL.md")
			writeTestFile(t, file, []byte("# local"))
			p.version.Store(2)
			if len(waveSync(t, a).Conflicts) != 1 {
				t.Fatal("expected conflict")
			}
			f.json(t, 1, "skills", "resolve", "weekly", "--json")
			f.json(t, 1, "skills", "resolve", "weekly", "--keep-local", "--use-company", "--json")
			args := []string{"skills", "resolve", "weekly", mode, "--json"}
			if mode != "--keep-local" {
				args = append(args, "--targets", "codex")
			}
			if mode == "--fork-local" {
				args = append(args, "--compact")
			}
			got := f.json(t, 0, args...)
			if got["ok"] != true || got["slug"] != "weekly" || len(a.localConflicts()) != 0 {
				t.Fatal(got)
			}
			requireAbsent(t, a.stagedSkill("codex", "weekly"))
			if mode == "--keep-local" {
				if waveRead(t, file) != "# local" {
					t.Fatal("overwrote local")
				}
			} else if !strings.Contains(waveRead(t, file), "内容 2") {
				t.Fatal("company update missing")
			}
			if mode == "--fork-local" && !strings.Contains(waveRead(t, filepath.Join(codexSkillsDir(f.home), "weekly-mine/SKILL.md")), "# local") {
				t.Fatal("missing fork")
			}
		})
	}
}

func TestProdCredentialIsolation(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux fallback")
	}
	f, _ := hardeningFixture(t)
	a := f.a
	path := filepath.Join(a.Dir, "credentials.json")
	if key, err := a.DirectAPIKey(); err != nil || key != waveKey {
		t.Fatal("credential unavailable", err)
	}
	if err := a.storeToken("second", "model", "other"); err != nil {
		t.Fatal(err)
	}
	if err := a.DirectLogout(); err != nil {
		t.Fatal(err)
	}
	if data := waveRead(t, path); strings.Contains(data, waveKey) || !strings.Contains(data, "other") {
		t.Fatal("wrong credential deleted")
	}
	if err := a.deleteToken("second", "model"); err != nil {
		t.Fatal(err)
	}
	requireAbsent(t, path, filepath.Join(f.home, "xdg/YueWorkbench/credentials.json"))
	waveLogin(t, a, waveOrigin)
	writeTestFile(t, path, []byte("invalid JSON"))
	if err := a.DirectLogout(); err == nil || fileMissing(a.directSessionFile()) || waveRead(t, path) != "invalid JSON" {
		t.Fatal("silently discarded malformed credentials")
	}
}

func TestProdForbiddenBridge(t *testing.T) {
	f, _ := hardeningFixture(t)
	t.Setenv(bridgePortEnvVar, "18789")
	orig := localGUIClient
	defer func() { localGUIClient = orig }()
	probes := 0
	localGUIClient = &http.Client{Transport: handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/state" {
			w.WriteHeader(200)
			return
		}
		if r.URL.Host != "127.0.0.1:18789" || r.URL.Path != "/bridge/ping" {
			t.Errorf("unexpected URL %s", r.URL)
		}
		probes++
		w.WriteHeader(403)
		io.WriteString(w, `{"ok":false,"code":"BRIDGE_ORIGIN_FORBIDDEN"}`)
	})}}
	for i := range 2 {
		if i == 1 {
			if err := writeJSON(filepath.Join(f.a.Dir, guiStateFilename), GUIState{Origin: "http://127.0.0.1:12345", Token: protocol.Token()}); err != nil {
				t.Fatal(err)
			}
		}
		if b := f.json(t, 0, "doctor", "--json")["bridge"].(cliObject); b["listening"] != false || probes != 1 {
			t.Fatal(b, probes)
		}
	}
}

func TestProdURIActionFeedback(t *testing.T) {
	a, _ := newDirectTestAgent(t)
	g := &LocalGUI{agent: a, token: "gui-token", uriAction: &URIActionNotice{
		Action: "install-skill", Status: "login_required", Slug: "weekly", Message: "请登录 <weekly>",
	}}
	h := g.Handler()
	request := func(method, path, token string, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, path, nil)
		if token != "" {
			r.Header.Set("X-YUE-GUI-Token", token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got %d, want %d", method, path, w.Code, want)
		}
		return w.Body.String()
	}
	hasAction := func() bool {
		t.Helper()
		var state map[string]json.RawMessage
		if err := json.Unmarshal([]byte(request("GET", "/api/state", g.token, 200)), &state); err != nil {
			t.Fatal(err)
		}
		_, ok := state["uri_action"]
		return ok
	}

	const marker = `data-uri-action-ssr="1"`
	if strings.Contains(request("GET", "/", "", 200), marker) {
		t.Fatal("unauthenticated page exposed the launch notice")
	}
	page := request("GET", "/?token="+g.token, "", 200)
	if !strings.Contains(page, marker) || !strings.Contains(page, "请登录 &lt;weekly&gt;") {
		t.Fatal("missing escaped launch notice")
	}
	const dismiss = "/api/uri-action/dismiss"
	request("POST", dismiss, "", 401)
	request("POST", dismiss, "wrong-token", 401)
	legacy := httptest.NewRequest("POST", dismiss, nil)
	legacy.Header.Set("X-YUE-Local-Token", g.token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, legacy)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("dismiss with legacy header: got %d, want 401", w.Code)
	}
	if !hasAction() {
		t.Fatal("unauthenticated request cleared the notice")
	}
	var reply map[string]bool
	if err := json.Unmarshal([]byte(request("POST", dismiss, g.token, 200)), &reply); err != nil || !reply["ok"] {
		t.Fatalf("dismiss response: %v, %v", reply, err)
	}
	if hasAction() || strings.Contains(request("GET", "/?token="+g.token, "", 200), marker) {
		t.Fatal("dismissed notice still present")
	}
}

func TestProdColdURI(t *testing.T) {
	for _, status := range []string{"login_required", "installed", "conflict", "error"} {
		t.Run(status, func(t *testing.T) {
			f, p := hardeningFixture(t)
			t.Setenv("YUE_AGENT_NO_BROWSER", "")
			tab := "skills"
			switch status {
			case "login_required":
				tab = "clients"
				if err := f.a.DirectLogout(); err != nil {
					t.Fatal(err)
				}
			case "error":
				p.denied = "/api/v1/client/skills"
			case "conflict":
				waveSync(t, f.a)
				writeTestFile(t, filepath.Join(waveDir(f.a), "SKILL.md"), []byte("edit"))
				p.version.Store(2)
			}
			l := &waveListener{make(chan net.Conn), make(chan struct{})}
			origListen, origOpen, origClient := listenGUI, openURIWindow, localGUIClient
			defer func() { listenGUI, openURIWindow, localGUIClient = origListen, origOpen, origClient }()
			listenGUI = func(network, addr string) (net.Listener, error) { return l, nil }
			localGUIClient = &http.Client{Transport: &http.Transport{DialContext: l.dial, DisableKeepAlives: true}}
			opened := make(chan string, 1)
			openURIWindow = func(s string) error { opened <- s; return nil }
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			done := make(chan error, 1)
			go func() {
				done <- HandleYUEURI(ctx, f.a.Dir, "yue://install-skill?slug=weekly&targets=codex", false, false, io.Discard)
			}()
			defer func() {
				cancel()
				if err := <-done; err != nil {
					t.Error(err)
				}
			}()
			select {
			case link := <-opened:
				if !strings.Contains(link, "&tab="+tab) {
					t.Fatal("incorrect GUI tab")
				}
				state, ok := CheckRunningGUI(ctx, f.a.Dir)
				if !ok {
					t.Fatal("GUI did not launch")
				}
				resp, err := state.request(ctx, "GET", "/api/state", nil)
				if err != nil {
					t.Fatal(err)
				}
				var payload struct {
					Action URIActionNotice `json:"uri_action"`
				}
				err = json.NewDecoder(resp.Body).Decode(&payload)
				resp.Body.Close()
				if err != nil || payload.Action.Status != status || payload.Action.Slug != "weekly" || payload.Action.Message == "" {
					t.Fatal(payload, err)
				}
				page, err := localGUIClient.Get(link)
				if err != nil {
					t.Fatal(err)
				}
				raw, err := io.ReadAll(page.Body)
				page.Body.Close()
				if err != nil || !bytes.Contains(raw, []byte(payload.Action.Message)) {
					t.Fatal("missing visible notice", err)
				}
				if status == "installed" && fileMissing(filepath.Join(waveDir(f.a), "SKILL.md")) {
					t.Fatal("missing installed skill")
				}
			case <-ctx.Done():
				t.Fatal("GUI timed out")
			}
		})
	}
}

func TestProdForwardLoginRequired(t *testing.T) {
	t.Setenv("YUE_AGENT_NO_BROWSER", "")
	origOpen, origClient := openURIWindow, localGUIClient
	defer func() { openURIWindow, localGUIClient = origOpen, origClient }()
	state := GUIState{Origin: "http://127.0.0.1:18181", Token: protocol.Token()}
	localGUIClient = &http.Client{Transport: handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/api/direct/skills/install" || r.Header.Get("X-YUE-GUI-Token") != state.Token {
			t.Error("unexpected request")
		}
		w.WriteHeader(http.StatusUnauthorized)
	})}}
	link := YUEURI{Action: "install-skill", Slug: "weekly", Tab: "skills"}
	opened := ""
	openURIWindow = func(s string) error { opened = s; return nil }
	if err := link.forward(t.Context(), &state, true); err == nil || opened != "" {
		t.Fatal("unexpected headless behavior")
	}
	if err := link.forward(t.Context(), &state, false); err == nil || opened != state.launchURL("") {
		t.Fatal("login prompt not opened")
	}
}

func TestProdCleanupPreservesEditsAndLinks(t *testing.T) {
	f, _ := hardeningFixture(t)
	a := f.a
	f.json(t, 0, "sync", "codex,cursor", "--json")
	edited := filepath.Join(codexSkillsDir(f.home), metaSkillSlug, "SKILL.md")
	writeTestFile(t, edited, []byte("mine"))
	cursor := filepath.Join(f.home, ".cursor/skills/weekly")
	m, _ := readLocalSkillMeta(cursor)
	m.UpdateConflict = true
	if err := writeJSON(filepath.Join(cursor, directSkillMetaFile), m); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(f.home, ".claude/skills/legacy")
	writeTestFile(t, filepath.Join(legacy, ".yue-managed.json"), []byte(`{"managed_by":"yue-workbench"}`))
	writeTestFile(t, filepath.Join(legacy+".yue.bak", "SKILL.md"), []byte("original"))
	outside := t.TempDir()
	writeTestFile(t, filepath.Join(outside, directSkillMetaFile), []byte(`{"slug":"linked"}`))
	if err := os.Symlink(outside, filepath.Join(codexSkillsDir(f.home), "linked")); err != nil && runtime.GOOS != "windows" {
		t.Fatal(err)
	}
	// Tracked destinations must be restored even when the root has since changed.
	t.Setenv("YUE_CODEX_SKILLS_DIR", filepath.Join(f.home, "other"))
	if _, _, err := a.RestoreClientSync(t.Context(), "cursor"); err != nil {
		t.Fatal(err)
	}
	rule := filepath.Join(f.home, ".cursor/rules/weekly.mdc")
	if fileMissing(rule) || fileMissing(cursor) {
		t.Fatal("conflicted cursor skill removed")
	}
	result, err := a.CleanManaged(t.Context())
	if err != nil || result.Retained != 2 || !result.Credentials || result.Config == 0 || result.Skills == 0 {
		t.Fatal(result, err)
	}
	if waveRead(t, edited) != "mine" || waveRead(t, filepath.Join(legacy, "SKILL.md")) != "original" || fileMissing(filepath.Join(outside, directSkillMetaFile)) || fileMissing(rule) {
		t.Fatal("lost personal data")
	}
	requireAbsent(t, filepath.Join(f.home, ".codex/skills/weekly"))
}

func TestProdBootstrapRefreshAndOffline(t *testing.T) {
	f, p := hardeningFixture(t)
	p.boot.DefaultModel = "updated"
	p.boot.Models = []DirectModel{{ID: "updated"}}
	p.boot.MCPConnectors[0].Slug = "new-team"
	p.boot.GatewayURL = "https://new.example.org/gateway/v1"
	f.json(t, 0, "sync", "codex", "--json")
	s, err := f.a.LoadDirectSession()
	if err != nil || s.SelectedModel != "updated" || s.GatewayURL != p.boot.GatewayURL || s.MCPConnectors[0].Slug != "new-team" {
		t.Fatal("stale bootstrap", err)
	}
	old := makeAgentHTTPClient
	defer func() { makeAgentHTTPClient = old }()
	makeAgentHTTPClient = func() *http.Client {
		return &http.Client{Transport: handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) })}}
	}
	f.json(t, 0, "sync", "codex", "--model", "manual", "--mcp=false", "--json")
	s, err = f.a.LoadDirectSession()
	if err != nil || s.SelectedModel != "manual" || s.GatewayURL != p.boot.GatewayURL || s.IncludeMCPEnabled() {
		t.Fatal("offline fallback lost settings", err)
	}
}

func TestProdCodexRootInline(t *testing.T) {
	f, _ := hardeningFixture(t)
	path := filepath.Join(f.home, ".codex/config.toml")
	writeTestFile(t, path, []byte(`# file header
model_providers = { personal = {name = "My provider"}, yue = { name = "old" } } # provider
mcp_servers = { personal = {command = "bin"} } # mcp
`))
	for _, toggle := range []string{"--mcp=true", "--mcp=false"} {
		f.json(t, 0, "sync", "codex", toggle, "--json")
		raw := waveRead(t, path)
		var doc cliObject
		if err := toml.Unmarshal([]byte(raw), &doc); err != nil {
			t.Fatal(err)
		}
		for _, v := range []string{"# file header", "# provider", "# mcp", "My provider", "bin"} {
			if !strings.Contains(raw, v) {
				t.Errorf("missing %s", v)
			}
		}
		if (doc["mcp_servers"].(cliObject)["team"] != nil) != (toggle == "--mcp=true") {
			t.Fatal("wrong MCP toggle")
		}
	}
}

func TestProdLinuxBundles(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("Python is required for the offline packaging test")
	}
	dir := t.TempDir()
	for _, arch := range []string{"x64", "arm64"} {
		writeTestFile(t, filepath.Join(dir, "YUE-Workbench-Linux-"+arch), []byte("assistant"))
		writeTestFile(t, filepath.Join(dir, "yue-linux-"+arch), []byte("cli-"+arch))
	}
	cmd := exec.Command(python, "../../packaging/make-bundle.py", "--dist", dir, "--out", dir, "--portal", waveOrigin, "--tenant", "Test")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for _, arch := range []string{"x64", "arm64"} {
		z, err := zip.OpenReader(filepath.Join(dir, "YUE-Workbench-Linux-"+arch+"-Bundle.zip"))
		if err != nil {
			t.Fatal(err)
		}
		defer z.Close()
		cli := "yue-linux-" + arch
		info, err := fs.Stat(z, cli)
		if err != nil || info.Mode().Perm() != 0755 {
			t.Fatal("CLI mode", err)
		}
		data, err := fs.ReadFile(z, cli)
		if err != nil || string(data) != "cli-"+arch {
			t.Fatal("wrong CLI", err)
		}
		sums, err := fs.ReadFile(z, "SHA256SUMS.txt")
		if err != nil || !strings.Contains(string(sums), protocol.SHA(data)+"  "+cli+"\n") {
			t.Fatal("missing CLI checksum", err)
		}
		readme, err := fs.ReadFile(z, "安装与接入说明.txt")
		if err != nil || !strings.Contains(string(readme), cli) {
			t.Fatal("missing CLI instructions", err)
		}
	}
}
