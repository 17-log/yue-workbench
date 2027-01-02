package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

func TestV105AuthLoginStartResumeNonBlocking(t *testing.T) {
	t.Setenv("YUE_AGENT_NO_BROWSER", "")
	open, sleep := cliOpenBrowser, cliPollSleep
	t.Cleanup(func() { cliOpenBrowser, cliPollSleep = open, sleep })
	cliOpenBrowser = func(string) error { t.Fatal("opened browser in JSON mode"); return nil }
	var delays []time.Duration
	cliPollSleep = func(ctx context.Context, d time.Duration) error {
		delays = append(delays, d)
		return ctx.Err()
	}
	polls := 0
	var challenge string
	mode := "pending"
	f := newCLIHandlerFixture(t, false, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/client/bootstrap" {
			if r.Header.Get("Authorization") != "Bearer "+cliKey {
				t.Fatal("bootstrap token")
			}
			fmt.Fprint(w, `{"user":{"username":"mei"},"tenant":{"name":"team"}}`)
			return
		}
		var req cliObject
		if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&req) != nil {
			t.Fatal(r.URL)
		}
		switch r.URL.Path {
		case "/api/v1/client/device-login":
			challenge = fieldText(req, "code_challenge")
			fmt.Fprint(w, `{"authorization_id":"flow","device_code":"secret-device","user_code":"ABCD1234","verification_url":"https://work.example.org/?authorize=other","interval":5,"expires_in":600}`)
		case "/api/v1/client/device-login/token":
			polls++
			if r.URL.Host != "work.example.org" || req["device_code"] != "secret-device" || protocol.Challenge(fieldText(req, "code_verifier")) != challenge {
				t.Fatal("bad token request")
			}
			switch mode {
			case "pending", "loop":
				fmt.Fprint(w, `{"status":"pending","retry_after":7}`)
				if mode == "loop" {
					mode = "approved"
				}
			case "approved":
				fmt.Fprintf(w, `{"status":"approved","api_key":%q}`, cliKey)
			default:
				w.WriteHeader(map[string]int{"SLOW_DOWN": 429, "ACCESS_DENIED": 403, "DEVICE_LOGIN_EXPIRED": 410, "SCOPE_EXCEEDS_ROLE": 403}[mode])
				fmt.Fprintf(w, `{"code":%q}`, mode)
			}
		default:
			t.Fatal(r.URL)
		}
	})
	file := filepath.Join(f.a.Dir, "pending-cli-login.json")
	start := func() {
		t.Helper()
		before, now := polls, time.Now()
		raw := f.run(t, 0, "auth", "login", "--start", "--portal", waveOrigin, "--json")
		if time.Since(now) >= 2*time.Second || polls != before {
			t.Fatal("start blocked or polled")
		}
		st, err := os.Stat(file)
		if err != nil || (runtime.GOOS != "windows" && st.Mode().Perm() != 0600) {
			t.Fatal(st, err)
		}
		var p pendingCLILogin
		if readJSON(file, &p) != nil || p.FlowID != "flow" || p.DeviceCode != "secret-device" || p.Portal != waveOrigin || p.Interval != 5 || p.Verifier == "" || p.ExpiresAt.Location() != time.UTC || time.Until(p.ExpiresAt) < 590*time.Second {
			t.Fatal("invalid pending file")
		}
		for _, secret := range []string{"device_code", "code_verifier", p.Verifier, p.DeviceCode} {
			if strings.Contains(raw, secret) {
				t.Fatal("leaked credential")
			}
		}
		var out cliObject
		if json.Unmarshal([]byte(raw), &out) != nil || !reflect.DeepEqual(out, cliObject{"ok": true, "status": "pending", "flow_id": "flow", "portal_url": waveOrigin, "verification_url": waveOrigin + "/?authorize=other", "user_code": "ABCD1234", "expires_in": float64(600), "interval": float64(5), "client_name": defaultCLIClientName(), "scope_mode": "full", "next_command": "yue auth login --resume flow --json"}) {
			t.Fatal(out)
		}
	}
	resume := func(exit int, flags ...string) cliObject {
		t.Helper()
		return f.json(t, exit, append([]string{"auth", "login", "--resume", "flow", "--json"}, flags...)...)
	}
	writer, err := Open(f.a.Dir, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	w1 := writer
	t.Cleanup(func() { w1.Close() })
	start()
	if got := f.json(t, 1, "auth", "login", "--resume", "wrong", "--json"); got["code"] != "LOGIN_FLOW_NOT_FOUND" || got["hint"] != "请重新运行 yue auth login --start" {
		t.Fatal(got)
	}
	if got := resume(1, "--once"); got["code"] != "AGENT_BUSY" || fileMissing(file) || polls != 0 {
		t.Fatal(got)
	}
	if got := f.json(t, 1, "auth", "login", "--json"); got["code"] != "AGENT_BUSY" {
		t.Fatal(got)
	}
	writer.Close()
	if got := resume(0, "--once", "--scopes=", "--portal", "https://other.invalid"); got["ok"] != true || got["status"] != "pending" || got["flow_id"] != "flow" || got["retry_after"] != float64(7) || got["expires_in"].(float64) <= 0 || got["next_command"] != "yue auth login --resume flow --json" || fileMissing(file) || polls != 1 {
		t.Fatal(got)
	}
	mode = "SLOW_DOWN"
	if got := resume(0, "--wait=0s"); got["status"] != "pending" || got["retry_after"] != float64(10) || polls != 2 {
		t.Fatal(got)
	}
	mode = "approved"
	if got := resume(0, "--once"); got["status"] != "approved" || got["flow_id"] != "flow" || got["minted_by"] != "device_login" || got["next_steps"] != "yue agent setup --target <codex|claude_code|cursor> --apply --json" || !fileMissing(file) || polls != 3 || len(delays) != 0 {
		t.Fatal(got, polls, delays)
	}
	if s, err := f.a.LoadDirectSession(); err != nil || s.MintedBy != "device_login" || s.User.Username != "mei" || !f.a.HasDirectSession() {
		t.Fatal("session not saved", err)
	}
	if got := resume(1); got["code"] != "LOGIN_FLOW_NOT_FOUND" {
		t.Fatal(got)
	}
	writeTestFile(t, file, []byte("{"))
	if got := resume(1); got["code"] != "LOGIN_FLOW_NOT_FOUND" {
		t.Fatal(got)
	}
	start()
	var p pendingCLILogin
	if err := readJSON(file, &p); err != nil {
		t.Fatal(err)
	}
	p.ExpiresAt = time.Now().Add(-time.Second)
	if err := writeJSON(file, p); err != nil {
		t.Fatal(err)
	}
	writer, err = Open(f.a.Dir, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	w2 := writer
	t.Cleanup(func() { w2.Close() })
	if got := resume(2); got["code"] != "DEVICE_LOGIN_EXPIRED" || !fileMissing(file) || polls != 3 {
		t.Fatal(got)
	}
	writer.Close()
	for _, mode = range []string{"ACCESS_DENIED", "DEVICE_LOGIN_EXPIRED", "SCOPE_EXCEEDS_ROLE"} {
		start()
		if got := resume(2); got["code"] != mode || !fileMissing(file) {
			t.Fatal(got)
		}
	}
	mode = "loop"
	start()
	if got := resume(0, "--wait=120s"); got["status"] != "approved" || !slices.Equal(delays, []time.Duration{7 * time.Second}) {
		t.Fatal(got, delays)
	}
	mode = "pending"
	start()
	before := polls
	cliPollSleep = sleepWithContext
	if got := resume(0, "--wait=50ms"); got["status"] != "pending" || polls != before+1 || fileMissing(file) {
		t.Fatal(got, polls)
	}
}

func TestV105ScopedLoginIsolatedNameAndEmptyScopes(t *testing.T) {
	hits := 0
	var name string
	f := newCLIHandlerFixture(t, false, func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.URL.Path == "/api/v1/client/bootstrap" {
			fmt.Fprint(w, `{}`)
			return
		}
		var req cliObject
		if json.NewDecoder(r.Body).Decode(&req) != nil || !reflect.DeepEqual(req["scopes"], []any{"skills:read"}) {
			t.Fatal(req)
		}
		name = fieldText(req, "client_name")
		switch r.URL.Path {
		case "/api/v1/client/device-login":
			fmt.Fprint(w, `{"device_code":"secret-device","user_code":"ABCD1234","verification_url":"https://work.example.org/?authorize=fallback"}`)
		case "/api/v1/client/login":
			fmt.Fprintf(w, `{"api_key":%q}`, cliKey)
		default:
			t.Fatal(r.URL)
		}
	})
	run := func(exit int, args ...string) cliObject {
		t.Helper()
		return f.json(t, exit, append([]string{"auth", "login", "--portal", waveOrigin, "--json"}, args...)...)
	}
	for _, args := range [][]string{{"--scopes", ""}, {"--start", "--scopes", ", ,"}} {
		if got := run(1, args...); got["code"] != "INVALID_SCOPE" || got["error"] != "权限参数不能为空" || got["hint"] != "权限参数无效，请运行 yue discover --json 查看可用权限。" {
			t.Fatal(got)
		}
	}
	for _, args := range [][]string{{"--start", "--resume", "x"}, {"--start", "--api-key", "key"}, {"--resume=x", "--account="}, {"--resume=x", "--password", "pw"}, {"--start", "--code", "code"}, {"--wait=-1s"}, {"--start", "--wait=121s"}, {"--api-key=key", "--scopes="}} {
		if got := run(1, args...); got["code"] != "CLI_ERROR" {
			t.Fatal(got)
		}
	}
	if hits != 0 {
		t.Fatal(hits)
	}
	got := run(0, "--start", "--scopes", "skills:read")
	if !strings.HasPrefix(name, "YUE CLI Scoped · ") || got["client_name"] != name || got["scope_mode"] != "scoped" || !reflect.DeepEqual(got["requested_scopes"], []any{"skills:read"}) || got["flow_id"] != "fallback" || got["interval"] != float64(1) || got["expires_in"] != float64(600) {
		t.Fatal(got, name)
	}
	run(0, "--start", "--scopes", "skills:read", "--client-name", "  My\t CLI ")
	if name != "My CLI" {
		t.Fatal(name)
	}
	run(0, "--code", "test-code", "--scopes", "skills:read")
	if !strings.HasPrefix(name, "YUE CLI Scoped · ") {
		t.Fatal(name)
	}
	run(0, "--code", "test-code", "--scopes", "skills:read", "--client-name=")
	if name != defaultCLIClientName() {
		t.Fatal(name)
	}
}

func TestV105AgentSafeRejectsTrailingGlobalFlags(t *testing.T) {
	f := newCLIHandlerFixture(t, false, func(_ http.ResponseWriter, r *http.Request) { t.Fatal(r.URL) })
	for _, args := range [][]string{{"whoami", "--state-dir", "X"}, {"budget", "--portal", waveOrigin}, {"skills", "ls", "--allow-http"}, {"skills", "--allow-http", "ls"}, {"doctor", "--desktop-config", "F"}, {"me", "--allow-http=false"}} {
		got := f.json(t, 2, append(args, "--json")...)
		if got["code"] != "AGENT_SAFE_FLAG_REJECTED" || got["error"] != "只读命令不接受全局路径或地址参数" || got["hint"] != "只读命令不接受 --state-dir/--portal/--allow-http/--desktop-config；如确需，请将全局参数放在命令之前并由用户确认。" {
			t.Fatal(got)
		}
	}
	for _, args := range [][]string{{"--state-dir", t.TempDir(), "whoami"}, {"skills", "install", "x", "--portal", waveOrigin}} {
		if got := f.json(t, 2, append(args, "--json")...); got["code"] != "DIRECT_NOT_LOGGED_IN" {
			t.Fatal(got)
		}
	}
}

func TestV105AgentSetupNoProviderOverwrite(t *testing.T) {
	t.Setenv("YUE_CODEX_SKILLS_DIR", "")
	t.Setenv("YUE_NO_META_SKILL", "")
	t.Setenv("YUE_NO_CLI_ALLOWLIST", "")
	f := newCLIHandlerFixture(t, false, func(_ http.ResponseWriter, r *http.Request) { t.Fatal("unexpected network", r.URL) })
	const config = "[model_providers.custom]\nname='mine'\n[mcp_servers.test]\ncommand='local'\n"
	const settings = `{"env":{"ANTHROPIC_AUTH_TOKEN":"yue_sk_personal","ANTHROPIC_BASE_URL":"local"},"permissions":{"allow":["Read(*)","Bash(yue me:*)"],"deny":["Write(*)"]},"custom":9007199254740993,"mcpServers":{"own":{"command":"private"}}}`
	codex := filepath.Join(f.home, ".codex", "config.toml")
	claude := filepath.Join(f.home, ".claude", "settings.json")
	ledger := f.a.multiClientLedgerPath()
	extra := filepath.Join(f.home, ".agents", "skills", metaSkillSlug)
	writeTestFile(t, codex, []byte(config))
	writeTestFile(t, claude, []byte(settings))
	snapshot := func() map[string]string {
		files := map[string]string{}
		if err := filepath.Walk(f.home, func(path string, st os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			files[path] = st.ModTime().String()
			if st.Mode().IsRegular() {
				files[path] += waveRead(t, path)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return files
	}
	setup := func(target string, apply, changed bool) []any {
		t.Helper()
		got := f.json(t, 0, "agent", "setup", "--target", target, fmt.Sprintf("--apply=%t", apply), "--json")
		if got["applied"] != apply || got["ok"] != true {
			t.Fatal(got)
		}
		rows := got["targets"].([]any)
		for _, row := range rows {
			if row.(cliObject)["changed"] != changed {
				t.Fatal(got)
			}
		}
		if !apply && got["next"] != "仅预览，添加 --apply 以应用更改。" {
			t.Fatal(got)
		}
		if apply && len(rows) == 3 && got["next"] != "请重启或新开一个 Codex / Claude Code / Cursor 会话" {
			t.Fatal(got)
		}
		return rows
	}
	before := snapshot()
	const all = "codex,claude-code,claude,claude_code,cursor,codex"
	preview := setup(all, false, true)
	if len(preview) != 3 || preview[0].(cliObject)["allowlist"] != codexRulesPath(f.home) || preview[1].(cliObject)["target"] != "claude_code" || preview[1].(cliObject)["allowlist"] != claude || preview[2].(cliObject)["allowlist"] != nil || !reflect.DeepEqual(before, snapshot()) || !fileMissing(ledger) {
		t.Fatal(preview)
	}
	for _, arg := range [][]string{nil, {"--target", ", "}} {
		if got := f.json(t, 1, append([]string{"agent", "setup", "--json"}, arg...)...); got["code"] != "AGENT_TARGET_REQUIRED" {
			t.Fatal(got)
		}
	}
	if got := f.json(t, 1, "agent", "setup", "--target", "codex,unknown", "--apply", "--json"); got["code"] != "CLI_ERROR" || !fileMissing(extra) {
		t.Fatal(got)
	}
	if sum := fmt.Sprintf("%x", sha256.Sum256([]byte(metaSkillMD))); sum != "d088516e358468eb4d01cad0bd57198ecbaad4a0e0ebb233a233474c878f3b9f" || len(metaSkillMD) != 1944 {
		t.Fatal(sum)
	}
	codexRow := setup("codex", true, true)[0].(cliObject)
	main := filepath.Join(f.home, ".codex", "skills", metaSkillSlug)
	if !reflect.DeepEqual(codexRow["skill_paths"], []any{main, extra}) {
		t.Fatal(codexRow)
	}
	for _, dir := range []string{main, extra} {
		meta, _ := readLocalSkillMeta(dir)
		if meta == nil || !meta.BuiltinMeta || skillDirModified(dir, *meta) || waveRead(t, filepath.Join(dir, "SKILL.md")) != metaSkillMD || waveRead(t, filepath.Join(dir, "agents", "openai.yaml")) == "" {
			t.Fatal(dir)
		}
	}
	if !strings.Contains(waveRead(t, codexRulesPath(f.home)), `["yue","skills","ls"]`) || waveRead(t, codex) != config || waveRead(t, claude) != settings {
		t.Fatal("invalid Codex setup")
	}
	setup("codex", true, false)
	setup("claude_code", true, true)
	decode := func(raw string) cliObject {
		var m cliObject
		d := json.NewDecoder(strings.NewReader(raw))
		d.UseNumber()
		if err := d.Decode(&m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	modified := decode(waveRead(t, claude))
	permissions := modified["permissions"].(cliObject)
	allow := permissions["allow"].([]any)
	if len(allow) != 31 || allow[0] != "Read(*)" || allow[1] != "Bash(yue me:*)" || !slices.Contains(allow, any("Bash(yue skills ls:*)")) {
		t.Fatal(allow)
	}
	permissions["allow"] = allow[:2]
	if !reflect.DeepEqual(modified, decode(settings)) {
		t.Fatal(modified)
	}
	rec := f.a.loadMultiClientLedger().Clients["claude_code"]
	if rec == nil || rec.Applied || len(rec.Files) > 0 || len(rec.CLIGrants) != 29 || slices.Contains(rec.CLIGrants, "Bash(yue me:*)") {
		t.Fatal(rec)
	}
	if row := setup("cursor", true, true)[0].(cliObject); row["allowlist"] != nil {
		t.Fatal(row)
	}
	for _, name := range []string{".claude", ".cursor"} {
		dir := filepath.Join(f.home, name, "skills", metaSkillSlug)
		if waveRead(t, filepath.Join(dir, "SKILL.md")) != metaSkillMD || !fileMissing(filepath.Join(dir, "agents", "openai.yaml")) || fileMissing(filepath.Join(dir, directSkillMetaFile)) {
			t.Fatal(dir)
		}
	}
	before = snapshot()
	setup(all, true, false)
	setup(all, false, false)
	if !reflect.DeepEqual(before, snapshot()) {
		t.Fatal("setup rewrote files")
	}
	cleanup := func(exit int) cliObject {
		return f.json(t, exit, "cleanup", "--confirm-clean-managed", "--json")["result"].(cliObject)
	}
	cleanup(0)
	if !fileMissing(extra) || !fileMissing(main) || !fileMissing(codexRulesPath(f.home)) || waveRead(t, codex) != config || !reflect.DeepEqual(decode(waveRead(t, claude)), decode(settings)) {
		t.Fatal("cleanup changed personal settings or left unmodified skill")
	}
	if err := f.a.installMetaSkill([]string{"codex"}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(extra, "SKILL.md")
	if waveRead(t, file) != metaSkillMD || fileMissing(main) {
		t.Fatal("sync did not install both copies")
	}
	writeTestFile(t, file, []byte("personal edits"))
	cleanup(4)
	if waveRead(t, file) != "personal edits" || !fileMissing(main) {
		t.Fatal("modified copy lost")
	}
	t.Setenv("YUE_CODEX_SKILLS_DIR", filepath.Dir(extra))
	if row := setup("codex", false, true)[0].(cliObject); !reflect.DeepEqual(row["skill_paths"], []any{extra}) {
		t.Fatal("duplicate paths", row)
	}
	meta, _ := readLocalSkillMeta(extra)
	meta.BuiltinMeta = false
	meta.FileHashes = map[string]string{"SKILL.md": protocol.SHA([]byte("personal edits"))}
	if err := writeJSON(filepath.Join(extra, directSkillMetaFile), meta); err != nil {
		t.Fatal(err)
	}
	cleanup(0)
	if waveRead(t, file) != "personal edits" {
		t.Fatal("non-builtin removed")
	}
	t.Setenv("YUE_CODEX_SKILLS_DIR", "")
	t.Setenv("YUE_NO_META_SKILL", "1")
	setup("claude", true, true)
	f.json(t, 0, "unlink", "--json")
	if !reflect.DeepEqual(decode(waveRead(t, claude)), decode(settings)) {
		t.Fatal("unlink changed personal settings")
	}
	outside := filepath.Join(t.TempDir(), "settings.json")
	if err := os.Rename(claude, outside); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, claude); err != nil {
		t.Fatal(err)
	}
	before = snapshot()
	setup("claude_code", true, false)
	if !reflect.DeepEqual(before, snapshot()) || !reflect.DeepEqual(decode(waveRead(t, outside)), decode(settings)) {
		t.Fatal("followed symlink")
	}
	t.Setenv("YUE_NO_CLI_ALLOWLIST", "1")
	setup(all, true, false)
	if !fileMissing(main) || !fileMissing(codexRulesPath(f.home)) {
		t.Fatal("opt-outs ignored")
	}
}

func TestV105BudgetCompactUnlimitedAndMissingQuota(t *testing.T) {
	unlimited := true
	quota := ""
	f := newCLIHandlerFixture(t, true, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/client/budget":
			if unlimited {
				fmt.Fprint(w, `{"currency":"CNY","unlimited":true,"spent_micro":0,"limit_micro":0,"remaining_micro":0}`)
				return
			}
			fmt.Fprint(w, `{"currency":"CNY","unlimited":false,"limit_micro":10000000,"spent_micro":2000000,"remaining_micro":8000000,"can_request_budget":true}`)
		case "/api/v1/client/bootstrap":
			fmt.Fprintf(w, `{"user":{"username":"mei"}%s}`, quota)
		case "/api/v1/client/cli-release":
			fmt.Fprint(w, `{"configured":false}`)
		case "/gateway/v1/models":
			fmt.Fprint(w, `{"data":[]}`)
		default:
			t.Fatal(r.URL)
		}
	})
	got := f.json(t, 0, "budget", "--compact")
	human := f.run(t, 0, "budget")
	if got["limit"] != "不限额" || got["remaining"] != "不限额" || strings.Contains(fmt.Sprint(got, human), "¥0.00") || strings.Count(human, "不限额") != 2 {
		t.Fatal(got, human)
	}
	unlimited = false
	if got := f.json(t, 0, "budget", "--compact"); got["limit"] != "¥10.00" || got["spent"] != "¥2.00" || got["remaining"] != "¥8.00" || got["portal_budget_url"] != waveOrigin+"/#keys?action=request-budget" {
		t.Fatal(got)
	}
	quota = `,"quota":{"unlimited":true}`
	f.json(t, 0, "auth", "login", "--api-key", cliKey, "--json")
	if got := f.json(t, 0, "status", "--compact"); got["unlimited"] != true || got["remaining"] != "不限额" {
		t.Fatal(got)
	}
	quota = ""
	for _, tc := range []struct {
		args []string
		key  string
	}{
		{[]string{"whoami", "--json"}, "budget"}, {[]string{"whoami", "--compact"}, "remaining"},
		{[]string{"status", "--compact"}, "remaining"}, {[]string{"auth", "login", "--api-key", cliKey, "--json"}, "quota"},
	} {
		got := f.json(t, 0, tc.args...)
		if v, ok := got[tc.key]; !ok || v != nil || got["unlimited"] == true || strings.Contains(fmt.Sprint(got), "¥0.00") {
			t.Fatal(got)
		}
		if tc.args[0] == "status" && got["unlimited"] != false {
			t.Fatal(got)
		}
	}
	for _, args := range [][]string{{"whoami"}, {"status"}, {"auth", "login", "--api-key", cliKey}} {
		out := f.run(t, 0, args...)
		if !strings.Contains(out, "余额 —（需 budget:read）") || strings.Contains(out, "不限额") || strings.Contains(out, "¥0.00") {
			t.Fatal(out)
		}
	}
	if s, err := f.a.LoadDirectSession(); err != nil || s.HasQuota || s.Quota != (DirectQuota{}) {
		t.Fatal("cached quota persisted", err)
	}
}

func TestV105SkillCatalogPagingNeverPrunesUnseen(t *testing.T) {
	t.Setenv("YUE_CODEX_SKILLS_DIR", "")
	var offsets []int
	var headers []string
	checks := map[string]int{}
	mode := "paged"
	rows := make([]DirectRemoteSkill, 505)
	for i := range rows {
		rows[i] = DirectRemoteSkill{Slug: fmt.Sprintf("skill-%d", i+1), Version: "1"}
	}
	f := newCLIHandlerFixture(t, true, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+cliKey {
			t.Fatal("missing auth")
		}
		if r.URL.Path == "/api/v1/client/skills/activity" {
			w.WriteHeader(204)
			return
		}
		if r.URL.Path != "/api/v1/client/skills" || r.Method != "GET" {
			t.Fatal(r.URL)
		}
		q := r.URL.Query()
		if slug := q.Get("slug"); slug != "" {
			checks[slug]++
			switch slug {
			case "visible":
				fmt.Fprint(w, `{"skills":[{"slug":"other"},{"slug":"visible"}]}`)
			case "unavailable":
				w.WriteHeader(500)
			case "malformed":
				fmt.Fprint(w, "{")
			case "unknown":
				fmt.Fprint(w, `{"skills":null}`)
			case "retired":
				fmt.Fprint(w, `{"skills":[]}`)
			default:
				t.Fatal("unexpected lookup", slug)
			}
			return
		}
		offset, err := strconv.Atoi(q.Get("offset"))
		if err != nil || q.Get("limit") != "500" {
			t.Fatal(q)
		}
		offsets = append(offsets, offset)
		headers = append(headers, r.Header.Get("If-None-Match"))
		w.Header().Set("ETag", fmt.Sprintf("tag-%d", offset))
		page := cliObject{"signing_key_id": fmt.Sprintf("key-%d", offset)}
		switch mode {
		case "paged":
			if offset != 0 && offset != 200 {
				t.Fatal(offset)
			}
			page["skills"] = rows[offset:min(205, offset+200)]
			page["complete"], page["next_offset"] = offset == 200, 200
		case "legacy":
			page["skills"] = rows[offset:min(505, offset+500)]
		case "endless":
			page["complete"], page["skills"] = false, rows[:1]
		case "stalled":
			page["complete"], page["skills"] = false, []any{}
		case "dedupe":
			if offset == 0 {
				page["complete"], page["next_offset"], page["skills"] = false, 9, rows[:2]
			} else {
				page["complete"] = true
				page["skills"] = []DirectRemoteSkill{{Slug: "skill-1", Version: "later"}, {}, {}, rows[2]}
			}
		case "single":
			page["skills"] = rows[:1]
		default:
			t.Fatal(mode)
		}
		if err := json.NewEncoder(w).Encode(page); err != nil {
			t.Fatal(err)
		}
	})
	a := f.a
	roots := []string{codexSkillsDir(f.home), filepath.Join(f.home, ".claude", "skills")}
	seed := func(root, slug string) string {
		t.Helper()
		dir := filepath.Join(root, slug)
		data := []byte("# " + slug + "\n")
		writeTestFile(t, filepath.Join(dir, "SKILL.md"), data)
		meta := LocalSkillMeta{ManagedBy: metaSkillSlug, Slug: slug, Version: "1", PortalURL: waveOrigin, FileHashes: map[string]string{"SKILL.md": protocol.SHA(data)}}
		if err := writeJSON(filepath.Join(dir, directSkillMetaFile), meta); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	live := seed(roots[0], "skill-203")
	candidates := []string{"visible", "unavailable", "malformed", "unknown", "retired"}
	for _, root := range roots {
		for _, slug := range candidates {
			dir := seed(root, slug)
			if slug == "visible" || slug == "unavailable" {
				writeTestFile(t, filepath.Join(dir, "SKILL.md"), []byte("# local changes"))
			}
		}
	}
	sync := func() (DirectSkillSyncSummary, error) {
		offsets, headers = nil, nil
		a.skillSyncMu.Lock()
		defer a.skillSyncMu.Unlock()
		return a.syncSkillsLocked(t.Context(), []string{"codex", "claude_code"}, DirectSkillSyncOptions{}, true)
	}
	writeTestFile(t, a.catalogFile(), []byte(`{"etag":"legacy","skills":[]}`))
	got, err := sync()
	if err != nil || got.Pruned != 1 || got.UpToDate != 1 || got.Failed != 0 || len(got.Conflicts) != 0 || !slices.Equal(offsets, []int{0, 200}) || !slices.Equal(headers, []string{"", ""}) || !fileMissing(a.catalogFile()) || fileMissing(live) {
		t.Fatal(got, err, offsets, headers)
	}
	for _, slug := range candidates {
		if checks[slug] != 1 {
			t.Fatal(checks)
		}
		for _, root := range roots {
			dir := filepath.Join(root, slug)
			if slug == "retired" {
				if !fileMissing(dir) {
					t.Fatal(dir)
				}
			} else if meta, _ := readLocalSkillMeta(dir); meta == nil || meta.UpdateConflict {
				t.Fatal(dir, meta)
			}
		}
	}
	mode = "legacy"
	far := seed(roots[0], "skill-505")
	if got, err := sync(); err != nil || got.UpToDate != 2 || got.Pruned != 0 || !slices.Equal(offsets, []int{0, 500}) || fileMissing(far) {
		t.Fatal(got, offsets, err)
	}
	sess, err := a.LoadDirectSession()
	if err != nil {
		t.Fatal(err)
	}
	mode = "single"
	cat, _, err := a.fetchSkillCatalog(t.Context(), sess, cliKey, true)
	if err != nil || !cat.complete || !cat.singlePage {
		t.Fatal(cat, err)
	}
	a.saveSkillCatalog(cat)
	var cache skillCatalogCache
	if readJSON(a.catalogFile(), &cache) != nil || !cache.SinglePage || cache.ETag != "tag-0" {
		t.Fatal(cache)
	}
	mode = "dedupe"
	offsets, headers = nil, nil
	cat, _, err = a.fetchSkillCatalog(t.Context(), sess, cliKey, true)
	if err != nil || !cat.complete || cat.singlePage || cat.etag != "tag-0" || cat.SigningKeyID != "key-0" || !slices.Equal(offsets, []int{0, 9}) || !slices.Equal(headers, []string{"tag-0", ""}) || len(cat.Skills) != 5 || cat.Skills[0].Version != "1" || cat.Skills[4].Slug != "skill-3" {
		t.Fatal(cat, err, offsets, headers)
	}
	before := waveRead(t, a.catalogFile())
	mode = "endless"
	if got, err := sync(); err == nil || got.Pruned != 0 || len(offsets) != 40 || offsets[39] != 39 || fileMissing(live) || waveRead(t, a.catalogFile()) != before {
		t.Fatal(got, err, offsets)
	} else if exit, code, _ := cliFailure(err); exit != 1 || code != "SKILL_CATALOG_TOO_LARGE" {
		t.Fatal(err)
	}
	mode = "stalled"
	if got, err := sync(); err == nil || got.Pruned != 0 || len(offsets) != 1 || fileMissing(far) {
		t.Fatal(got, err, offsets)
	}
}

func TestV105DirectInstallResolvesBySlug(t *testing.T) {
	t.Setenv("YUE_CODEX_SKILLS_DIR", "")
	md := []byte("# Skill 250\n")
	bundle := makeTestZip(t, []zipTestEntry{{Name: "SKILL.md", Body: md}})
	item := DirectRemoteSkill{ID: "version-250", SkillID: "id-250", Slug: "skill-250", Name: "Skill 250", Version: "1", SHA256: protocol.SHA(bundle)}
	var requests []string
	f := newCLIHandlerFixture(t, true, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/client/skills":
			requests = append(requests, r.URL.RawQuery)
			q := r.URL.Query()
			switch {
			case q.Get("slug") == "denied":
				w.WriteHeader(401)
			case q.Get("slug") == "skill-250" || q.Get("offset") == "200":
				_ = json.NewEncoder(w).Encode(skillCatalog{Skills: []DirectRemoteSkill{item}})
			case q.Get("offset") == "0":
				fmt.Fprint(w, `{"skills":[{"slug":"first"}],"complete":false,"next_offset":200}`)
			default:
				fmt.Fprint(w, `{"skills":[]}`)
			}
		case "/api/v1/client/skills/version-250/bundle.zip":
			w.Write(bundle)
		case "/api/v1/client/skills/activity":
			w.WriteHeader(204)
		default:
			t.Fatal(r.URL)
		}
	})
	got := f.json(t, 0, "skills", "install", "skill-250", "--targets", "codex", "--json")
	if got["slug"] != item.Slug || got["ok"] != true || !slices.Equal(requests, []string{"slug=skill-250"}) || waveRead(t, filepath.Join(codexSkillsDir(f.home), item.Slug, "SKILL.md")) != string(md) {
		t.Fatal(got, requests)
	}
	requests = nil
	got = f.json(t, 0, "skills", "install", "id-250", "--targets", "claude", "--json")
	if got["slug"] != item.Slug || !slices.Equal(requests, []string{"slug=id-250", "limit=500&offset=0", "limit=500&offset=200"}) {
		t.Fatal(got, requests)
	}
	requests = nil
	f.json(t, 2, "skills", "install", "denied", "--json")
	if !slices.Equal(requests, []string{"slug=denied"}) {
		t.Fatal(requests)
	}
}

func TestV105JSONContractOkAndCompactDiscover(t *testing.T) {
	scopes := []any{"profile:read", "budget:read", "skills:read", "skills:write", "connectors:read", "gateway:invoke", "usage:read", "ops:read"}
	var recent, projected []any
	for i, slug := range []string{"weekly-sales-report", "new-staff-onboarding", "team-morning-standup", "fourth", "fifth"} {
		recent = append(recent, cliObject{"slug": slug, "version": "1.2.3", "display_name": "内部工作流程", "updated_at": "2026-12-24T08:00:00Z"})
		if i < 3 {
			projected = append(projected, cliObject{"slug": slug, "version": "1.2.3"})
		}
	}
	server := cliObject{
		"ok": true, "api_version": 1, "server_version": "1.0.5", "features": cliObject{"scoped_tokens": true},
		"scopes":     cliObject{"effective": scopes, "role_ceiling": scopes, "catalog": scopes, "scope_mode": "full"},
		"cli":        cliObject{"latest_version": "1.0.6", "update_available": false, "download_url": "https://example.org/get"},
		"skills":     cliObject{"total": 205, "recent": recent, "categories": []any{"行政", "人事"}},
		"connectors": cliObject{"mcp": 3, "cli_tools": 2, "other": 1},
		"endpoints":  strings.Repeat("ignored", 600),
	}
	f := newCLIHandlerFixture(t, true, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/client/capabilities":
			if server == nil {
				w.WriteHeader(503)
				fmt.Fprint(w, `{"code":"OFFLINE"}`)
				return
			}
			_ = json.NewEncoder(w).Encode(server)
		case "/gateway/v1/models":
			fmt.Fprint(w, `{"data":[]}`)
		case "/api/v1/client/connector-status":
			fmt.Fprint(w, `{"items":[]}`)
		default:
			t.Fatal(r.URL)
		}
	})
	for _, args := range [][]string{{"schema", "auth", "login"}, {"diag"}, {"clients"}} {
		if got := f.json(t, 0, append(args, "--json")...); got["ok"] != true {
			t.Fatal(got)
		}
		cmd, _ := lookupCLICommand(args[0])
		if !slices.Contains(cmd.Output, "ok") {
			t.Fatal(cmd.Output)
		}
	}
	human := f.run(t, 0, "clients")
	full := f.json(t, 0, "clients", "--json")["clients"].([]any)
	if json.Valid([]byte(human)) || len(full) == 0 || len(full) != strings.Count(human, "\n") {
		t.Fatal(human)
	}
	for _, v := range full {
		client := v.(cliObject)
		installed, synced := "未安装", "未同步"
		if client["detected"] == true {
			installed = "已安装"
		}
		if client["connected"] == true {
			synced = "已同步"
		}
		if !strings.Contains(human, fmt.Sprintf("%s  %s  %s\n", client["title"], installed, synced)) {
			t.Fatal(client, human)
		}
	}
	if got := f.json(t, 0, "clients", "--compact"); got["ok"] != true || len(got) != 2 {
		t.Fatal(got)
	}
	fullDiscover := f.json(t, 0, "discover", "--json")
	if fullDiscover["server"].(cliObject)["endpoints"] != server["endpoints"] {
		t.Fatal("lost server fields")
	}
	for _, v := range fullDiscover["cli"].(cliObject)["commands"].([]any) {
		if _, ok := v.(cliObject)["ok"]; ok {
			t.Fatal(v)
		}
	}
	raw := f.run(t, 0, "discover", "--json", "--compact")
	if len(raw) > 2560 {
		t.Fatalf("compact response is %d bytes: %s", len(raw), raw)
	}
	t.Logf("compact discover: %d bytes", len(raw))
	var got cliObject
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	commands := cliObject{}
	for _, cmd := range cliCommands {
		if !cmd.Hidden {
			commands[cmd.Name] = cmd.Summary
		}
	}
	var readonly []any
	for _, prefix := range readOnlyPrefixes() {
		readonly = append(readonly, prefix)
	}
	osName, arch := cliPlatform()
	want := cliObject{"ok": true,
		"cli":    cliObject{"version": clientVersion(), "os": osName, "arch": arch, "commands": commands, "read_only": readonly, "more": "yue schema <命令> --json"},
		"server": cliObject{"server_version": "1.0.5", "scopes": scopes, "latest_version": "1.0.6", "update_available": false, "skills_total": float64(205), "recent_skills": projected, "connectors": cliObject{"mcp": float64(3), "cli_tools": float64(2)}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatal(got)
	}
	server = cliObject{"ok": true, "skills": cliObject{"total": 0}, "connectors": cliObject{"mcp": 0}}
	if got := f.json(t, 0, "discover", "--compact"); !reflect.DeepEqual(got["server"], cliObject{"skills_total": float64(0), "connectors": cliObject{"mcp": float64(0)}}) {
		t.Fatal(got)
	}
	server = cliObject{"server_version": strings.Repeat("v", 4096)}
	if raw := f.run(t, 0, "discover", "--compact"); len(raw) > 2560 || !strings.Contains(raw, "server_error") {
		t.Fatal("oversized server data was not bounded")
	}
	server = nil
	if got := f.json(t, 0, "discover", "--compact"); got["server"] != nil || got["server_error"].(cliObject)["code"] != "OFFLINE" {
		t.Fatal(got)
	}
}

func TestV105ErrorExitMapping(t *testing.T) {
	const skillHint = "请检查失败项目，在 yue gui 中处理本地修改后重试。"
	for _, tc := range []struct {
		code string
		exit int
		hint string
	}{
		{"CLI_RELEASE_MISMATCH", 1, "发布文件与清单不符，请联系企业管理员重新发布。"},
		{"API_KEY_LIMIT_REACHED", 1, "个人有效密钥已达上限，请在工作台「密钥与用量」吊销不再使用的旧密钥后重试。"},
		{"VERSION_CONFLICT", 3, skillHint}, {"IMPORT_CONFLICT", 3, skillHint}, {"ACTIVE_SKILL_VERSION", 3, skillHint},
		{"ANOTHER_CONFLICT", 3, "状态已变化，请刷新后重试。"},
	} {
		err := parseDirectHTTPError(409, []byte(fmt.Sprintf(`{"code":%q}`, tc.code)))
		if exit, code, hint := cliFailure(err); exit != tc.exit || code != tc.code || hint != tc.hint {
			t.Fatal(exit, code, hint)
		}
	}
	for _, err := range []error{errCLIPartial, fmt.Errorf("install: %w", errSkillConflict), errors.New("SKILL_LOCAL_CONFLICT: edited"), errors.New("SKILL_LOCAL_SYMLINK_CONFLICT: linked")} {
		if exit, code, hint := cliFailure(err); exit != 3 || code != "SKILL_CONFLICT" || hint != skillHint {
			t.Fatal(exit, code, hint)
		}
	}
	f := newCLIHandlerFixture(t, true, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(422)
		fmt.Fprint(w, `{"code":"SKILL_SECRET_DETECTED","message":"发现敏感信息","details":{"extra":"retained","findings":[{"file":"SKILL.md","line":5,"rule_id":"token"}]}}`)
	})
	dir := filepath.Join(f.home, "example")
	writeTestFile(t, filepath.Join(dir, "SKILL.md"), []byte("# example\n"))
	for _, args := range [][]string{{"skills", "show", "example", "--json"}, {"skills", "push", dir, "--compact"}} {
		got := f.json(t, 1, args...)
		details, _ := got["details"].(cliObject)
		want := []any{cliObject{"file": "SKILL.md", "line": float64(5), "rule_id": "token"}}
		if got["code"] != "SKILL_SECRET_DETECTED" || !reflect.DeepEqual(got["findings"], want) || !reflect.DeepEqual(details["findings"], want) || args[1] == "show" && details["extra"] != "retained" {
			t.Fatal(got)
		}
	}
}

func TestV105PushShareURLAndRawWarning(t *testing.T) {
	const md = "<!-- yue:skill=weekly@1 -->\n# 原文\n\n  缩进，末尾无换行"
	var risk string
	var scripts bool
	f := newCLIHandlerFixture(t, true, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/client/skills/push":
			if r.Method != "POST" {
				t.Fatal(r.Method)
			}
			fmt.Fprint(w, `{"slug":"weekly","name":"周报","version":"1","state":"published"}`)
		case "/api/v1/client/skills/weekly/show":
			_ = json.NewEncoder(w).Encode(cliObject{"risk_level": risk, "has_scripts": scripts, "skill_md": md, "skill_md_clean": "cleaned"})
		case "/api/v1/client/skills/search":
			fmt.Fprint(w, `{"query":"周报","total":1,"match":"fuzzy","items":[{"slug":"weekly","match":{"field":"name"}}]}`)
		default:
			t.Fatal(r.URL)
		}
	})
	dir := filepath.Join(f.home, "weekly")
	writeTestFile(t, filepath.Join(dir, "SKILL.md"), []byte(md))
	for _, flag := range []string{"--json", "--compact"} {
		if got := f.json(t, 0, "skills", "push", dir, flag); got["ok"] != true || got["share_url"] != waveOrigin+"/#skills?install=weekly" {
			t.Fatal(got)
		}
	}
	for _, tc := range []struct {
		level   string
		scripts bool
		warning string
	}{
		{"", false, ""}, {"low", false, ""}, {"medium", false, "medium"}, {"high", false, "high"}, {"", true, "low，含脚本"}, {"low", true, "low，含脚本"}, {"high", true, "high，含脚本"},
	} {
		risk, scripts = tc.level, tc.scripts
		short := f.json(t, 0, "skills", "show", "weekly", "--compact")
		if short["risk_level"] != risk || short["has_scripts"] != scripts || (risk != "" && short["risk"] != risk) {
			t.Fatal(short)
		}
		var out, stderr bytes.Buffer
		exit := RunCLI(t.Context(), []string{"skills", "show", "weekly", "--raw"}, CLIOptions{HomeDir: f.home, StateDir: f.a.Dir, Stdout: &out, Stderr: &stderr})
		want := ""
		if tc.warning != "" {
			want = "[YUE] 注意：该技能风险等级 " + tc.warning + "；技能内容仅供参考，执行其中命令前须经用户确认。\n"
		}
		if exit != 0 || out.String() != md || stderr.String() != want {
			t.Fatal(exit, out.String(), stderr.String())
		}
	}
	got := f.json(t, 0, "skills", "search", "周报", "--compact")
	if got["match"] != "fuzzy" || !reflect.DeepEqual(got["items"].([]any)[0].(cliObject)["match"], cliObject{"field": "name"}) {
		t.Fatal(got)
	}
}
