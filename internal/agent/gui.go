package agent

import (
	"cmp"
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

const guiContentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:"

//go:embed gui_assets/index.html gui_assets/gui.css gui_assets/gui.js gui_assets/mark.svg
var guiAssets embed.FS

// LocalGUI serves the strictly loopback-only desktop assistant UI.
type LocalGUI struct {
	uriAction *URIActionNotice
	agent     *Agent
	token     string
	origin    string
	bridge    *LocalBridge
	mu        sync.Mutex
	quit      func()
}

// RedactedPushFinding represents a single redacted secret-scan location returned
// on HTTP 422 from POST /api/skills/push (never containing secret values).
type RedactedPushFinding struct {
	File   string `json:"file"`
	Line   int    `json:"line"`
	RuleID string `json:"rule_id"`
}

// LocalConnectorStatus describes local readiness of an office CLI or MCP connector.
type LocalConnectorStatus struct {
	officeStatus
	Package      string   `json:"-"`
	ConnectorID  string   `json:"connector_id,omitempty"`
	Slug         string   `json:"slug"`
	Name         string   `json:"name"`
	Kind         string   `json:"kind"`
	Preset       string   `json:"preset,omitempty"`
	AuthMode     string   `json:"auth_mode,omitempty"`
	InstallHint  string   `json:"install_hint,omitempty"`
	AuthCommand  string   `json:"auth_command,omitempty"`
	DocsURL      string   `json:"docs_url,omitempty"`
	Proxied      bool     `json:"proxied,omitempty"`
	Transport    string   `json:"transport,omitempty"`
	Command      string   `json:"command,omitempty"`
	EndpointURL  string   `json:"endpoint_url,omitempty"`
	EnvKeys      []string `json:"env_keys,omitempty"`
	Installed    bool     `json:"installed"`
	BinaryPath   string   `json:"binary_path,omitempty"`
	Status       string   `json:"status"`
	Detail       string   `json:"detail"`
	ServerBound  bool     `json:"server_bound"`
	ServerSynced bool     `json:"server_synced"`
	UpdatedAt    string   `json:"updated_at,omitempty"`
}

// ServeGUI starts a strictly loopback-only local HTTP server with per-launch
// session token protection (X-YUE-GUI-Token), starts the optional localhost-only
// Web<->Desktop 1-click install bridge (default 127.0.0.1:18789), and opens
// the YUE local assistant UI.
func (a *Agent) ServeGUI(ctx context.Context) error {
	return a.serveGUI(ctx, "")
}

func (a *Agent) serveGUI(ctx context.Context, tab string) error {
	return a.serveGUIWithAction(ctx, tab, nil)
}

var listenGUI = net.Listen

func (a *Agent) serveGUIWithAction(ctx context.Context, tab string, notice *URIActionNotice) error {
	ln, err := listenGUI("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer ln.Close()
	addr := ln.Addr().String()
	token := protocol.Token()

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	g := &LocalGUI{
		uriAction: notice,
		agent:     a,
		token:     token,
		origin:    "http://" + addr,
		quit:      cancel,
	}
	a.StartSkillAutoSync(runCtx)
	g.bridge = NewLocalBridge(a, &g.mu)
	bridgeAddr, bridgeOK := g.bridge.Start(runCtx)
	state := GUIState{PID: os.Getpid(), Origin: g.origin, Token: token, StartedAt: protocol.Now()}
	state.URL = state.launchURL(tab)
	if bridgeOK {
		state.BridgeURL = "http://" + bridgeAddr
	}
	stateFile := filepath.Join(a.Dir, guiStateFilename)
	if err := writeJSON(stateFile, state); err != nil {
		return err
	}
	defer removeGUIState(stateFile, token)

	srv := &http.Server{
		Handler:           g.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		<-runCtx.Done()
		c, ccancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer ccancel()
		_ = srv.Shutdown(c)
	}()

	fmt.Fprintf(a.Output, "YUE 本地助手已启动：%s\n", g.origin)
	if bridgeOK {
		fmt.Fprintf(a.Output, "Web 一键安装桥接已就绪：http://%s\n", bridgeAddr)
	}
	fmt.Fprintf(a.Output, "按 Ctrl+C 或在页面点击「关闭本地助手」退出。\n")
	a.openLocal(state.URL)
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (g *LocalGUI) serveEmbeddedAsset(assetPath, contentType string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, err := guiAssets.ReadFile(assetPath)
		if err != nil {
			http.Error(w, "ui asset missing", http.StatusInternalServerError)
			return
		}
		// Show the cold-launch result only on the authenticated launch page.
		if assetPath == "gui_assets/index.html" && g.token != "" && subtle.ConstantTimeCompare([]byte(r.URL.Query().Get("token")), []byte(g.token)) == 1 {
			g.mu.Lock()
			action := g.uriAction
			g.mu.Unlock()
			if action != nil {
				notice := `<aside class="card" role="status" data-uri-action-ssr="1">` + html.EscapeString(action.Message) + `</aside>`
				raw = []byte(strings.Replace(string(raw), "</header>", "</header>"+notice, 1))
			}
		}
		setGUISecurityHeaders(w)
		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write(raw)
	}
}

func setGUISecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Security-Policy", guiContentSecurityPolicy)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "no-store")
}

func (g *LocalGUI) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		g.serveEmbeddedAsset("gui_assets/index.html", "text/html; charset=utf-8")(w, r)
	})
	mux.HandleFunc("GET /gui.css", g.serveEmbeddedAsset("gui_assets/gui.css", "text/css; charset=utf-8"))
	mux.HandleFunc("GET /gui.js", g.serveEmbeddedAsset("gui_assets/gui.js", "application/javascript; charset=utf-8"))
	mux.HandleFunc("GET /mark.svg", g.serveEmbeddedAsset("gui_assets/mark.svg", "image/svg+xml"))

	mux.HandleFunc("GET /api/prefs", g.guard(g.handlePrefs))
	mux.HandleFunc("PUT /api/prefs", g.guard(g.handlePrefs))
	mux.HandleFunc("POST /api/direct/pair/start", g.guard(g.handlePairStart))
	mux.HandleFunc("POST /api/skills/resolve-conflict", g.guard(g.handleResolveConflict))
	mux.HandleFunc("POST /api/skills/fork-local", g.guard(g.handleForkLocal))
	mux.HandleFunc("GET /api/office-cli/setup", g.guard(g.handleOfficeSetup))
	mux.HandleFunc("POST /api/office-cli/setup", g.guard(g.handleOfficeSetup))

	// Direct-mode CC-Switch API
	mux.HandleFunc("GET /api/state", g.guard(g.handleState))
	mux.HandleFunc("POST /api/uri-action/dismiss", g.requireAuth(g.handleDismissURIAction, false))
	mux.HandleFunc("POST /api/direct/login", g.guard(g.handleDirectLogin))
	mux.HandleFunc("POST /api/direct/connect-key", g.guard(g.handleDirectConnectKey))
	mux.HandleFunc("POST /api/direct/import-onboard", g.guard(g.handleImportOnboard))
	mux.HandleFunc("POST /api/direct/bootstrap", g.guard(g.handleDirectBootstrap))
	mux.HandleFunc("POST /api/direct/logout", g.guard(g.handleDirectLogout))
	mux.HandleFunc("GET /api/direct/probe", g.guard(g.handleDirectProbe))
	mux.HandleFunc("POST /api/direct/probe", g.guard(g.handleDirectProbe))
	mux.HandleFunc("GET /api/direct/clients/preview", g.guard(g.handleDirectClientsPreview))
	mux.HandleFunc("POST /api/direct/clients/sync", g.guard(g.handleDirectClientsSync))
	mux.HandleFunc("POST /api/direct/clients/restore", g.guard(g.handleDirectClientsRestore))
	mux.HandleFunc("GET /api/direct/skills", g.guard(g.handleDirectSkillsList))
	mux.HandleFunc("POST /api/direct/skills/install", g.guard(g.handleDirectSkillInstall))
	mux.HandleFunc("POST /api/direct/skills/sync-all", g.guard(g.handleDirectSkillsSyncAll))
	mux.HandleFunc("POST /api/direct/skills/remove", g.guard(g.handleDirectSkillRemove))

	// Wave 2B Bidirectional Skill Upload & Office Connector Readiness API
	mux.HandleFunc("GET /api/skills/local", g.guard(g.handleSkillsLocal))
	mux.HandleFunc("POST /api/skills/push", g.guard(g.handleSkillsPush))
	mux.HandleFunc("GET /api/connectors/status", g.guard(g.handleConnectorsStatusGet))
	mux.HandleFunc("POST /api/connectors/status", g.guard(g.handleConnectorsStatusPost))

	// Local shared utilities (kept compatible with existing client helpers)
	mux.HandleFunc("GET /api/clients", g.guard(g.handleClientsInspect))
	mux.HandleFunc("POST /api/connector-env", g.guard(g.handleConnectorEnv))
	mux.HandleFunc("POST /api/quit", g.guard(g.handleQuit))
	return mux
}

func (g *LocalGUI) guard(next http.HandlerFunc) http.HandlerFunc {
	return g.requireAuth(next, true)
}

func (g *LocalGUI) requireAuth(next http.HandlerFunc, allowLegacyToken bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" && g.origin != "" && origin != g.origin {
			writeGUIError(w, http.StatusForbidden, "禁止跨源访问本机助手")
			return
		}
		got := r.Header.Get("X-YUE-GUI-Token")
		if got == "" && allowLegacyToken {
			got = r.Header.Get("X-YUE-Local-Token")
		}
		if got == "" || subtle.ConstantTimeCompare([]byte(got), []byte(g.token)) != 1 {
			writeGUIError(w, http.StatusUnauthorized, "本机访问令牌无效，请重新打开 YUE 本地助手")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		next(w, r)
	}
}

func writeGUIJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeGUIError(w http.ResponseWriter, status int, msg string) {
	writeGUIJSON(w, status, humanizeGUIError(status, msg))
}

func (g *LocalGUI) bridgeStatusSnapshot() BridgeStatus {
	if g.bridge != nil {
		return g.bridge.Status()
	}
	addr, enabled := resolveBridgeListenAddr()
	st := BridgeStatus{Enabled: enabled, Addr: addr}
	if addr != "" {
		st.URL = "http://" + addr
	}
	return st
}

func (g *LocalGUI) buildStatePayload(ctx context.Context) map[string]any {
	source, discovered := g.agent.DiscoverOnboarding()
	var discMap map[string]any
	if discovered != nil {
		discMap = map[string]any{
			"portal_url":  discovered.PortalURL,
			"gateway_url": discovered.GatewayURL,
			"tenant_name": discovered.TenantName,
			"allow_http":  discovered.AllowHTTP,
			"source":      source,
		}
	}

	loggedIn := false
	var sessionPtr *DirectSession
	if s, err := g.agent.LoadDirectSession(); err == nil {
		if _, kErr := g.agent.DirectAPIKey(); kErr == nil {
			loggedIn = true
			// Keep connector authentication headers in the on-disk session.
			for _, connectors := range [][]DirectMCPConnector{s.MCPConnectors, s.CLITools} {
				for i := range connectors {
					connectors[i].Headers = nil
				}
			}
			sessionPtr = &s
		}
	}

	var clientsOverview *MultiClientOverview
	var connectorEnv map[string]map[string]string
	if ov, err := g.agent.InspectMultiClient(ctx); err == nil {
		clientsOverview = &ov
		connectorEnv = ov.ConnectorEnv
	}
	skillTargets, _ := g.agent.DirectSkillTargets()
	pre := g.agent.Precheck(ctx)

	payload := map[string]any{
		"version":            protocol.ProductVersion,
		"platform_os":        runtime.GOOS,
		"state_dir":          g.agent.Dir,
		"allow_http_default": g.agent.AllowHTTPDefault,
		"discovered":         discMap,
		"logged_in":          loggedIn,
		"session":            sessionPtr,
		"clients":            clientsOverview,
		"skill_targets":      skillTargets,
		"connector_env":      connectorEnv,
		"precheck_summary":   pre.Summary(),
		"precheck_en":        englishPrecheckSummary(pre),
		"bridge":             g.bridgeStatusSnapshot(),
	}
	if g.uriAction != nil {
		payload["uri_action"] = g.uriAction
	}
	g.agent.addSyncState(payload, nil)
	return payload
}

func englishPrecheckSummary(pre Report) string {
	result := pre.Result
	if pre.Code != "" {
		result += " · " + strings.ToLower(strings.ReplaceAll(pre.Code, "_", " "))
	}
	return fmt.Sprintf("%s %s · %s (native %s)\nAccount %s · State %s\nAgent %s · Codex %s\nPrecheck %s\nFree space %.1f GiB",
		pre.OS, pre.Build, pre.Arch, pre.NativeArch, pre.Account, strings.ReplaceAll(pre.StateLocation, "_", " "),
		pre.Agent, strings.ReplaceAll(pre.RuntimeState, "_", " "), result, float64(pre.AvailableBytes)/(1<<30))
}

func (g *LocalGUI) handleDismissURIAction(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	g.uriAction = nil
	g.mu.Unlock()
	writeGUIJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (g *LocalGUI) handleState(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	payload := g.buildStatePayload(r.Context())
	g.mu.Unlock()
	writeGUIJSON(w, http.StatusOK, payload)
}

func (g *LocalGUI) handleImportOnboard(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Content string `json:"content"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&in); err != nil {
		writeGUIError(w, http.StatusBadRequest, "请求格式无效")
		return
	}
	g.mu.Lock()
	profile, err := g.agent.ImportOnboarding([]byte(in.Content))
	if err != nil {
		g.mu.Unlock()
		writeGUIError(w, http.StatusBadRequest, err.Error())
		return
	}
	state := g.buildStatePayload(r.Context())
	g.mu.Unlock()
	writeGUIJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"profile": profile,
		"state":   state,
	})
}

func (g *LocalGUI) handleDirectLogin(w http.ResponseWriter, r *http.Request) {
	var in struct {
		PortalURL string `json:"portal_url"`
		AllowHTTP bool   `json:"allow_http"`
		Account   string `json:"account"`
		Password  string `json:"password"`
		Code      string `json:"code"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in); err != nil {
		writeGUIError(w, http.StatusBadRequest, "请求格式无效")
		return
	}
	allowHTTP := in.AllowHTTP || g.agent.AllowHTTPDefault

	g.mu.Lock()
	_, err := g.agent.DirectLogin(r.Context(), in.PortalURL, allowHTTP, in.Account, in.Password, in.Code)
	if err != nil {
		g.mu.Unlock()
		writeGUIError(w, statusForDirectErr(err), err.Error())
		return
	}
	state := g.buildStatePayload(r.Context())
	g.mu.Unlock()

	writeGUIJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": "登录成功，已连接企业工作台",
		"session": state["session"],
		"state":   state,
	})
}

func (g *LocalGUI) handleDirectConnectKey(w http.ResponseWriter, r *http.Request) {
	var in struct {
		PortalURL string `json:"portal_url"`
		AllowHTTP bool   `json:"allow_http"`
		APIKey    string `json:"api_key"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in); err != nil {
		writeGUIError(w, http.StatusBadRequest, "请求格式无效")
		return
	}
	allowHTTP := in.AllowHTTP || g.agent.AllowHTTPDefault

	g.mu.Lock()
	_, err := g.agent.DirectConnectWithKey(r.Context(), in.PortalURL, allowHTTP, in.APIKey)
	if err != nil {
		g.mu.Unlock()
		writeGUIError(w, statusForDirectErr(err), err.Error())
		return
	}
	state := g.buildStatePayload(r.Context())
	g.mu.Unlock()

	writeGUIJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": "API Key 验证通过，已连接企业工作台",
		"session": state["session"],
		"state":   state,
	})
}

func (g *LocalGUI) handleDirectBootstrap(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	_, err := g.agent.DirectBootstrap(r.Context())
	if err != nil {
		g.mu.Unlock()
		writeGUIError(w, statusForDirectErr(err), err.Error())
		return
	}
	state := g.buildStatePayload(r.Context())
	g.mu.Unlock()
	writeGUIJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"session": state["session"],
		"state":   state,
	})
}

func (g *LocalGUI) handleDirectLogout(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	err := g.agent.DirectLogout()
	state := g.buildStatePayload(r.Context())
	g.mu.Unlock()
	if err != nil {
		writeGUIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeGUIJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": "已退出登录",
		"state":   state,
	})
}

func (g *LocalGUI) handleDirectProbe(w http.ResponseWriter, r *http.Request) {
	result := g.agent.DirectProbeGateway(r.Context())
	writeGUIJSON(w, http.StatusOK, result)
}

func (g *LocalGUI) handleDirectClientsPreview(w http.ResponseWriter, r *http.Request) {
	model := strings.TrimSpace(r.URL.Query().Get("model"))
	includeMCP := r.URL.Query().Get("include_mcp") != "0"
	includeKey := r.URL.Query().Get("include_key") == "1"

	g.mu.Lock()
	session, sErr := g.agent.LoadDirectSession()
	previews, err := g.agent.DirectClientPreviews(model, includeMCP, includeKey)
	g.mu.Unlock()
	if err != nil {
		writeGUIError(w, statusForDirectErr(err), err.Error())
		return
	}
	gatewayURL := session.GatewayURL
	if gatewayURL == "" && sErr == nil {
		gatewayURL = strings.TrimRight(session.PortalURL, "/") + "/gateway/v1"
	}
	writeGUIJSON(w, http.StatusOK, map[string]any{
		"gateway_url":        gatewayURL,
		"anthropic_base_url": deriveAnthropicBaseURL(gatewayURL),
		"model":              session.EffectiveModel(model),
		"clients":            previews,
	})
}

func (g *LocalGUI) handleDirectClientsSync(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Clients    []string `json:"clients"`
		ClientID   string   `json:"client_id"`
		Model      string   `json:"model"`
		IncludeMCP *bool    `json:"include_mcp"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in); err != nil {
		writeGUIError(w, http.StatusBadRequest, "请求格式无效")
		return
	}
	targets := in.Clients
	if len(targets) == 0 && strings.TrimSpace(in.ClientID) != "" {
		targets = []string{strings.TrimSpace(in.ClientID)}
	}
	includeMCP := true
	if in.IncludeMCP != nil {
		includeMCP = *in.IncludeMCP
	}

	g.mu.Lock()
	synced, err := g.agent.DirectSyncClients(r.Context(), targets, strings.TrimSpace(in.Model), includeMCP)
	var overview *MultiClientOverview
	if err == nil {
		if ov, ovErr := g.agent.InspectMultiClient(r.Context()); ovErr == nil {
			overview = &ov
		}
	}
	g.mu.Unlock()
	if err != nil {
		writeGUIError(w, statusForDirectErr(err), err.Error())
		return
	}
	msg := "未选择或未检测到可写入的本地客户端"
	if len(synced) == 1 {
		msg = fmt.Sprintf("已写入 %s 配置（原文件已按时间自动备份）", synced[0].Title)
	} else if len(synced) > 1 {
		names := make([]string, 0, len(synced))
		for _, item := range synced {
			names = append(names, item.Title)
		}
		msg = fmt.Sprintf("已一键同步 %d 款客户端：%s（原配置已按时间备份）", len(synced), strings.Join(names, "、"))
	}
	writeGUIJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"message":  msg,
		"synced":   synced,
		"overview": overview,
	})
}

func (g *LocalGUI) handleDirectClientsRestore(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ClientID string `json:"client_id"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in); err != nil {
		writeGUIError(w, http.StatusBadRequest, "请求格式无效")
		return
	}
	clientID := normalizeClientID(in.ClientID)
	g.mu.Lock()
	restored, status, err := g.agent.RestoreClientSync(r.Context(), clientID)
	var overview *MultiClientOverview
	if err == nil {
		if ov, ovErr := g.agent.InspectMultiClient(r.Context()); ovErr == nil {
			overview = &ov
		}
	}
	g.mu.Unlock()
	if err != nil {
		writeGUIError(w, http.StatusBadRequest, err.Error())
		return
	}
	msg := fmt.Sprintf("%s 暂无可还原的备份", status.Title)
	if restored {
		msg = fmt.Sprintf("已还原 %s 的原始本地配置", status.Title)
	}
	writeGUIJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"restored": restored,
		"message":  msg,
		"overview": overview,
	})
}

func (g *LocalGUI) handleDirectSkillsList(w http.ResponseWriter, r *http.Request) {
	skills, err := g.agent.DirectListSkills(r.Context())
	if err != nil {
		writeGUIError(w, statusForDirectErr(err), err.Error())
		return
	}
	targets, _ := g.agent.DirectSkillTargets()
	writeGUIJSON(w, http.StatusOK, map[string]any{
		"skills":  skills,
		"targets": targets,
	})
}

func (g *LocalGUI) handleDirectSkillInstall(w http.ResponseWriter, r *http.Request) {
	var in struct {
		VersionID string   `json:"version_id"`
		SkillID   string   `json:"skill_id"`
		Slug      string   `json:"slug"`
		Targets   []string `json:"targets"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in); err != nil {
		writeGUIError(w, http.StatusBadRequest, "请求格式无效")
		return
	}
	query := cmp.Or(strings.TrimSpace(in.VersionID), strings.TrimSpace(in.SkillID))
	if query == "" {
		query = strings.TrimSpace(in.Slug)
	}

	g.mu.Lock()
	res, err := g.agent.DirectInstallSkill(r.Context(), query, in.Targets)
	var skills []DirectSkillItem
	if err == nil {
		skills, _ = g.agent.DirectListSkills(r.Context())
	}
	g.mu.Unlock()
	if err != nil {
		writeGUIError(w, statusForDirectErr(err), err.Error())
		return
	}
	msg := fmt.Sprintf("已安装技能 %s (%s) 到 %d 个目录", res.Name, res.Version, len(res.Paths))
	if len(res.Conflicts) > 0 {
		msg = "已保留本地修改，请选择如何处理技能冲突。"
	}
	writeGUIJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": msg,
		"result":  res,
		"skills":  skills,
	})
}

func (g *LocalGUI) handleDirectSkillsSyncAll(w http.ResponseWriter, r *http.Request) {
	var in struct {
		IncludeAll bool     `json:"include_all"`
		Targets    []string `json:"targets"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in); err != nil {
		writeGUIError(w, http.StatusBadRequest, "请求格式无效")
		return
	}
	g.mu.Lock()
	summary, err := g.agent.DirectSyncSkills(r.Context(), in.Targets, DirectSkillSyncOptions{IncludeAll: in.IncludeAll})
	var skills []DirectSkillItem
	if err == nil {
		skills, _ = g.agent.DirectListSkills(r.Context())
	}
	g.mu.Unlock()
	if err != nil {
		writeGUIError(w, statusForDirectErr(err), err.Error())
		return
	}
	msg := fmt.Sprintf("同步完成：新安装 %d 项，更新 %d 项，已是最新 %d 项", summary.Installed, summary.Updated, summary.UpToDate)
	if summary.Pruned > 0 {
		msg += fmt.Sprintf("，已清理下线 %d 项", summary.Pruned)
	}
	if summary.Failed > 0 || len(summary.Conflicts) > 0 {
		_, note := summary.outcome(nil)
		msg += "。" + note
	}
	writeGUIJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": msg,
		"summary": summary,
		"skills":  skills,
	})
}

func (g *LocalGUI) handleDirectSkillRemove(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Slug    string   `json:"slug"`
		Targets []string `json:"targets"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in); err != nil {
		writeGUIError(w, http.StatusBadRequest, "请求格式无效")
		return
	}
	g.mu.Lock()
	res, err := g.agent.DirectRemoveSkill(in.Slug, in.Targets)
	var skills []DirectSkillItem
	if err == nil {
		skills, _ = g.agent.DirectListSkills(r.Context())
	}
	g.mu.Unlock()
	if err != nil {
		writeGUIError(w, http.StatusBadRequest, err.Error())
		return
	}
	msg := fmt.Sprintf("已从 %d 个目录卸载受管技能 %s", len(res.RemovedTargets), res.Slug)
	if len(res.RemovedTargets) == 0 && len(res.SkippedUnmanaged) > 0 {
		msg = fmt.Sprintf("技能 %s 为个人自建目录（无 .yue-skill-meta.json），已安全跳过保护", res.Slug)
	}
	writeGUIJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": msg,
		"result":  res,
		"skills":  skills,
	})
}

// handleSkillsLocal implements GET /api/skills/local, scanning ~/.codex/skills,
// ~/.agents/skills, ~/.claude/skills, and other client roots (including Chinese folder names).
func (g *LocalGUI) handleSkillsLocal(w http.ResponseWriter, _ *http.Request) {
	items, err := g.agent.ScanLocalSkills()
	if err != nil {
		writeGUIError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if items == nil {
		items = []LocalDiscoveredSkill{}
	}
	writeGUIJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"items": items,
		"count": len(items),
	})
}

// handleSkillsPush implements POST /api/skills/push, packaging a local skill folder
// via DirectPushLocalSkill and returning structured redacted Gitleaks findings on HTTP 422.
func (g *LocalGUI) handleSkillsPush(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Path               string   `json:"path"`
		Slug               string   `json:"slug"`
		DisplayName        string   `json:"display_name"`
		Summary            string   `json:"summary"`
		Scenario           string   `json:"scenario"`
		Version            string   `json:"version"`
		Visibility         string   `json:"visibility"`
		DepartmentID       string   `json:"department_id"`
		Connectors         []string `json:"connectors"`
		RequiredConnectors []string `json:"required_connectors"`
		TargetClients      []string `json:"target_clients"`
		IsDefault          bool     `json:"is_default"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 128<<10)).Decode(&in); err != nil {
		writeGUIError(w, http.StatusBadRequest, "请求格式无效")
		return
	}
	pathOrSlug := strings.TrimSpace(in.Path)
	if pathOrSlug == "" {
		pathOrSlug = strings.TrimSpace(in.Slug)
	}
	if pathOrSlug == "" {
		writeGUIError(w, http.StatusBadRequest, "请选择本地技能目录或输入技能路径")
		return
	}

	var connectors []string
	seenConn := map[string]bool{}
	for _, raw := range append(in.Connectors, in.RequiredConnectors...) {
		for _, part := range strings.Split(raw, ",") {
			t := strings.TrimSpace(part)
			if t != "" && !seenConn[t] {
				seenConn[t] = true
				connectors = append(connectors, t)
			}
		}
	}

	opts := DirectPushSkillOptions{
		DisplayName:        strings.TrimSpace(in.DisplayName),
		Slug:               strings.TrimSpace(in.Slug),
		Summary:            strings.TrimSpace(in.Summary),
		Scenario:           strings.TrimSpace(in.Scenario),
		Version:            strings.TrimSpace(in.Version),
		Visibility:         strings.TrimSpace(in.Visibility),
		DepartmentID:       strings.TrimSpace(in.DepartmentID),
		RequiredConnectors: connectors,
		TargetClients:      in.TargetClients,
		IsDefault:          in.IsDefault,
	}

	g.mu.Lock()
	res, err := g.agent.DirectPushLocalSkill(r.Context(), pathOrSlug, opts)
	var skills []DirectSkillItem
	if err == nil {
		skills, _ = g.agent.DirectListSkills(r.Context())
	}
	g.mu.Unlock()

	if err != nil {
		status := statusForDirectErr(err)
		payload := map[string]any{
			"ok":    false,
			"error": err.Error(),
		}
		var ae apiError
		if errors.As(err, &ae) {
			payload["code"] = ae.Code
			payload["error"] = ae.Message
			if findings := extractRedactedPushFindings(ae.Message); len(findings) > 0 {
				payload["findings"] = findings
				payload["details"] = map[string]any{"findings": findings}
			}
		}
		writeGUIJSON(w, status, payload)
		return
	}

	title := res.DisplayName
	if title == "" {
		title = res.Name
	}
	if title == "" {
		title = res.Slug
	}
	msg := fmt.Sprintf("技能「%s」(%s) 已通过安全扫描并发布上线", title, res.Version)
	if res.State == "submitted" {
		msg = fmt.Sprintf("技能「%s」(%s) 已通过安全扫描并提交管理员审核", title, res.Version)
	}
	writeGUIJSON(w, http.StatusOK, map[string]any{
		"ok":               true,
		"skill_id":         res.SkillID,
		"version_id":       res.VersionID,
		"skill_version_id": res.SkillVersionID,
		"slug":             res.Slug,
		"name":             res.Name,
		"display_name":     title,
		"summary":          res.Summary,
		"version":          res.Version,
		"state":            res.State,
		"is_default":       res.IsDefault,
		"has_openai_yaml":  res.HasOpenAIYAML,
		"files":            res.Files,
		"message":          msg,
		"skills":           skills,
	})
}

// extractRedactedPushFindings parses redacted "file:line [rule_id]" segments
// produced by parseDirectPushError without exposing any secret values.
func extractRedactedPushFindings(msg string) []RedactedPushFinding {
	const marker = "（命中位置："
	start := strings.Index(msg, marker)
	if start < 0 {
		return nil
	}
	rest := msg[start+len(marker):]
	if end := strings.LastIndex(rest, "）"); end >= 0 {
		rest = rest[:end]
	}
	var out []RedactedPushFinding
	for _, seg := range strings.Split(rest, ";") {
		part := strings.TrimSpace(seg)
		if part == "" {
			continue
		}
		lb := strings.LastIndex(part, " [")
		rb := strings.LastIndex(part, "]")
		if lb <= 0 || rb <= lb+2 {
			continue
		}
		ruleID := strings.TrimSpace(part[lb+2 : rb])
		loc := strings.TrimSpace(part[:lb])
		colon := strings.LastIndex(loc, ":")
		if colon <= 0 {
			continue
		}
		lineNum, err := strconv.Atoi(strings.TrimSpace(loc[colon+1:]))
		if err != nil || lineNum < 0 {
			continue
		}
		out = append(out, RedactedPushFinding{
			File:   strings.TrimSpace(loc[:colon]),
			Line:   lineNum,
			RuleID: ruleID,
		})
	}
	return out
}

// handleConnectorsStatusGet implements GET /api/connectors/status, probing local
// office CLIs (dingtalk_cli/dws, feishu_cli/lark, wecom_cli/wecom-cli) and MCP connectors.
func (g *LocalGUI) handleConnectorsStatusGet(w http.ResponseWriter, r *http.Request) {
	items := g.probeLocalConnectors(r.Context())
	readyCount := 0
	for _, it := range items {
		if it.Status == "ready" {
			readyCount++
		}
	}
	writeGUIJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"items":       items,
		"ready_count": readyCount,
		"total_count": len(items),
	})
}

// handleConnectorsStatusPost implements POST /api/connectors/status, probing or accepting
// explicit connector readiness updates and syncing bound items to PUT /api/v1/client/connector-status.
func (g *LocalGUI) handleConnectorsStatusPost(w http.ResponseWriter, r *http.Request) {
	type statusOverride struct {
		ConnectorID string `json:"connector_id"`
		Slug        string `json:"slug"`
		Status      string `json:"status"`
		Detail      string `json:"detail"`
	}
	var in struct {
		Items  []statusOverride `json:"items"`
		Verify bool             `json:"verify"`
	}
	if r.Body != nil {
		raw, err := io.ReadAll(io.LimitReader(r.Body, 128<<10))
		if err != nil {
			writeGUIError(w, http.StatusBadRequest, "读取请求失败")
			return
		}
		if len(strings.TrimSpace(string(raw))) > 0 {
			if err := json.Unmarshal(raw, &in); err != nil {
				writeGUIError(w, http.StatusBadRequest, "请求格式无效")
				return
			}
		}
	}

	for _, ov := range in.Items {
		st := strings.ToLower(strings.TrimSpace(ov.Status))
		switch st {
		case "unknown", "not_installed", "needs_auth", "ready", "error":
		default:
			writeGUIError(w, http.StatusBadRequest, "连接器状态仅支持 unknown、not_installed、needs_auth、ready 或 error")
			return
		}
	}

	items := g.probeLocalConnectors(r.Context())

	if in.Verify {
		for i := range items {
			it := &items[i]
			if !it.Installed || it.Status != "unknown" || officeDefaults[it.Preset].Command == "" {
				continue
			}
			it.officeStatus = checkDetectedOfficeStatus(r.Context(), it.Preset, it.Command, it.BinaryPath, g.agent.office.read)
			it.Status, it.Detail = it.officeStatus.display()
		}
	}
	// Apply explicit overrides if provided.
	if len(in.Items) > 0 {
		byKey := map[string]int{}
		for i, it := range items {
			if it.ConnectorID != "" {
				byKey[it.ConnectorID] = i
			}
			if it.Slug != "" {
				byKey[strings.ToLower(it.Slug)] = i
			}
		}
		for _, ov := range in.Items {
			st := strings.ToLower(strings.TrimSpace(ov.Status))
			idx, ok := byKey[strings.TrimSpace(ov.ConnectorID)]
			if !ok && ov.Slug != "" {
				idx, ok = byKey[strings.ToLower(strings.TrimSpace(ov.Slug))]
			}
			if ok {
				items[idx].Status = st
				if strings.TrimSpace(ov.Detail) != "" {
					items[idx].Detail = strings.TrimSpace(ov.Detail)
				}
				items[idx].ServerBound = true
			} else {
				slug := strings.TrimSpace(ov.Slug)
				if slug == "" {
					slug = strings.TrimSpace(ov.ConnectorID)
				}
				items = append(items, LocalConnectorStatus{
					ConnectorID: strings.TrimSpace(ov.ConnectorID),
					Slug:        slug,
					Name:        slug,
					Kind:        "mcp",
					Status:      st,
					Detail:      strings.TrimSpace(ov.Detail),
					ServerBound: true,
				})
			}
		}
	}

	// Sync tenant-registered connectors to server PUT /api/v1/client/connector-status.
	synced := false
	syncedCount := 0
	syncError := ""
	if session, err := g.agent.LoadDirectSession(); err == nil {
		if apiKey, kErr := g.agent.DirectAPIKey(); kErr == nil {
			var batch []map[string]any
			for _, it := range items {
				if !it.ServerBound {
					continue
				}
				entry := map[string]any{
					"status": it.Status,
					"detail": it.Detail,
				}
				if it.ConnectorID != "" {
					entry["connector_id"] = it.ConnectorID
				}
				if it.Slug != "" {
					entry["slug"] = it.Slug
				}
				batch = append(batch, entry)
			}
			if len(batch) > 0 {
				var srvResp struct {
					Items []struct {
						ConnectorID string `json:"connector_id"`
						Slug        string `json:"slug"`
						Status      string `json:"status"`
						Detail      string `json:"detail"`
						UpdatedAt   string `json:"updated_at"`
					} `json:"items"`
				}
				syncCtx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
				_, callErr := g.agent.directJSONCall(
					syncCtx,
					session.PortalURL,
					session.AllowHTTP,
					http.MethodPut,
					"/api/v1/client/connector-status",
					apiKey,
					map[string]any{"items": batch},
					&srvResp,
				)
				cancel()
				if callErr != nil {
					syncError = callErr.Error()
				} else {
					synced = true
					syncedCount = len(batch)
					updBySlug := map[string]string{}
					for _, sItem := range srvResp.Items {
						updBySlug[strings.ToLower(sItem.Slug)] = sItem.UpdatedAt
					}
					for i := range items {
						if items[i].ServerBound {
							items[i].ServerSynced = true
							if u := updBySlug[strings.ToLower(items[i].Slug)]; u != "" {
								items[i].UpdatedAt = u
							}
						}
					}
				}
			}
		}
	}

	readyCount := 0
	for _, it := range items {
		if it.Status == "ready" {
			readyCount++
		}
	}
	msg := fmt.Sprintf("已完成办公工具检测（%d/%d 就绪）", readyCount, len(items))
	if synced {
		msg += fmt.Sprintf("，已同步 %d 项状态至工作台", syncedCount)
	}
	writeGUIJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"synced":       synced,
		"synced_count": syncedCount,
		"sync_error":   syncError,
		"message":      msg,
		"items":        items,
		"ready_count":  readyCount,
		"total_count":  len(items),
	})
}

func (g *LocalGUI) probeLocalConnectors(ctx context.Context) []LocalConnectorStatus {
	return g.inspectConnectors(ctx, true)
}
func (g *LocalGUI) inspectConnectors(ctx context.Context, queryServer bool) []LocalConnectorStatus {
	home, _ := g.agent.userHomeDir()
	savedEnv := g.agent.LoadConnectorEnv()

	var items []LocalConnectorStatus
	bySlug, byPreset := map[string]int{}, map[string]int{}
	add := func(c LocalConnectorStatus) {
		preset := officePreset(c.Preset, c.Command)
		if preset != "" {
			c.Preset = preset
			c.Kind = "cli_tool"
		}
		key := strings.ToLower(strings.TrimSpace(c.Slug))
		idx, found := bySlug[key]
		if !found && preset != "" {
			idx, found = byPreset[preset]
		}
		if !found {
			idx = len(items)
			items = append(items, c)
		} else {
			old := &items[idx]
			old.ConnectorID = cmp.Or(c.ConnectorID, old.ConnectorID)
			old.Slug = cmp.Or(c.Slug, old.Slug)
			old.Name = cmp.Or(c.Name, old.Name)
			old.Kind = cmp.Or(c.Kind, old.Kind)
			old.Preset = cmp.Or(c.Preset, old.Preset)
			old.AuthMode = cmp.Or(c.AuthMode, old.AuthMode)
			old.Transport = cmp.Or(c.Transport, old.Transport)
			old.Command = cmp.Or(c.Command, old.Command)
			old.EndpointURL = cmp.Or(c.EndpointURL, old.EndpointURL)
			old.InstallHint = cmp.Or(c.InstallHint, old.InstallHint)
			old.AuthCommand = cmp.Or(c.AuthCommand, old.AuthCommand)
			old.DocsURL = cmp.Or(c.DocsURL, old.DocsURL)
			old.Proxied = c.Proxied || old.Proxied
			if len(c.EnvKeys) > 0 {
				old.EnvKeys = c.EnvKeys
			}
			old.Status, old.Detail, old.UpdatedAt = c.Status, c.Detail, c.UpdatedAt
		}
		if key != "" {
			bySlug[key] = idx
		}
		if preset != "" {
			byPreset[preset] = idx
		}
	}

	if session, err := g.agent.LoadDirectSession(); err == nil {
		localStatus := func(c DirectMCPConnector) LocalConnectorStatus {
			return LocalConnectorStatus{
				ConnectorID: c.ID, Slug: c.EffectiveSlug(), Name: c.Name, Kind: c.Kind,
				Preset: c.Preset, AuthMode: c.AuthMode, Transport: c.Transport, Command: c.Command,
				EndpointURL: c.EffectiveEndpoint(), EnvKeys: c.EnvKeys, ServerBound: true,
				InstallHint: c.InstallHint, AuthCommand: c.AuthCommand, DocsURL: c.DocsURL, Proxied: c.Proxied,
			}
		}
		for _, c := range session.EnabledCLITools() {
			c.Kind = "cli_tool"
			add(localStatus(c))
		}
		for _, c := range session.MCPConnectors {
			if c.IsEnabled() && !c.IsCLITool() {
				add(localStatus(c))
			}
		}
		if apiKey, err := g.agent.DirectAPIKey(); queryServer && err == nil {
			var resp struct {
				Items []struct {
					DirectMCPConnector
					ConnectorID string `json:"connector_id"`
					Status      string `json:"status"`
					Detail      string `json:"detail"`
					UpdatedAt   string `json:"updated_at"`
				} `json:"items"`
			}
			pCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
			_, err := g.agent.directJSONCall(pCtx, session.PortalURL, session.AllowHTTP, http.MethodGet, "/api/v1/client/connector-status", apiKey, nil, &resp)
			cancel()
			if err == nil {
				for _, row := range resp.Items {
					if !row.IsEnabled() {
						continue
					}
					item := localStatus(row.DirectMCPConnector)
					item.ConnectorID = cmp.Or(row.ConnectorID, item.ConnectorID)
					item.Status, item.Detail, item.UpdatedAt = row.Status, row.Detail, row.UpdatedAt
					add(item)
				}
			}
		}
	}
	for _, id := range []string{"dingtalk_cli", "feishu_cli", "wecom_cli"} {
		if _, found := byPreset[id]; !found {
			add(LocalConnectorStatus{Preset: id})
		}
	}

	for i := range items {
		it := &items[i]
		applyOfficeDefaults(it)
		if it.Kind == "" {
			it.Kind = "mcp"
		}
		if it.Preset != "" && isOfficeCLIPresetOrCmd(*it) {
			it.officeStatus = uncheckedOffice("not_installed")
		}
		isCLI := strings.EqualFold(it.Kind, "cli_tool") || strings.EqualFold(it.Transport, "stdio")
		if isCLI {
			cmds := candidateCommandsForConnector(*it)
			binPath := findLocalCommand(home, cmds...)
			if binPath == "" {
				it.Installed = false
				it.BinaryPath = ""
				it.Status = "not_installed"
				if len(cmds) > 0 {
					it.Detail = fmt.Sprintf("本机未检测到命令 %s", cmds[0])
				} else {
					it.Detail = "本机未检测到对应 CLI 工具"
				}
				continue
			}
			it.Installed = true
			it.BinaryPath = binPath

			if len(it.EnvKeys) > 0 {
				missing := missingConnectorEnvKeys(it.Slug, it.EnvKeys, savedEnv)
				if len(missing) > 0 {
					it.Status, it.Detail = "needs_auth", "待填写环境变量："+strings.Join(missing, ", ")
					it.officeStatus = uncheckedOffice("missing_credentials")
					continue
				}
			}
			if isOfficeCLIPresetOrCmd(*it) {
				it.officeStatus = uncheckedOffice("unverified")
				it.Status, it.Detail = it.officeStatus.display()
			} else {
				it.Status, it.Detail = "unknown", "已安装，尚未验证自定义工具"
			}
			continue
		}

		// Remote HTTP/SSE MCP connector
		it.Installed = true
		if len(it.EnvKeys) > 0 && strings.EqualFold(it.AuthMode, "per_user") {
			missing := missingConnectorEnvKeys(it.Slug, it.EnvKeys, savedEnv)
			if len(missing) > 0 {
				it.Status = "needs_auth"
				it.Detail = fmt.Sprintf("待填写个人凭据：%s", strings.Join(missing, ", "))
				continue
			}
		}
		if strings.TrimSpace(it.EndpointURL) != "" {
			it.Status = "unknown"
			it.Detail = "企业 MCP 服务入口已配置，连通性与权限未验证"
		} else {
			it.Status = "unknown"
			it.Detail = "尚未配置 MCP 端点地址"
		}
	}

	return items
}

func candidateCommandsForConnector(c LocalConnectorStatus) []string {
	var out []string
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" {
			return
		}
		for _, ex := range out {
			if ex == v {
				return
			}
		}
		out = append(out, v)
	}
	add(c.Command)
	switch strings.ToLower(strings.TrimSpace(c.Preset)) {
	case "dingtalk_cli":
		add("dws")
	case "feishu_cli":
		add("lark-cli")
		add("lark")
		add("feishu-cli")
		add("feishu")
	case "wecom_cli":
		add("wecom-cli")
	}
	return out
}

func findLocalCommand(home string, cmds ...string) string {
	for _, cmd := range cmds {
		if cmd == "" {
			continue
		}
		if p, err := exec.LookPath(cmd); err == nil && p != "" {
			return p
		}
		if home != "" {
			candidate := filepath.Join(home, ".local", "bin", cmd)
			if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(candidate), ".exe") {
				if info, err := os.Stat(candidate + ".exe"); err == nil && !info.IsDir() {
					return candidate + ".exe"
				}
			}
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				return candidate
			}
		}
	}
	return ""
}

func missingConnectorEnvKeys(slug string, keys []string, savedEnv map[string]map[string]string) []string {
	var missing []string
	perConn := savedEnv[slug]
	for _, k := range keys {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		if strings.TrimSpace(perConn[k]) != "" || strings.TrimSpace(os.Getenv(k)) != "" {
			continue
		}
		missing = append(missing, k)
	}
	return missing
}

func (g *LocalGUI) handleClientsInspect(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	overview, err := g.agent.InspectMultiClient(r.Context())
	g.mu.Unlock()
	if err != nil {
		writeGUIError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeGUIJSON(w, http.StatusOK, overview)
}

func (g *LocalGUI) handleConnectorEnv(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ConnectorEnv map[string]map[string]string `json:"connector_env"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 128<<10)).Decode(&in); err != nil {
		writeGUIError(w, http.StatusBadRequest, "请求格式无效")
		return
	}
	g.mu.Lock()
	saved := g.agent.LoadConnectorEnv()
	for slug, entries := range in.ConnectorEnv {
		for k, v := range entries {
			if prev := saved[slug][k]; prev != "" && v == maskSecretValue(prev) {
				entries[k] = prev
			}
		}
	}
	err := g.agent.SaveConnectorEnv(in.ConnectorEnv)
	g.mu.Unlock()
	if err != nil {
		writeGUIError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeGUIJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"message": "已保存本地 MCP 个人环境变量，重新同步客户端即可生效",
	})
}

func (g *LocalGUI) handleQuit(w http.ResponseWriter, _ *http.Request) {
	writeGUIJSON(w, http.StatusOK, map[string]any{"ok": true})
	if g.quit != nil {
		go func() {
			time.Sleep(150 * time.Millisecond)
			g.quit()
		}()
	}
}

func statusForDirectErr(err error) int {
	if errors.Is(err, errDirectNotLoggedIn) {
		return http.StatusUnauthorized
	}
	var ae apiError
	if errors.As(err, &ae) {
		if ae.Status >= 500 && ae.Status < 600 {
			return ae.Status
		}
		switch ae.Status {
		case http.StatusUnauthorized,
			http.StatusForbidden,
			http.StatusNotFound,
			http.StatusConflict,
			http.StatusUnprocessableEntity,
			http.StatusTooManyRequests:
			return ae.Status
		}
	}
	return http.StatusBadRequest
}
