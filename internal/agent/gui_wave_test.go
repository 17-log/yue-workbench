package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func waveBridge(t *testing.T, b *LocalBridge, method, path, origin, media, body string, status int) map[string]any {
	t.Helper()
	req := httptest.NewRequest(method, "http://127.0.0.1:18789"+path, strings.NewReader(body))
	req.Header.Set("Origin", origin)
	if media != "" {
		req.Header.Set("Content-Type", media)
	}
	rec := httptest.NewRecorder()
	b.Handler().ServeHTTP(rec, req)
	var data map[string]any
	if rec.Code != status || (status != 204 && json.Unmarshal(rec.Body.Bytes(), &data) != nil) || strings.Contains(rec.Body.String(), waveKey) {
		t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body)
	}
	if status == 204 && rec.Header().Get("Access-Control-Allow-Origin") != origin {
		t.Fatal(rec.Header())
	}
	return data
}
func waveStartPair(t *testing.T, a *Agent) string {
	t.Helper()
	result := waveGUI(t, a, "POST", "/api/direct/pair/start", `{"portal_url":"https://work.example.org"}`, 200)
	code := strings.TrimPrefix(result["pair_url"].(string), waveOrigin+"/#pair-helper?code=")
	if !regexp.MustCompile(`^[A-Z2-9]{8}$`).MatchString(code) {
		t.Fatal(result)
	}
	expires, err := time.Parse(time.RFC3339, result["expires_at"].(string))
	if err != nil || expires.Sub(a.pairing.clock().UTC().Truncate(time.Second)) < 10*time.Minute-time.Second {
		t.Fatal(result)
	}
	return code
}

func TestPairingRandomReadFailure(t *testing.T) {
	a, _ := newWaveCatalog(t)
	a.pairing.random = strings.NewReader("short")
	result := waveGUI(t, a, "POST", "/api/direct/pair/start", `{"portal_url":"https://work.example.org"}`, 500)
	if result["error"] != "无法生成配对码" || result["pair_url"] != nil || a.pairing.origin() != "" {
		t.Fatal(result)
	}
}

func TestPairingGuardsLoginAndImmediateSync(t *testing.T) {
	a, c := newWaveCatalog(t)
	now := time.Now().UTC()
	a.pairing.now = func() time.Time { return now }
	a.opener = func(string) error { t.Fatal("opener must be disabled"); return nil }
	b := NewLocalBridge(a, nil)
	const path = "/bridge/pair"
	const jsonType = "application/json"
	submit := func(code string, status int) {
		result := waveBridge(t, b, "POST", path, waveOrigin, jsonType, fmt.Sprintf(`{"code":%q,"api_key":%q}`, code, waveKey), status)
		if status == 200 && (result["ok"] != true || result["user_name"] != "小李" || result["tenant_name"] != "华东") {
			t.Fatal(result)
		}
		if status != 200 && (result["ok"] != false || result["code"] == "") {
			t.Fatal(result)
		}
	}
	code := waveStartPair(t, a)
	if !b.isAllowedOrigin(waveOrigin) {
		t.Fatal("pending origin not recognized")
	}
	waveBridge(t, b, "OPTIONS", path, waveOrigin, "", "", 204)
	waveBridge(t, b, "POST", path, "https://evil.example", jsonType, fmt.Sprintf(`{"code":%q,"api_key":%q}`, code, waveKey), 403)
	waveBridge(t, b, "POST", path, waveOrigin, "text/plain", "{}", 415)
	waveBridge(t, b, "POST", path, waveOrigin, jsonType, "{}"+strings.Repeat(" ", 8191), 413)
	waveBridge(t, b, "POST", path, waveOrigin, jsonType, fmt.Sprintf(`{"code":%q,"api_key":"%s-invalid"}`, code, waveKey), 401)
	submit("00000000", 403)
	if a.HasDirectSession() {
		t.Fatal("invalid attempt logged in")
	}
	now = now.Add(10 * time.Minute)
	submit(code, 403)
	if b.isAllowedOrigin(waveOrigin) {
		t.Fatal("expired origin retained")
	}
	code = waveStartPair(t, a)
	for i := 0; i < 5; i++ {
		submit("00000000", 403)
	}
	submit(code, 403)
	if b.isAllowedOrigin(waveOrigin) {
		t.Fatal("pending pair not cleared")
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := a.startSkillAutoSync(ctx, time.Hour, time.Hour)
	defer func() { cancel(); <-done }()
	code = waveStartPair(t, a)
	submit(code, 200)
	submit(code, 403)
	if !a.HasDirectSession() || a.pairing.origin() != "" {
		t.Fatal("bad session")
	}
	waitWave(t, func() bool { return c.bundles.Load() == 1 })
}

func TestGUIPrefsPersist(t *testing.T) {
	a, _ := newWaveCatalog(t)
	if waveGUI(t, a, "GET", "/api/prefs", "", 200)["view_mode"] != "simple" {
		t.Fatal("wrong default")
	}
	waveGUI(t, a, "PUT", "/api/prefs", `{"view_mode":"tech"}`, 200)
	waveGUI(t, a, "PUT", "/api/prefs", `{"view_mode":"other"}`, 400)
	restarted := &Agent{HomeDir: a.HomeDir, Dir: a.Dir}
	if waveGUI(t, restarted, "GET", "/api/prefs", "", 200)["view_mode"] != "tech" {
		t.Fatal("prefs did not persist")
	}
	restarted.State.Portal = waveOrigin
	if waveBridge(t, NewLocalBridge(restarted, nil), "GET", "/bridge/ping", waveOrigin, "", "", 200)["view_mode"] != "tech" {
		t.Fatal("wrong bridge prefs")
	}
}

func TestBridgePingRedaction(t *testing.T) {
	a, _ := newWaveCatalog(t)
	t.Setenv("YUE_CODEX_SKILLS_DIR", filepath.Join(a.HomeDir, "private-override"))
	waveLogin(t, a, waveOrigin)
	b := NewLocalBridge(a, nil)
	nonce := b.bridgeNonce()
	code := waveStartPair(t, a)
	waveSync(t, a)
	m, _ := readLocalSkillMeta(waveDir(a))
	m.Name = nonce + waveKey + code
	if err := writeJSON(filepath.Join(waveDir(a), directSkillMetaFile), m); err != nil {
		t.Fatal(err)
	}
	a.autoSync.record(DirectSkillSyncSummary{Failed: 1, Errors: []DirectSkillSyncError{{Name: a.HomeDir, Slug: code, Target: nonce, Message: "同步失败", Detail: a.Dir + waveKey}}}, nil)
	ping := waveBridge(t, b, "GET", "/bridge/ping", waveOrigin, "", "", 200)
	raw, _ := json.Marshal(ping)
	for _, secret := range []string{waveKey, nonce, code, "bridge_nonce", "api_key", a.HomeDir, a.Dir, "private-override", "/tmp/"} {
		if strings.Contains(string(raw), secret) {
			t.Fatal("ping leak", string(raw))
		}
	}
	if ping["pair_pending"] != true || len(ping["installed_skills"].([]any)) != 1 || len(ping["local_connectors"].([]any)) == 0 {
		t.Fatal(ping)
	}
}

func TestGUIErrorHints(t *testing.T) {
	for _, tc := range []struct {
		status  int
		message string
	}{
		{400, "DIRECT_NOT_LOGGED_IN: 尚未登录"}, {400, "ALREADY_BOUND_OTHER_PORTAL: 已绑定"}, {400, "ONBOARDING_BAD: CODE: 配置无效"}, {403, "HTTP_403 (403) 拒绝访问"}, {401, "Unauthorized"}, {500, "INTERNAL_ERROR"}, {400, "dial tcp: timeout"}, {400, ""},
	} {
		rec := httptest.NewRecorder()
		writeGUIError(rec, tc.status, tc.message)
		var data map[string]string
		if json.Unmarshal(rec.Body.Bytes(), &data) != nil || rec.Code != tc.status || data["hint"] == "" || data["code"] == "" || !guiChinese.MatchString(data["error"]) || regexp.MustCompile(`^[A-Z_]+:`).MatchString(data["error"]) {
			t.Fatal(rec.Body)
		}
	}
}

func TestOfficeCLISetupJobs(t *testing.T) {
	const path = "/api/office-cli/setup"
	for _, tc := range []struct{ preset, mode, state, command, pkg, authDir string }{
		{"dingtalk_cli", "no_node", "need_node", "dws", "", ""},
		{"dingtalk_cli", "install", "done", "dws", "dingtalk-workspace-cli", ".dws"},
		{"wecom_cli", "installed", "manual", "wecom-cli", "", ".wecom-cli"},
		{"feishu_cli", "install", "manual", "lark-cli", "@larksuite/cli", ".lark"},
		{"wecom_cli", "denied", "failed", "wecom-cli", "@wecom/cli", ""},
		{"dingtalk_cli", "timeout", "failed", "dws", "dingtalk-workspace-cli", ""},
	} {
		t.Run(tc.preset+tc.mode, func(t *testing.T) {
			a, _ := newWaveCatalog(t)
			s := &a.office
			s.authTimeout = 100 * time.Millisecond
			s.pollInterval = time.Millisecond
			release := make(chan struct{})
			s.lookPath = func(cmd string) (string, error) {
				<-release
				if cmd == "npm" && tc.mode != "no_node" || cmd == tc.command && tc.mode == "installed" {
					return cmd, nil
				}
				return "", os.ErrNotExist
			}
			var calls []string
			signedIn := false
			s.read = func(ctx context.Context, name string, args ...string) ([]byte, error) {
				return mockOfficeResponse(t, name, args, signedIn)
			}
			s.run = func(ctx context.Context, detached bool, name string, args ...string) (string, error) {
				calls = append(calls, name+" "+strings.Join(args, " "))
				if !detached {
					deadline, ok := ctx.Deadline()
					if name != "npm" || !ok || time.Until(deadline) > 5*time.Minute || time.Until(deadline) < 4*time.Minute {
						t.Error("bad install timeout")
					}
					if tc.mode == "denied" {
						return "npm EACCES", errors.New("failed")
					}
					return "ok", nil
				}
				if name != tc.command {
					t.Error("unexpected command", name)
				}
				if tc.mode != "timeout" {
					signedIn = true
					dir := filepath.Join(a.HomeDir, tc.authDir)
					if err := os.MkdirAll(dir, 0700); err != nil {
						return "", err
					}
					return "", os.WriteFile(filepath.Join(dir, "auth.json"), []byte(`{"token":"test"}`), 0600)
				}
				return "", nil
			}
			waveGUI(t, a, "POST", path, `{"preset":"other"}`, 400)
			waveGUI(t, a, "GET", path+"?job=unknown", "", 404)
			body := fmt.Sprintf(`{"preset":%q,"package":"ignore-me"}`, tc.preset)
			id := waveGUI(t, a, "POST", path, body, 202)["job_id"].(string)
			if waveGUI(t, a, "POST", path, body, 202)["job_id"] != id {
				t.Error("duplicate job")
			}
			close(release)
			var result map[string]any
			waitWave(t, func() bool { result = waveGUI(t, a, "GET", path+"?job="+id, "", 200); return result["done"] == true })
			if result["state"] != tc.state || result["step_text"] == "" {
				t.Fatal(result)
			}
			var want []string
			if tc.pkg != "" {
				want = append(want, "npm install -g "+tc.pkg)
			}
			if tc.mode == "no_node" && result["download_url"] != "https://nodejs.org/zh-cn/download" {
				t.Fatal(result)
			}
			if tc.mode == "denied" && !strings.Contains(result["hint"].(string), "权限") {
				t.Fatal(result)
			}
			if tc.command == "dws" && tc.mode != "no_node" {
				want = append(want, tc.command+" auth login")
			}
			if tc.state == "manual" && !strings.Contains(result["manual_command"].(string), tc.command+" auth") {
				t.Fatal(result)
			}
			if _, leaks := result["log_tail"]; leaks {
				t.Fatal("raw installer log was exposed")
			}
			if !slices.Equal(calls, want) {
				t.Fatal(calls, want)
			}
		})
	}
}

func TestSkillSyncTimingAndRecovery(t *testing.T) {
	for raw, want := range map[string]time.Duration{
		"": 10 * time.Minute, "-1s": 10 * time.Minute,
		"50ms": 5 * time.Second, "7m": 7 * time.Minute,
		"off": 0, "0": 0, "0s": 0, "0m": 0,
	} {
		t.Setenv("YUE_SKILL_SYNC_INTERVAL", raw)
		t.Setenv("YUE_SKILL_SYNC_INITIAL_DELAY", "20ms")
		if got, delay := skillSyncTiming(); got != want || delay != 20*time.Millisecond {
			t.Fatal(raw, got, delay)
		}
	}
	a, c := newWaveCatalog(t)
	a.autoSyncTick(t.Context())
	if c.lists.Load() != 0 {
		t.Fatal("logged-out sync")
	}
	waveLogin(t, a, waveOrigin)
	a.Client.Transport = handlerTransport{http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("test") })}
	a.autoSyncTick(t.Context())
	if a.autoSync.result != "error" {
		t.Fatal("panic not reported")
	}
	a.Client.Transport = handlerTransport{c}
	a.autoSyncTick(t.Context())
	if a.autoSync.result != "updated" {
		t.Fatal("did not recover")
	}
}

func TestPairingSessionDefaultAndInjectedOpener(t *testing.T) {
	a, _ := newWaveCatalog(t)
	waveLogin(t, a, waveOrigin)
	var opened string
	a.opener = func(url string) error { opened = url; return nil }
	t.Setenv("YUE_AGENT_NO_BROWSER", "0")
	start := waveGUI(t, a, "POST", "/api/direct/pair/start", "{}", 200)
	if opened != start["pair_url"] || !strings.HasPrefix(opened, waveOrigin+"/#pair-helper?code=") {
		t.Fatal("wrong pairing destination")
	}
	b := NewLocalBridge(a, nil)
	waveGUI(t, a, "POST", "/api/direct/pair/start", `{"portal_url":"http://new.example.org"}`, 400)
	waveGUI(t, a, "POST", "/api/direct/pair/start", `{"portal_url":"http://new.example.org","allow_http":true}`, 200)
	waveBridge(t, b, "OPTIONS", "/bridge/pair", waveOrigin, "", "", 403)
	waveBridge(t, b, "GET", "/bridge/install-nonce", "http://new.example.org", "", "", 403)
	waveBridge(t, b, "OPTIONS", "/bridge/pair", "http://new.example.org", "", "", 204)
}
