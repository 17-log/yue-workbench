package agent

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/17-log/yue-workbench/protocol"
)

const (
	defaultBridgePort = "18789"
	bridgePortEnvVar  = "YUE_AGENT_BRIDGE_PORT"
)

// BridgeStatus describes the companion Web<->Desktop 1-click install bridge state.
type BridgeStatus struct {
	Enabled   bool   `json:"enabled"`
	Listening bool   `json:"listening"`
	Addr      string `json:"addr,omitempty"`
	URL       string `json:"url,omitempty"`
}

// BridgeSkillTarget is a sanitized target descriptor exposed by GET /bridge/ping
// (omitting OS-specific absolute home paths).
type BridgeSkillTarget struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	DisplayPath string `json:"display_path"`
	DefaultOn   bool   `json:"default_on"`
}

// LocalBridge serves the optional localhost-only companion bridge on 127.0.0.1:18789
// so the Web Portal can detect the running Desktop Helper and trigger 1-click skill
// installs directly into ~/.codex/skills (and other client roots) without ever
// exposing the user's API key or GUI session token.
type LocalBridge struct {
	agent     *Agent
	mu        *sync.Mutex
	stateMu   sync.RWMutex
	enabled   bool
	listening bool
	addr      string
	nonce     string
}

// NewLocalBridge creates a companion bridge bound to the given Agent.
func NewLocalBridge(a *Agent, mu *sync.Mutex) *LocalBridge {
	if mu == nil {
		mu = &sync.Mutex{}
	}
	return &LocalBridge{
		agent: a,
		mu:    mu,
	}
}

// Status returns a snapshot of the companion bridge's runtime state.
func (b *LocalBridge) Status() BridgeStatus {
	if b == nil {
		return BridgeStatus{}
	}
	b.stateMu.RLock()
	defer b.stateMu.RUnlock()
	st := BridgeStatus{
		Enabled:   b.enabled,
		Listening: b.listening,
		Addr:      b.addr,
	}
	if b.addr != "" {
		st.URL = "http://" + b.addr
	}
	return st
}

// resolveBridgeListenAddr reads YUE_AGENT_BRIDGE_PORT and returns a strictly
// loopback-only 127.0.0.1:<port> address, or enabled=false when disabled ("0").
func resolveBridgeListenAddr() (string, bool) {
	raw := strings.TrimSpace(os.Getenv(bridgePortEnvVar))
	if raw == "" {
		return "127.0.0.1:" + defaultBridgePort, true
	}
	lower := strings.ToLower(raw)
	if lower == "0" || lower == "off" || lower == "false" || lower == "disabled" || lower == "none" {
		return "", false
	}
	if strings.HasPrefix(lower, "127.0.0.1:") {
		raw = strings.TrimSpace(raw[len("127.0.0.1:"):])
	}
	port, err := strconv.Atoi(raw)
	if err != nil || port <= 0 || port > 65535 {
		return "", false
	}
	return fmt.Sprintf("127.0.0.1:%d", port), true
}

// Start launches the optional localhost-only companion bridge listener.
// If disabled via YUE_AGENT_BRIDGE_PORT=0 or if the port is already occupied,
// Start silently skips without returning an error so parallel instances/tests never fail.
func (b *LocalBridge) Start(ctx context.Context) (string, bool) {
	addr, enabled := resolveBridgeListenAddr()
	if !enabled {
		b.stateMu.Lock()
		b.enabled = false
		b.listening = false
		b.addr = ""
		b.stateMu.Unlock()
		return "", false
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		b.stateMu.Lock()
		b.enabled = true
		b.listening = false
		b.addr = addr
		b.stateMu.Unlock()
		return "", false
	}

	b.agent.StartSkillAutoSync(ctx)
	boundAddr := ln.Addr().String()
	b.stateMu.Lock()
	b.enabled = true
	b.listening = true
	b.addr = boundAddr
	b.stateMu.Unlock()

	srv := &http.Server{
		Handler:           b.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
	}

	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(c)
		b.stateMu.Lock()
		b.listening = false
		b.stateMu.Unlock()
	}()

	go func() {
		_ = srv.Serve(ln)
	}()

	return boundAddr, true
}

// Handler scopes install operations to the bound portal, even during pairing.
func (b *LocalBridge) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("OPTIONS /bridge/pair", b.handleBridgePreflight)
	mux.HandleFunc("POST /bridge/pair", b.handlePair)
	mux.HandleFunc("OPTIONS /bridge/install-nonce", b.handleBridgePreflight)
	mux.HandleFunc("GET /bridge/install-nonce", func(w http.ResponseWriter, r *http.Request) {
		if !b.agent.HasDirectSession() {
			bridgeError(w, 401, "DIRECT_NOT_LOGGED_IN")
			return
		}
		writeGUIJSON(w, 200, map[string]string{"bridge_nonce": b.bridgeNonce()})
	})
	mux.HandleFunc("OPTIONS /bridge/ping", b.handleBridgePreflight)
	mux.HandleFunc("GET /bridge/ping", b.handleBridgePing)
	mux.HandleFunc("OPTIONS /bridge/install-skill", b.handleBridgePreflight)
	mux.HandleFunc("POST /bridge/install-skill", b.handleBridgeInstallSkill)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.setBridgeCommonHeaders(w)
		if !b.isAllowedBridgeHost(r.Host) {
			writeGUIJSON(w, http.StatusForbidden, map[string]any{"ok": false, "code": "BRIDGE_HOST_FORBIDDEN"})
			return
		}
		// Keep the origin check and install in the same GUI session.
		b.mu.Lock()
		defer b.mu.Unlock()
		origin := strings.TrimSpace(r.Header.Get("Origin"))
		var allowed bool
		switch r.URL.Path {
		case "/bridge/pair":
			allowed = origin != "" && origin == b.agent.pairing.origin()
		case "/bridge/ping":
			allowed = b.isAllowedOrigin(origin)
		default:
			allowed = b.boundOrigin(origin)
		}
		if len(r.Header.Values("Origin")) != 1 || !allowed {
			writeGUIJSON(w, http.StatusForbidden, map[string]any{"ok": false, "code": "BRIDGE_ORIGIN_FORBIDDEN"})
			return
		}
		b.setBridgeCORSHeaders(w, origin)
		mux.ServeHTTP(w, r)
	})
}

func (b *LocalBridge) bridgeNonce() string {
	b.stateMu.Lock()
	defer b.stateMu.Unlock()
	if b.nonce == "" {
		b.nonce = protocol.Token()
	}
	return b.nonce
}

func isAllowedBridgeHost(rawHost string) bool {
	host, port, err := net.SplitHostPort(rawHost)
	if err != nil || (host != "127.0.0.1" && !strings.EqualFold(host, "localhost")) ||
		rawHost != host+":"+port {
		return false
	}
	n, err := strconv.ParseUint(port, 10, 16)
	return err == nil && n > 0
}

func (b *LocalBridge) isAllowedBridgeHost(rawHost string) bool {
	if !isAllowedBridgeHost(rawHost) {
		return false
	}
	addr := b.Status().Addr
	if addr == "" {
		return true
	}
	_, port, _ := net.SplitHostPort(rawHost)
	_, bound, err := net.SplitHostPort(addr)
	return err == nil && port == bound
}

func (b *LocalBridge) setBridgeCommonHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Vary", "Origin")
}

func (b *LocalBridge) setBridgeCORSHeaders(w http.ResponseWriter, origin string) {
	w.Header().Set("Access-Control-Allow-Origin", origin)
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-YUE-Bridge-Nonce")
}

func (b *LocalBridge) handleBridgePreflight(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}

func (b *LocalBridge) handleBridgePing(w http.ResponseWriter, r *http.Request) {
	loggedIn := false
	serverURL := ""
	tenantName := ""
	userName := ""
	if s, err := b.agent.LoadDirectSession(); err == nil {
		serverURL = strings.TrimSpace(s.PortalURL)
		tenantName = strings.TrimSpace(s.Tenant.Name)
		userName = strings.TrimSpace(s.User.DisplayName)
		if userName == "" {
			userName = strings.TrimSpace(s.User.Username)
		}
		if _, kErr := b.agent.DirectAPIKey(); kErr == nil {
			loggedIn = true
		}
	}
	if serverURL == "" {
		if _, disc := b.agent.DiscoverOnboarding(); disc != nil {
			serverURL = strings.TrimSpace(disc.PortalURL)
		}
	}

	rawTargets, _ := b.agent.DirectSkillTargets()
	targets := make([]BridgeSkillTarget, 0, len(rawTargets))
	for _, t := range rawTargets {
		displayPath := t.DisplayPath
		if t.ID == "codex" && displayPath != "~/.codex/skills" {
			displayPath = ""
		}
		targets = append(targets, BridgeSkillTarget{
			ID:          t.ID,
			Title:       t.Title,
			DisplayPath: displayPath,
			DefaultOn:   t.DefaultOn,
		})
	}

	label := b.pingLabel()
	if u, err := url.Parse(serverURL); err == nil && u.Host != "" && label(u.Host) != "" && (u.Scheme == "https" || u.Scheme == "http") {
		serverURL = normalizeOriginURL(u)
	} else {
		serverURL = ""
	}
	installed := b.agent.DirectListLocalInstalledSkills()
	for i, v := range installed {
		installed[i].Slug = label(v.Slug)
		installed[i].Name = label(v.Name)
		installed[i].Version = label(v.Version)
	}
	connectors := []map[string]string{}
	for _, c := range (&LocalGUI{agent: b.agent}).inspectConnectors(r.Context(), false) {
		status := c.Status
		if status != "ready" && status != "not_installed" {
			status = "needs_login"
		}
		connectors = append(connectors, map[string]string{"name": label(c.Name), "slug": label(c.Slug), "status": status})
	}
	payload := map[string]any{
		"ok":               true,
		"view_mode":        b.agent.prefs().ViewMode,
		"pair_pending":     b.agent.pairing.origin() != "",
		"local_connectors": connectors,
		"installed_skills": installed,
		"version":          protocol.ProductVersion,
		"logged_in":        loggedIn,
		"server_url":       serverURL,
		"tenant_name":      label(tenantName),
		"user_name":        label(userName),
		"targets":          targets,
	}
	b.agent.addSyncState(payload, label)
	writeGUIJSON(w, 200, payload)
}

func (b *LocalBridge) handleBridgeInstallSkill(w http.ResponseWriter, r *http.Request) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" || len(r.Header.Values("Content-Type")) != 1 {
		writeGUIJSON(w, http.StatusUnsupportedMediaType, map[string]any{"ok": false, "code": "BRIDGE_CONTENT_TYPE_INVALID"})
		return
	}
	const header = "X-YUE-Bridge-Nonce"
	if len(r.Header.Values(header)) != 1 || subtle.ConstantTimeCompare([]byte(r.Header.Get(header)), []byte(b.bridgeNonce())) != 1 {
		writeGUIJSON(w, http.StatusForbidden, map[string]any{"ok": false, "code": "BRIDGE_NONCE_INVALID"})
		return
	}
	var in struct {
		VersionID string   `json:"version_id"`
		SkillID   string   `json:"skill_id"`
		Slug      string   `json:"slug"`
		Targets   []string `json:"targets"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&in); err != nil {
		writeGUIJSON(w, http.StatusBadRequest, map[string]any{
			"ok":    false,
			"code":  "INVALID_REQUEST",
			"error": "请求格式无效",
		})
		return
	}
	query := strings.TrimSpace(in.VersionID)
	if query == "" {
		query = strings.TrimSpace(in.SkillID)
	}
	if query == "" {
		query = strings.TrimSpace(in.Slug)
	}
	if query == "" {
		writeGUIJSON(w, http.StatusBadRequest, map[string]any{
			"ok":    false,
			"code":  "SKILL_ID_REQUIRED",
			"error": "请提供 version_id 或 slug",
		})
		return
	}

	res, err := b.agent.DirectInstallSkill(r.Context(), query, in.Targets)
	if err != nil {
		code := "BRIDGE_INSTALL_FAILED"
		msg := "技能安装失败，请在本地助手中查看详情"
		if errors.Is(err, errDirectNotLoggedIn) {
			code = "DIRECT_NOT_LOGGED_IN"
			msg = "YUE 本地助手尚未登录，请先在本地助手完成登录"
		} else if errors.Is(err, errSkillSignature) {
			code = "SKILL_SIGNATURE_INVALID"
			msg = "技能包签名验证失败，已拦截安装"
		}
		writeGUIJSON(w, statusForDirectErr(err), map[string]any{
			"ok":    false,
			"code":  code,
			"error": msg,
		})
		return
	}

	if len(res.Conflicts) > 0 && len(res.Targets) == 0 {
		writeGUIJSON(w, 409, map[string]any{"ok": false, "code": "SKILL_LOCAL_CONFLICT", "error": "已保留本地修改，请在本地助手中处理技能冲突。"})
		return
	}
	displayName := strings.TrimSpace(res.Name)
	hasOpenAIYAML := false
	if i := slices.Index(res.Targets, "codex"); i >= 0 && i < len(res.Paths) {
		yamlPath := filepath.Join(res.Paths[i], filepath.FromSlash(skillpack.OpenAIYAMLPath))
		if rawYAML, yErr := os.ReadFile(yamlPath); yErr == nil {
			hasOpenAIYAML = true
			if doc, pErr := skillpack.ParseOpenAIYAML(rawYAML); pErr == nil && strings.TrimSpace(doc.Interface.DisplayName) != "" {
				displayName = strings.TrimSpace(doc.Interface.DisplayName)
			}
		}
	}
	if displayName == "" {
		displayName = res.Slug
	}
	promptHint := fmt.Sprintf("用「%s」这个技能帮我完成今天的任务", displayName)

	writeGUIJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"skill_id":        res.SkillID,
		"version_id":      res.SkillID,
		"slug":            res.Slug,
		"name":            res.Name,
		"display_name":    displayName,
		"version":         res.Version,
		"targets":         res.Targets,
		"installed_paths": res.Paths,
		"files_count":     res.FilesCount,
		"has_openai_yaml": hasOpenAIYAML,
		"prompt_hint":     promptHint,
	})
}

func (b *LocalBridge) isAllowedOrigin(rawOrigin string) bool {
	return rawOrigin != "" && (rawOrigin == b.agent.pairing.origin() || b.boundOrigin(rawOrigin))
}

func (b *LocalBridge) boundOrigin(rawOrigin string) bool {
	u, err := parseStrictOrigin(rawOrigin)
	if err != nil {
		return false
	}
	targetNorm := normalizeOriginURL(u)
	for _, allowed := range b.allowedServerOrigins() {
		if targetNorm == allowed {
			return true
		}
	}
	return false
}

func (b *LocalBridge) allowedServerOrigins() []string {
	if s, err := b.agent.LoadDirectSession(); err == nil && strings.TrimSpace(s.PortalURL) != "" {
		u, err := url.Parse(strings.TrimSpace(s.PortalURL))
		if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return nil
		}
		return []string{normalizeOriginURL(u)}
	}
	rawURLs := []string{b.agent.State.Portal}
	if profile := b.agent.State.ImportedProfile; profile != nil {
		rawURLs = append(rawURLs, profile.PortalURL)
	}
	if _, profile := b.agent.DiscoverOnboarding(); profile != nil {
		rawURLs = append(rawURLs, profile.PortalURL)
	}
	var out []string
	seen := map[string]bool{}
	for _, raw := range rawURLs {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") {
			continue
		}
		norm := normalizeOriginURL(u)
		if norm != "" && !seen[norm] {
			seen[norm] = true
			out = append(out, norm)
		}
	}
	return out
}

func parseStrictOrigin(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "null") {
		return nil, errors.New("empty origin")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, err
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, errors.New("unsupported scheme")
	}
	if u.Host == "" || u.User != nil || u.Path != "" || u.ForceQuery || u.RawQuery != "" || strings.Contains(trimmed, "#") || strings.HasSuffix(u.Host, ":") {
		return nil, errors.New("not a bare origin")
	}
	if u.Hostname() == "" {
		return nil, errors.New("empty host")
	}
	return u, nil
}

func normalizeOriginURL(u *url.URL) string {
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	if port != "" {
		return scheme + "://" + net.JoinHostPort(host, port)
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return fmt.Sprintf("%s://%s", scheme, host)
}

// A portal-supplied label or a local metadata field can itself contain a
// credential or a path. Only include plain labels in the bridge projection.
func (b *LocalBridge) pingLabel() func(string) string {
	key, _ := b.agent.DirectAPIKey()
	b.stateMu.RLock()
	nonce := b.nonce
	b.stateMu.RUnlock()
	pair := &b.agent.pairing
	pair.mu.Lock()
	code := ""
	if p := pair.current(); p != nil {
		code = p.code
	}
	pair.mu.Unlock()
	return func(s string) string {
		if strings.ContainsAny(s, "/\\") || strings.Contains(s, "yue_sk_") {
			return ""
		}
		for _, secret := range []string{key, nonce, code} {
			if secret != "" && strings.Contains(s, secret) {
				return ""
			}
		}
		return s
	}
}
