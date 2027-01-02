package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	syncatomic "sync/atomic"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/17-log/yue-workbench/protocol"
)

func TestLocalBridgePingOriginGuardsAndSkillInstall(t *testing.T) {
	ctx := context.Background()
	const apiKey = "yue_sk_bridge_secret_never_leak_777"

	morningZip := makeTestZip(t, []zipTestEntry{
		{
			Name: "SKILL.md",
			Body: []byte("---\nname: ke-hu-chen-hui\ndescription: 客户晨会：整理今日优先联系客户\n---\n\n# 客户晨会\n\n步骤一：汇总重点客户\n"),
		},
	})
	morningSHA := protocol.SHA(morningZip)

	var activityCount syncatomic.Int32
	portal := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+apiKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v1/client/bootstrap":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tenant":        map[string]any{"id": "t1", "name": "Demo Corp"},
				"user":          map[string]any{"id": "u1", "username": "alice", "display_name": "Alice"},
				"key":           map[string]any{"id": "k1", "prefix": "yue_sk_...777"},
				"portal_url":    "http://" + r.Host,
				"gateway_url":   "http://" + r.Host + "/gateway/v1",
				"default_model": "gpt-5",
				"models":        []map[string]any{{"id": "gpt-5", "healthy": true}},
			})
		case "/api/v1/client/skills":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"skills": []map[string]any{
					{
						"id":           "ver-bridge-morning",
						"skill_id":     "sk-bridge-morning",
						"slug":         "ke-hu-chen-hui",
						"name":         "客户晨会",
						"display_name": "客户晨会",
						"summary":      "整理今日优先联系客户并输出晨会简报",
						"version":      "1.0.0",
						"sha256":       morningSHA,
						"files":        []string{"SKILL.md"},
						"download_url": "/api/v1/client/skills/ver-bridge-morning/bundle.zip",
					},
				},
			})
		case "/api/v1/client/skills/ver-bridge-morning/bundle.zip":
			w.Header().Set("X-YUE-Skill-SHA256", morningSHA)
			_, _ = w.Write(morningZip)
		case "/api/v1/client/skills/activity":
			activityCount.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"accepted": true})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	const portalURL = "http://127.0.0.1:8780"
	a, home := newDirectTestAgent(t)
	a.Client.Transport = handlerTransport{portal}
	a.State.Portal = "http://localhost:8780"
	bridge := NewLocalBridge(a, nil)
	h := bridge.Handler()

	// 1. Before login: GET /bridge/ping from localhost reports logged_in=false, version=0.95.0, 6 targets.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18789/bridge/ping", nil)
	req.Header.Set("Origin", "http://localhost:8780")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /bridge/ping failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Access-Control-Allow-Origin") != "http://localhost:8780" {
		t.Fatalf("unexpected ACAO header: %q", rec.Header().Get("Access-Control-Allow-Origin"))
	}
	var pingBefore struct {
		OK       bool                `json:"ok"`
		Version  string              `json:"version"`
		LoggedIn bool                `json:"logged_in"`
		Targets  []BridgeSkillTarget `json:"targets"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pingBefore); err != nil {
		t.Fatal(err)
	}
	if !pingBefore.OK || pingBefore.Version != protocol.ProductVersion || pingBefore.LoggedIn || len(pingBefore.Targets) != 6 {
		t.Fatalf("unexpected pre-login ping: %+v", pingBefore)
	}

	// 2. Evil origins & localhost lookalikes MUST be rejected with 403.
	for _, evilOrigin := range []string{"https://evil.example", "http://localhost.evil.com", "http://127.0.0.1.evil.com", "null"} {
		recEvil := httptest.NewRecorder()
		reqEvil := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18789/bridge/ping", nil)
		reqEvil.Header.Set("Origin", evilOrigin)
		h.ServeHTTP(recEvil, reqEvil)
		if recEvil.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for evil origin %q, got %d", evilOrigin, recEvil.Code)
		}
		if recEvil.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("must not set ACAO for rejected origin %q", evilOrigin)
		}
	}

	// 3. POST /bridge/install-skill without Origin -> 403.
	recNoOrigin := httptest.NewRecorder()
	h.ServeHTTP(recNoOrigin, httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18789/bridge/install-skill", strings.NewReader(`{"slug":"ke-hu-chen-hui"}`)))
	if recNoOrigin.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when Origin missing on POST /bridge/install-skill, got %d", recNoOrigin.Code)
	}

	// 4. POST /bridge/install-skill before login -> 401.
	recUnauth := httptest.NewRecorder()
	reqUnauth := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18789/bridge/install-skill", strings.NewReader(`{"slug":"ke-hu-chen-hui"}`))
	reqUnauth.Header.Set("Origin", "http://localhost:8780")
	reqUnauth.Header.Set("Content-Type", "application/json")
	reqUnauth.Header.Set("X-YUE-Bridge-Nonce", bridge.bridgeNonce())
	h.ServeHTTP(recUnauth, reqUnauth)
	if recUnauth.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when bridge agent not logged in, got %d: %s", recUnauth.Code, recUnauth.Body.String())
	}

	// 5. Non-bridge paths return 404.
	recOther := httptest.NewRecorder()
	other := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18789/api/state", nil)
	other.Header.Set("Origin", a.State.Portal)
	h.ServeHTTP(recOther, other)
	if recOther.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for non-bridge path /api/state, got %d", recOther.Code)
	}

	// 6. Connect agent to mock portal, then test bound server origin & CORS preflight & 1-click install!
	if _, err := a.DirectConnectWithKey(ctx, portalURL, false, apiKey); err != nil {
		t.Fatal(err)
	}

	// Also verify a non-loopback bound session PortalURL origin is allowed while others stay rejected.
	sess, err := a.LoadDirectSession()
	if err != nil {
		t.Fatal(err)
	}
	sessOrigPortal := sess.PortalURL
	sess.PortalURL = "https://portal.company.example/workbench"
	if err := a.SaveDirectSession(sess); err != nil {
		t.Fatal(err)
	}
	preflight := httptest.NewRecorder()
	optReq := httptest.NewRequest(http.MethodOptions, "http://127.0.0.1:18789/bridge/install-skill", nil)
	optReq.Header.Set("Origin", "https://portal.company.example")
	h.ServeHTTP(preflight, optReq)
	if preflight.Code != http.StatusNoContent ||
		preflight.Header().Get("Access-Control-Allow-Origin") != "https://portal.company.example" ||
		preflight.Header().Get("Access-Control-Allow-Methods") != "GET, POST, OPTIONS" ||
		preflight.Header().Get("Access-Control-Allow-Headers") != "Content-Type, X-YUE-Bridge-Nonce" {
		t.Fatalf("unexpected preflight response: code=%d headers=%v", preflight.Code, preflight.Header())
	}
	// Restore mock server URL for actual download.
	sess.PortalURL = sessOrigPortal
	if err := a.SaveDirectSession(sess); err != nil {
		t.Fatal(err)
	}

	// GET /bridge/ping after login must report logged_in=true, server_url, and NEVER leak apiKey!
	recLogged := httptest.NewRecorder()
	reqLogged := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:18789/bridge/ping", nil)
	reqLogged.Header.Set("Origin", portalURL)
	h.ServeHTTP(recLogged, reqLogged)
	if recLogged.Code != http.StatusOK {
		t.Fatalf("ping after login failed: %d %s", recLogged.Code, recLogged.Body.String())
	}
	if strings.Contains(recLogged.Body.String(), apiKey) {
		t.Fatal("GET /bridge/ping leaked raw API key!")
	}
	if !strings.Contains(recLogged.Body.String(), `"logged_in":true`) {
		t.Fatalf("expected logged_in=true in ping: %s", recLogged.Body.String())
	}

	// POST /bridge/install-skill installs SKILL.md + agents/openai.yaml into ~/.codex/skills/<slug>
	if strings.Contains(recLogged.Body.String(), "bridge_nonce") {
		t.Fatal("ping exposed install nonce")
	}
	nonceRequest := httptest.NewRequest("GET", "http://127.0.0.1:18789/bridge/install-nonce", nil)
	nonceRequest.Header.Set("Origin", portalURL)
	nonceResponse := httptest.NewRecorder()
	h.ServeHTTP(nonceResponse, nonceRequest)
	var ping struct {
		Nonce string `json:"bridge_nonce"`
	}
	if json.Unmarshal(nonceResponse.Body.Bytes(), &ping) != nil || ping.Nonce == "" || ping.Nonce == apiKey {
		t.Fatal("missing bridge nonce")
	}
	installPayload, _ := json.Marshal(map[string]any{
		"version_id": "ver-bridge-morning",
		"slug":       "ke-hu-chen-hui",
		"targets":    []string{"claude_code", "codex"},
	})
	recInstall := httptest.NewRecorder()
	reqInstall := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18789/bridge/install-skill", bytes.NewReader(installPayload))
	reqInstall.Header.Set("Origin", portalURL)
	reqInstall.Header.Set("Content-Type", "application/json; charset=utf-8")
	reqInstall.Header.Set("X-YUE-Bridge-Nonce", ping.Nonce)
	h.ServeHTTP(recInstall, reqInstall)
	if recInstall.Code != http.StatusOK {
		t.Fatalf("POST /bridge/install-skill failed: %d %s", recInstall.Code, recInstall.Body.String())
	}
	if strings.Contains(recInstall.Body.String(), apiKey) {
		t.Fatal("POST /bridge/install-skill leaked raw API key!")
	}

	var installOut struct {
		OK             bool     `json:"ok"`
		Slug           string   `json:"slug"`
		DisplayName    string   `json:"display_name"`
		Targets        []string `json:"targets"`
		InstalledPaths []string `json:"installed_paths"`
		HasOpenAIYAML  bool     `json:"has_openai_yaml"`
		PromptHint     string   `json:"prompt_hint"`
	}
	if err := json.Unmarshal(recInstall.Body.Bytes(), &installOut); err != nil {
		t.Fatal(err)
	}
	if !installOut.OK ||
		installOut.Slug != "ke-hu-chen-hui" ||
		installOut.DisplayName != "客户晨会" ||
		!installOut.HasOpenAIYAML ||
		len(installOut.Targets) != 2 || installOut.Targets[1] != "codex" ||
		len(installOut.InstalledPaths) != 2 ||
		!strings.Contains(installOut.PromptHint, "用「客户晨会」这个技能") {
		t.Fatalf("unexpected bridge install response: %+v", installOut)
	}

	codexDir := filepath.Join(home, ".codex", "skills", "ke-hu-chen-hui")
	if _, err := os.Stat(filepath.Join(codexDir, "SKILL.md")); err != nil {
		t.Fatalf("expected SKILL.md in %s: %v", codexDir, err)
	}
	yamlRaw, err := os.ReadFile(filepath.Join(codexDir, filepath.FromSlash(skillpack.OpenAIYAMLPath)))
	if err != nil {
		t.Fatalf("expected agents/openai.yaml in %s: %v", codexDir, err)
	}
	doc, err := skillpack.ParseOpenAIYAML(yamlRaw)
	if err != nil || doc.Interface.DisplayName != "客户晨会" {
		t.Fatalf("unexpected materialized openai.yaml: %+v err=%v", doc, err)
	}
	if activityCount.Load() != 1 {
		t.Fatalf("expected 1 activity report to server, got %d", activityCount.Load())
	}
}

func TestLocalBridgeStartDisableAndOccupiedPortGracefulSkip(t *testing.T) {
	a, _ := newDirectTestAgent(t)

	// Case 1: Disabled via YUE_AGENT_BRIDGE_PORT=0
	t.Setenv(bridgePortEnvVar, "0")
	bDisabled := NewLocalBridge(a, nil)
	if addr, ok := bDisabled.Start(context.Background()); ok || addr != "" {
		t.Fatalf("expected disabled bridge, got addr=%q ok=%v", addr, ok)
	}
	if st := bDisabled.Status(); st.Enabled || st.Listening {
		t.Fatalf("unexpected disabled bridge status: %+v", st)
	}

	// Case 2: Occupied port silently skips without failing
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	_, occupiedPort, _ := net.SplitHostPort(blocker.Addr().String())
	t.Setenv(bridgePortEnvVar, occupiedPort)
	bBusy := NewLocalBridge(a, nil)
	if addr, ok := bBusy.Start(context.Background()); ok || addr != "" {
		t.Fatalf("expected occupied bridge port to silently skip, got addr=%q ok=%v", addr, ok)
	}
	if st := bBusy.Status(); !st.Enabled || st.Listening {
		t.Fatalf("unexpected busy-port bridge status: %+v", st)
	}

	// Case 3: Available ephemeral port starts, serves /bridge/ping, and shuts down on ctx cancel
	probeLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, freePort, _ := net.SplitHostPort(probeLn.Addr().String())
	_ = probeLn.Close()

	t.Setenv(bridgePortEnvVar, freePort)
	ctx, cancel := context.WithCancel(context.Background())
	a.State.Portal = "https://ai.corp.com"
	bLive := NewLocalBridge(a, nil)
	boundAddr, ok := bLive.Start(ctx)
	if !ok || boundAddr != fmt.Sprintf("127.0.0.1:%s", freePort) {
		cancel()
		t.Fatalf("expected bridge listening on 127.0.0.1:%s, got addr=%q ok=%v", freePort, boundAddr, ok)
	}

	client := &http.Client{Timeout: 3 * time.Second}
	req, _ := http.NewRequest(http.MethodGet, "http://"+boundAddr+"/bridge/ping", nil)
	req.Header.Set("Origin", a.State.Portal)
	resp, err := client.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("GET live bridge /bridge/ping failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		cancel()
		t.Fatalf("expected 200 from live bridge, got %d", resp.StatusCode)
	}
	cancel()
}

func TestBridgeRequestGuards(t *testing.T) {
	a, _ := newDirectTestAgent(t)
	a.State.Portal = "http://localhost:8780"
	b := NewLocalBridge(a, nil)
	b.addr = "127.0.0.1:18789"
	h := b.Handler()
	const prod = "https://ai.corp.com"
	const loop = "http://127.0.0.1:8780"
	check := func(method, host, origin, content, nonce string, want int, code string) {
		t.Helper()
		path := "/bridge/ping"
		if method != "GET" {
			path = "/bridge/install-skill"
		}
		req := httptest.NewRequest(method, path, strings.NewReader(`{"slug":"weekly"}`))
		req.Host = host
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if content != "" {
			req.Header.Set("Content-Type", content)
		}
		if nonce != "" {
			req.Header.Set("X-YUE-Bridge-Nonce", nonce)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want || !strings.Contains(rec.Body.String(), code) || ((code == "BRIDGE_HOST_FORBIDDEN" || code == "BRIDGE_ORIGIN_FORBIDDEN") && rec.Header().Get("Access-Control-Allow-Origin") != "") {
			t.Errorf("%s %q %q -> %d %v %s", method, host, origin, rec.Code, rec.Header(), rec.Body)
		}
	}
	for _, bound := range []string{prod, loop} {
		if err := a.SaveDirectSession(DirectSession{KeyRef: "test", PortalURL: bound + "/workbench", GatewayURL: "https://gateway.example.org/v1"}); err != nil {
			t.Fatal(err)
		}
		for _, method := range []string{"OPTIONS", "GET", "POST"} {
			for _, host := range []string{"evil.org:18789", "127.0.0.1:3000", "localhost", "127.0.0.1:0", "localhost:65536", "[::1]:18789", "localhost:invalid", "127.0.0.1.evil.com:18789", ""} {
				check(method, host, bound, "application/json", b.bridgeNonce(), 403, "BRIDGE_HOST_FORBIDDEN")
			}
			for _, origin := range []string{"", "null", "http://localhost:3000", "http://localhost:8780", "http://127.0.0.1:3000", "https://gateway.example.org", bound + "/path", bound + "#"} {
				check(method, b.addr, origin, "application/json", b.bridgeNonce(), 403, "BRIDGE_ORIGIN_FORBIDDEN")
			}
			if bound == prod {
				check(method, b.addr, loop, "application/json", b.bridgeNonce(), 403, "BRIDGE_ORIGIN_FORBIDDEN")
			}
		}
		check("OPTIONS", "LOCALHOST:18789", bound, "", "", 204, "")
		check("GET", b.addr, bound, "", "", 200, "pair_pending")
		for _, media := range []string{"", "text/plain", "application/json-invalid", "application/x-www-form-urlencoded", "application/json; not valid"} {
			check("POST", b.addr, bound, media, b.bridgeNonce(), 415, "BRIDGE_CONTENT_TYPE_INVALID")
		}
		for _, nonce := range []string{"", "invalid", NewLocalBridge(a, nil).bridgeNonce()} {
			check("POST", b.addr, bound, "application/json", nonce, 403, "BRIDGE_NONCE_INVALID")
		}
	}
}
