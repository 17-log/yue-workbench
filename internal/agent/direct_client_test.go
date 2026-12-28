package agent

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	syncatomic "sync/atomic"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/pelletier/go-toml/v2"
)

type zipTestEntry struct {
	Name string
	Body []byte
	Mode os.FileMode
}

func makeTestZip(t *testing.T, entries []zipTestEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		hdr := &zip.FileHeader{
			Name:   e.Name,
			Method: zip.Deflate,
		}
		if e.Mode != 0 {
			hdr.SetMode(e.Mode)
		} else {
			hdr.SetMode(0o644)
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(e.Body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func newDirectTestAgent(t *testing.T) (*Agent, string) {
	t.Helper()
	home := t.TempDir()
	appData := filepath.Join(home, "AppData", "Roaming")
	localAppData := filepath.Join(home, "AppData", "Local")
	for _, d := range []string{appData, localAppData} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", appData)
	t.Setenv("LOCALAPPDATA", localAppData)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))
	stateDir := filepath.Join(home, "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	a := &Agent{
		Dir:     stateDir,
		HomeDir: home,
		Output:  io.Discard,
		Client:  newAgentHTTPClient(),
	}
	return a, home
}

func newDirectMockServer(t *testing.T, tlsMode bool, expectedKey string) (*httptest.Server, *syncatomic.Int32, *syncatomic.Int32) {
	t.Helper()
	var loginHits syncatomic.Int32
	var bootstrapHits syncatomic.Int32
	var skillZip []byte
	skillZip = makeTestZip(t, []zipTestEntry{
		{Name: "SKILL.md", Body: []byte("# Weekly Report\nGenerate weekly report.\n"), Mode: 0o644},
		{Name: "scripts/run.sh", Body: []byte("#!/bin/sh\necho ok\n"), Mode: 0o755},
	})
	skillSHA := protocol.SHA(skillZip)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/client/login":
			loginHits.Add(1)
			var in struct {
				Account    string `json:"account"`
				Password   string `json:"password"`
				Code       string `json:"code"`
				ClientName string `json:"client_name"`
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if in.Account != "alice" || in.Password != "secret123" {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]string{"code": "AUTH_FAILED", "message": "账号或密码错误"})
				return
			}
			scheme := "http"
			if r.TLS != nil {
				scheme = "https"
			}
			origin := scheme + "://" + r.Host
			_ = json.NewEncoder(w).Encode(map[string]any{
				"api_key":    expectedKey,
				"key_id":     "key-001",
				"key_prefix": "yue_sk_...9999",
				"user": map[string]any{
					"id":              "user-1",
					"username":        "alice",
					"email":           "alice@example.com",
					"display_name":    "Alice Chen",
					"role":            "member",
					"department_name": "产品研发部",
				},
				"tenant": map[string]any{
					"id":   "tenant-1",
					"name": "Acme Corp",
				},
				"portal_url":  origin,
				"gateway_url": origin + "/gateway/v1",
			})
		case "/api/v1/client/bootstrap":
			bootstrapHits.Add(1)
			if r.Header.Get("Authorization") != "Bearer "+expectedKey {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]string{"code": "UNAUTHORIZED", "message": "无效的 API Key"})
				return
			}
			scheme := "http"
			if r.TLS != nil {
				scheme = "https"
			}
			origin := scheme + "://" + r.Host
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tenant": map[string]any{"id": "tenant-1", "name": "Acme Corp"},
				"user": map[string]any{
					"id":              "user-1",
					"username":        "alice",
					"email":           "alice@example.com",
					"display_name":    "Alice Chen",
					"role":            "member",
					"department_name": "产品研发部",
				},
				"key": map[string]any{
					"id":             "key-001",
					"name":           "YUE 助手 (devbox)",
					"prefix":         "yue_sk_...9999",
					"allowed_models": []string{},
				},
				"portal_url":  origin,
				"gateway_url": origin + "/gateway/v1",
				"quota": map[string]any{
					"budget_micro_cny":    500_000_000,
					"spent_micro_cny":     125_500_000,
					"reserved_micro_cny":  0,
					"remaining_micro_cny": 374_500_000,
					"unlimited":           false,
				},
				"default_model": "demo-work",
				"models": []map[string]any{
					{"id": "demo-work", "display_name": "Demo Work", "protocol": "both", "healthy": true},
					{"id": "demo-fast", "display_name": "Demo Fast", "protocol": "both", "healthy": true},
					{"id": "demo-deep", "display_name": "Demo Deep", "protocol": "responses", "healthy": true},
				},
				"mcp_connectors": []map[string]any{
					{
						"id":        "mcp-1",
						"slug":      "corp-wiki",
						"name":      "企业知识库",
						"transport": "streamable_http",
						"endpoint":  "https://mcp.example.com/wiki",
						"headers":   map[string]string{"X-Tenant": "t1"},
						"enabled":   true,
					},
					{
						"id":        "mcp-2",
						"slug":      "disabled-tool",
						"name":      "已停用连接器",
						"transport": "streamable_http",
						"endpoint":  "https://mcp.example.com/off",
						"enabled":   false,
					},
				},
				"skills_count": 1,
			})
		case "/api/v1/client/skills":
			if r.Header.Get("Authorization") != "Bearer "+expectedKey {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"skills": []map[string]any{
					{
						"id":           "ver-1",
						"skill_id":     "skill-1",
						"slug":         "weekly-report",
						"name":         "企业周报助手",
						"summary":      "自动整理周报与风险项",
						"version":      "1.0.0",
						"sha256":       skillSHA,
						"files":        []string{"SKILL.md", "scripts/run.sh"},
						"has_scripts":  true,
						"skill_md":     "# Weekly Report\nGenerate weekly report.\n",
						"download_url": "/api/v1/client/skills/ver-1/bundle.zip",
						"updated_at":   "2026-12-11T00:00:00Z",
					},
				},
			})
		case "/api/v1/client/skills/ver-1/bundle.zip":
			if r.Header.Get("Authorization") != "Bearer "+expectedKey {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/zip")
			w.Header().Set("X-YUE-Skill-SHA256", skillSHA)
			_, _ = w.Write(skillZip)
		case "/gateway/v1/models":
			if r.Header.Get("Authorization") != "Bearer "+expectedKey {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid api key"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]string{
					{"id": "demo-work"},
					{"id": "demo-fast"},
					{"id": "demo-deep"},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	var srv *httptest.Server
	if tlsMode {
		srv = httptest.NewTLSServer(handler)
	} else {
		srv = httptest.NewServer(handler)
	}
	t.Cleanup(srv.Close)
	return srv, &loginHits, &bootstrapHits
}

func TestDirectLoginBootstrapProbeHTTPSAndNonLoopbackHTTP(t *testing.T) {
	ctx := context.Background()
	const apiKey = "yue_sk_live_test_key_0123456789999"

	// 1. HTTPS server with allow_http=false succeeds end-to-end.
	tlsSrv, loginHits, bootHits := newDirectMockServer(t, true, apiKey)
	aHTTPS, _ := newDirectTestAgent(t)
	aHTTPS.Client = tlsSrv.Client()

	sess, err := aHTTPS.DirectLogin(ctx, tlsSrv.URL, false, "alice", "secret123", "")
	if err != nil {
		t.Fatalf("DirectLogin over HTTPS failed: %v", err)
	}
	if sess.Tenant.Name != "Acme Corp" || sess.User.DisplayName != "Alice Chen" || sess.DefaultModel != "demo-work" || len(sess.Models) != 3 {
		t.Fatalf("unexpected direct session: %+v", sess)
	}
	if sess.Quota.RemainingMicroCNY != 374_500_000 || sess.SkillsCount != 1 {
		t.Fatalf("unexpected quota/skills_count: %+v", sess)
	}
	if loginHits.Load() != 1 || bootHits.Load() != 1 {
		t.Fatalf("expected 1 login + 1 bootstrap call, got %d / %d", loginHits.Load(), bootHits.Load())
	}

	// Ensure raw API key is NEVER written to direct_session.json.
	rawSession, err := os.ReadFile(aHTTPS.directSessionFile())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawSession), apiKey) {
		t.Fatal("raw API key leaked into direct_session.json")
	}
	gotKey, err := aHTTPS.DirectAPIKey()
	if err != nil || gotKey != apiKey {
		t.Fatalf("DirectAPIKey mismatch: got=%q err=%v", gotKey, err)
	}

	// Gateway probe over HTTPS succeeds with live model count.
	probe := aHTTPS.DirectProbeGateway(ctx)
	if !probe.OK || probe.StatusCode != 200 || probe.ModelsCount != 3 || probe.LatencyMS < 0 {
		t.Fatalf("unexpected HTTPS gateway probe: %+v", probe)
	}

	// Logout clears both session file and keyring key.
	if err := aHTTPS.DirectLogout(); err != nil {
		t.Fatalf("DirectLogout failed: %v", err)
	}
	if aHTTPS.HasDirectSession() {
		t.Fatal("expected HasDirectSession=false after logout")
	}

	// Connect with invalid API key must fail and NOT persist session.
	if _, err := aHTTPS.DirectConnectWithKey(ctx, tlsSrv.URL, false, "yue_sk_wrong_key"); err == nil {
		t.Fatal("expected invalid API key to be rejected")
	}
	if aHTTPS.HasDirectSession() {
		t.Fatal("invalid API key must not persist session")
	}

	// Connect with valid API key persists session.
	sessKey, err := aHTTPS.DirectConnectWithKey(ctx, tlsSrv.URL, false, apiKey)
	if err != nil || sessKey.User.Username != "alice" || !aHTTPS.HasDirectSession() {
		t.Fatalf("DirectConnectWithKey failed: sess=%+v err=%v", sessKey, err)
	}

	// 2. Non-loopback HTTP (http://203.0.113.10:8780) enforces allow_http security gate!
	httpSrv, httpLoginHits, httpBootHits := newDirectMockServer(t, false, apiKey)
	aHTTP, _ := newDirectTestAgent(t)
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, httpSrv.Listener.Addr().String())
	}
	t.Cleanup(tr.CloseIdleConnections)
	aHTTP.Client = &http.Client{
		Timeout:   10 * time.Second,
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	const remoteHTTP = "http://203.0.113.10:8780"
	if _, err := aHTTP.DirectLogin(ctx, remoteHTTP, false, "alice", "secret123", ""); err == nil || !strings.Contains(err.Error(), "SERVER_TLS_REQUIRED") {
		t.Fatalf("expected SERVER_TLS_REQUIRED without allow_http, got %v", err)
	}
	if _, err := aHTTP.DirectConnectWithKey(ctx, remoteHTTP, false, apiKey); err == nil || !strings.Contains(err.Error(), "SERVER_TLS_REQUIRED") {
		t.Fatalf("expected SERVER_TLS_REQUIRED on key connect without allow_http, got %v", err)
	}
	if httpLoginHits.Load() != 0 || httpBootHits.Load() != 0 {
		t.Fatalf("expected zero network calls when allow_http=false")
	}

	// Opt-in allow_http=true succeeds cleanly over non-loopback HTTP.
	sessHTTP, err := aHTTP.DirectLogin(ctx, remoteHTTP, true, "alice", "secret123", "")
	if err != nil {
		t.Fatalf("DirectLogin over non-loopback HTTP with allow_http=true failed: %v", err)
	}
	if !sessHTTP.AllowHTTP || sessHTTP.PortalURL != remoteHTTP || sessHTTP.GatewayURL != remoteHTTP+"/gateway/v1" {
		t.Fatalf("unexpected non-loopback HTTP session: %+v", sessHTTP)
	}
	probeHTTP := aHTTP.DirectProbeGateway(ctx)
	if !probeHTTP.OK || probeHTTP.ModelsCount != 3 {
		t.Fatalf("unexpected non-loopback HTTP gateway probe: %+v", probeHTTP)
	}
}

func TestDirectSkillsInstallUpdateRemoveAndZipSlipProtection(t *testing.T) {
	ctx := context.Background()
	const apiKey = "yue_sk_skills_test_key_0001"

	v1Zip := makeTestZip(t, []zipTestEntry{
		{Name: "SKILL.md", Body: []byte("# Ops Guide v1\nStep 1.\n"), Mode: 0o644},
		{Name: "scripts/check.sh", Body: []byte("#!/bin/sh\necho v1\n"), Mode: 0o755},
	})
	v2Zip := makeTestZip(t, []zipTestEntry{
		{Name: "SKILL.md", Body: []byte("# Ops Guide v2\nStep 2.\n"), Mode: 0o644},
		{Name: "scripts/check.sh", Body: []byte("#!/bin/sh\necho v2\n"), Mode: 0o755},
	})
	zipSlipArchive := makeTestZip(t, []zipTestEntry{
		{Name: "SKILL.md", Body: []byte("# Bad\n"), Mode: 0o644},
		{Name: "../escaped.txt", Body: []byte("pwned"), Mode: 0o644},
	})
	symlinkArchive := makeTestZip(t, []zipTestEntry{
		{Name: "SKILL.md", Body: []byte("# Sym\n"), Mode: 0o644},
		{Name: "link.sh", Body: []byte("/etc/passwd"), Mode: os.ModeSymlink | 0o777},
	})
	reservedMetaArchive := makeTestZip(t, []zipTestEntry{
		{Name: "SKILL.md", Body: []byte("# Spoof\n"), Mode: 0o644},
		{Name: directSkillMetaFile, Body: []byte(`{"managed_by":"spoof"}`), Mode: 0o644},
	})

	activeVersion := "1.0.0"
	activeZip := v1Zip
	activeHeaderSHA := protocol.SHA(v1Zip)
	activeCatalogSHA := protocol.SHA(v1Zip)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+apiKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v1/client/bootstrap":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tenant":        map[string]any{"id": "t1", "name": "TestCorp"},
				"user":          map[string]any{"id": "u1", "username": "dev", "display_name": "Dev"},
				"key":           map[string]any{"id": "k1", "prefix": "yue_sk_...0001"},
				"portal_url":    "http://" + r.Host,
				"gateway_url":   "http://" + r.Host + "/gateway/v1",
				"quota":         map[string]any{"unlimited": true},
				"default_model": "demo-work",
				"models":        []map[string]any{{"id": "demo-work", "healthy": true}},
				"skills_count":  1,
			})
		case "/api/v1/client/skills":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"skills": []map[string]any{
					{
						"id":           "ver-ops",
						"skill_id":     "sk-ops",
						"slug":         "ops-guide",
						"name":         "运维规范",
						"summary":      "标准运维检查清单",
						"version":      activeVersion,
						"sha256":       activeCatalogSHA,
						"files":        []string{"SKILL.md", "scripts/check.sh"},
						"has_scripts":  true,
						"skill_md":     "# Ops Guide",
						"download_url": "/api/v1/client/skills/ver-ops/bundle.zip",
					},
					{
						"id":           "ver-slip",
						"slug":         "evil-slip",
						"name":         "Zip Slip",
						"version":      "1.0.0",
						"sha256":       protocol.SHA(zipSlipArchive),
						"download_url": "/api/v1/client/skills/ver-slip/bundle.zip",
					},
					{
						"id":           "ver-sym",
						"slug":         "evil-sym",
						"name":         "Symlink",
						"version":      "1.0.0",
						"sha256":       protocol.SHA(symlinkArchive),
						"download_url": "/api/v1/client/skills/ver-sym/bundle.zip",
					},
					{
						"id":           "ver-meta",
						"slug":         "evil-meta",
						"name":         "Reserved Meta",
						"version":      "1.0.0",
						"sha256":       protocol.SHA(reservedMetaArchive),
						"download_url": "/api/v1/client/skills/ver-meta/bundle.zip",
					},
				},
			})
		case "/api/v1/client/skills/ver-ops/bundle.zip":
			w.Header().Set("Content-Type", "application/zip")
			w.Header().Set("X-YUE-Skill-SHA256", activeHeaderSHA)
			_, _ = w.Write(activeZip)
		case "/api/v1/client/skills/ver-slip/bundle.zip":
			w.Header().Set("X-YUE-Skill-SHA256", protocol.SHA(zipSlipArchive))
			_, _ = w.Write(zipSlipArchive)
		case "/api/v1/client/skills/ver-sym/bundle.zip":
			w.Header().Set("X-YUE-Skill-SHA256", protocol.SHA(symlinkArchive))
			_, _ = w.Write(symlinkArchive)
		case "/api/v1/client/skills/ver-meta/bundle.zip":
			w.Header().Set("X-YUE-Skill-SHA256", protocol.SHA(reservedMetaArchive))
			_, _ = w.Write(reservedMetaArchive)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	a, home := newDirectTestAgent(t)
	if _, err := a.DirectConnectWithKey(ctx, srv.URL, false, apiKey); err != nil {
		t.Fatal(err)
	}

	// 1. Initially not_installed.
	list1, err := a.DirectListSkills(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if list1[3].Slug != "ops-guide" || list1[3].Status != "not_installed" {
		// Find ops-guide cleanly.
		var ops DirectSkillItem
		for _, it := range list1 {
			if it.Slug == "ops-guide" {
				ops = it
			}
		}
		if ops.Status != "not_installed" {
			t.Fatalf("expected ops-guide not_installed, got %+v", ops)
		}
	}

	// 2. Install into codex, claude_code, and opencode.
	targets := []string{"codex", "claude_code", "opencode"}
	res, err := a.DirectInstallSkill(ctx, "ops-guide", targets)
	if err != nil {
		t.Fatalf("DirectInstallSkill failed: %v", err)
	}
	if res.Version != "1.0.0" || len(res.Paths) != 3 || res.FilesCount != 3 {
		t.Fatalf("unexpected install result (expected 2 archive files + materialized agents/openai.yaml): %+v", res)
	}
	for _, rel := range []string{".codex/skills/ops-guide", ".claude/skills/ops-guide", ".config/opencode/skills/ops-guide"} {
		dir := filepath.Join(home, rel)
		if b, err := os.ReadFile(filepath.Join(dir, "SKILL.md")); err != nil || !strings.Contains(string(b), "v1") {
			t.Fatalf("missing SKILL.md in %s: %v", dir, err)
		}
		yaml, err := os.ReadFile(filepath.Join(dir, "agents", "openai.yaml"))
		if strings.HasPrefix(rel, ".codex/") {
			if err != nil || !strings.Contains(string(yaml), "display_name:") {
				t.Fatalf("missing Codex interface: %v", err)
			}
		} else if !os.IsNotExist(err) {
			t.Fatalf("unexpected Codex interface in %s", dir)
		}
		scriptInfo, err := os.Stat(filepath.Join(dir, "scripts", "check.sh"))
		if err != nil {
			t.Fatalf("missing script in %s: %v", dir, err)
		}
		if runtime.GOOS != "windows" && scriptInfo.Mode().Perm()&0o100 == 0 {
			t.Fatalf("expected script executable bit preserved, got %v", scriptInfo.Mode().Perm())
		}
		var meta LocalSkillMeta
		if err := readJSON(filepath.Join(dir, directSkillMetaFile), &meta); err != nil || meta.Version != "1.0.0" || meta.ManagedBy != "yue-workbench" {
			t.Fatalf("invalid .yue-skill-meta.json in %s: %+v err=%v", dir, meta, err)
		}
	}

	// 3. DirectListSkills now reports installed v1.0.0.
	list2, err := a.DirectListSkills(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ops2 DirectSkillItem
	for _, it := range list2 {
		if it.Slug == "ops-guide" {
			ops2 = it
		}
	}
	if ops2.Status != "installed" || ops2.LocalVersion != "1.0.0" || len(ops2.InstalledTargets) != 3 {
		t.Fatalf("expected installed v1.0.0 across 3 targets, got %+v", ops2)
	}

	// 4. Remote upgrades to v2.0.0 -> DirectListSkills reports update_available, then reinstall updates cleanly.
	activeVersion = "2.0.0"
	activeZip = v2Zip
	activeHeaderSHA = protocol.SHA(v2Zip)
	activeCatalogSHA = protocol.SHA(v2Zip)

	list3, err := a.DirectListSkills(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ops3 DirectSkillItem
	for _, it := range list3 {
		if it.Slug == "ops-guide" {
			ops3 = it
		}
	}
	if ops3.Status != "update_available" || ops3.LocalVersion != "1.0.0" || ops3.Version != "2.0.0" {
		t.Fatalf("expected update_available (1.0.0 -> 2.0.0), got %+v", ops3)
	}

	if _, err := a.DirectInstallSkill(ctx, "ver-ops", targets); err != nil {
		t.Fatalf("upgrade install failed: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(home, ".codex/skills/ops-guide/SKILL.md")); err != nil || !strings.Contains(string(b), "v2") {
		t.Fatalf("expected v2 SKILL.md after upgrade: %v", err)
	}

	// 5. SHA-256 mismatch MUST fail before modifying disk.
	activeHeaderSHA = strings.Repeat("0", 64)
	if _, err := a.DirectInstallSkill(ctx, "ver-ops", []string{"codex"}); err == nil || !strings.Contains(err.Error(), "SKILL_SHA256_MISMATCH") {
		t.Fatalf("expected SKILL_SHA256_MISMATCH, got %v", err)
	}
	activeHeaderSHA = protocol.SHA(v2Zip)

	// 6. Zip-slip, symlink, and reserved meta spoofing MUST all be blocked!
	if _, err := a.DirectInstallSkill(ctx, "evil-slip", []string{"codex"}); err == nil || !strings.Contains(err.Error(), "SKILL_ZIP_SLIP_BLOCKED") {
		t.Fatalf("expected SKILL_ZIP_SLIP_BLOCKED, got %v", err)
	}
	if _, err := os.Lstat(filepath.Join(home, ".codex/skills/escaped.txt")); !os.IsNotExist(err) {
		t.Fatal("zip-slip created file outside skill dir!")
	}
	if _, err := a.DirectInstallSkill(ctx, "evil-sym", []string{"codex"}); err == nil || !strings.Contains(err.Error(), "SKILL_ZIP_SYMLINK_FORBIDDEN") {
		t.Fatalf("expected SKILL_ZIP_SYMLINK_FORBIDDEN, got %v", err)
	}
	if _, err := a.DirectInstallSkill(ctx, "evil-meta", []string{"codex"}); err == nil || !strings.Contains(err.Error(), "SKILL_ZIP_RESERVED_FILE") {
		t.Fatalf("expected SKILL_ZIP_RESERVED_FILE, got %v", err)
	}

	// 7. Personal unmanaged skill MUST NEVER be removed by DirectRemoveSkill!
	personalDir := filepath.Join(home, ".codex", "skills", "my-personal-skill")
	if err := os.MkdirAll(personalDir, 0o700); err != nil {
		t.Fatal(err)
	}
	personalFile := filepath.Join(personalDir, "SKILL.md")
	if err := os.WriteFile(personalFile, []byte("# Hands off\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rmPersonal, err := a.DirectRemoveSkill("my-personal-skill", nil)
	if err != nil {
		t.Fatalf("unexpected error removing unmanaged skill: %v", err)
	}
	if len(rmPersonal.RemovedTargets) != 0 || len(rmPersonal.SkippedUnmanaged) != 1 || rmPersonal.SkippedUnmanaged[0] != "codex" {
		t.Fatalf("expected personal skill to be skipped, got %+v", rmPersonal)
	}
	if _, err := os.Stat(personalFile); err != nil {
		t.Fatal("personal unmanaged skill was deleted!")
	}

	// 8. Managed skill removal deletes managed dirs cleanly.
	rmManaged, err := a.DirectRemoveSkill("ops-guide", nil)
	if err != nil {
		t.Fatalf("DirectRemoveSkill failed: %v", err)
	}
	if len(rmManaged.RemovedTargets) != 3 {
		t.Fatalf("expected 3 removed targets, got %+v", rmManaged)
	}
	if _, err := os.Lstat(filepath.Join(home, ".codex/skills/ops-guide")); !os.IsNotExist(err) {
		t.Fatal("managed skill still exists after removal")
	}
}

func TestDirectSyncClientsCodexClaudeCodeAndRollback(t *testing.T) {
	ctx := context.Background()
	const apiKey = "yue_sk_sync_test_key_9999"
	srv, _, _ := newDirectMockServer(t, false, apiKey)

	a, home := newDirectTestAgent(t)
	if _, err := a.DirectConnectWithKey(ctx, srv.URL, false, apiKey); err != nil {
		t.Fatal(err)
	}

	// Pre-populate personal Codex & Claude Code configs + a Tab-2 managed skill.
	origCodex := []byte("check_for_update_on_startup = false\n\n[mcp_servers.personal_tool]\ncommand = 'my-bin'\n")
	origClaudeSettings := []byte("{\n  \"env\": {\n    \"MY_VAR\": \"keep\"\n  }\n}\n")
	origClaudeJSON := []byte("{\n  \"mcpServers\": {\n    \"local_tool\": {\n      \"type\": \"stdio\",\n      \"command\": \"node\"\n    }\n  }\n}\n")

	codexPath := filepath.Join(home, ".codex", "config.toml")
	claudeSettingsPath := filepath.Join(home, ".claude", "settings.json")
	claudeJSONPath := filepath.Join(home, ".claude.json")
	managedSkillMD := filepath.Join(home, ".codex", "skills", "weekly-report", "SKILL.md")

	for _, f := range []struct {
		p string
		b []byte
	}{
		{codexPath, origCodex},
		{claudeSettingsPath, origClaudeSettings},
		{claudeJSONPath, origClaudeJSON},
		{managedSkillMD, []byte("# Keep Tab 2 Skill\n")},
	} {
		if err := os.MkdirAll(filepath.Dir(f.p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.p, f.b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 1. DirectSyncClients with model=demo-work and includeMCP=true.
	synced, err := a.DirectSyncClients(ctx, []string{"codex", "claude_code"}, "demo-work", true)
	if err != nil {
		t.Fatalf("DirectSyncClients failed: %v", err)
	}
	if len(synced) != 2 {
		t.Fatalf("expected 2 synced clients, got %d", len(synced))
	}

	// Verify Codex config.toml exact required flags!
	rawCodex, err := os.ReadFile(codexPath)
	if err != nil {
		t.Fatal(err)
	}
	var codexDoc map[string]any
	if err := toml.Unmarshal(rawCodex, &codexDoc); err != nil {
		t.Fatalf("invalid codex config.toml: %v\n%s", err, rawCodex)
	}
	if codexDoc["model"] != "demo-work" || codexDoc["model_provider"] != "yue" {
		t.Fatalf("unexpected codex root: %+v", codexDoc)
	}
	yueProv := codexDoc["model_providers"].(map[string]any)["yue"].(map[string]any)
	if yueProv["wire_api"] != "responses" ||
		yueProv["requires_openai_auth"] != false ||
		yueProv["supports_websockets"] != false ||
		yueProv["base_url"] != srv.URL+"/gateway/v1" {
		t.Fatalf("unexpected codex provider config: %+v", yueProv)
	}
	httpHdrs := yueProv["http_headers"].(map[string]any)
	if httpHdrs["Authorization"] != "Bearer "+apiKey {
		t.Fatalf("unexpected codex Authorization header: %+v", httpHdrs)
	}
	mcpMap := codexDoc["mcp_servers"].(map[string]any)
	if mcpMap["corp-wiki"] == nil || mcpMap["personal_tool"] == nil || mcpMap["disabled-tool"] != nil {
		t.Fatalf("unexpected codex mcp_servers (expected enabled + personal, no disabled): %+v", mcpMap)
	}

	// Verify Claude Code settings.json and .claude.json.
	var cSet map[string]any
	if err := readJSON(claudeSettingsPath, &cSet); err != nil {
		t.Fatal(err)
	}
	cEnv := cSet["env"].(map[string]any)
	if cEnv["ANTHROPIC_BASE_URL"] != srv.URL+"/gateway" ||
		cEnv["ANTHROPIC_AUTH_TOKEN"] != apiKey ||
		cEnv["ANTHROPIC_MODEL"] != "demo-work" ||
		cEnv["MY_VAR"] != "keep" {
		t.Fatalf("unexpected claude settings.json: %+v", cSet)
	}
	var cRoot map[string]any
	if err := readJSON(claudeJSONPath, &cRoot); err != nil {
		t.Fatal(err)
	}
	cMCP := cRoot["mcpServers"].(map[string]any)
	if cMCP["corp-wiki"] == nil || cMCP["local_tool"] == nil || cMCP["disabled-tool"] != nil {
		t.Fatalf("unexpected claude.json mcpServers: %+v", cMCP)
	}

	// Verify InspectMultiClient reflects live model and backup.
	ov, err := a.InspectMultiClient(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range ov.Clients {
		if c.ID == "codex" || c.ID == "claude_code" {
			if !c.Connected || !c.HasBackup || c.SyncedModel != "demo-work" {
				t.Fatalf("expected %s connected with demo-work & backup, got %+v", c.ID, c)
			}
		}
	}

	// 2. Re-sync with model=demo-fast and includeMCP=false -> removes enterprise MCP, preserves personal MCP & original .yue.bak.
	if _, err := a.DirectSyncClients(ctx, []string{"codex"}, "demo-fast", false); err != nil {
		t.Fatalf("second DirectSyncClients failed: %v", err)
	}
	rawCodex2, _ := os.ReadFile(codexPath)
	var codexDoc2 map[string]any
	_ = toml.Unmarshal(rawCodex2, &codexDoc2)
	mcpMap2 := codexDoc2["mcp_servers"].(map[string]any)
	if codexDoc2["model"] != "demo-fast" || mcpMap2["corp-wiki"] != nil || mcpMap2["personal_tool"] == nil {
		t.Fatalf("expected demo-fast without enterprise MCP while keeping personal_tool: %+v", codexDoc2)
	}

	// 3. Rollback via RestoreClientSync restores exact original files and leaves Tab 2 skill untouched.
	for _, cid := range []string{"codex", "claude_code"} {
		restored, st, err := a.RestoreClientSync(ctx, cid)
		if err != nil || !restored || st.Connected || st.HasBackup {
			t.Fatalf("restore %s failed: restored=%v st=%+v err=%v", cid, restored, st, err)
		}
	}
	for _, tc := range []struct {
		p    string
		want []byte
	}{
		{codexPath, origCodex},
		{claudeSettingsPath, origClaudeSettings},
		{claudeJSONPath, origClaudeJSON},
	} {
		got, err := os.ReadFile(tc.p)
		if err != nil || !bytes.Equal(got, tc.want) {
			t.Fatalf("file %s not restored byte-for-byte:\ngot:  %q\nwant: %q", tc.p, got, tc.want)
		}
	}
	if _, err := os.Stat(managedSkillMD); err != nil {
		t.Fatal("DirectSyncClients / RestoreClientSync should not remove Tab 2 skills")
	}
}

func TestDirectLocalGUIEndToEndAndTokenProtection(t *testing.T) {
	const apiKey = "yue_sk_gui_e2e_key_9999"
	srv, _, _ := newDirectMockServer(t, false, apiKey)

	a, home := newDirectTestAgent(t)
	g := &LocalGUI{agent: a, token: "gui-secret-token-v090", origin: "http://127.0.0.1:28990"}
	h := g.Handler()

	doReq := func(method, path string, body any, token, origin string) *httptest.ResponseRecorder {
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, path, rdr)
		if token != "" {
			req.Header.Set("X-YUE-GUI-Token", token)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Strict CSRF/token protection checks.
	if rec := doReq("GET", "/api/state", nil, "", ""); rec.Code != 401 {
		t.Fatalf("expected 401 without token, got %d", rec.Code)
	}
	if rec := doReq("GET", "/api/state", nil, "wrong-token", ""); rec.Code != 401 {
		t.Fatalf("expected 401 with wrong token, got %d", rec.Code)
	}
	if rec := doReq("GET", "/api/state", nil, "gui-secret-token-v090", "https://evil.example"); rec.Code != 403 {
		t.Fatalf("expected 403 for cross-origin request, got %d", rec.Code)
	}

	// 2. HTML root + external modular JS/CSS serve redesigned CC-Switch UI under strict CSP with zero MDM jargon.
	htmlRec := httptest.NewRecorder()
	h.ServeHTTP(htmlRec, httptest.NewRequest("GET", "/", nil))
	html := htmlRec.Body.String()
	jsRec := httptest.NewRecorder()
	h.ServeHTTP(jsRec, httptest.NewRequest("GET", "/gui.js", nil))
	js := jsRec.Body.String()
	combinedUI := html + "\n" + js
	if htmlRec.Code != 200 || jsRec.Code != 200 ||
		!strings.Contains(htmlRec.Header().Get("Content-Security-Policy"), "script-src 'self'") ||
		!strings.Contains(html, "YUE 本地助手") ||
		!strings.Contains(html, `/gui.js`) ||
		!strings.Contains(combinedUI, "X-YUE-GUI-Token") ||
		!strings.Contains(combinedUI, "账号密码登录") ||
		!strings.Contains(combinedUI, "API Key 直连") ||
		!strings.Contains(combinedUI, "一键配置客户端") ||
		!strings.Contains(combinedUI, "技能中心") ||
		!strings.Contains(combinedUI, "连接与诊断") ||
		!strings.Contains(combinedUI, "xattr -cr") {
		t.Fatalf("embedded UI missing required CC-Switch elements or CSP header (html=%d js=%d csp=%q)", htmlRec.Code, jsRec.Code, htmlRec.Header().Get("Content-Security-Policy"))
	}
	for _, forbidden := range []string{"设备验证码", "同步设备任务", "会议样例", "部署接续码"} {
		if strings.Contains(combinedUI, forbidden) {
			t.Fatalf("embedded UI still contains legacy MDM text %q", forbidden)
		}
	}

	// 3. Initial state -> logged_in=false.
	stRec := doReq("GET", "/api/state", nil, "gui-secret-token-v090", "http://127.0.0.1:28990")
	if stRec.Code != 200 || strings.Contains(stRec.Body.String(), `"logged_in":true`) {
		t.Fatalf("expected logged_in=false initially, got %d: %s", stRec.Code, stRec.Body.String())
	}

	// 4. POST /api/direct/login -> logs in and hydrates session without leaking raw api_key.
	loginRec := doReq("POST", "/api/direct/login", map[string]any{
		"portal_url": srv.URL,
		"account":    "alice",
		"password":   "secret123",
	}, "gui-secret-token-v090", "http://127.0.0.1:28990")
	if loginRec.Code != 200 {
		t.Fatalf("login failed: %d %s", loginRec.Code, loginRec.Body.String())
	}
	if strings.Contains(loginRec.Body.String(), apiKey) {
		t.Fatal("login GUI response must not leak raw api_key")
	}

	// 5. GET /api/direct/probe -> live gateway probe.
	probeRec := doReq("GET", "/api/direct/probe", nil, "gui-secret-token-v090", "")
	if probeRec.Code != 200 || !strings.Contains(probeRec.Body.String(), `"ok":true`) {
		t.Fatalf("probe failed: %d %s", probeRec.Code, probeRec.Body.String())
	}

	// 6. GET /api/direct/clients/preview -> masked by default, full key only when include_key=1.
	prevMasked := doReq("GET", "/api/direct/clients/preview?model=demo-work&include_mcp=1&include_key=0", nil, "gui-secret-token-v090", "")
	if prevMasked.Code != 200 || strings.Contains(prevMasked.Body.String(), apiKey) {
		t.Fatalf("masked preview leaked key or failed: %d", prevMasked.Code)
	}
	prevReal := doReq("GET", "/api/direct/clients/preview?model=demo-work&include_mcp=1&include_key=1", nil, "gui-secret-token-v090", "")
	if prevReal.Code != 200 || !strings.Contains(prevReal.Body.String(), apiKey) {
		t.Fatalf("real preview missing key or failed: %d", prevReal.Code)
	}

	// 7. POST /api/direct/clients/sync + restore.
	syncRec := doReq("POST", "/api/direct/clients/sync", map[string]any{
		"clients":     []string{"codex", "claude_code"},
		"model":       "demo-work",
		"include_mcp": true,
	}, "gui-secret-token-v090", "")
	if syncRec.Code != 200 {
		t.Fatalf("clients sync failed: %d %s", syncRec.Code, syncRec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(home, ".codex/config.toml")); err != nil {
		t.Fatalf("codex config.toml not written: %v", err)
	}
	restoreRec := doReq("POST", "/api/direct/clients/restore", map[string]any{"client_id": "codex"}, "gui-secret-token-v090", "")
	if restoreRec.Code != 200 {
		t.Fatalf("clients restore failed: %d %s", restoreRec.Code, restoreRec.Body.String())
	}

	// 8. Skills list -> install -> sync-all -> remove.
	skListRec := doReq("GET", "/api/direct/skills", nil, "gui-secret-token-v090", "")
	if skListRec.Code != 200 || !strings.Contains(skListRec.Body.String(), "weekly-report") {
		t.Fatalf("skills list failed: %d %s", skListRec.Code, skListRec.Body.String())
	}
	skInstRec := doReq("POST", "/api/direct/skills/install", map[string]any{
		"skill_id": "ver-1",
		"targets":  []string{"codex", "claude_code"},
	}, "gui-secret-token-v090", "")
	if skInstRec.Code != 200 || !strings.Contains(skInstRec.Body.String(), `"status":"installed"`) {
		t.Fatalf("skill install failed: %d %s", skInstRec.Code, skInstRec.Body.String())
	}
	skSyncRec := doReq("POST", "/api/direct/skills/sync-all", map[string]any{
		"targets": []string{"codex", "claude_code"},
	}, "gui-secret-token-v090", "")
	if skSyncRec.Code != 200 || !strings.Contains(skSyncRec.Body.String(), `"up_to_date":1`) {
		t.Fatalf("skills sync-all failed: %d %s", skSyncRec.Code, skSyncRec.Body.String())
	}
	skRmRec := doReq("POST", "/api/direct/skills/remove", map[string]any{
		"slug": "weekly-report",
	}, "gui-secret-token-v090", "")
	if skRmRec.Code != 200 || !strings.Contains(skRmRec.Body.String(), `"status":"not_installed"`) {
		t.Fatalf("skill remove failed: %d %s", skRmRec.Code, skRmRec.Body.String())
	}

	// 9. Logout clears session.
	outRec := doReq("POST", "/api/direct/logout", map[string]any{}, "gui-secret-token-v090", "")
	if outRec.Code != 200 || !strings.Contains(outRec.Body.String(), `"logged_in":false`) {
		t.Fatalf("logout failed: %d %s", outRec.Code, outRec.Body.String())
	}
}
