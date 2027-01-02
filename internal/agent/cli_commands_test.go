package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/17-log/yue-workbench/protocol"
)

const cliKey = "yue_sk_cli_mock_12345678"

type cliFixture struct {
	a                       *Agent
	home                    string
	status                  int
	fallback, broken, empty bool
}

func newCLIFixture(t *testing.T) *cliFixture {
	t.Helper()
	a, home := newDirectTestAgent(t)
	t.Setenv("YUE_CODEX_SKILLS_DIR", "")
	t.Setenv("YUE_NO_META_SKILL", "")
	t.Setenv("YUE_NO_CLI_ALLOWLIST", "")
	t.Setenv("YUE_AGENT_BRIDGE_PORT", "0")
	t.Setenv("YUE_TEST_MISSING_KEY", "")
	f := &cliFixture{a: a, home: home}
	bundle := makeTestZip(t, []zipTestEntry{{Name: "SKILL.md", Body: []byte("# 周报\n")}})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+cliKey {
			t.Errorf("missing authorization for %s", r.URL.Path)
		}
		if r.Method != "GET" && r.URL.Path != "/api/v1/client/skills/activity" && r.URL.Path != "/api/v1/client/skills/push" {
			t.Errorf("unexpected %s %s", r.Method, r.URL)
		}
		if f.status != 0 {
			w.WriteHeader(f.status)
			io.WriteString(w, `{"code":"DENIED","error":"denied"}`)
			return
		}
		q := r.URL.Query()
		switch r.URL.Path {
		case "/api/v1/client/cli-release":
			io.WriteString(w, `{"ok":true,"configured":false}`)
		case "/api/v1/client/bootstrap":
			io.WriteString(w, `{"user":{"username":"mei","display_name":"小梅","department_name":"销售","role":"member"},"tenant":{"id":"team","name":"团队"},"key":{"prefix":"yue_sk_cli"},"models":[{"id":"demo-work"}],"mcp_connectors":[{"slug":"cached","name":"缓存","endpoint":"https://workbench.example.org/mcp","headers":{"Authorization":"secret-header"}}]}`)
		case "/gateway/v1/models":
			io.WriteString(w, `{"data":[{"id":"demo-work"}]}`)
		case "/api/v1/client/skills/search":
			if q.Get("q") != "团队 周报" || q.Get("category") != "行政" || q.Get("tags") != "a,b" || q.Get("limit") != "20" {
				t.Errorf("query %v", q)
			}
			io.WriteString(w, `{"ok":true,"query":"团队 周报","total":1,"items":[{"slug":"weekly","display_name":"周报","version":"1","summary":"写周报","is_default":true,"installed_by_me":false,"risk_level":"low","required_connectors":["dws"],"install_count":6}]}`)
		case "/api/v1/client/skills/weekly/show":
			io.WriteString(w, `{"ok":true,"slug":"weekly","display_name":"周报","version":"1","skill_md":"<!-- yue:skill=weekly@1 -->\n# 干净原文\n","skill_md_clean":"# 干净原文\n","install_command":"yue skills install weekly","risk_findings":[{"extra":{"score":1}}],"risk_level":"low"}`)
		case "/api/v1/client/skills/fallback/show":
			io.WriteString(w, `{"ok":true,"skill_md_clean":"clean-fallback"}`)
		case "/api/v1/client/skills":
			if f.empty {
				io.WriteString(w, `{"skills":[]}`)
				return
			}
			fmt.Fprintf(w, `{"skills":[{"id":"v1","slug":"weekly","name":"Weekly","display_name":"周报","version":"1","sha256":%q,"is_default":true}]}`, protocol.SHA(bundle))
		case "/api/v1/client/skills/v1/bundle.zip":
			if f.broken {
				w.WriteHeader(500)
				return
			}
			w.Write(bundle)
		case "/api/v1/client/skills/activity":
			io.WriteString(w, `{"ok":true}`)
		case "/api/v1/client/skills/push":
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Error(err)
				return
			}
			defer r.MultipartForm.RemoveAll()
			for k, v := range map[string]string{"display_name": "周报", "slug": "weekly", "scenario": "weekly", "summary": "report", "visibility": "tenant", "version": "2", "is_default": "true", "target_clients": "codex", "required_connectors": "dws"} {
				if r.FormValue(k) != v {
					t.Errorf("%s: %q", k, r.FormValue(k))
				}
			}
			io.WriteString(w, `{"slug":"weekly","name":"周报","version":"2","state":"submitted"}`)
		case "/api/v1/client/budget":
			io.WriteString(w, `{"ok":true,"month":"2026-12","currency":"CNY","limit_micro":10000000,"spent_micro":2000000,"remaining_micro":8000000,"billing_mode":"actual","unlimited":false,"usage_pct":20,"can_request_budget":true,"guardrails":{"rpm_limit":3}}`)
		case "/api/v1/client/usage":
			if q.Get("days") != "7" || q.Get("limit") != "20" {
				t.Errorf("usage params %v", q)
			}
			io.WriteString(w, `{"ok":true,"currency":"CNY","days":7,"totals":{"requests":3,"failed_requests":0,"total_tokens":88,"cache_hit_rate":0.5,"actual_micro":2000000,"avg_latency_ms":42},"by_model":[{"custom":"yes"}],"by_skill":[{"skill_slug":"weekly"}],"recent":[{"id":9007199254740993}]}`)
		case "/api/v1/client/connector-status":
			io.WriteString(w, `{"items":[]}`)
		case "/api/v1/client/connectors":
			if f.fallback {
				w.WriteHeader(404)
				return
			}
			io.WriteString(w, `{"ok":true,"cli_tools":[{"slug":"extra","name":"额外工具","command":"yue-test-extra"},{"slug":"ding","preset":"dingtalk_cli"}],"mcp_connectors":[{"slug":"wiki","name":"知识库","proxied":true,"headers":{"Authorization":"secret-header"}},{"slug":"db","name":"数据","env_keys":["YUE_TEST_MISSING_KEY"]}]}`)
		default:
			t.Errorf("unexpected request %s", r.URL)
			w.WriteHeader(404)
		}
	})
	// Exercise HTTP serialization and concurrent requests without binding a host port.
	listener := &waveListener{make(chan net.Conn), make(chan struct{})}
	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}}
	server.Start()
	t.Cleanup(server.Close)
	original := makeAgentHTTPClient
	makeAgentHTTPClient = func() *http.Client { return &http.Client{Transport: &http.Transport{DialContext: listener.dial}} }
	a.Client = makeAgentHTTPClient()
	t.Cleanup(func() { makeAgentHTTPClient = original; a.DirectLogout(); a.Close() })
	f.json(t, 0, "login", "-portal", server.URL, "--api-key", cliKey, "--json")
	return f
}

func (f *cliFixture) run(t *testing.T, exit int, args ...string) string {
	t.Helper()
	var out, stderr bytes.Buffer
	got := RunCLI(context.Background(), args, CLIOptions{StateDir: f.a.Dir, HomeDir: f.home, Stdout: &out, Stderr: &stderr, Stdin: strings.NewReader("n\n")})
	if got != exit || stderr.Len() != 0 || out.Len() == 0 || strings.Contains(out.String(), cliKey) || strings.Contains(out.String(), "secret-header") {
		t.Fatalf("%v: exit=%d stdout=%s stderr=%s", args, got, &out, &stderr)
	}
	return out.String()
}

func (f *cliFixture) json(t *testing.T, exit int, args ...string) cliObject {
	t.Helper()
	raw := f.run(t, exit, args...)
	var data cliObject
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		t.Fatalf("%v: %s", args, raw)
	}
	if (slices.Contains(args, "--compact") || slices.Contains(args, "-compact")) && strings.Count(raw, "\n") != 1 {
		t.Fatalf("not compact: %s", raw)
	}
	if exit != 0 && (data["ok"] != false || data["code"] == "" || fieldText(data, "hint") == "" || fieldText(data, "error") == "") {
		t.Fatalf("bad error: %s", raw)
	}
	return data
}

var cliQueries = [][]string{
	{"skills", "search", "团队", "-category", "行政", "周报", "--tags=a,b"},
	{"skills", "show", "weekly"}, {"skills", "list"}, {"skills", "local"}, {"budget"}, {"usage", "--days", "7", "--limit=20"}, {"connectors"}, {"doctor"}, {"status"},
}

func TestCLIReadCommands(t *testing.T) {
	f := newCLIFixture(t)
	writeTestFile(t, filepath.Join(f.home, ".local", "bin", "dws"), []byte("test"))
	writeTestFile(t, filepath.Join(f.home, ".dws", "auth.json"), []byte(`{"token":"local"}`))
	writeTestFile(t, filepath.Join(f.home, ".local", "bin", "lark-cli"), []byte("test"))
	writeTestFile(t, filepath.Join(f.home, ".claude", "skills", "notes", "SKILL.md"), []byte("# 笔记"))
	for _, args := range cliQueries {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			human := f.run(t, 0, args...)
			if json.Valid([]byte(human)) {
				t.Fatal(human)
			}
			full := f.json(t, 0, append(slices.Clone(args), "--json")...)
			short := f.json(t, 0, append([]string{"-json", "--compact"}, args...)...)
			if full["ok"] != true || short["ok"] != true {
				t.Fatal(full, short)
			}
			switch args[0] {
			case "skills":
				switch args[1] {
				case "search":
					item := short["items"].([]any)[0].(cliObject)
					if item["name"] != "周报" || item["risk"] != "low" || item["installed"] != false || item["connectors"] == nil || item["install_count"] != nil {
						t.Fatal(item)
					}
				case "show":
					if full["risk_findings"].([]any)[0].(cliObject)["extra"] == nil || short["skill_md_clean"] != "# 干净原文\n" || short["install_command"] == nil || short["skill_md"] != nil {
						t.Fatal(full, short)
					}
				default:
					if full["skills"] == nil || short["items"] == nil || full["total"] != float64(1) {
						t.Fatal(full, short)
					}
				}
			case "budget":
				if full["guardrails"] == nil || short["remaining"] != "¥8.00" || short["guardrails"] != nil {
					t.Fatal(full, short)
				}
			case "usage":
				if short["recent"] != nil || short["totals"].(cliObject)["tokens"] != float64(88) || short["by_model"].([]any)[0].(cliObject)["custom"] != "yes" || !strings.Contains(f.run(t, 0, "usage", "--json"), "9007199254740993") {
					t.Fatal(full, short)
				}
			case "connectors":
				rows := full["cli_tools"].([]any)
				if len(rows) != 4 {
					t.Fatal(rows)
				}
				for _, entry := range rows {
					row := entry.(cliObject)
					for _, k := range []string{"installed", "binary_path", "auth_ready", "status", "detail", "install_hint", "auth_command"} {
						if _, ok := row[k]; !ok {
							t.Errorf("missing %s in %v", k, row)
						}
					}
					if row["auth_ready"] != false || row["verification"] != "not_checked" || row["permissions"] != "not_checked" ||
						row["command"] == "dws" && (row["auth_state"] != "unverified" || row["enabled_by_org"] != true) ||
						row["command"] == "lark-cli" && (row["status"] != "unknown" || row["enabled_by_org"] != false) {
						t.Error(row)
					}
				}
				mcp := full["mcp_connectors"].([]any)
				if mcp[0].(cliObject)["proxied"] != true || mcp[0].(cliObject)["status"] != "configured" || mcp[1].(cliObject)["status"] != "needs_auth" {
					t.Fatal(mcp)
				}
			case "doctor":
				if full["healthy"] != true || len(full["clients"].([]any)) != 7 || full["auth"].(cliObject)["auth_valid"] != true || full["server"].(cliObject)["models_count"] != float64(1) || full["budget"].(cliObject)["health"] != "ok" || full["cli"].(cliObject)["allowlist"] == nil {
					t.Fatal(full)
				}
			case "status":
				if full["session"] == nil || short["logged_in"] != true {
					t.Fatal(full, short)
				}
			}
		})
	}
	if got := f.run(t, 0, "skills", "show", "--raw", "weekly"); got != "<!-- yue:skill=weekly@1 -->\n# 干净原文\n" {
		t.Fatal(got)
	}
	if human := f.run(t, 0, "skills", "show", "weekly"); strings.Contains(human, "<!-- yue:skill=") || !strings.Contains(human, "# 干净原文\n") {
		t.Fatal(human)
	}
	if got := f.run(t, 0, "skills", "show", "fallback", "-raw"); got != "clean-fallback" {
		t.Fatal(got)
	}
	f.fallback = true
	if got := f.json(t, 0, "connectors", "--json"); got["mcp_connectors"].([]any)[0].(cliObject)["slug"] != "cached" {
		t.Fatal(got)
	}
}

func TestCLIConcurrentReaders(t *testing.T) {
	f := newCLIFixture(t)
	writer, err := Open(f.a.Dir, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	var wg sync.WaitGroup
	for _, args := range append(slices.Clone(cliQueries), []string{"skills", "ls"}, []string{"clients"}, []string{"help"}, []string{"version"}, []string{"probe"}, []string{"diag"}, []string{"network"}, []string{"desktop-probe"}) {
		wg.Go(func() {
			var out, stderr bytes.Buffer
			exit := RunCLI(t.Context(), append(slices.Clone(args), "--json"), CLIOptions{StateDir: f.a.Dir, HomeDir: f.home, Stdout: &out, Stderr: &stderr})
			if exit != 0 || !json.Valid(out.Bytes()) || stderr.Len() != 0 {
				t.Errorf("%v: %d %s %s", args, exit, &out, &stderr)
			}
		})
	}
	wg.Wait()
	for _, cmd := range []string{"sync", "logout", "cleanup", "restore", "login", "import", "unlink", "sync-clients", "skills install", "skills sync", "skills remove", "skills push"} {
		data := f.json(t, 1, append(strings.Fields(cmd), "--compact")...)
		if data["code"] != "AGENT_BUSY" || !strings.Contains(fieldText(data, "hint"), "退出") {
			t.Error(data)
		}
	}
}

func TestCLIWriteCommands(t *testing.T) {
	f := newCLIFixture(t)
	for _, mode := range []string{"", "--json", "-compact"} {
		for _, cmd := range []string{"skills install weekly --targets codex", "skills sync -all --targets=codex", "skills push weekly --name 周报 --slug weekly --version 2 --visibility tenant --scenario weekly --summary report --connectors dws --targets codex --default", "skills remove weekly --targets codex"} {
			args := strings.Fields(cmd)
			if mode == "" {
				f.run(t, 0, args...)
				continue
			}
			data := f.json(t, 0, append(args, mode)...)
			if data["ok"] != true {
				t.Fatal(data)
			}
			switch args[1] {
			case "install":
				if data["display_name"] != "周报" || data["installed_paths"] == nil || data["prompt_hint"] == nil || data["notice"] == nil {
					t.Fatal(data)
				}
			case "sync":
				if data["up_to_date"] != float64(1) {
					t.Fatal(data)
				}
			case "push":
				if data["state"] != "submitted" {
					t.Fatal(data)
				}
			case "remove":
				if data["removed_targets"] == nil {
					t.Fatal(data)
				}
			}
		}
	}
	f.json(t, 0, "skills", "rm", "weekly", "--json")
	f.json(t, 0, "skills", "uninstall", "weekly", "--json")
	f.json(t, 0, "sync", "-clients", "codex", "--json")
	f.json(t, 0, "sync-clients", "codex", "--compact")
	f.json(t, 0, "restore-client", "codex", "--json")
	f.json(t, 0, "logout", "--json")
	if got := f.json(t, 0, "status", "-compact"); got["logged_in"] != false {
		t.Fatal(got)
	}
	if got := f.json(t, 0, "doctor", "--json"); got["healthy"] != false {
		t.Fatal(got)
	}
	f.json(t, 2, "budget", "-json")
}

func TestCLIErrorsAndPartialResults(t *testing.T) {
	f := newCLIFixture(t)
	if !strings.Contains(f.run(t, 0), "yue gui") {
		t.Fatal("missing gui help")
	}
	f.json(t, 1, "skills", "show", "--compact")
	f.json(t, 1, "unknown", "-json")
	f.json(t, 1, "usage", "-days", "bad", "--compact")
	f.json(t, 1, "skills", "show", "../invalid", "--json")
	for _, f.status = range []int{401, 403} {
		f.json(t, 2, "skills", "show", "weekly", "--compact")
		f.json(t, 2, "budget", "--json")
		f.json(t, 2, "status", "--json")
	}
	f.status = 500
	f.json(t, 1, "connectors", "--json")
	f.status = 0
	f.broken = true
	if got := f.json(t, 3, "skills", "sync", "--all", "--compact"); got["failed"] != float64(1) || got["errors"] == nil {
		t.Fatal(got)
	}
	f.broken = false
	f.json(t, 0, "skills", "install", "weekly", "--targets", "codex", "--json")
	path := filepath.Join(codexSkillsDir(f.home), "weekly", "SKILL.md")
	writeTestFile(t, path, []byte("mine"))
	for _, args := range [][]string{{"install", "weekly", "--targets=codex", "--json"}, {"install", "weekly", "--compact"}, {"sync", "--json"}} {
		got := f.json(t, 3, append([]string{"skills"}, args...)...)
		if len(got["conflicts"].([]any)) != 1 {
			t.Fatal(got)
		}
	}
	if raw, _ := os.ReadFile(path); string(raw) != "mine" {
		t.Fatal("lost local edit")
	}
	writeTestFile(t, filepath.Join(f.a.runtimeParent(), ".runtime-download"), []byte("incomplete"))
	if got := f.json(t, 4, "-confirm-clean-managed", "cleanup", "--json"); got["code"] != "CLEANUP_RETAINED" {
		t.Fatal(got)
	}
	for _, code := range []string{"UNAUTHORIZED", "AUTH_EXPIRED"} {
		if exit, _, _ := cliFailure(apiError{Code: code}); exit != 2 {
			t.Errorf("%s returned %d", code, exit)
		}
	}
}

func TestSkillInstallSuggestionMatchesSingleAgent(t *testing.T) {
	t.Setenv("YUE_NO_META_SKILL", "")
	f := newCLIFixture(t)
	check := func(want string) {
		t.Helper()
		for _, flag := range []string{"--json", "--compact"} {
			got := f.json(t, 0, "skills", "show", "weekly", flag)
			if got["install_command"] != want {
				t.Fatal(got)
			}
		}
	}
	const base = "yue skills install weekly"
	check(base)
	f.json(t, 0, "agent", "setup", "--target", "cursor", "--json")
	check(base)
	f.json(t, 0, "agent", "setup", "--target", "cursor", "--apply", "--json")
	check(base + " --targets cursor")
	f.json(t, 0, "agent", "setup", "--target", "claude_code", "--apply", "--json")
	check(base)
}

func TestCLIMetaSkill(t *testing.T) {
	f := newCLIFixture(t)
	ctx := context.Background()
	ids := []string{"codex", "claude_code", "cursor", "opencode", "qwen_code", "gemini_cli"}
	syncClients := func() {
		t.Helper()
		if _, err := f.a.DirectSyncClients(ctx, ids, "", true); err != nil {
			t.Fatal(err)
		}
	}
	f.empty = true
	t.Setenv("YUE_NO_META_SKILL", "1")
	syncClients()
	if got := f.a.DirectListLocalInstalledSkills(); len(got) != 0 {
		t.Fatal(got)
	}
	t.Setenv("YUE_NO_META_SKILL", "")
	syncClients()
	for _, id := range ids {
		_, _, root, _ := f.a.resolveSkillTargetDir(f.home, id)
		dir := filepath.Join(root, "yue-workbench")
		meta, _ := readLocalSkillMeta(dir)
		if meta == nil || !meta.BuiltinMeta || meta.Slug != "yue-workbench" || meta.ManagedBy != "yue-workbench" || meta.Name != "企业工作台助手" || meta.Version != metaSkillVersion() || meta.FileHashes["SKILL.md"] == "" || skillDirModified(dir, *meta) {
			t.Fatalf("%s: %+v", id, meta)
		}
		md, err := os.ReadFile(filepath.Join(dir, "SKILL.md"))
		if err != nil || !bytes.Contains(md, []byte("yue skills show <slug> --raw")) {
			t.Fatalf("missing guide: %s %v", md, err)
		}
		yaml, err := os.ReadFile(filepath.Join(dir, "agents", "openai.yaml"))
		if id != "codex" {
			if !os.IsNotExist(err) || len(meta.FileHashes) != 1 {
				t.Fatal(id, err, meta)
			}
		} else {
			parsed, err := skillpack.ParseOpenAIYAML(yaml)
			if err != nil || parsed.Interface.DisplayName != "企业工作台助手" || parsed.Interface.ShortDescription != "搜索公司技能、查看工作做法、查询余额与排障" || meta.FileHashes["agents/openai.yaml"] == "" {
				t.Fatal(err, string(yaml))
			}
		}
	}
	dir := filepath.Join(codexSkillsDir(f.home), metaSkillSlug)
	path := filepath.Join(dir, "SKILL.md")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	syncClients()
	if now, err := os.Stat(path); err != nil || !os.SameFile(info, now) {
		t.Fatal("rewrote unchanged skill")
	}
	writeTestFile(t, path, []byte("my edit"))
	meta, _ := readLocalSkillMeta(dir)
	meta.Version = "0.1.0"
	if err := writeJSON(filepath.Join(dir, directSkillMetaFile), meta); err != nil {
		t.Fatal(err)
	}
	syncClients()
	summary, err := f.a.DirectSyncAllSkills(ctx, ids)
	if err != nil || summary.Pruned != 0 || len(summary.Conflicts) > 0 || summary.Failed != 0 {
		t.Fatal(summary, err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "my edit" {
		t.Fatal(string(data), err)
	}
	report := f.json(t, 0, "doctor", "--json")
	// Revoke a normal skill in the same roots, including a locally edited built-in.
	f.empty = false
	if _, err := f.a.DirectSyncAllSkills(ctx, ids); err != nil {
		t.Fatal(err)
	}
	f.empty = true
	if got, err := f.a.DirectSyncAllSkills(ctx, ids); err != nil || got.Pruned != 1 || len(got.Conflicts) > 0 {
		t.Fatal(got, err)
	}
	if got := f.a.DirectListLocalInstalledSkills(); len(got) != 1 || got[0].Slug != metaSkillSlug || len(got[0].Targets) != len(ids) {
		t.Fatal(got)
	}
	if len(report["cli"].(cliObject)["meta_skill_targets"].([]any)) != len(ids) {
		t.Fatal(report)
	}
}

func TestCLIAllowlist(t *testing.T) {
	f := newCLIFixture(t)
	f.empty = true
	ctx := context.Background()
	original := []byte("{\n  \"permissions\":{\"allow\":[\"Read(*)\",\"Bash(yue status:*)\"],\"deny\":[\"Bash(no)\"],\"ask\":[\"Write(*)\"],\"defaultMode\":\"default\",\"custom\":{\"n\":1}},\"custom\":true\n}\n")
	settings := filepath.Join(f.home, ".claude", "settings.json")
	rules := codexRulesPath(f.home)
	userRules := filepath.Join(filepath.Dir(rules), "mine.rules")
	writeTestFile(t, settings, original)
	writeTestFile(t, userRules, []byte("# personal"))
	syncBoth := func() {
		t.Helper()
		if _, err := f.a.DirectSyncClients(ctx, []string{"claude_code", "codex"}, "", true); err != nil {
			t.Fatal(err)
		}
	}
	read := func(path string) string {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	verifyRemoved := func() {
		t.Helper()
		if _, err := os.Lstat(rules); !os.IsNotExist(err) {
			t.Fatal("rules still present", err)
		}
		if read(userRules) != "# personal" {
			t.Fatal("personal rules changed")
		}
		var want cliObject
		if err := json.Unmarshal(original, &want); err != nil {
			t.Fatal(err)
		}
		got, err := readExistingJSONMap(settings)
		if err != nil || !reflect.DeepEqual(got["permissions"], want["permissions"]) || got["custom"] != true {
			t.Fatal("changed permissions", got["permissions"], err)
		}
	}
	t.Setenv("YUE_NO_CLI_ALLOWLIST", "1")
	syncBoth()
	verifyRemoved()
	t.Setenv("YUE_NO_CLI_ALLOWLIST", "")
	syncBoth()
	once := read(rules)
	syncBoth()
	if read(rules) != once || !strings.HasPrefix(once, "# Managed by YUE Workbench (yue-readonly.rules)\n") {
		t.Fatal(once)
	}
	doc, err := readExistingJSONMap(settings)
	if err != nil {
		t.Fatal(err)
	}
	perms := doc["permissions"].(cliObject)
	allow := perms["allow"].([]any)
	if len(allow) != 31 || allow[0] != "Read(*)" || len(strings.Split(strings.TrimSpace(once), "\n")) != 31 {
		t.Fatal(allow, once)
	}
	for _, bin := range []string{"yue", "yue-agent"} {
		for _, cmd := range []string{"skills search", "skills show", "skills list", "skills ls", "skills local", "budget", "usage", "connectors", "doctor", "status", "whoami", "me", "auth status", "discover", "schema"} {
			prefix := bin + " " + cmd
			pattern, _ := json.Marshal(strings.Fields(prefix))
			if !slices.Contains(allow, any("Bash("+prefix+":*)")) || strings.Count(once, `prefix_rule(pattern = `+string(pattern)+`, decision = "allow", justification = "`) != 1 {
				t.Fatal(prefix, allow, once)
			}
		}
	}
	for _, cmd := range []string{"install", "push", "resolve", "remove", "rm", "uninstall", "sync", "sync-clients", "login", "logout", "cleanup", "restore", "restore-client", "import", "unlink", "gui", "open-uri"} {
		if strings.Contains(once, `"`+cmd+`"`) || strings.Contains(fmt.Sprint(allow), " "+cmd+":*)") {
			t.Fatal("unsafe rule", cmd)
		}
	}
	report := f.json(t, 0, "doctor", "--json")
	policy := report["cli"].(cliObject)["allowlist"].(cliObject)
	if policy["codex_configured"] != true || policy["claude_code_configured"] != true {
		t.Error(policy)
	}
	for _, id := range []string{"codex", "claude_code"} {
		if ok, _, err := f.a.RestoreClientSync(ctx, id); err != nil || !ok {
			t.Fatal(id, ok, err)
		}
	}
	verifyRemoved()
	if read(settings) != string(original) {
		t.Fatal("restore not byte exact")
	}
	syncBoth()
	session, err := f.a.LoadDirectSession()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.a.CleanManaged(ctx); err != nil {
		t.Fatal(err)
	}
	verifyRemoved()
	f.json(t, 0, "login", "--portal", session.PortalURL, "--api-key", cliKey, "--json")
	writeTestFile(t, rules, []byte("# user file"))
	syncBoth()
	if _, _, err := f.a.RestoreClientSync(ctx, "codex"); err != nil {
		t.Fatal(err)
	}
	if read(rules) != "# user file" {
		t.Fatal("overwrote unmanaged rules")
	}
}

func TestCLICodexExecPolicy(t *testing.T) {
	codex, err := exec.LookPath("codex")
	if err != nil {
		t.Skip("Codex CLI unavailable")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	t.Setenv("YUE_NO_CLI_ALLOWLIST", "")
	if _, err := updateCodexRules(home, false); err != nil {
		t.Fatal(err)
	}
	for _, prefix := range append(cliPrefixes(), "yue skills install", "yue-agent sync", "yue skills rm", "yue status-update") {
		args := append([]string{"execpolicy", "check", "--rules", codexRulesPath(home), "--"}, strings.Fields(prefix)...)
		cmd := exec.Command(codex, append(args, "--json")...)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		var data cliObject
		if json.Unmarshal(out, &data) != nil || (data["decision"] == "allow") != slices.Contains(cliPrefixes(), prefix) {
			t.Errorf("%s: %s", prefix, out)
		}
	}
}

func TestCLIEntryPointsAndBridge(t *testing.T) {
	f := newCLIFixture(t)
	t.Setenv("YUE_AGENT_NO_BROWSER", "1")
	s := GUIState{Origin: "http://127.0.0.1:18321", BridgeURL: "http://127.0.0.1:18789", Token: "gui-token"}
	if err := writeJSON(filepath.Join(f.a.Dir, guiStateFilename), s); err != nil {
		t.Fatal(err)
	}
	prev := localGUIClient
	defer func() { localGUIClient = prev }()
	calls := 0
	localGUIClient = &http.Client{Transport: handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/state":
			if r.Header.Get("X-YUE-GUI-Token") != s.Token {
				t.Error("missing GUI token")
			}
			calls++
		case "/bridge/ping":
			if r.Header.Get("X-YUE-GUI-Token") != "" {
				t.Error("leaked token")
			}
		default:
			t.Error(r.URL)
		}
		io.WriteString(w, `{"ok":true}`)
	})}}
	for _, args := range [][]string{{"gui"}, {"-gui"}, {"open-uri", "yue://open"}, {"yue://open?tab=skills"}, nil} {
		var out bytes.Buffer
		opts := CLIOptions{StateDir: f.a.Dir, HomeDir: f.home, Stdout: &out, Stderr: &out, ProgName: "yue"}
		if args == nil {
			opts.ProgName = "yue-agent"
			opts.DefaultGUI = true
		}
		if code := RunCLI(t.Context(), args, opts); code != 0 || out.Len() != 0 {
			t.Fatalf("%v: %d %s", args, code, &out)
		}
	}
	if calls != 5 {
		t.Fatal(calls)
	}
	b := f.json(t, 0, "doctor", "--json")["bridge"].(cliObject)
	if b["gui_running"] != true || b["listening"] != true || b["url"] != s.BridgeURL {
		t.Fatal(b)
	}
}

func TestCLIAmountFormattingFX(t *testing.T) {
	cny := cliObject{"limit_micro": json.Number("10000000"), "small_micro": json.Number("5000")}
	if got := amount(cny, "limit_micro", "CNY", 7.25); got != "¥10.00" {
		t.Fatalf("CNY limit got %q", got)
	}
	if got := amount(cny, "small_micro", "CNY", 7.25); got != "¥0.0050" {
		t.Fatalf("CNY small got %q", got)
	}
	usd := cliObject{"limit_micro": json.Number("72500000"), "small_micro": json.Number("7250")}
	if got := amount(usd, "limit_micro", "USD", 7.25); got != "$10.00" {
		t.Fatalf("USD limit got %q", got)
	}
	if got := amount(usd, "small_micro", "USD", 7.25); got != "$0.0010" {
		t.Fatalf("USD small got %q", got)
	}
	if got := amount(cliObject{"neg": json.Number("-7250000")}, "neg", "USD", 7.25); got != "-$1.00" {
		t.Fatalf("USD neg got %q", got)
	}
}
