package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestYueCLIE2E(t *testing.T) {
	// 1. Build the real `yue` binary into t.TempDir() (never inside the repository).
	binDir := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	binName := "yue"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	yueBin := filepath.Join(binDir, binName)
	buildCmd := exec.Command("go", "build", "-o", yueBin, filepath.Join("..", "..", "cmd", "yue"))
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build ./cmd/yue failed: %v\n%s", err, string(out))
	}

	// 2. Start a real management.Server + dummy upstream MCP server holding corporate secrets.
	const corpSecret = "corp-secret-live-token-2026"
	const corpHeader = "corp-secret-x-org-header"
	upstreamMCP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"tools":[]}}`)
	}))
	defer upstreamMCP.Close()

	env := newWaveAE2EEnv(t)
	if _, err := env.srv.DB.Exec(`UPDATE tenants SET billing_timezone='UTC'`); err != nil {
		t.Fatal(err)
	}
	deptID := env.createDept(t, "销售部")
	memberID, memClient, memCSRF := env.createMember(t, "王小雨", "wangxy", "member", deptID, "Pass2026!wang")
	pat := env.createPAT(t, memClient, memCSRF, "yue-cli-e2e")

	// Quick-publish `客户晨会` (`ke-hu-chen-hui` @ 1.0.0) with real Ed25519 signature + openai.yaml + ROI marker.
	var pub struct {
		SkillID   string `json:"skill_id"`
		VersionID string `json:"skill_version_id"`
		Slug      string `json:"slug"`
		Version   string `json:"version"`
		State     string `json:"state"`
		Sig       string `json:"ed25519_sig"`
	}
	env.portalCall(t, env.admin, env.adminCSRF, http.MethodPost, "/api/v1/skills/quick-publish", map[string]any{
		"display_name": "客户晨会",
		"slug":         "ke-hu-chen-hui",
		"summary":      "每日销售客户晨会纪要与跟进清单",
		"category":     "销售",
		"tags":         []string{"晨会", "客户"},
		"skill_md":     "---\nname: ke-hu-chen-hui\ndescription: 每日销售客户晨会纪要与跟进清单\n---\n\n# 客户晨会\n\n1. 汇总昨日重点客户进展\n2. 列出今日拜访与跟进事项\n",
		"is_default":   false,
	}, http.StatusOK, &pub)
	if pub.State != "published" || pub.Slug != "ke-hu-chen-hui" || pub.Version != "1.0.0" || pub.Sig == "" {
		t.Fatalf("unexpected quick-publish response: %+v", pub)
	}

	// Configure enterprise office CLI + shared HTTP MCP with corporate secrets.
	env.portalCall(t, env.admin, env.adminCSRF, http.MethodPost, "/api/v1/tenant/connectors", map[string]any{
		"preset": "dingtalk_cli",
	}, http.StatusCreated, nil)
	env.portalCall(t, env.admin, env.adminCSRF, http.MethodPost, "/api/v1/tenant/connectors", map[string]any{
		"slug":         "erp-mcp",
		"name":         "ERP 数据",
		"summary":      "共享 ERP 查询接口",
		"transport":    "streamable_http",
		"auth_mode":    "shared",
		"endpoint_url": upstreamMCP.URL + "/mcp",
		"headers": map[string]string{
			"Authorization": "Bearer " + corpSecret,
			"X-Corp-Key":    corpHeader,
		},
	}, http.StatusCreated, nil)

	// Seed one real settled usage request attributed to `ke-hu-chen-hui` so budget & usage return live figures.
	now := time.Now().UTC().Add(-time.Minute)
	usageID := uuid.NewString()
	month := now.Format("2006-01")
	if _, err := env.srv.DB.Exec(`INSERT INTO usage_requests(id,tenant,member,device,route,month,price_id,input_price,cached_price,output_price,reserved,amount,state,created,
		member_name,department_id,department_name,input_tokens,cached_tokens,output_tokens,channel_id,channel_group,source_kind,endpoint,
		stream,cache_creation_tokens,standard_micro,wholesale_micro,latency_ms,ttft_ms,http_status,error_code,failover_attempts)
		SELECT $1,m.tenant,m.id,'pat:e2e','demo-work',$2,'price','1','1','1',2500000,2500000,'settled',$3,
			m.name,$4,COALESCE(d.name,''),1200,300,300,'','默认组','official','/v1/responses',1,0,2500000,1000000,180,45,200,'',0
		FROM members m LEFT JOIN departments d ON d.tenant=m.tenant AND d.id=$4 WHERE m.id=$5`,
		usageID, month, now.Unix(), deptID, memberID); err != nil {
		t.Fatalf("seed usage_requests: %v", err)
	}
	if err := env.srv.Ledger().RecordTelemetry(t.Context(), usageID, ledger.RequestTelemetry{
		HTTPStatus:         200,
		LatencyMS:          180,
		SkillSlug:          "ke-hu-chen-hui",
		SkillVersion:       "1.0.0",
		SkillInvocationKey: "e2e-inv-1",
	}); err != nil {
		t.Fatalf("RecordTelemetry: %v", err)
	}

	// 3. Prepare isolated tempHome & stateDir so the live `yue` binary never touches host files/keyring.
	tempHome := t.TempDir()
	stateDir := filepath.Join(t.TempDir(), "state")

	claudeSettingsPath := filepath.Join(tempHome, ".claude", "settings.json")
	writeTestFile(t, claudeSettingsPath, []byte("{\n  \"permissions\": {\n    \"allow\": [\"Read(*)\"]\n  },\n  \"user_pref\": \"keep\"\n}\n"))
	writeTestFile(t, filepath.Join(tempHome, ".codex", "config.toml"), []byte("# pre-existing user codex config\n"))
	writeTestFile(t, filepath.Join(tempHome, ".local", "bin", "dws"), []byte("#!/bin/sh\nexit 0\n"))
	if err := os.Chmod(filepath.Join(tempHome, ".local", "bin", "dws"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(tempHome, ".dws", "auth.json"), []byte(`{"token":"local-dws"}`))

	tempTmp := filepath.Join(tempHome, "tmp")
	tempAppData := filepath.Join(tempHome, "AppData", "Roaming")
	tempLocalAppData := filepath.Join(tempHome, "AppData", "Local")
	for _, d := range []string{tempTmp, tempAppData, tempLocalAppData} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	baseEnv := []string{
		"HOME=" + tempHome,
		"USERPROFILE=" + tempHome,
		"APPDATA=" + tempAppData,
		"LOCALAPPDATA=" + tempLocalAppData,
		"TEMP=" + tempTmp,
		"TMP=" + tempTmp,
		"XDG_CONFIG_HOME=" + filepath.Join(tempHome, ".config"),
		"XDG_DATA_HOME=" + filepath.Join(tempHome, ".local", "share"),
		"PATH=" + binDir + string(os.PathListSeparator) + "/usr/bin" + string(os.PathListSeparator) + "/bin",
		"DBUS_SESSION_BUS_ADDRESS=",
		"NO_PROXY=127.0.0.1,localhost",
		"no_proxy=127.0.0.1,localhost",
		"HTTP_PROXY=",
		"HTTPS_PROXY=",
		"ALL_PROXY=",
		"YUE_AGENT_BRIDGE_PORT=0",
		"YUE_CODEX_SKILLS_DIR=",
		"YUE_NO_META_SKILL=",
		"YUE_NO_CLI_ALLOWLIST=",
	}
	if runtime.GOOS == "windows" {
		for _, k := range []string{"SYSTEMROOT", "WINDIR", "COMSPEC", "PATHEXT"} {
			if v := os.Getenv(k); v != "" {
				baseEnv = append(baseEnv, k+"="+v)
			}
		}
	}
	if runtime.GOOS == "darwin" {
		// Preserve full macOS session environment (Keychain / XPC / LaunchServices) while keeping HOME & proxy isolated.
		overrideKeys := map[string]bool{
			"HOME": true, "XDG_CONFIG_HOME": true, "XDG_DATA_HOME": true, "PATH": true,
			"DBUS_SESSION_BUS_ADDRESS": true, "NO_PROXY": true, "no_proxy": true,
			"HTTP_PROXY": true, "http_proxy": true, "HTTPS_PROXY": true, "https_proxy": true,
			"ALL_PROXY": true, "all_proxy": true, "YUE_AGENT_BRIDGE_PORT": true,
			"YUE_CODEX_SKILLS_DIR": true, "YUE_NO_META_SKILL": true, "YUE_NO_CLI_ALLOWLIST": true,
		}
		var darwinEnv []string
		for _, kv := range os.Environ() {
			k, _, ok := strings.Cut(kv, "=")
			if ok && !overrideKeys[k] {
				darwinEnv = append(darwinEnv, kv)
			}
		}
		baseEnv = append(darwinEnv, baseEnv...)
		if realHome, err := os.UserHomeDir(); err == nil && realHome != "" {
			if err := os.MkdirAll(filepath.Join(tempHome, "Library", "Preferences"), 0o700); err != nil {
				t.Fatal(err)
			}
			src := filepath.Join(realHome, "Library", "Preferences", "com.apple.security.plist")
			dst := filepath.Join(tempHome, "Library", "Preferences", "com.apple.security.plist")
			if _, err := os.Stat(src); err == nil && os.Symlink(src, dst) == nil {
				t.Cleanup(func() { _ = os.Remove(dst) })
			}
		}
	}

	runYue := func(wantExit int, args ...string) (string, string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
		defer cancel()
		fullArgs := append([]string{"--state-dir", stateDir}, args...)
		cmd := exec.CommandContext(ctx, yueBin, fullArgs...)
		cmd.Env = baseEnv
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		gotExit := 0
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				gotExit = exitErr.ExitCode()
			} else {
				t.Fatalf("exec yue %v failed: %v", args, err)
			}
		}
		if gotExit != wantExit {
			t.Fatalf("yue %v: exit=%d want=%d\nstdout=%s\nstderr=%s", args, gotExit, wantExit, stdout.String(), stderr.String())
		}
		for _, forbidden := range []string{corpSecret, corpHeader, "corp-secret", upstreamMCP.URL, pat} {
			if strings.Contains(stdout.String(), forbidden) || strings.Contains(stderr.String(), forbidden) {
				t.Fatalf("yue %v leaked forbidden secret %q\nstdout=%s\nstderr=%s", args, forbidden, stdout.String(), stderr.String())
			}
		}
		return stdout.String(), stderr.String()
	}

	runYueJSON := func(wantExit int, args ...string) map[string]any {
		t.Helper()
		stdout, stderr := runYue(wantExit, args...)
		if stderr != "" {
			t.Fatalf("yue %v: expected empty stderr in JSON mode, got %q", args, stderr)
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(stdout), &obj); err != nil {
			t.Fatalf("yue %v: invalid JSON: %v\n%s", args, err, stdout)
		}
		if slices.Contains(args, "--compact") && strings.Count(stdout, "\n") != 1 {
			t.Fatalf("yue %v: expected single-line compact JSON, got:\n%s", args, stdout)
		}
		return obj
	}

	// 4. Login via real `yue login`.
	loginOut := runYueJSON(0, "login", "--portal", env.httpSrv.URL, "--allow-http", "--api-key", pat, "--json")
	if loginOut["ok"] != true {
		t.Fatalf("login ok != true: %+v", loginOut)
	}
	sessDoc, err := readExistingJSONMap(filepath.Join(stateDir, directSessionFilename))
	if err != nil || fieldText(sessDoc, "signing_public_key_b64") == "" {
		t.Fatalf("expected persisted Ed25519 signing_public_key_b64 after login: err=%v doc=%+v", err, sessDoc)
	}

	// 5. `yue skills search "晨会" --json --compact` -> finds `客户晨会` with ok: true.
	searchOut := runYueJSON(0, "skills", "search", "晨会", "--json", "--compact")
	if searchOut["ok"] != true || searchOut["total"] != float64(1) {
		t.Fatalf("unexpected skills search output: %+v", searchOut)
	}
	items, _ := searchOut["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("expected 1 item, got %+v", searchOut)
	}
	hit, _ := items[0].(map[string]any)
	if hit["slug"] != "ke-hu-chen-hui" || hit["name"] != "客户晨会" || hit["version"] != "1.0.0" {
		t.Fatalf("unexpected skill hit: %+v", hit)
	}

	// 6. `yue skills show ke-hu-chen-hui --raw` -> prints SKILL.md containing `<!-- yue:skill=ke-hu-chen-hui@1.0.0 -->`.
	rawShow, rawErr := runYue(0, "skills", "show", "ke-hu-chen-hui", "--raw")
	if rawErr != "" {
		t.Fatalf("skills show --raw stderr=%q", rawErr)
	}
	wantMarker := "<!-- yue:skill=ke-hu-chen-hui@1.0.0 -->"
	if !strings.Contains(rawShow, wantMarker) || !strings.Contains(rawShow, "# 客户晨会") {
		t.Fatalf("skills show --raw missing ROI marker or body:\n%s", rawShow)
	}
	// Non-raw human terminal output prints clean markdown without the HTML ROI marker.
	humanShow, humanErr := runYue(0, "skills", "show", "ke-hu-chen-hui")
	if humanErr != "" || strings.Contains(humanShow, "<!-- yue:skill=") || !strings.Contains(humanShow, "# 客户晨会") {
		t.Fatalf("non-raw skills show should print clean markdown without ROI marker:\nstdout=%s\nstderr=%s", humanShow, humanErr)
	}
	// JSON output returns both skill_md (with marker) and skill_md_clean (stripped).
	jsonShow := runYueJSON(0, "skills", "show", "ke-hu-chen-hui", "--json")
	if jsonShow["ok"] != true || !strings.Contains(fieldText(jsonShow, "skill_md"), wantMarker) || strings.Contains(fieldText(jsonShow, "skill_md_clean"), "<!-- yue:skill=") {
		t.Fatalf("skills show --json contract mismatch: %+v", jsonShow)
	}
	// Confirm server recorded `skill.cli_show` activity.
	var showEvents int
	if err := env.srv.DB.QueryRow(`SELECT COUNT(*) FROM skill_activity WHERE skill=$1 AND kind='skill.cli_show'`, pub.SkillID).Scan(&showEvents); err != nil || showEvents < 2 {
		t.Fatalf("expected >=2 skill.cli_show events, got %d (err=%v)", showEvents, err)
	}

	// 7. `yue skills install ke-hu-chen-hui --targets codex --json` -> real Ed25519 verified install + openai.yaml.
	installOut := runYueJSON(0, "skills", "install", "ke-hu-chen-hui", "--targets", "codex", "--json")
	if installOut["ok"] != true || installOut["slug"] != "ke-hu-chen-hui" || installOut["version"] != "1.0.0" {
		t.Fatalf("unexpected skills install output: %+v", installOut)
	}
	installedDir := filepath.Join(tempHome, ".codex", "skills", "ke-hu-chen-hui")
	installedMD, err := os.ReadFile(filepath.Join(installedDir, "SKILL.md"))
	if err != nil || !strings.Contains(string(installedMD), wantMarker) {
		t.Fatalf("installed SKILL.md invalid: err=%v body=%q", err, string(installedMD))
	}
	openAIYAML, err := os.ReadFile(filepath.Join(installedDir, "agents", "openai.yaml"))
	if err != nil {
		t.Fatalf("missing agents/openai.yaml in codex skill dir: %v", err)
	}
	parsedYAML, err := skillpack.ParseOpenAIYAML(openAIYAML)
	if err != nil || parsedYAML.Interface.DisplayName != "客户晨会" {
		t.Fatalf("invalid agents/openai.yaml: err=%v parsed=%+v\n%s", err, parsedYAML, string(openAIYAML))
	}

	// 8. `yue budget`, `yue usage`, `yue connectors`, `yue doctor` -> all exit 0, valid JSON, zero leaked secrets.
	budgetOut := runYueJSON(0, "budget", "--json", "--compact")
	if budgetOut["ok"] != true || budgetOut["currency"] != "CNY" || budgetOut["limit"] != "¥50.00" || budgetOut["spent"] != "¥2.50" || budgetOut["remaining"] != "¥47.50" {
		t.Fatalf("unexpected budget compact output: %+v", budgetOut)
	}

	usageOut := runYueJSON(0, "usage", "--json", "--compact")
	if usageOut["ok"] != true {
		t.Fatalf("unexpected usage compact output: %+v", usageOut)
	}
	totals, _ := usageOut["totals"].(map[string]any)
	if totals["requests"] != float64(1) || totals["tokens"] != float64(1500) || totals["actual"] != "¥2.50" {
		t.Fatalf("unexpected usage totals: %+v", totals)
	}
	bySkill, _ := usageOut["by_skill"].([]any)
	if len(bySkill) != 1 || bySkill[0].(map[string]any)["slug"] != "ke-hu-chen-hui" {
		t.Fatalf("unexpected usage by_skill: %+v", bySkill)
	}

	connectorsOut := runYueJSON(0, "connectors", "--json")
	if connectorsOut["ok"] != true {
		t.Fatalf("unexpected connectors output: %+v", connectorsOut)
	}
	mcps, _ := connectorsOut["mcp_connectors"].([]any)
	if len(mcps) != 1 {
		t.Fatalf("expected 1 mcp connector, got %+v", mcps)
	}
	erpMCP, _ := mcps[0].(map[string]any)
	if erpMCP["slug"] != "erp-mcp" || erpMCP["proxied"] != true || erpMCP["status"] != "ready" {
		t.Fatalf("unexpected erp-mcp view: %+v", erpMCP)
	}
	if _, hasHeaders := erpMCP["headers"]; hasHeaders {
		t.Fatalf("connectors output must not include raw headers: %+v", erpMCP)
	}
	cliTools, _ := connectorsOut["cli_tools"].([]any)
	foundDWSReady := false
	for _, rawTool := range cliTools {
		tool, _ := rawTool.(map[string]any)
		if tool["command"] == "dws" && tool["installed"] == true && tool["auth_ready"] == true {
			foundDWSReady = true
		}
	}
	if !foundDWSReady {
		t.Fatalf("expected ready dws in cli_tools, got %+v", cliTools)
	}

	doctorOut := runYueJSON(0, "doctor", "--json")
	if server, _ := doctorOut["server"].(map[string]any); server["server_version"] != protocol.Version {
		t.Fatalf("doctor server.server_version = %v, want %s", server["server_version"], protocol.Version)
	}
	statusOut := runYueJSON(0, "status", "--json")
	if session, _ := statusOut["session"].(map[string]any); session["server_version"] != protocol.Version {
		t.Fatalf("status session.server_version = %v, want %s", session["server_version"], protocol.Version)
	}
	if doctorOut["ok"] != true || doctorOut["healthy"] != true {
		t.Fatalf("expected healthy doctor output, got %+v", doctorOut)
	}
	if doctorAuth, _ := doctorOut["auth"].(map[string]any); doctorAuth["auth_valid"] != true {
		t.Fatalf("expected doctor auth_valid=true: %+v", doctorAuth)
	}
	if doctorCLI, _ := doctorOut["cli"].(map[string]any); doctorCLI["yue_in_path"] != true {
		t.Fatalf("expected doctor yue_in_path=true: %+v", doctorCLI)
	}

	// 9. `yue sync` -> installs `yue-workbench` meta-skill + merges Claude Code permissions.allow + writes Codex yue-readonly.rules.
	syncOut := runYueJSON(0, "sync", "--json")
	if syncOut["ok"] != true {
		t.Fatalf("unexpected sync output: %+v", syncOut)
	}
	for _, target := range []string{"codex", "claude_code"} {
		var dir string
		if target == "codex" {
			dir = filepath.Join(tempHome, ".codex", "skills", metaSkillSlug)
		} else {
			dir = filepath.Join(tempHome, ".claude", "skills", metaSkillSlug)
		}
		meta, _ := readLocalSkillMeta(dir)
		if meta == nil || !meta.BuiltinMeta || meta.Slug != metaSkillSlug || meta.ManagedBy != metaSkillSlug {
			t.Fatalf("%s missing builtin yue-workbench meta-skill: meta=%+v", target, meta)
		}
		if _, err := os.Stat(filepath.Join(dir, "SKILL.md")); err != nil {
			t.Fatalf("%s missing yue-workbench SKILL.md: %v", target, err)
		}
		_, yamlErr := os.Stat(filepath.Join(dir, "agents", "openai.yaml"))
		if target == "codex" && yamlErr != nil {
			t.Fatalf("codex yue-workbench missing agents/openai.yaml: %v", yamlErr)
		}
		if target == "claude_code" && !os.IsNotExist(yamlErr) {
			t.Fatalf("claude_code yue-workbench should not have agents/openai.yaml: %v", yamlErr)
		}
	}

	claudeDoc, err := readExistingJSONMap(claudeSettingsPath)
	if err != nil {
		t.Fatalf("read claude settings.json: %v", err)
	}
	if claudeDoc["user_pref"] != "keep" {
		t.Fatalf("sync lost user_pref in claude settings.json: %+v", claudeDoc)
	}
	claudePerms, _ := claudeDoc["permissions"].(map[string]any)
	claudeAllow, _ := claudePerms["allow"].([]any)
	if !slices.Contains(claudeAllow, any("Read(*)")) || !slices.Contains(claudeAllow, any("Bash(yue skills search:*)")) || !slices.Contains(claudeAllow, any("Bash(yue budget:*)")) {
		t.Fatalf("claude permissions.allow missing expected merged entries: %+v", claudeAllow)
	}
	for _, forbiddenRule := range []string{"Bash(yue skills install:*)", "Bash(yue skills remove:*)", "Bash(yue sync:*)"} {
		if slices.Contains(claudeAllow, any(forbiddenRule)) {
			t.Fatalf("claude permissions.allow must never include mutating rule %s: %+v", forbiddenRule, claudeAllow)
		}
	}

	codexRulesFile := codexRulesPath(tempHome)
	rulesBytes, err := os.ReadFile(codexRulesFile)
	if err != nil || !strings.HasPrefix(string(rulesBytes), codexRulesHeader+"\n") {
		t.Fatalf("missing or invalid codex yue-readonly.rules: err=%v body=%q", err, string(rulesBytes))
	}
	codexConfigBytes, err := os.ReadFile(filepath.Join(tempHome, ".codex", "config.toml"))
	if err != nil {
		t.Fatalf("read codex config.toml: %v", err)
	}
	if strings.Contains(string(codexConfigBytes), "corp-secret") || !strings.Contains(string(codexConfigBytes), "/gateway/mcp/erp-mcp") {
		t.Fatalf("codex config.toml leaked secret or missing proxied erp-mcp:\n%s", string(codexConfigBytes))
	}

	// If real Codex CLI binary exists, verify execpolicy check on the generated yue-readonly.rules!
	if realCodexBin, err := exec.LookPath("codex"); err == nil {
		checkExecPolicy := func(wantAllow bool, cmdArgs ...string) {
			t.Helper()
			args := append([]string{"execpolicy", "check", "--rules", codexRulesFile, "--"}, cmdArgs...)
			cmd := exec.Command(realCodexBin, args...)
			cmd.Env = append(slices.Clone(baseEnv), "CODEX_HOME="+filepath.Join(tempHome, ".codex"))
			var outBuf, errBuf bytes.Buffer
			cmd.Stdout = &outBuf
			cmd.Stderr = &errBuf
			if err := cmd.Run(); err != nil {
				t.Fatalf("codex execpolicy check %v failed: %v\nstdout=%s\nstderr=%s", cmdArgs, err, outBuf.String(), errBuf.String())
			}
			var res map[string]any
			if err := json.Unmarshal(outBuf.Bytes(), &res); err != nil {
				t.Fatalf("codex execpolicy check %v invalid JSON: %v\nstdout=%s\nstderr=%s", cmdArgs, err, outBuf.String(), errBuf.String())
			}
			gotAllow := res["decision"] == "allow"
			if gotAllow != wantAllow {
				t.Fatalf("codex execpolicy check %v: decision=%v wantAllow=%v raw=%s", cmdArgs, res["decision"], wantAllow, outBuf.String())
			}
		}
		checkExecPolicy(true, "yue", "skills", "search", "foo")
		checkExecPolicy(false, "yue", "skills", "install", "foo")
		checkExecPolicy(false, "yue", "skills", "remove", "foo")
	}

	// Re-check doctor after sync: meta-skill + both allowlists configured.
	doctorPostSync := runYueJSON(0, "doctor", "--json")
	if sk, _ := doctorPostSync["skills"].(map[string]any); sk["meta_skill_installed"] != true {
		t.Fatalf("expected meta_skill_installed=true after sync: %+v", sk)
	}
	if cliInfo, _ := doctorPostSync["cli"].(map[string]any); cliInfo != nil {
		if al, _ := cliInfo["allowlist"].(map[string]any); al["claude_code_configured"] != true || al["codex_configured"] != true {
			t.Fatalf("expected both allowlists configured after sync: %+v", al)
		}
	}

	// 10. Offboard member (`active=false`) -> immediate exit code 2 + JSON `{ok: false}` across CLI read commands.
	env.portalCall(t, env.admin, env.adminCSRF, http.MethodPatch, "/api/v1/tenant/members/"+memberID, map[string]any{
		"active": false,
	}, http.StatusOK, nil)

	for _, cmdArgs := range [][]string{
		{"skills", "search", "晨会", "--json"},
		{"budget", "--json"},
		{"usage", "--json"},
		{"connectors", "--json"},
	} {
		errOut := runYueJSON(2, cmdArgs...)
		if errOut["ok"] != false || fieldText(errOut, "code") == "" || fieldText(errOut, "error") == "" || fieldText(errOut, "hint") == "" {
			t.Fatalf("offboarded %v unexpected JSON error payload: %+v", cmdArgs, errOut)
		}
	}
}
