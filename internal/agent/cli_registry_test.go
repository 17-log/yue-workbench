package agent

import (
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

// Route real CLI requests through httptest.ResponseRecorder without opening a port.
func newCLIHandlerFixture(t *testing.T, logged bool, handler http.HandlerFunc) *cliFixture {
	t.Helper()
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	t.Setenv(bridgePortEnvVar, "0")
	a, home := newDirectTestAgent(t)
	old := makeAgentHTTPClient
	makeAgentHTTPClient = func() *http.Client {
		return &http.Client{Transport: handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-YUE-Client-Version") != clientVersion() {
				t.Errorf("wrong version on %s", r.URL)
			}
			handler(w, r)
		})}}
	}
	a.Client = makeAgentHTTPClient()
	t.Cleanup(func() { makeAgentHTTPClient = old; a.DirectLogout(); a.Close() })
	if logged {
		s := DirectSession{KeyRef: "direct-" + protocol.Token(), PortalURL: waveOrigin, GatewayURL: waveOrigin + "/gateway/v1", MintedBy: "api_key"}
		if err := a.SaveDirectSession(s); err != nil {
			t.Fatal(err)
		}
		if err := a.storeToken(s.KeyRef, directAPIKeyKind, cliKey); err != nil {
			t.Fatal(err)
		}
	}
	return &cliFixture{a: a, home: home}
}

func TestB1RegistryDispatchDiscoverAndSchema(t *testing.T) {
	original, version := cliCommands, buildVersion
	t.Cleanup(func() { cliCommands, buildVersion = original, version })
	buildVersion = "1.0.4"
	cliCommands = append(slices.Clone(original), cliCommand{Name: "example", Summary: "测试", Flags: func(fs *flag.FlagSet, _ *commandFlags) {
		fs.Duration("wait", time.Second, "等待")
		fs.Float64("ratio", 0.5, "比例")
		fs.Bool("quiet", false, "静默")
		fs.Uint("count", 1, "数量")
	}})
	osName, arch := cliPlatform()
	calls := 0
	f := newCLIHandlerFixture(t, true, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != "GET" || r.URL.RequestURI() != "/api/v1/client/capabilities?os="+osName+"&arch="+arch || r.Header.Get("Authorization") != "Bearer "+cliKey {
			t.Fatal(r.URL)
		}
		if d, ok := r.Context().Deadline(); !ok || time.Until(d) > 5*time.Second {
			t.Error("missing timeout")
		}
		if calls > 1 {
			w.WriteHeader(503)
			fmt.Fprint(w, `{"code":"OFFLINE"}`)
			return
		}
		fmt.Fprint(w, `{"ok":true,"unknown":{"nested":true}}`)
	})
	help := f.run(t, 0, "help")
	if !strings.Contains(help, "yue example") || !strings.Contains(help, "1.0.4") || strings.Contains(help, "desktop-credential") || f.json(t, 0, "version", "--json")["version"] != "1.0.4" {
		t.Fatal(help)
	}
	local := f.json(t, 0, "discover", "--local", "--json")
	if local["server"] != nil || local["server_error"] != nil || calls != 0 {
		t.Fatal(local)
	}
	cli := local["cli"].(cliObject)
	if cli["version"] != "1.0.4" || cli["os"] != osName || cli["arch"] != arch || len(cli["exit_codes"].(cliObject)) != 5 {
		t.Fatal(cli)
	}
	entries := map[string]cliObject{}
	for _, item := range cli["commands"].([]any) {
		m := item.(cliObject)
		name := fieldText(m, "name")
		if entries[name] != nil || len(m) != 9 || m["effects"] == nil || m["aliases"] == nil || m["flags"] == nil || m["output_keys"] == nil {
			t.Fatal(m)
		}
		m["ok"] = true
		entries[name] = m
	}
	for _, name := range strings.Split("setup|find|verify-connectors|tool list|tool schema|tool status|tool prepare|tool run|run|resume|result|help|version|gui|open-uri|auth login|auth status|auth logout|agent setup|whoami|discover|schema|update|skills search|skills show|skills list|skills local|skills install|skills sync|skills remove|skills resolve|skills push|budget|usage|connectors|doctor|status|diag|clients|sync|restore|import|cleanup|unlink|example", "|") {
		if entries[name] == nil {
			t.Fatal(name)
		}
		got := f.json(t, 0, append([]string{"schema", "--json"}, strings.Fields(strings.ToUpper(name))...)...)
		if !reflect.DeepEqual(got, entries[name]) {
			t.Fatal(got)
		}
	}
	for _, name := range strings.Fields("probe network desktop-probe desktop-profile desktop-credential") {
		if cmd, ok := lookupCLICommand(name); !ok || !cmd.Hidden || entries[name] != nil {
			t.Error(name)
		}
	}
	for alias, name := range map[string]string{"login": "auth login", "logout": "auth logout", "me": "whoami", "skills ls": "skills list", "skills rm": "skills remove", "skills uninstall": "skills remove", "sync-clients": "sync", "restore-client": "restore"} {
		got := f.json(t, 0, append([]string{"schema", "--json"}, strings.Fields(alias)...)...)
		if !reflect.DeepEqual(got, entries[name]) {
			t.Fatal(alias, got)
		}
	}
	for _, name := range []string{"", "invalid"} {
		if got := f.json(t, 1, append([]string{"schema", "--json"}, strings.Fields(name)...)...); got["code"] != "UNKNOWN_COMMAND" {
			t.Fatal(got)
		}
	}
	flags := func(v any) map[string]string {
		out := map[string]string{}
		for _, item := range v.([]any) {
			m := item.(cliObject)
			if fieldText(m, "usage") == "" {
				t.Fatal(m)
			}
			out[fieldText(m, "name")] = fieldText(m, "type") + "=" + fieldText(m, "default")
		}
		return out
	}
	if flags(cli["global_flags"])["json"] != "bool=false" || flags(entries["auth login"]["flags"])["portal"] != "string=" {
		t.Fatal("missing global flags")
	}
	if got := flags(entries["example"]["flags"]); !reflect.DeepEqual(got, map[string]string{"wait": "duration=1s", "ratio": "float=0.5", "quiet": "bool=false", "count": "int=1"}) {
		t.Fatal(got)
	}
	if got := flags(entries["skills search"]["flags"]); !reflect.DeepEqual(got, map[string]string{"limit": "int=20", "category": "string=", "tags": "string="}) {
		t.Fatal(got)
	}
	if got := f.json(t, 0, "discover", "--compact"); got["server_error"] != nil || !reflect.DeepEqual(got["server"], cliObject{}) {
		t.Fatal(got)
	}
	if got := f.json(t, 0, "discover", "--json"); got["server"] != nil || got["server_error"].(cliObject)["code"] != "OFFLINE" {
		t.Fatal(got)
	}
	writer, err := Open(f.a.Dir, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	for _, cmd := range cliCommands {
		if cmd.Write {
			args := strings.Fields(cmd.Name)
			if cmd.Name == "agent setup" || cmd.Name == "setup" {
				args = append(args, "--target", "codex", "--apply")
			}
			got := f.json(t, 1, append(args, "--json")...)
			if got["code"] != "AGENT_BUSY" {
				t.Error(cmd.Name, got)
			}
		}
	}
	writer.Close()
	f.json(t, 0, "logout", "--json")
	if got := f.json(t, 0, "discover", "--json"); !reflect.DeepEqual(got["server_error"], cliObject{"code": "DIRECT_NOT_LOGGED_IN", "hint": "请运行 yue auth login 登录企业工作台。"}) {
		t.Fatal(got)
	}
}

func TestB2OutputKeysGolden(t *testing.T) {
	f := newCLIFixture(t)
	for command, keys := range map[string]string{
		"whoami":      "ok user tenant portal_url token budget",
		"auth status": "ok logged_in user tenant portal_url token update",
		"discover":    "ok cli server",
		"update":      "ok code current latest signature configured available",
		"budget":      "ok month currency billing_mode unlimited limit_micro spent_micro remaining_micro usage_pct can_request_budget",
		"usage":       "ok days currency totals by_model by_skill recent",
		"status":      "ok logged_in session gateway_probe clients installed_skills update",
	} {
		cmd, ok := lookupCLICommand(command)
		if !ok || !slices.Equal(cmd.Output, strings.Fields(keys)) {
			t.Fatal(command, cmd.Output)
		}
		args := strings.Fields(command)
		switch command {
		case "discover":
			args = append(args, "--local")
		case "update":
			args = append(args, "--check")
		}
		got := f.json(t, 0, append(args, "--json")...)
		for _, key := range cmd.Output {
			if _, ok := got[key]; !ok {
				t.Errorf("%s missing %s", command, key)
			}
		}
	}
}

func TestB3AllowlistFromRegistry(t *testing.T) {
	t.Setenv("YUE_NO_CLI_ALLOWLIST", "")
	want := strings.Split("skills search|skills show|skills list|skills ls|skills local|budget|usage|connectors|doctor|status|whoami|me|auth status|discover|schema", "|")
	if !slices.Equal(readOnlyPrefixes(), want) || len(cliPrefixes()) != 30 || strings.Count(string(codexRules()), "prefix_rule(") != 30 {
		t.Fatal(cliPrefixes())
	}
	for _, cmd := range cliCommands {
		if cmd.AgentSafe && cmd.Write {
			t.Fatal(cmd.Name)
		}
		for _, alias := range cmd.AgentSafeAliases {
			if !slices.Contains(cmd.Aliases, alias) {
				t.Fatal(alias)
			}
		}
	}
	for _, bin := range []string{"yue", "yue-agent"} {
		for _, name := range want {
			if !slices.Contains(cliPrefixes(), bin+" "+name) {
				t.Error(name)
			}
		}
		for _, name := range strings.Split("login|logout|auth login|auth logout|update|update --check|update --yes|sync|skills install|skills push|skills remove|skills rm|skills uninstall|skills resolve|skills sync|cleanup|unlink|restore|import|open-uri|gui|desktop-credential", "|") {
			for _, prefix := range cliPrefixes() {
				if strings.HasPrefix(bin+" "+name+" ", prefix+" ") {
					t.Fatal(prefix)
				}
			}
		}
	}
	user := []any{"Bash(yue me:*)", "Read(*)"}
	perms := cliObject{"allow": slices.Clone(user)}
	doc := cliObject{"permissions": perms}
	var rec syncClientRecord
	mergeClaudeRules(doc, &rec)
	mergeClaudeRules(doc, &rec)
	if len(rec.CLIGrants) != 29 || len(perms["allow"].([]any)) != 31 || !stripClaudeGrants(doc, &rec) || !reflect.DeepEqual(perms["allow"], user) {
		t.Fatal(perms)
	}
	home := t.TempDir()
	for _, wantChange := range []bool{true, false} {
		if changed, err := updateCodexRules(home, false); err != nil || changed != wantChange {
			t.Fatal(changed, err)
		}
	}
	writeTestFile(t, codexRulesPath(home), []byte("# personal"))
	if changed, err := updateCodexRules(home, true); changed || err != nil || waveRead(t, codexRulesPath(home)) != "# personal" {
		t.Fatal(changed, err)
	}
}

func TestB4MetaSkillBudgetAndContentHashUpgrade(t *testing.T) {
	if len(metaSkillMD) > 2048 || strings.Count(metaSkillMD, "\n") != 43 || !strings.Contains(metaSkillMD, "yue discover") || !strings.Contains(metaSkillMD, "yue whoami") {
		t.Fatal(metaSkillMD)
	}
	t.Setenv("YUE_NO_META_SKILL", "")
	t.Setenv("YUE_CODEX_SKILLS_DIR", "")
	a, home := newDirectTestAgent(t)
	dir := filepath.Join(codexSkillsDir(home), metaSkillSlug)
	path := filepath.Join(dir, "SKILL.md")
	metadata := filepath.Join(dir, directSkillMetaFile)
	for _, modified := range []bool{false, true} {
		old := []byte("previous")
		writeTestFile(t, path, old)
		meta := LocalSkillMeta{BuiltinMeta: true, ManagedBy: metaSkillSlug, Slug: metaSkillSlug, Version: protocol.Version, FileHashes: map[string]string{"SKILL.md": protocol.SHA(old)}}
		if err := writeJSON(metadata, meta); err != nil {
			t.Fatal(err)
		}
		if modified {
			writeTestFile(t, path, []byte("mine"))
		}
		if err := a.installMetaSkill([]string{"codex"}); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		m, _ := readLocalSkillMeta(dir)
		if m == nil {
			t.Fatal("missing meta-skill metadata")
		}
		if modified {
			if string(got) != "mine" || m.Version != protocol.Version {
				t.Fatal(m)
			}
		} else if string(got) != metaSkillMD || m.Version != clientVersion()+"+"+protocol.SHA(got)[:8] {
			t.Fatal(m)
		}
	}
}
