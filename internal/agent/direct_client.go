package agent

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

const (
	directSessionFilename  = "direct_session.json"
	directSessionSchema    = 1
	directAPIKeyKind       = "direct_api_key"
	directSkillMetaFile    = ".yue-skill-meta.json"
	maxDirectArchiveBytes  = 50 << 20
	maxDirectUnpackedBytes = 200 << 20
	maxDirectSkillFiles    = 2000
)

var (
	errDirectNotLoggedIn = errors.New("DIRECT_NOT_LOGGED_IN: 尚未登录企业工作台，请先登录或使用 API Key 直连")
	slugSanitizeRe       = regexp.MustCompile(`[^a-z0-9-]+`)
)

// DirectUser describes the signed-in employee returned by /api/v1/client/login and /bootstrap.
type DirectUser struct {
	ID             string `json:"id"`
	Username       string `json:"username"`
	Email          string `json:"email"`
	DisplayName    string `json:"display_name"`
	Role           string `json:"role"`
	DepartmentName string `json:"department_name"`
}

// DirectTenant identifies the enterprise tenant.
type DirectTenant struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// DirectKeyInfo describes the personal API key bound to this local assistant.
type DirectKeyInfo struct {
	ScopeMode     string   `json:"scope_mode,omitempty"`
	Scopes        []string `json:"scopes,omitempty"`
	CreatedAt     string   `json:"created_at,omitempty"`
	ExpiresAt     string   `json:"expires_at,omitempty"`
	ID            string   `json:"id"`
	Name          string   `json:"name,omitempty"`
	Prefix        string   `json:"prefix"`
	AllowedModels []string `json:"allowed_models,omitempty"`
}

// DirectQuota represents the employee's real-time balance/quota in micro-CNY (1 CNY = 1,000,000 micro_cny).
type DirectQuota struct {
	BudgetMicroCNY    int64 `json:"budget_micro_cny"`
	SpentMicroCNY     int64 `json:"spent_micro_cny"`
	ReservedMicroCNY  int64 `json:"reserved_micro_cny"`
	RemainingMicroCNY int64 `json:"remaining_micro_cny"`
	Unlimited         bool  `json:"unlimited"`
}

// DirectModel represents an authorized gateway model returned by /api/v1/client/bootstrap.
type DirectModel struct {
	ID                       string `json:"id"`
	DisplayName              string `json:"display_name,omitempty"`
	Protocol                 string `json:"protocol,omitempty"`
	Healthy                  bool   `json:"healthy"`
	ProviderType             string `json:"provider_type,omitempty"`
	SourceKind               string `json:"source_kind,omitempty"`
	SourceLabel              string `json:"source_label,omitempty"`
	InputPriceMicroCNY       int64  `json:"input_price_micro_cny,omitempty"`
	CachedInputPriceMicroCNY int64  `json:"cached_input_price_micro_cny,omitempty"`
	OutputPriceMicroCNY      int64  `json:"output_price_micro_cny,omitempty"`
}

// DirectMCPConnector represents an enterprise MCP connector returned by /api/v1/client/bootstrap.
type DirectMCPConnector struct {
	ID          string            `json:"id"`
	Slug        string            `json:"slug,omitempty"`
	Name        string            `json:"name"`
	Summary     string            `json:"summary,omitempty"`
	Kind        string            `json:"kind,omitempty"`
	Preset      string            `json:"preset,omitempty"`
	AuthMode    string            `json:"auth_mode,omitempty"`
	InstallHint string            `json:"install_hint,omitempty"`
	AuthCommand string            `json:"auth_command,omitempty"`
	DocsURL     string            `json:"docs_url,omitempty"`
	Proxied     bool              `json:"proxied,omitempty"`
	Transport   string            `json:"transport"`
	Endpoint    string            `json:"endpoint,omitempty"`
	EndpointURL string            `json:"endpoint_url,omitempty"`
	Command     string            `json:"command,omitempty"`
	Args        []string          `json:"args,omitempty"`
	EnvKeys     []string          `json:"env_keys,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	Enabled     *bool             `json:"enabled,omitempty"`
}

func (c DirectMCPConnector) IsCLITool() bool {
	return isCLIToolConnector(c.Kind, c.Preset, c.Transport, c.Command)
}

// IsEnabled reports whether the MCP connector is enabled (defaults to true when omitted).
func (c DirectMCPConnector) IsEnabled() bool {
	return c.Enabled == nil || *c.Enabled
}

// EffectiveSlug returns a clean identifier for client config tables.
func (c DirectMCPConnector) EffectiveSlug() string {
	if s := strings.TrimSpace(c.Slug); s != "" {
		return s
	}
	if s := sanitizeDirectSlug(c.Name); s != "" {
		return s
	}
	if s := sanitizeDirectSlug(c.ID); s != "" {
		return s
	}
	return ""
}

// EffectiveEndpoint returns the HTTP/SSE endpoint URL supporting both "endpoint" and "endpoint_url".
func (c DirectMCPConnector) EffectiveEndpoint() string {
	if u := strings.TrimSpace(c.EndpointURL); u != "" {
		return u
	}
	return strings.TrimSpace(c.Endpoint)
}

// ToDescriptor converts DirectMCPConnector into the multi-client sync ConnectorDescriptor.
func (c DirectMCPConnector) ToDescriptor() ConnectorDescriptor {
	return ConnectorDescriptor{
		ID:          c.ID,
		Slug:        c.EffectiveSlug(),
		Name:        c.Name,
		Summary:     c.Summary,
		Kind:        c.Kind,
		Preset:      c.Preset,
		AuthMode:    c.AuthMode,
		InstallHint: c.InstallHint,
		AuthCommand: c.AuthCommand,
		DocsURL:     c.DocsURL,
		Proxied:     c.Proxied,
		Transport:   c.Transport,
		EndpointURL: c.EffectiveEndpoint(),
		Command:     c.Command,
		Args:        c.Args,
		EnvKeys:     c.EnvKeys,
		Headers:     c.Headers,
	}
}

// DirectLoginResponse mirrors POST /api/v1/client/login.
type DirectLoginResponse struct {
	ScopeMode  string       `json:"scope_mode,omitempty"`
	Scopes     []string     `json:"scopes,omitempty"`
	ExpiresAt  string       `json:"expires_at,omitempty"`
	APIKey     string       `json:"api_key"`
	KeyID      string       `json:"key_id"`
	KeyPrefix  string       `json:"key_prefix"`
	User       DirectUser   `json:"user"`
	Tenant     DirectTenant `json:"tenant"`
	PortalURL  string       `json:"portal_url"`
	GatewayURL string       `json:"gateway_url"`
}

// DirectBootstrapData mirrors GET /api/v1/client/bootstrap.
type DirectBootstrapData struct {
	ServerVersion        string               `json:"server_version,omitempty"`
	MinClientVersion     string               `json:"min_client_version,omitempty"`
	LatestClientVersion  string               `json:"latest_client_version,omitempty"`
	DownloadURL          string               `json:"download_url,omitempty"`
	Tenant               DirectTenant         `json:"tenant"`
	User                 DirectUser           `json:"user"`
	Key                  DirectKeyInfo        `json:"key"`
	PortalURL            string               `json:"portal_url"`
	GatewayURL           string               `json:"gateway_url"`
	Quota                *DirectQuota         `json:"quota,omitempty"`
	DefaultModel         string               `json:"default_model"`
	Models               []DirectModel        `json:"models"`
	MCPConnectors        []DirectMCPConnector `json:"mcp_connectors"`
	CLITools             []DirectMCPConnector `json:"cli_tools,omitempty"`
	SigningPublicKeyB64  string               `json:"signing_public_key_b64,omitempty"`
	SigningPublicKeysB64 []string             `json:"signing_public_keys_b64,omitempty"`
	SigningKeyID         string               `json:"signing_key_id,omitempty"`
	SkillsCount          int                  `json:"skills_count"`
}

// DirectSession is persisted as non-secret metadata in direct_session.json.
// The raw API key is NEVER written to this file; it lives in the OS keyring
// (or Linux 0600 credentials.json fallback via storeToken/loadToken).
type DirectSession struct {
	MintedBy             string               `json:"minted_by,omitempty"`
	ScopeMode            string               `json:"scope_mode,omitempty"`
	Scopes               []string             `json:"scopes,omitempty"`
	KeyExpiresAt         string               `json:"key_expires_at,omitempty"`
	ServerVersion        string               `json:"server_version,omitempty"`
	MinClientVersion     string               `json:"min_client_version,omitempty"`
	LatestClientVersion  string               `json:"latest_client_version,omitempty"`
	DownloadURL          string               `json:"download_url,omitempty"`
	Schema               int                  `json:"schema"`
	KeyRef               string               `json:"key_ref"`
	KeyID                string               `json:"key_id,omitempty"`
	KeyPrefix            string               `json:"key_prefix,omitempty"`
	PortalURL            string               `json:"portal_url"`
	GatewayURL           string               `json:"gateway_url"`
	AllowHTTP            bool                 `json:"allow_http,omitempty"`
	SelectedModel        string               `json:"selected_model,omitempty"`
	IncludeMCP           *bool                `json:"include_mcp,omitempty"`
	User                 DirectUser           `json:"user"`
	Tenant               DirectTenant         `json:"tenant"`
	Key                  DirectKeyInfo        `json:"key,omitempty"`
	Quota                DirectQuota          `json:"quota"`
	HasQuota             bool                 `json:"has_quota,omitempty"`
	DefaultModel         string               `json:"default_model,omitempty"`
	Models               []DirectModel        `json:"models,omitempty"`
	MCPConnectors        []DirectMCPConnector `json:"mcp_connectors,omitempty"`
	CLITools             []DirectMCPConnector `json:"cli_tools,omitempty"`
	SigningPublicKeyB64  string               `json:"signing_public_key_b64,omitempty"`
	SigningPublicKeysB64 []string             `json:"signing_public_keys_b64,omitempty"`
	SigningKeyID         string               `json:"signing_key_id,omitempty"`
	SkillsCount          int                  `json:"skills_count,omitempty"`
	UpdatedAt            string               `json:"updated_at,omitempty"`
}

// IncludeMCPEnabled returns whether MCP sync is enabled (defaults to true).
func (s DirectSession) IncludeMCPEnabled() bool {
	return s.IncludeMCP == nil || *s.IncludeMCP
}

// EnabledConnectorDescriptors converts enabled MCP connectors for multi-client sync.
func (s DirectSession) EnabledConnectorDescriptors() []ConnectorDescriptor {
	out := make([]ConnectorDescriptor, 0, len(s.MCPConnectors))
	for _, c := range s.MCPConnectors {
		if !c.IsEnabled() || c.IsCLITool() {
			continue
		}
		desc := c.ToDescriptor()
		if desc.Slug == "" {
			continue
		}
		out = append(out, desc)
	}
	return out
}

// EnabledCLITools includes legacy office tools sent in mcp_connectors.
func (s DirectSession) EnabledCLITools() []DirectMCPConnector {
	var out []DirectMCPConnector
	seen := map[string]bool{}
	add := func(c DirectMCPConnector) {
		preset := cmp.Or(officePreset(c.Preset, c.Command), strings.ToLower(strings.TrimSpace(c.Preset)))
		slug := strings.ToLower(c.EffectiveSlug())
		if !c.IsEnabled() || seen[preset] || seen[slug] {
			return
		}
		if preset != "" {
			seen[preset] = true
		}
		if slug != "" {
			seen[slug] = true
		}
		out = append(out, c)
	}
	for _, c := range s.CLITools {
		add(c)
	}
	for _, c := range s.MCPConnectors {
		if c.IsCLITool() {
			add(c)
		}
	}
	return out
}

// ModelIDs returns the ordered list of authorized model IDs.
func (s DirectSession) ModelIDs() []string {
	out := make([]string, 0, len(s.Models))
	for _, m := range s.Models {
		if id := strings.TrimSpace(m.ID); id != "" {
			out = append(out, id)
		}
	}
	return out
}

// EffectiveModel resolves the active default model choice.
func (s DirectSession) EffectiveModel(override string) string {
	if m := strings.TrimSpace(override); m != "" {
		return m
	}
	if m := strings.TrimSpace(s.SelectedModel); m != "" {
		return m
	}
	if m := strings.TrimSpace(s.DefaultModel); m != "" {
		return m
	}
	for _, m := range s.Models {
		if id := strings.TrimSpace(m.ID); id != "" {
			return id
		}
	}
	return ""
}

// DirectRemoteSkill mirrors a skill item returned by GET /api/v1/client/skills.
type DirectRemoteSkill struct {
	ID                  string          `json:"id"`
	SkillID             string          `json:"skill_id,omitempty"`
	Slug                string          `json:"slug"`
	Name                string          `json:"name"`
	DisplayName         string          `json:"display_name,omitempty"`
	Summary             string          `json:"summary"`
	Version             string          `json:"version"`
	SHA256              string          `json:"sha256"`
	Files               []string        `json:"files"`
	HasScripts          bool            `json:"has_scripts"`
	HasOpenAIYAML       bool            `json:"has_openai_yaml,omitempty"`
	SkillMD             string          `json:"skill_md"`
	AuthorName          string          `json:"author_name,omitempty"`
	Scenario            string          `json:"scenario,omitempty"`
	StepsPreview        []string        `json:"steps_preview,omitempty"`
	IsDefault           bool            `json:"is_default,omitempty"`
	InstalledByMe       bool            `json:"installed_by_me,omitempty"`
	InstallCount        int             `json:"install_count,omitempty"`
	RequiredConnectors  []string        `json:"required_connectors,omitempty"`
	TargetClients       []string        `json:"target_clients,omitempty"`
	Manifest            json.RawMessage `json:"manifest,omitempty"`
	SignatureEnvelope   json.RawMessage `json:"signature_envelope,omitempty"`
	SigningKeyID        string          `json:"signing_key_id,omitempty"`
	SigningPublicKeyB64 string          `json:"signing_public_key_b64,omitempty"`
	RiskLevel           string          `json:"risk_level,omitempty"`
	Category            string          `json:"category,omitempty"`
	Tags                []string        `json:"tags,omitempty"`
	catalogKeys         []string
	Ed25519Sig          string `json:"ed25519_sig,omitempty"`
	DownloadURL         string `json:"download_url"`
	UpdatedAt           string `json:"updated_at"`
}

// LocalSkillMeta is written to <skill_dir>/.yue-skill-meta.json to identify YUE-managed skills.
type LocalSkillMeta struct {
	BuiltinMeta    bool              `json:"builtin_meta,omitempty"`
	LocalModified  bool              `json:"local_modified,omitempty"`
	UpdateConflict bool              `json:"update_conflict,omitempty"`
	StagedVersion  string            `json:"staged_version,omitempty"`
	FileHashes     map[string]string `json:"file_hashes,omitempty"`
	StagedSHA256   string            `json:"staged_sha256,omitempty"`
	IgnoredVersion string            `json:"ignored_version,omitempty"`
	StagedAt       string            `json:"staged_at,omitempty"`

	ManagedBy   string `json:"managed_by"`
	SkillID     string `json:"skill_id"`
	Slug        string `json:"slug"`
	Name        string `json:"name,omitempty"`
	Version     string `json:"version"`
	SHA256      string `json:"sha256,omitempty"`
	InstalledAt string `json:"installed_at"`
	PortalURL   string `json:"portal_url,omitempty"`
	BackupDir   string `json:"backup_dir,omitempty"`
}

// DirectSkillTargetMeta describes a local client skill root directory.
type DirectSkillTargetMeta struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	DisplayPath string `json:"display_path"`
	AbsPath     string `json:"abs_path"`
	DefaultOn   bool   `json:"default_on"`
}

// DirectSkillTargetState tracks installation state of a skill in one target directory.
type DirectSkillTargetState struct {
	ignored         bool
	stagedConflict  *DirectSkillConflict
	LocalModified   bool   `json:"local_modified,omitempty"`
	UpdateConflict  bool   `json:"update_conflict,omitempty"`
	StagedVersion   string `json:"staged_version,omitempty"`
	Target          string `json:"target"`
	Title           string `json:"title"`
	Path            string `json:"path"`
	Installed       bool   `json:"installed"`
	Version         string `json:"version,omitempty"`
	SHA256          string `json:"sha256,omitempty"`
	UpdateAvailable bool   `json:"update_available"`
	UnmanagedExists bool   `json:"unmanaged_exists,omitempty"`
}

// DirectSkillItem merges remote catalog metadata with local installation state.
type DirectSkillItem struct {
	DirectRemoteSkill
	Status           string                            `json:"status"` // "not_installed" | "installed" | "update_available" | "conflict"
	LocalVersion     string                            `json:"local_version,omitempty"`
	InstalledTargets []string                          `json:"installed_targets"`
	TargetStates     map[string]DirectSkillTargetState `json:"target_states"`
}

// DirectSkillInstallResult reports the outcome of installing/updating a single skill.
type DirectSkillInstallResult struct {
	Conflicts  []DirectSkillConflict `json:"conflicts,omitempty"`
	SkillID    string                `json:"skill_id"`
	Slug       string                `json:"slug"`
	Name       string                `json:"name"`
	Version    string                `json:"version"`
	SHA256     string                `json:"sha256"`
	Targets    []string              `json:"targets"`
	FilesCount int                   `json:"files_count"`
	Paths      []string              `json:"paths"`
}

// DirectSkillRemoveResult reports the outcome of uninstalling a managed skill.
type DirectSkillRemoveResult struct {
	Slug             string   `json:"slug"`
	RemovedTargets   []string `json:"removed_targets"`
	SkippedUnmanaged []string `json:"skipped_unmanaged,omitempty"`
	NotFoundTargets  []string `json:"not_found_targets,omitempty"`
}

// DirectSkillSyncSummary aggregates 1-click "sync all enterprise skills".
type DirectSkillSyncSummary struct {
	Failed    int                        `json:"failed"`
	Errors    []DirectSkillSyncError     `json:"errors"`
	Conflicts []DirectSkillConflict      `json:"conflicts"`
	Targets   []string                   `json:"targets"`
	Installed int                        `json:"installed"`
	Updated   int                        `json:"updated"`
	UpToDate  int                        `json:"up_to_date"`
	Pruned    int                        `json:"pruned,omitempty"`
	Results   []DirectSkillInstallResult `json:"results"`
}

// DirectLocalInstalledSkill represents a locally installed managed skill discovered offline.
type DirectLocalInstalledSkill struct {
	LocalModified  bool     `json:"local_modified"`
	UpdateConflict bool     `json:"update_conflict"`
	Slug           string   `json:"slug"`
	Name           string   `json:"name"`
	Version        string   `json:"version"`
	Targets        []string `json:"targets"`
}

// DirectGatewayProbeResult holds real timed GET /gateway/v1/models connectivity results.
type DirectGatewayProbeResult struct {
	OK          bool   `json:"ok"`
	StatusCode  int    `json:"status_code,omitempty"`
	LatencyMS   int64  `json:"latency_ms"`
	ModelsCount int    `json:"models_count"`
	GatewayURL  string `json:"gateway_url,omitempty"`
	Error       string `json:"error,omitempty"`
}

func (a *Agent) directSessionFile() string {
	return filepath.Join(a.Dir, directSessionFilename)
}

// LoadDirectSession reads direct_session.json from the local agent state directory.
func (a *Agent) LoadDirectSession() (DirectSession, error) {
	var s DirectSession
	if err := readJSON(a.directSessionFile(), &s); err != nil {
		return DirectSession{}, err
	}
	if s.Schema != directSessionSchema || strings.TrimSpace(s.PortalURL) == "" || strings.TrimSpace(s.KeyRef) == "" {
		return DirectSession{}, errors.New("DIRECT_SESSION_INVALID")
	}
	return s, nil
}

// SaveDirectSession atomically persists non-secret direct-mode metadata.
func (a *Agent) SaveDirectSession(s DirectSession) error {
	s.Schema = directSessionSchema
	return writeJSON(a.directSessionFile(), s)
}

// DirectAPIKey loads the persisted direct-mode API key from OS keyring (or Linux 0600 fallback).
func (a *Agent) DirectAPIKey() (string, error) {
	s, err := a.LoadDirectSession()
	if err != nil {
		return "", errDirectNotLoggedIn
	}
	return a.directSessionKey(s)
}

func (a *Agent) directSessionKey(s DirectSession) (string, error) {
	key, err := a.loadToken(s.KeyRef, directAPIKeyKind)
	if err != nil || strings.TrimSpace(key) == "" {
		return "", fmt.Errorf("%w: 本机密钥存储中未找到 API Key，请重新登录", errDirectNotLoggedIn)
	}
	return strings.TrimSpace(key), nil
}

// HasDirectSession reports whether a usable direct-mode session and API key exist locally.
func (a *Agent) HasDirectSession() bool {
	_, err := a.DirectAPIKey()
	return err == nil
}

// DirectLogout removes the local direct-mode API key from keyring and deletes direct_session.json.
func (a *Agent) DirectLogout() error {
	a.skillSyncMu.Lock()
	defer a.skillSyncMu.Unlock()
	s, sErr := a.LoadDirectSession()
	var revokedToken string
	if sErr == nil {
		revokedToken, _ = a.directSessionKey(s)
		if err := a.deleteToken(s.KeyRef, directAPIKeyKind); err != nil {
			return err
		}
	}
	scrubErr := a.scrubDirectLogoutCredentials(revokedToken, s.KeyPrefix)
	a.resetSkillSync(false)
	removeErr := os.Remove(a.directSessionFile())
	if errors.Is(removeErr, os.ErrNotExist) {
		removeErr = nil
	}
	return errors.Join(scrubErr, removeErr)
}

func (a *Agent) httpClient() *http.Client {
	if a.Client != nil {
		return a.Client
	}
	return makeAgentHTTPClient()
}

func (a *Agent) directPlatformQuery(ctx context.Context, endpoint string, out any) error {
	session, err := a.LoadDirectSession()
	if err != nil {
		return errDirectNotLoggedIn
	}
	key, err := a.directSessionKey(session)
	if err != nil {
		return err
	}
	osName, arch := cliPlatform()
	path := "/api/v1/client/" + endpoint + "?os=" + osName + "&arch=" + arch
	_, err = a.directJSONCall(ctx, session.PortalURL, session.AllowHTTP, http.MethodGet, path, key, nil, out)
	return err
}

func (a *Agent) directJSONCall(ctx context.Context, baseURL string, allowHTTP bool, method, relPath, apiKey string, input, output any) (int, error) {
	portal, err := allowedURLWithHTTP(baseURL, false, allowHTTP)
	if err != nil {
		return 0, err
	}
	if !strings.HasPrefix(relPath, "/") || strings.HasPrefix(relPath, "//") {
		return 0, errors.New("INVALID_API_PATH")
	}
	var body io.Reader
	if input != nil {
		encoded, mErr := json.Marshal(input)
		if mErr != nil {
			return 0, mErr
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, portal+relPath, body)
	if err != nil {
		return 0, err
	}
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-YUE-Client-Version", clientVersion())
	req.Header.Set("Accept", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := a.httpClient().Do(req)
	if err != nil {
		return 0, fmt.Errorf("无法连接企业工作台（%s）：%w", portal, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return resp.StatusCode, parseDirectHTTPError(resp.StatusCode, raw)
	}
	if output == nil || resp.StatusCode == http.StatusNoContent {
		return resp.StatusCode, nil
	}
	decoder := json.NewDecoder(io.LimitReader(resp.Body, 32<<20))
	if _, ok := output.(*map[string]any); ok {
		decoder.UseNumber()
	}
	if err := decoder.Decode(output); err != nil {
		return resp.StatusCode, fmt.Errorf("工作台响应解析失败: %w", err)
	}
	return resp.StatusCode, nil
}

type directAPIError struct {
	apiError
	Details map[string]any
}

func (e directAPIError) Unwrap() error { return e.apiError }

func parseDirectHTTPError(status int, raw []byte) error {
	var errBody struct {
		Details map[string]any `json:"details"`
		Code    string         `json:"code"`
		Message string         `json:"message"`
		Error   string         `json:"error"`
	}
	_ = json.Unmarshal(raw, &errBody)
	msg := strings.TrimSpace(errBody.Message)
	if msg == "" {
		msg = strings.TrimSpace(errBody.Error)
	}
	code := strings.TrimSpace(errBody.Code)
	if msg == "" {
		switch status {
		case http.StatusUnauthorized:
			msg = "认证失败：账号密码错误或 API Key 无效/已吊销"
		case http.StatusForbidden:
			msg = "无权访问该企业工作台资源"
		case http.StatusTooManyRequests:
			msg = "请求过于频繁，请稍后重试"
		case http.StatusNotFound:
			msg = "接口不存在，请确认企业工作台已升级至 v1.0.0+"
		default:
			msg = http.StatusText(status)
		}
	}
	if code == "" && status == http.StatusUnauthorized {
		code = "UNAUTHORIZED"
	}
	if code == "" {
		code = fmt.Sprintf("HTTP_%d", status)
	}
	return directAPIError{apiError: apiError{Status: status, Code: code, Message: msg}, Details: errBody.Details}
}

func resolveDirectGatewayURL(portalURL, reportedGateway string, allowHTTP bool) string {
	fallback := strings.TrimRight(portalURL, "/") + "/gateway/v1"
	candidate := strings.TrimSpace(reportedGateway)
	if candidate == "" {
		return fallback
	}
	normalized, err := allowedURLWithHTTP(candidate, true, allowHTTP)
	if err != nil {
		return fallback
	}
	// If the user connected to a non-loopback host (e.g. reverse proxy / public IP),
	// ignore a server-reported loopback gateway URL.
	pu, pErr := url.Parse(portalURL)
	gu, gErr := url.Parse(normalized)
	if pErr == nil && gErr == nil && !isLoopbackHost(pu.Hostname()) && isLoopbackHost(gu.Hostname()) {
		return fallback
	}
	return normalized
}

func isLoopbackHost(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func maskAPIKeyPrefix(apiKey string) string {
	k := strings.TrimSpace(apiKey)
	if len(k) <= 12 {
		if len(k) <= 4 {
			return "****"
		}
		return k[:4] + "****"
	}
	return k[:12] + "..."
}

func sanitizeDirectSlug(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = slugSanitizeRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) > 64 {
		s = strings.Trim(s[:64], "-")
	}
	return s
}

// DirectLogin authenticates via POST /api/v1/client/login, persists the minted personal
// API key & direct profile, then calls DirectBootstrap to hydrate live quota/models/MCPs.
func (a *Agent) DirectLogin(ctx context.Context, portalURL string, allowHTTP bool, account, password, code string) (DirectSession, error) {
	return a.DirectLoginWithScopes(ctx, portalURL, allowHTTP, account, password, code, nil, "YUE 助手 ("+a.alias()+")")
}

func (a *Agent) DirectLoginWithScopes(ctx context.Context, portalURL string, allowHTTP bool, account, password, code string, scopes []string, clientName string) (DirectSession, error) {
	a.skillSyncMu.Lock()
	defer a.skillSyncMu.Unlock()
	portal, err := allowedURLWithHTTP(portalURL, false, allowHTTP)
	if err != nil {
		return DirectSession{}, err
	}
	account = strings.TrimSpace(account)
	code = strings.TrimSpace(code)
	if account == "" && code == "" {
		return DirectSession{}, errors.New("LOGIN_CREDENTIALS_REQUIRED: 请输入账号和密码")
	}
	if account != "" && password == "" && code == "" {
		return DirectSession{}, errors.New("LOGIN_PASSWORD_REQUIRED: 请输入登录密码")
	}

	payload := cliObject{
		"account": account, "password": password, "code": code,
		"client_name": cleanCLIClientName(clientName),
	}
	if len(scopes) > 0 {
		payload["scopes"] = scopes
	}
	var resp DirectLoginResponse
	if _, err := a.directJSONCall(ctx, portal, allowHTTP, http.MethodPost, "/api/v1/client/login", "", payload, &resp); err != nil {
		return DirectSession{}, err
	}
	return a.saveMintedSession(ctx, portal, allowHTTP, resp, "password")
}

// The caller holds skillSyncMu while switching the active account.
func (a *Agent) saveMintedSession(ctx context.Context, portal string, allowHTTP bool, resp DirectLoginResponse, mintedBy string) (DirectSession, error) {
	apiKey := strings.TrimSpace(resp.APIKey)
	if apiKey == "" || strings.ContainsAny(apiKey, "\r\n") {
		return DirectSession{}, errors.New("LOGIN_RESPONSE_INVALID: 工作台未返回有效的 API Key")
	}

	prev, prevErr := a.LoadDirectSession()
	keyRef := "direct-" + uuid.NewString()
	if err := a.storeToken(keyRef, directAPIKeyKind, apiKey); err != nil {
		return DirectSession{}, fmt.Errorf("KEYCHAIN_UNAVAILABLE: 无法保存 API Key 到系统密钥存储: %w", err)
	}

	keyPrefix := strings.TrimSpace(resp.KeyPrefix)
	if keyPrefix == "" {
		keyPrefix = maskAPIKeyPrefix(apiKey)
	}
	includeMCP := true
	session := DirectSession{
		Schema:       directSessionSchema,
		KeyRef:       keyRef,
		KeyID:        resp.KeyID,
		MintedBy:     mintedBy,
		ScopeMode:    resp.ScopeMode,
		Scopes:       resp.Scopes,
		KeyExpiresAt: resp.ExpiresAt,
		KeyPrefix:    keyPrefix,
		PortalURL:    portal,
		GatewayURL:   resolveDirectGatewayURL(portal, resp.GatewayURL, allowHTTP),
		AllowHTTP:    allowHTTP,
		IncludeMCP:   &includeMCP,
		User:         resp.User,
		Tenant:       resp.Tenant,
		Key: DirectKeyInfo{
			ID:        resp.KeyID,
			Prefix:    keyPrefix,
			ScopeMode: resp.ScopeMode,
			Scopes:    resp.Scopes,
			ExpiresAt: resp.ExpiresAt,
		},
		UpdatedAt: protocol.Now(),
	}
	if err := a.SaveDirectSession(session); err != nil {
		_ = a.deleteToken(keyRef, directAPIKeyKind)
		return DirectSession{}, err
	}
	if prevErr == nil && prev.KeyRef != "" && prev.KeyRef != keyRef {
		_ = a.deleteToken(prev.KeyRef, directAPIKeyKind)
	}
	a.resetSkillSync(true)
	bootstrapped, err := a.DirectBootstrap(ctx)
	if err != nil {
		if mintedBy == "device_login" {
			if !authFailure(err) {
				return session, nil
			}
			_ = a.deleteToken(keyRef, directAPIKeyKind)
			_ = os.Remove(a.directSessionFile())
		}
		return session, err
	}
	return bootstrapped, nil
}

// DirectConnectWithKey validates an existing personal API key via GET /api/v1/client/bootstrap
// before persisting it to the OS keyring and direct_session.json.
func (a *Agent) DirectConnectWithKey(ctx context.Context, portalURL string, allowHTTP bool, apiKey string) (DirectSession, error) {
	a.skillSyncMu.Lock()
	defer a.skillSyncMu.Unlock()
	portal, err := allowedURLWithHTTP(portalURL, false, allowHTTP)
	if err != nil {
		return DirectSession{}, err
	}
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" || strings.ContainsAny(apiKey, "\r\n \t") {
		return DirectSession{}, errors.New("API_KEY_INVALID: 请输入有效的个人 API Key（如 yue_sk_...）")
	}

	var boot DirectBootstrapData
	if _, err := a.directJSONCall(ctx, portal, allowHTTP, http.MethodGet, "/api/v1/client/bootstrap", apiKey, nil, &boot); err != nil {
		return DirectSession{}, err
	}

	prev, prevErr := a.LoadDirectSession()
	keyRef := "direct-" + uuid.NewString()
	if err := a.storeToken(keyRef, directAPIKeyKind, apiKey); err != nil {
		return DirectSession{}, fmt.Errorf("KEYCHAIN_UNAVAILABLE: 无法保存 API Key 到系统密钥存储: %w", err)
	}

	includeMCP := true
	session := DirectSession{
		Schema:     directSessionSchema,
		KeyRef:     keyRef,
		MintedBy:   "api_key",
		PortalURL:  portal,
		AllowHTTP:  allowHTTP,
		IncludeMCP: &includeMCP,
	}
	applyBootstrapToSession(&session, boot, apiKey)
	if err := a.SaveDirectSession(session); err != nil {
		_ = a.deleteToken(keyRef, directAPIKeyKind)
		return DirectSession{}, err
	}
	if prevErr == nil && prev.KeyRef != "" && prev.KeyRef != keyRef {
		_ = a.deleteToken(prev.KeyRef, directAPIKeyKind)
	}
	a.resetSkillSync(true)
	return session, nil
}

// DirectBootstrap refreshes live tenant/user/quota/models/MCP connectors from /api/v1/client/bootstrap.
func (a *Agent) DirectBootstrap(ctx context.Context) (DirectSession, error) {
	session, err := a.fetchDirectBootstrap(ctx)
	if err != nil {
		return DirectSession{}, err
	}
	if err := a.SaveDirectSession(session); err != nil {
		return DirectSession{}, err
	}
	return session, nil
}

func (a *Agent) DirectBootstrapReadOnly(ctx context.Context) (DirectSession, error) {
	session, err := a.fetchDirectBootstrap(ctx)
	if err != nil {
		return a.LoadDirectSession()
	}
	return session, nil
}

func (a *Agent) fetchDirectBootstrap(ctx context.Context) (DirectSession, error) {
	session, err := a.LoadDirectSession()
	if err != nil {
		return DirectSession{}, errDirectNotLoggedIn
	}
	apiKey, err := a.directSessionKey(session)
	if err != nil {
		return DirectSession{}, err
	}

	var boot DirectBootstrapData
	if _, err := a.directJSONCall(ctx, session.PortalURL, session.AllowHTTP, http.MethodGet, "/api/v1/client/bootstrap", apiKey, nil, &boot); err != nil {
		return DirectSession{}, err
	}
	applyBootstrapToSession(&session, boot, apiKey)
	return session, nil
}

func applyBootstrapToSession(session *DirectSession, boot DirectBootstrapData, apiKey string) {
	if boot.Tenant.ID != "" || boot.Tenant.Name != "" {
		session.Tenant = boot.Tenant
	}
	if boot.User.ID != "" || boot.User.Username != "" || boot.User.DisplayName != "" {
		session.User = boot.User
	}
	session.Key = boot.Key
	if boot.Key.ScopeMode != "" {
		session.ScopeMode = boot.Key.ScopeMode
	}
	if boot.Key.Scopes != nil {
		session.Scopes = boot.Key.Scopes
	}
	if boot.Key.ExpiresAt != "" {
		session.KeyExpiresAt = boot.Key.ExpiresAt
	}
	if boot.Key.ID != "" {
		session.KeyID = boot.Key.ID
	}
	if boot.Key.Prefix != "" {
		session.KeyPrefix = boot.Key.Prefix
	} else if session.KeyPrefix == "" {
		session.KeyPrefix = maskAPIKeyPrefix(apiKey)
	}
	session.GatewayURL = resolveDirectGatewayURL(session.PortalURL, boot.GatewayURL, session.AllowHTTP)
	session.HasQuota = boot.Quota != nil
	session.Quota = DirectQuota{}
	if session.HasQuota {
		session.Quota = *boot.Quota
	}
	session.DefaultModel = strings.TrimSpace(boot.DefaultModel)
	if boot.Models != nil {
		session.Models = boot.Models
	} else {
		session.Models = []DirectModel{}
	}
	if boot.MCPConnectors != nil {
		session.MCPConnectors = sanitizeBootstrapConnectors(boot.MCPConnectors, apiKey)
	} else {
		session.MCPConnectors = []DirectMCPConnector{}
	}
	session.CLITools = sanitizeBootstrapConnectors(boot.CLITools, apiKey)
	session.ServerVersion = boot.ServerVersion
	session.MinClientVersion = boot.MinClientVersion
	session.LatestClientVersion = boot.LatestClientVersion
	session.DownloadURL = safeDownloadURL(boot.DownloadURL)
	if len(signingKeys(boot.SigningPublicKeysB64, boot.SigningPublicKeyB64)) > 0 {
		session.SigningPublicKeyB64 = boot.SigningPublicKeyB64
		session.SigningPublicKeysB64 = boot.SigningPublicKeysB64
		session.SigningKeyID = boot.SigningKeyID
	}
	session.SkillsCount = boot.SkillsCount

	modelIDs := session.ModelIDs()
	if session.SelectedModel == "" || (len(modelIDs) > 0 && !slices.Contains(modelIDs, session.SelectedModel)) {
		if session.DefaultModel != "" && (len(modelIDs) == 0 || slices.Contains(modelIDs, session.DefaultModel)) {
			session.SelectedModel = session.DefaultModel
		} else if len(modelIDs) > 0 {
			session.SelectedModel = modelIDs[0]
		}
	}
	if session.DefaultModel == "" && len(modelIDs) > 0 {
		session.DefaultModel = modelIDs[0]
	}
	session.UpdatedAt = protocol.Now()
}

// DirectSkillTargets returns all supported client skill target directories for the current user home.
func (a *Agent) DirectSkillTargets() ([]DirectSkillTargetMeta, error) {
	home, err := a.userHomeDir()
	if err != nil {
		return nil, err
	}
	return []DirectSkillTargetMeta{
		{
			ID:          "codex",
			Title:       "Codex",
			DisplayPath: strings.TrimSuffix(codexSkillsDisplayPath(home), "/"),
			AbsPath:     codexSkillsDir(home),
			DefaultOn:   true,
		},
		{
			ID:          "claude_code",
			Title:       "Claude Code",
			DisplayPath: "~/.claude/skills",
			AbsPath:     filepath.Join(home, ".claude", "skills"),
			DefaultOn:   true,
		},
		{
			ID:          "opencode",
			Title:       "OpenCode",
			DisplayPath: "~/.config/opencode/skills",
			AbsPath:     filepath.Join(home, ".config", "opencode", "skills"),
			DefaultOn:   false,
		},
		{
			ID:          "qwen_code",
			Title:       "Qwen Code",
			DisplayPath: "~/.qwen/skills",
			AbsPath:     filepath.Join(home, ".qwen", "skills"),
			DefaultOn:   false,
		},
		{
			ID:          "cursor",
			Title:       "Cursor",
			DisplayPath: "~/.cursor/skills",
			AbsPath:     filepath.Join(home, ".cursor", "skills"),
			DefaultOn:   false,
		},
		{
			ID:          "gemini_cli",
			Title:       "Gemini CLI",
			DisplayPath: "~/.gemini/skills",
			AbsPath:     filepath.Join(home, ".gemini", "skills"),
			DefaultOn:   false,
		},
	}, nil
}

var allDirectSkillTargetIDs = []string{
	"codex",
	"claude_code",
	"opencode",
	"qwen_code",
	"cursor",
	"gemini_cli",
}

func (a *Agent) resolveSkillTargetDir(home, target string) (canonicalID, title, absDir string, ok bool) {
	switch strings.ToLower(strings.TrimSpace(target)) {
	case "codex":
		return "codex", "Codex", codexSkillsDir(home), true
	case "claude_code", "claude", "claude-code":
		return "claude_code", "Claude Code", filepath.Join(home, ".claude", "skills"), true
	case "opencode", "open-code", "open_code":
		return "opencode", "OpenCode", filepath.Join(home, ".config", "opencode", "skills"), true
	case "qwen_code", "qwen", "qwen-code":
		return "qwen_code", "Qwen Code", filepath.Join(home, ".qwen", "skills"), true
	case "cursor":
		return "cursor", "Cursor", filepath.Join(home, ".cursor", "skills"), true
	case "gemini_cli", "gemini", "gemini-cli":
		return "gemini_cli", "Gemini CLI", filepath.Join(home, ".gemini", "skills"), true
	default:
		return "", "", "", false
	}
}

func (a *Agent) normalizeSkillTargets(targets []string, defaultAllKnown bool) ([]string, error) {
	if len(targets) == 0 {
		if defaultAllKnown {
			return slices.Clone(allDirectSkillTargetIDs), nil
		}
		return []string{"codex", "claude_code"}, nil
	}
	home, err := a.userHomeDir()
	if err != nil {
		return nil, err
	}
	var out []string
	seen := map[string]bool{}
	for _, raw := range targets {
		if strings.EqualFold(strings.TrimSpace(raw), "all") {
			for _, id := range allDirectSkillTargetIDs {
				if !seen[id] {
					seen[id] = true
					out = append(out, id)
				}
			}
			continue
		}
		id, _, _, ok := a.resolveSkillTargetDir(home, raw)
		if !ok {
			return nil, fmt.Errorf("UNSUPPORTED_SKILL_TARGET: 不支持的技能目录目标 %q（可选：codex, claude_code, opencode, qwen_code, cursor, gemini_cli）", raw)
		}
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("SKILL_TARGETS_EMPTY: 请至少选择一个本地技能目标目录")
	}
	return out, nil
}

func readLocalSkillMeta(skillDir string) (*LocalSkillMeta, bool) {
	info, err := os.Lstat(skillDir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, false
	}
	metaPath := filepath.Join(skillDir, directSkillMetaFile)
	if info, err := os.Lstat(metaPath); !errors.Is(err, os.ErrNotExist) {
		// An unreadable current marker must not silently fall back to legacy metadata.
		var meta *LocalSkillMeta
		if err != nil || !info.Mode().IsRegular() || readJSON(metaPath, &meta) != nil || meta == nil || (meta.Slug == "" && meta.ManagedBy == "") {
			return nil, true
		}
		return meta, false
	}
	legacyPath := filepath.Join(skillDir, ".yue-managed.json")
	if info, err := os.Lstat(legacyPath); err == nil && info.Mode().IsRegular() {
		var meta *LocalSkillMeta
		if readJSON(legacyPath, &meta) != nil || meta == nil {
			return nil, true
		}
		meta.ManagedBy = cmp.Or(meta.ManagedBy, metaSkillSlug)
		meta.Slug = cmp.Or(meta.Slug, filepath.Base(skillDir))
		return meta, false
	}
	// A directory with a missing or unreadable marker may contain user data
	// even when its SKILL.md was deleted. Never auto-install over it.
	return nil, true
}

func isSkillUpdateAvailable(remote DirectRemoteSkill, meta LocalSkillMeta) bool {
	if remote.Version != "" && meta.Version != "" && remote.Version != meta.Version {
		return true
	}
	if strings.TrimSpace(remote.SHA256) != "" && strings.TrimSpace(meta.SHA256) != "" {
		return !strings.EqualFold(strings.TrimSpace(remote.SHA256), strings.TrimSpace(meta.SHA256))
	}
	return false
}

// DirectListSkills fetches published enterprise skills and merges them with local installed state.
func (a *Agent) DirectListSkills(ctx context.Context) ([]DirectSkillItem, error) {
	session, err := a.LoadDirectSession()
	if err != nil {
		return nil, errDirectNotLoggedIn
	}
	apiKey, err := a.DirectAPIKey()
	if err != nil {
		return nil, err
	}
	resp, _, err := a.fetchSkillCatalog(ctx, session, apiKey, false)
	if err != nil {
		return nil, err
	}
	return a.mergeSkillCatalog(resp)
}

func (a *Agent) mergeSkillCatalog(resp skillCatalog) ([]DirectSkillItem, error) {
	home, err := a.userHomeDir()
	if err != nil {
		return nil, err
	}
	scanTargets := allDirectSkillTargetIDs
	items := make([]DirectSkillItem, 0, len(resp.Skills))
	for _, sk := range resp.Skills {
		sk.catalogKeys = resp.SigningPublicKeysB64
		if resp.SigningPublicKeyB64 != "" {
			sk.catalogKeys = append(slices.Clone(sk.catalogKeys), resp.SigningPublicKeyB64)
		}
		if sk.SigningKeyID == "" {
			sk.SigningKeyID = resp.SigningKeyID
		}
		if sk.Files == nil {
			sk.Files = []string{}
		}
		item := DirectSkillItem{
			DirectRemoteSkill: sk,
			Status:            "not_installed",
			InstalledTargets:  []string{},
			TargetStates:      map[string]DirectSkillTargetState{},
		}
		anyUpdate, conflict := false, false
		for _, tID := range scanTargets {
			if !validLocalSkillSlug(sk.Slug) {
				continue
			}
			_, title, rootDir, _ := a.resolveSkillTargetDir(home, tID)
			destDir := filepath.Join(rootDir, sk.Slug)
			meta, unmanaged := readLocalSkillMeta(destDir)
			ts := DirectSkillTargetState{
				Target:          tID,
				Title:           title,
				Path:            destDir,
				UnmanagedExists: unmanaged,
			}
			if meta != nil {
				ts.Installed = true
				ts.Version = meta.Version
				ts.SHA256 = meta.SHA256
				ts.LocalModified = skillDirModified(destDir, *meta)
				ts.UpdateConflict = meta.UpdateConflict
				ts.StagedVersion = meta.StagedVersion
				remoteSHA := strings.TrimSpace(sk.SHA256)
				if meta.UpdateConflict && meta.StagedVersion == sk.Version &&
					(meta.StagedSHA256 == "" || remoteSHA == "" || strings.EqualFold(meta.StagedSHA256, remoteSHA)) {
					staged := meta.conflict(tID)
					ts.stagedConflict = &staged
				}
				conflict = conflict || ts.UpdateConflict
				ts.ignored = meta.IgnoredVersion != "" && meta.IgnoredVersion == sk.Version
				ts.UpdateAvailable = isSkillUpdateAvailable(sk, *meta) && !ts.ignored
				item.InstalledTargets = append(item.InstalledTargets, tID)
				if item.LocalVersion == "" || ts.UpdateAvailable {
					item.LocalVersion = meta.Version
				}
				if ts.UpdateAvailable {
					anyUpdate = true
				}
			}
			item.TargetStates[tID] = ts
		}
		if len(item.InstalledTargets) > 0 {
			if conflict {
				item.Status = "conflict"
			} else if anyUpdate {
				item.Status = "update_available"
			} else {
				item.Status = "installed"
			}
		}
		items = append(items, item)
	}
	slices.SortFunc(items, func(x, y DirectSkillItem) int {
		return strings.Compare(x.Slug, y.Slug)
	})
	return items, nil
}

// DirectListLocalInstalledSkills scans local client skill roots offline for .yue-skill-meta.json skills.
func (a *Agent) DirectListLocalInstalledSkills() []DirectLocalInstalledSkill {
	home, err := a.userHomeDir()
	if err != nil {
		return []DirectLocalInstalledSkill{}
	}
	bySlug := map[string]*DirectLocalInstalledSkill{}
	for _, tID := range allDirectSkillTargetIDs {
		_, _, rootDir, ok := a.resolveSkillTargetDir(home, tID)
		if !ok {
			continue
		}
		entries, rErr := os.ReadDir(rootDir)
		if rErr != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() || !validLocalSkillSlug(entry.Name()) {
				continue
			}
			meta, _ := readLocalSkillMeta(filepath.Join(rootDir, entry.Name()))
			if meta == nil {
				continue
			}
			slug := meta.Slug
			if slug == "" {
				slug = entry.Name()
			}
			rec := bySlug[slug]
			if rec == nil {
				name := meta.Name
				if name == "" {
					name = slug
				}
				rec = &DirectLocalInstalledSkill{
					Slug:    slug,
					Name:    name,
					Version: meta.Version,
				}
				bySlug[slug] = rec
			}
			rec.LocalModified = rec.LocalModified || skillDirModified(filepath.Join(rootDir, entry.Name()), *meta)
			rec.UpdateConflict = rec.UpdateConflict || meta.UpdateConflict
			rec.Targets = append(rec.Targets, tID)
		}
	}
	out := make([]DirectLocalInstalledSkill, 0, len(bySlug))
	for _, v := range bySlug {
		out = append(out, *v)
	}
	slices.SortFunc(out, func(x, y DirectLocalInstalledSkill) int {
		return strings.Compare(x.Slug, y.Slug)
	})
	return out
}

type extractedSkillFile struct {
	RelPath string
	Data    []byte
	Mode    os.FileMode
}

func (a *Agent) skillsBySlug(ctx context.Context, session DirectSession, key, slug string) (skillCatalog, error) {
	var cat skillCatalog
	status, err := a.directJSONCall(ctx, session.PortalURL, session.AllowHTTP, http.MethodGet, "/api/v1/client/skills?slug="+url.QueryEscape(slug), key, nil, &cat)
	if err == nil && (status != http.StatusOK || cat.Skills == nil) {
		err = errors.New("工作台未返回有效的技能列表")
	}
	// Older servers can ignore the slug filter and return an entire page.
	cat.Skills = slices.DeleteFunc(cat.Skills, func(sk DirectRemoteSkill) bool { return sk.Slug != slug })
	return cat, err
}

func (a *Agent) installCandidates(ctx context.Context, session DirectSession, key, query string) ([]DirectSkillItem, error) {
	if validLocalSkillSlug(query) {
		cat, err := a.skillsBySlug(ctx, session, key, query)
		if authFailure(err) {
			return nil, err
		}
		if err == nil && len(cat.Skills) > 0 {
			return a.mergeSkillCatalog(cat)
		}
	}
	return a.DirectListSkills(ctx)
}

// DirectInstallSkill downloads /api/v1/client/skills/{id}/bundle.zip, verifies SHA-256 and
// safe zip structure (blocking zip-slip & symlinks), and installs into each selected target dir.
func (a *Agent) DirectInstallSkill(ctx context.Context, skillIDOrSlug string, targets []string) (DirectSkillInstallResult, error) {
	a.skillSyncMu.Lock()
	defer a.skillSyncMu.Unlock()
	session, err := a.LoadDirectSession()
	if err != nil {
		return DirectSkillInstallResult{}, errDirectNotLoggedIn
	}
	apiKey, err := a.DirectAPIKey()
	if err != nil {
		return DirectSkillInstallResult{}, err
	}
	normTargets, err := a.normalizeSkillTargets(targets, false)
	if err != nil {
		return DirectSkillInstallResult{}, err
	}
	query := strings.TrimSpace(skillIDOrSlug)
	if query == "" {
		return DirectSkillInstallResult{}, errors.New("SKILL_ID_REQUIRED: 请指定要安装的技能 ID 或标识")
	}

	skills, err := a.installCandidates(ctx, session, apiKey, query)
	if err != nil {
		return DirectSkillInstallResult{}, err
	}
	var chosen *DirectSkillItem
	for i := range skills {
		if skills[i].ID == query || (skills[i].SkillID != "" && skills[i].SkillID == query) || skills[i].Slug == query {
			chosen = &skills[i]
			break
		}
	}
	if chosen == nil {
		return DirectSkillInstallResult{}, fmt.Errorf("SKILL_NOT_FOUND: 未在技能中心找到技能 %q", query)
	}
	normTargets = slices.DeleteFunc(normTargets, func(id string) bool { return chosen.TargetStates[id].ignored })
	if len(normTargets) == 0 {
		return DirectSkillInstallResult{}, errors.New("SKILL_LOCAL_CONFLICT: 已保留本地修改")
	}
	action := "install"
	if chosen.Status == "update_available" || chosen.Status == "installed" {
		action = "update"
	}
	res, err := a.installResolvedDirectSkill(ctx, session, apiKey, chosen.DirectRemoteSkill, normTargets)
	res.Name = cmp.Or(chosen.DisplayName, res.Name, res.Slug)
	if err == nil && len(res.Targets) > 0 {
		a.reportDirectSkillActivityBestEffort(ctx, session, apiKey, chosen.DirectRemoteSkill.SkillID, chosen.DirectRemoteSkill.ID, chosen.DirectRemoteSkill.Slug, action, res.Targets)
	}
	return res, err
}

type DirectSkillSyncOptions struct {
	IncludeAll bool
}

// DirectSyncAllSkills refreshes defaults and existing local installs only.
func (a *Agent) DirectSyncAllSkills(ctx context.Context, targets []string) (DirectSkillSyncSummary, error) {
	return a.DirectSyncSkills(ctx, targets, DirectSkillSyncOptions{IncludeAll: false})
}

func (a *Agent) DirectSyncSkills(ctx context.Context, targets []string, opts DirectSkillSyncOptions) (DirectSkillSyncSummary, error) {
	a.skillSyncMu.Lock()
	defer a.skillSyncMu.Unlock()
	return a.syncSkillsLocked(ctx, targets, opts, false)
}

func (a *Agent) syncSkillsLocked(ctx context.Context, targets []string, opts DirectSkillSyncOptions, background bool) (summary DirectSkillSyncSummary, err error) {
	summary.Errors = []DirectSkillSyncError{}
	summary.Conflicts = []DirectSkillConflict{}
	summary.Results = []DirectSkillInstallResult{}
	defer func() {
		a.autoSync.record(summary, err)
	}()
	session, err := a.LoadDirectSession()
	if err != nil {
		return summary, errDirectNotLoggedIn
	}
	apiKey, err := a.DirectAPIKey()
	if err != nil {
		return summary, err
	}
	normTargets, err := a.normalizeSkillTargets(targets, background)
	if err != nil {
		return summary, err
	}
	summary.Targets = normTargets
	catalog, unchanged, err := a.fetchSkillCatalog(ctx, session, apiKey, background)
	if err != nil || unchanged {
		return summary, err
	}
	skills, err := a.mergeSkillCatalog(catalog)
	if err != nil {
		return summary, err
	}
	activeSlugs := make(map[string]bool, len(skills))
	for _, sk := range skills {
		if ctx.Err() != nil {
			return summary, ctx.Err()
		}
		activeSlugs[sk.Slug] = true
		var needTargets []string
		hadAnyInstalled := false
		hadStagedConflict := false
		for _, tID := range normTargets {
			st := sk.TargetStates[tID]
			if st.UnmanagedExists || (background && !st.Installed && tID != "codex" && tID != "claude_code") {
				continue
			}
			if !opts.IncludeAll && !sk.IsDefault && !st.Installed {
				continue
			}
			if st.Installed {
				hadAnyInstalled = true
			}
			if st.stagedConflict != nil {
				summary.Conflicts = append(summary.Conflicts, *st.stagedConflict)
				hadStagedConflict = true
				continue
			}
			if !st.Installed || st.UpdateAvailable {
				needTargets = append(needTargets, tID)
			}
		}
		if len(needTargets) == 0 {
			if !hadStagedConflict && (opts.IncludeAll || sk.IsDefault || hadAnyInstalled) {
				summary.UpToDate++
			}
			continue
		}
		res, iErr := a.installResolvedDirectSkill(ctx, session, apiKey, sk.DirectRemoteSkill, needTargets)
		summary.Conflicts = append(summary.Conflicts, res.Conflicts...)
		if authFailure(iErr) {
			return summary, iErr
		}
		if iErr != nil {
			summary.fail(sk.Slug, sk.Name, strings.Join(needTargets, ","), iErr)
			continue
		}
		if len(res.Targets) == 0 {
			continue
		}
		summary.Results = append(summary.Results, res)
		if hadAnyInstalled {
			summary.Updated++
			a.reportDirectSkillActivityBestEffort(ctx, session, apiKey, sk.SkillID, sk.ID, sk.Slug, "update", res.Targets)
		} else {
			summary.Installed++
			a.reportDirectSkillActivityBestEffort(ctx, session, apiKey, sk.SkillID, sk.ID, sk.Slug, "install", res.Targets)
		}
	}

	// Prune locally managed skills (carrying .yue-skill-meta.json or legacy
	// .yue-managed.json) whose slug is no longer published on this server.
	if ctx.Err() != nil {
		return summary, ctx.Err()
	}
	if catalog.complete {
		summary.Pruned = a.pruneRevokedManagedSkills(ctx, session, apiKey, normTargets, activeSlugs, &summary)
	}
	if background && summary.Failed == 0 && ctx.Err() == nil {
		a.saveSkillCatalog(catalog)
	}
	return summary, ctx.Err()
}

func (a *Agent) pruneRevokedManagedSkills(ctx context.Context, session DirectSession, apiKey string, targets []string, activeSlugs map[string]bool, summary *DirectSkillSyncSummary) int {
	home, err := a.userHomeDir()
	if err != nil {
		return 0
	}
	prunedSlugs := map[string]LocalSkillMeta{}
	prunedTargets := map[string][]string{}
	for _, tID := range targets {
		_, _, rootDir, ok := a.resolveSkillTargetDir(home, tID)
		if !ok {
			continue
		}
		entries, err := os.ReadDir(rootDir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			dir := filepath.Join(rootDir, entry.Name())
			meta, _ := readLocalSkillMeta(dir)
			if meta == nil {
				continue
			}
			if meta.BuiltinMeta {
				continue
			}
			slug := strings.TrimSpace(meta.Slug)
			if slug == "" {
				slug = entry.Name()
			}
			if activeSlugs[slug] {
				continue
			}
			// Only prune skills managed by this portal (or without recorded portal).
			if meta.PortalURL != "" && session.PortalURL != "" &&
				strings.TrimRight(meta.PortalURL, "/") != strings.TrimRight(session.PortalURL, "/") {
				continue
			}
			if slug != entry.Name() || !validLocalSkillSlug(slug) {
				continue
			}
			// Cache both confirmed absence and uncertain results across targets.
			if _, checked := activeSlugs[slug]; !checked {
				cat, err := a.skillsBySlug(ctx, session, apiKey, slug)
				activeSlugs[slug] = err != nil || len(cat.Skills) > 0
				if activeSlugs[slug] {
					continue
				}
			}
			if skillDirModified(dir, *meta) {
				if err := a.markConflict(dir, tID, meta, nil); err != nil {
					summary.fail(slug, meta.Name, tID, err)
					continue
				}
				summary.Conflicts = append(summary.Conflicts, meta.conflict(tID))
				continue
			}
			if ctx.Err() != nil {
				return len(prunedSlugs)
			}
			if err := a.retireSkill(dir, tID, *meta); err != nil {
				summary.fail(slug, meta.Name, tID, err)
			} else {
				if tID == "cursor" {
					_ = removeCursorRule(dir, slug)
				}
				if meta.BackupDir != "" {
					if info, bErr := os.Lstat(meta.BackupDir); bErr == nil && info.IsDir() {
						if err := moveDirSafely(meta.BackupDir, dir); err != nil {
							summary.fail(slug, meta.Name, tID, err)
						}
					}
				}
				syncDirectory(rootDir)
				prunedSlugs[slug] = *meta
				prunedTargets[slug] = append(prunedTargets[slug], tID)
			}
		}
	}
	for slug, meta := range prunedSlugs {
		a.reportDirectSkillActivityBestEffort(ctx, session, apiKey, "", meta.SkillID, slug, "uninstall", prunedTargets[slug])
	}
	return len(prunedSlugs)
}

func (a *Agent) reportDirectSkillActivityBestEffort(ctx context.Context, session DirectSession, apiKey, skillID, versionID, slug, action string, targets []string) {
	if strings.TrimSpace(session.PortalURL) == "" || strings.TrimSpace(apiKey) == "" {
		return
	}
	actCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	payload := map[string]any{
		"skill_id":         skillID,
		"skill_version_id": versionID,
		"slug":             slug,
		"action":           action,
		"targets":          targets,
	}
	if len(targets) > 0 {
		payload["target"] = targets[0]
	}
	_, _ = a.directJSONCall(actCtx, session.PortalURL, session.AllowHTTP, http.MethodPost, "/api/v1/client/skills/activity", apiKey, payload, nil)
}

func (a *Agent) installResolvedDirectSkill(ctx context.Context, session DirectSession, apiKey string, sk DirectRemoteSkill, targets []string) (DirectSkillInstallResult, error) {
	slug := sk.Slug
	if !validLocalSkillSlug(slug) {
		return DirectSkillInstallResult{}, fmt.Errorf("SKILL_SLUG_INVALID: 非法的技能目录标识 %q", sk.Slug)
	}
	portal, err := allowedURLWithHTTP(session.PortalURL, false, session.AllowHTTP)
	if err != nil {
		return DirectSkillInstallResult{}, err
	}
	relDownload := fmt.Sprintf("/api/v1/client/skills/%s/bundle.zip", url.PathEscape(sk.ID))
	if dl := strings.TrimSpace(sk.DownloadURL); strings.HasPrefix(dl, "/api/v1/client/skills/") && !strings.HasPrefix(dl, "//") {
		relDownload = dl
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, portal+relDownload, nil)
	if err != nil {
		return DirectSkillInstallResult{}, err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("X-YUE-Client-Version", clientVersion())
	req.Header.Set("Accept", "application/zip")
	resp, err := a.httpClient().Do(req)
	if err != nil {
		return DirectSkillInstallResult{}, fmt.Errorf("下载技能包失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return DirectSkillInstallResult{}, parseDirectHTTPError(resp.StatusCode, raw)
	}

	zipBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxDirectArchiveBytes+1))
	if err != nil {
		return DirectSkillInstallResult{}, fmt.Errorf("读取技能压缩包失败: %w", err)
	}
	if len(zipBytes) > maxDirectArchiveBytes {
		return DirectSkillInstallResult{}, errors.New("SKILL_ARCHIVE_TOO_LARGE: 技能包超过 50 MiB 大小限制")
	}

	actualSHA := protocol.SHA(zipBytes)
	if err := verifyDirectSkillSignature(session, sk, resp.Header.Get("X-YUE-Skill-Signature"), zipBytes, actualSHA); err != nil {
		return DirectSkillInstallResult{}, err
	}
	headerSHA := strings.TrimSpace(resp.Header.Get("X-YUE-Skill-SHA256"))
	if headerSHA != "" && !strings.EqualFold(headerSHA, actualSHA) {
		return DirectSkillInstallResult{}, fmt.Errorf("SKILL_SHA256_MISMATCH: 技能包校验和与响应头不匹配（期望 %s，实际 %s）", headerSHA, actualSHA)
	}
	expectedSHA := strings.TrimSpace(sk.SHA256)
	if expectedSHA != "" && !strings.EqualFold(expectedSHA, actualSHA) {
		return DirectSkillInstallResult{}, fmt.Errorf("SKILL_SHA256_MISMATCH: 技能包校验和与清单不匹配（期望 %s，实际 %s）", expectedSHA, actualSHA)
	}

	files, err := extractDirectSkillArchive(zipBytes, slug)
	if err != nil {
		return DirectSkillInstallResult{}, err
	}

	// Keep the Codex interface file separate, even when supplied by the archive.
	var codexYAML *extractedSkillFile
	files = slices.DeleteFunc(files, func(f extractedSkillFile) bool {
		if !strings.EqualFold(f.RelPath, skillpack.OpenAIYAMLPath) {
			return false
		}
		f.RelPath = skillpack.OpenAIYAMLPath
		codexYAML = &f
		return true
	})

	home, err := a.userHomeDir()
	if err != nil {
		return DirectSkillInstallResult{}, err
	}

	meta := LocalSkillMeta{
		ManagedBy:   "yue-workbench",
		SkillID:     sk.ID,
		Slug:        slug,
		Name:        sk.Name,
		Version:     sk.Version,
		SHA256:      actualSHA,
		InstalledAt: protocol.Now(),
		PortalURL:   portal,
	}

	installedPaths := []string{}
	installedTargets := []string{}
	var conflicts []DirectSkillConflict
	filesCount := len(files)
	for _, tID := range targets {
		_, _, rootDir, ok := a.resolveSkillTargetDir(home, tID)
		if !ok {
			continue
		}
		destDir := filepath.Join(rootDir, slug)
		targetFiles := files
		if tID == "codex" {
			if codexYAML == nil {
				name := cmp.Or(strings.TrimSpace(sk.DisplayName), strings.TrimSpace(sk.Name), slug)
				codexYAML = &extractedSkillFile{RelPath: skillpack.OpenAIYAMLPath, Data: skillpack.BuildOpenAIYAML(name, sk.Summary, "", sk.RequiredConnectors), Mode: 0600}
			}
			targetFiles = append(slices.Clip(files), *codexYAML)
			filesCount = len(targetFiles)
		}

		conflict, err := a.writeDirectSkillDir(tID, rootDir, destDir, targetFiles, meta)
		if err != nil {
			return DirectSkillInstallResult{}, fmt.Errorf("写入 %s 技能目录失败: %w", tID, err)
		}
		if conflict != nil {
			conflicts = append(conflicts, *conflict)
			continue
		}
		installedTargets = append(installedTargets, tID)
		if tID == "cursor" {
			if err := writeCursorRule(destDir, slug, sk.Summary); err != nil {
				return DirectSkillInstallResult{}, err
			}
		}
		installedPaths = append(installedPaths, destDir)
	}

	return DirectSkillInstallResult{
		SkillID:    sk.ID,
		Slug:       slug,
		Name:       sk.Name,
		Version:    sk.Version,
		SHA256:     actualSHA,
		Targets:    installedTargets,
		Conflicts:  conflicts,
		FilesCount: filesCount,
		Paths:      installedPaths,
	}, nil
}

func extractDirectSkillArchive(zipBytes []byte, expectedSlug string) ([]extractedSkillFile, error) {
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		return nil, fmt.Errorf("SKILL_ZIP_INVALID: 无法解析技能压缩包: %w", err)
	}
	if len(zr.File) == 0 {
		return nil, errors.New("SKILL_ZIP_EMPTY: 技能压缩包为空")
	}
	if len(zr.File) > maxDirectSkillFiles {
		return nil, errors.New("SKILL_ZIP_TOO_MANY_FILES: 技能包文件数超过上限")
	}

	type rawEntry struct {
		f       *zip.File
		cleaned string
	}
	var fileEntries []rawEntry
	hasRootSkillMD := false
	allPrefixedWithSlug := expectedSlug != ""

	for _, f := range zr.File {
		mode := f.Mode()
		if mode&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("SKILL_ZIP_SYMLINK_FORBIDDEN: 拒绝包含符号链接的技能包 (%s)", f.Name)
		}
		if mode&(os.ModeDevice|os.ModeCharDevice|os.ModeNamedPipe|os.ModeSocket) != 0 {
			return nil, fmt.Errorf("SKILL_ZIP_SPECIAL_FILE_FORBIDDEN: 拒绝包含特殊文件 (%s)", f.Name)
		}
		rawName := f.Name
		if rawName == "" || strings.ContainsRune(rawName, 0) || strings.Contains(rawName, `\`) {
			return nil, fmt.Errorf("SKILL_ZIP_PATH_INVALID: 非法路径 %q", rawName)
		}
		if strings.HasPrefix(rawName, "/") {
			return nil, fmt.Errorf("SKILL_ZIP_PATH_INVALID: 拒绝绝对路径 %q", rawName)
		}
		if len(rawName) >= 2 && rawName[1] == ':' {
			return nil, fmt.Errorf("SKILL_ZIP_PATH_INVALID: 拒绝带盘符路径 %q", rawName)
		}
		for _, seg := range strings.Split(strings.TrimSuffix(rawName, "/"), "/") {
			if seg == ".." {
				return nil, fmt.Errorf("SKILL_ZIP_SLIP_BLOCKED: 检测到路径穿越 %q", rawName)
			}
		}
		isDir := strings.HasSuffix(rawName, "/") || mode.IsDir()
		cleaned := path.Clean(strings.TrimSuffix(rawName, "/"))
		if isDir {
			if cleaned == "." || cleaned == "" {
				continue
			}
			if cleaned == ".." || strings.HasPrefix(cleaned, "../") || !filepath.IsLocal(filepath.FromSlash(cleaned)) {
				return nil, fmt.Errorf("SKILL_ZIP_SLIP_BLOCKED: 非法目录路径 %q", rawName)
			}
			continue
		}
		if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || !filepath.IsLocal(filepath.FromSlash(cleaned)) {
			return nil, fmt.Errorf("SKILL_ZIP_SLIP_BLOCKED: 非法文件路径 %q", rawName)
		}
		if strings.EqualFold(path.Base(cleaned), directSkillMetaFile) || strings.EqualFold(path.Base(cleaned), ".yue-managed.json") {
			return nil, fmt.Errorf("SKILL_ZIP_RESERVED_FILE: 技能包不允许包含保留文件 %q", directSkillMetaFile)
		}
		if cleaned == "SKILL.md" {
			hasRootSkillMD = true
		}
		if allPrefixedWithSlug && !strings.HasPrefix(cleaned, expectedSlug+"/") {
			allPrefixedWithSlug = false
		}
		fileEntries = append(fileEntries, rawEntry{f: f, cleaned: cleaned})
	}

	stripPrefix := !hasRootSkillMD && allPrefixedWithSlug && len(fileEntries) > 0
	var out []extractedSkillFile
	var totalBytes int64
	seenLower := map[string]bool{}
	foundSkillMD := false

	for _, entry := range fileEntries {
		rel := entry.cleaned
		if stripPrefix {
			rel = strings.TrimPrefix(rel, expectedSlug+"/")
			rel = path.Clean(rel)
			if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || !filepath.IsLocal(filepath.FromSlash(rel)) {
				return nil, fmt.Errorf("SKILL_ZIP_SLIP_BLOCKED: 非法文件路径 %q", entry.f.Name)
			}
			if rel == directSkillMetaFile || path.Base(rel) == directSkillMetaFile {
				return nil, fmt.Errorf("SKILL_ZIP_RESERVED_FILE: 技能包不允许包含保留文件 %q", directSkillMetaFile)
			}
		}
		lower := strings.ToLower(rel)
		if seenLower[lower] {
			return nil, fmt.Errorf("SKILL_ZIP_DUPLICATE_PATH: 技能包存在重复路径 %q", rel)
		}
		seenLower[lower] = true

		rc, oErr := entry.f.Open()
		if oErr != nil {
			return nil, fmt.Errorf("SKILL_ZIP_READ_ERROR: 读取 %s 失败: %w", rel, oErr)
		}
		remaining := maxDirectUnpackedBytes - totalBytes
		if remaining < 0 {
			rc.Close()
			return nil, errors.New("SKILL_ZIP_TOO_LARGE: 技能包解压体积超过 200 MiB 上限")
		}
		data, rErr := io.ReadAll(io.LimitReader(rc, remaining+1))
		rc.Close()
		if rErr != nil {
			return nil, fmt.Errorf("SKILL_ZIP_READ_ERROR: 解压 %s 失败: %w", rel, rErr)
		}
		totalBytes += int64(len(data))
		if totalBytes > maxDirectUnpackedBytes {
			return nil, errors.New("SKILL_ZIP_TOO_LARGE: 技能包解压体积超过 200 MiB 上限")
		}
		if rel == "SKILL.md" {
			foundSkillMD = true
		}
		fileMode := os.FileMode(0o600)
		if entry.f.Mode()&0o111 != 0 {
			fileMode = 0o700
		}
		out = append(out, extractedSkillFile{
			RelPath: rel,
			Data:    data,
			Mode:    fileMode,
		})
	}
	if !foundSkillMD {
		return nil, errors.New("SKILL_MD_MISSING: 技能包缺少必需的 SKILL.md 入口文件")
	}
	return out, nil
}

func (a *Agent) writeDirectSkillDir(targetID, rootDir, destDir string, files []extractedSkillFile, meta LocalSkillMeta) (*DirectSkillConflict, error) {
	if err := os.MkdirAll(rootDir, 0o700); err != nil {
		return nil, err
	}
	stageDir, err := os.MkdirTemp(rootDir, ".yue-skill-stage-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(stageDir)

	for _, f := range files {
		targetPath := filepath.Join(stageDir, filepath.FromSlash(f.RelPath))
		rel, rErr := filepath.Rel(stageDir, targetPath)
		if rErr != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return nil, fmt.Errorf("SKILL_ZIP_SLIP_BLOCKED: 目标路径越界 %q", f.RelPath)
		}
		if err := os.MkdirAll(filepath.Dir(targetPath), 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(targetPath, f.Data, f.Mode); err != nil {
			return nil, err
		}
	}

	return a.publishSkillTree(stageDir, destDir, targetID, meta)
}

// DirectRemoveSkill cleanly removes YUE-managed skill directories (recognizing
// both .yue-skill-meta.json and legacy .yue-managed.json so user's own personal
// skills are NEVER touched).
func (a *Agent) DirectRemoveSkill(slug string, targets []string) (DirectSkillRemoveResult, error) {
	a.skillSyncMu.Lock()
	defer a.skillSyncMu.Unlock()
	slug = strings.TrimSpace(slug)
	if !validLocalSkillSlug(slug) {
		return DirectSkillRemoveResult{}, fmt.Errorf("SKILL_SLUG_INVALID: 非法的技能标识 %q", slug)
	}
	normTargets, err := a.normalizeSkillTargets(targets, true)
	if err != nil {
		return DirectSkillRemoveResult{}, err
	}
	home, err := a.userHomeDir()
	if err != nil {
		return DirectSkillRemoveResult{}, err
	}

	result := DirectSkillRemoveResult{
		Slug:           slug,
		RemovedTargets: []string{},
	}
	var removedMeta LocalSkillMeta
	for _, tID := range normTargets {
		_, _, rootDir, ok := a.resolveSkillTargetDir(home, tID)
		if !ok {
			continue
		}
		destDir := filepath.Join(rootDir, slug)
		info, statErr := os.Lstat(destDir)
		if errors.Is(statErr, os.ErrNotExist) {
			if tID == "cursor" {
				if err := removeCursorRule(destDir, slug); err != nil {
					return result, err
				}
			}
			result.NotFoundTargets = append(result.NotFoundTargets, tID)
			continue
		}
		if statErr != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			result.SkippedUnmanaged = append(result.SkippedUnmanaged, tID)
			continue
		}
		meta, _ := readLocalSkillMeta(destDir)
		if meta == nil || skillDirModified(destDir, *meta) {
			// STRICT PROTECTION: never delete directories without a YUE managed marker!
			result.SkippedUnmanaged = append(result.SkippedUnmanaged, tID)
			continue
		}
		if removedMeta.SkillID == "" {
			removedMeta = *meta
		}
		if err := os.RemoveAll(destDir); err != nil {
			return result, fmt.Errorf("卸载 %s 中的技能 %s 失败: %w", tID, slug, err)
		}
		if tID == "cursor" {
			if err := removeCursorRule(destDir, slug); err != nil {
				return result, err
			}
		}
		// Restore any previously backed-up unmanaged personal skill (external backup preferred, legacy .yue.bak fallback).
		restored := false
		if meta.BackupDir != "" {
			if bInfo, bErr := os.Lstat(meta.BackupDir); bErr == nil && bInfo.IsDir() && bInfo.Mode()&os.ModeSymlink == 0 {
				if moveDirSafely(meta.BackupDir, destDir) == nil {
					restored = true
				}
			}
		}
		if !restored {
			legacyBak := destDir + ".yue.bak"
			if bInfo, bErr := os.Lstat(legacyBak); bErr == nil && bInfo.IsDir() && bInfo.Mode()&os.ModeSymlink == 0 {
				_ = os.Rename(legacyBak, destDir)
			}
		}
		syncDirectory(rootDir)
		result.RemovedTargets = append(result.RemovedTargets, tID)
	}
	if len(result.RemovedTargets) > 0 {
		if session, sErr := a.LoadDirectSession(); sErr == nil {
			if apiKey, kErr := a.DirectAPIKey(); kErr == nil {
				a.reportDirectSkillActivityBestEffort(context.Background(), session, apiKey, "", removedMeta.SkillID, slug, "uninstall", result.RemovedTargets)
			}
		}
	}
	return result, nil
}

// DirectSyncClients writes live gateway_url, api_key, chosen model, optional enabled
// enterprise MCP connectors, and managed/default skills to the selected local clients.
func (a *Agent) DirectSyncClients(ctx context.Context, clients []string, model string, includeMCP bool) ([]ClientSyncStatus, error) {
	session, err := a.LoadDirectSession()
	if err != nil {
		return nil, errDirectNotLoggedIn
	}
	apiKey, err := a.DirectAPIKey()
	if err != nil {
		return nil, err
	}
	fresh, bErr := a.fetchDirectBootstrap(ctx)
	if authFailure(bErr) {
		return nil, bErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if bErr == nil {
		session = fresh
	}
	gatewayURL := session.GatewayURL
	if gatewayURL == "" {
		gatewayURL = strings.TrimRight(session.PortalURL, "/") + "/gateway/v1"
	}
	chosenModel := session.EffectiveModel(model)

	targetClients, err := a.resolveDirectSyncTargets(ctx, clients)
	if err != nil || len(targetClients) == 0 {
		return []ClientSyncStatus{}, err
	}

	// Persist user's model and MCP toggle preferences only after validating the targets.
	session.SelectedModel = chosenModel
	incCopy := includeMCP
	session.IncludeMCP = &incCopy
	if err := a.SaveDirectSession(session); err != nil {
		return nil, err
	}

	var connectors []ConnectorDescriptor
	if includeMCP {
		connectors = hydrateProxiedConnectorHeaders(session.EnabledConnectorDescriptors(), apiKey)
	} else {
		connectors = []ConnectorDescriptor{}
	}

	creds := SyncCredentials{
		GatewayURL:       gatewayURL,
		AnthropicBaseURL: deriveAnthropicBaseURL(gatewayURL),
		APIKey:           apiKey,
		TenantName:       session.Tenant.Name,
		Model:            chosenModel,
		Models:           session.ModelIDs(),
		Connectors:       connectors,
		Skills:           a.ListEnterpriseSkills(),
		SkipSkillSync:    false,
	}

	results := make([]ClientSyncStatus, 0, len(targetClients))
	var skillCapableTargets []string
	for _, cid := range targetClients {
		st, aErr := a.ApplyClientSyncWithCredentials(ctx, cid, creds)
		if aErr != nil {
			return results, aErr
		}
		results = append(results, st)
		if st.SupportsSkills {
			skillCapableTargets = append(skillCapableTargets, cid)
		}
	}

	// Best-effort sync of tenant default/recommended skills and updates for
	// already-managed skills when syncing skill-capable clients in direct mode.
	if len(skillCapableTargets) > 0 {
		if err := a.installMetaSkill(skillCapableTargets); err != nil {
			return results, err
		}
		summary, syncErr := a.DirectSyncAllSkills(ctx, skillCapableTargets)
		if authFailure(syncErr) {
			return results, syncErr
		}
		home, err := a.userHomeDir()
		if err != nil {
			return results, err
		}
		ledger := a.loadMultiClientLedger()
		outcome, note := summary.outcome(syncErr)
		for i := range results {
			if results[i].SupportsSkills {
				id := results[i].ID
				rec := ledger.Clients[id]
				if rec == nil {
					return results, errors.New("客户端同步记录缺失")
				}
				a.recordClientManagedSkills(home, id, rec)
				results[i].SyncedSkills = managedSkillCount(rec)
				results[i].Connected = a.checkClientConnected(home, id, gatewayURL, creds.AnthropicBaseURL, rec)
				results[i].SkillSyncStatus = outcome
				results[i].Subtitle += " · " + note
			}
		}
		if err := a.saveMultiClientLedger(ledger); err != nil {
			return results, err
		}
	}
	return results, nil
}

func (a *Agent) resolveDirectSyncTargets(ctx context.Context, clients []string) ([]string, error) {
	if len(clients) == 0 || (len(clients) == 1 && strings.EqualFold(strings.TrimSpace(clients[0]), "all")) {
		ov, err := a.InspectMultiClient(ctx)
		if err != nil {
			return nil, err
		}
		var detected []string
		for _, st := range ov.Clients {
			if st.Mode == "sync" && st.Detected {
				detected = append(detected, st.ID)
			}
		}
		return detected, nil
	}
	seen := map[string]bool{}
	var out []string
	for _, raw := range clients {
		cid := normalizeClientID(raw)
		if !slices.Contains(SupportedClientIDs, cid) {
			return nil, fmt.Errorf("UNSUPPORTED_CLIENT: 不支持的客户端 %q（可选：%s）", raw, strings.Join(SupportedClientIDs, ", "))
		}
		if !seen[cid] {
			seen[cid] = true
			out = append(out, cid)
		}
	}
	return out, nil
}

func normalizeClientID(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "claude", "claude-code", "claude_code":
		return "claude_code"
	case "codex":
		return "codex"
	case "qwen", "qwen-code", "qwen_code":
		return "qwen_code"
	case "opencode", "open-code", "open_code":
		return "opencode"
	case "cursor":
		return "cursor"
	case "gemini_cli", "gemini", "gemini-cli":
		return "gemini_cli"
	case "cherry", "cherry-studio", "cherry_studio":
		return "cherry_studio"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// DirectClientPreviews generates preview snippets for all supported clients from the active direct session.
func (a *Agent) DirectClientPreviews(model string, includeMCP, includeKey bool) (map[string]ClientExportProfile, error) {
	session, err := a.LoadDirectSession()
	if err != nil {
		return nil, errDirectNotLoggedIn
	}
	gatewayURL := session.GatewayURL
	if gatewayURL == "" {
		gatewayURL = strings.TrimRight(session.PortalURL, "/") + "/gateway/v1"
	}
	chosenModel := session.EffectiveModel(model)
	displayKey := session.KeyPrefix
	if displayKey == "" {
		displayKey = "yue_sk_********"
	}
	if includeKey {
		rawKey, kErr := a.DirectAPIKey()
		if kErr != nil {
			return nil, kErr
		}
		displayKey = rawKey
	}
	var connectors []ConnectorDescriptor
	if includeMCP {
		connectors = session.EnabledConnectorDescriptors()
	}
	var env map[string]map[string]string
	if includeKey {
		env = a.LoadConnectorEnv()
		connectors = hydrateProxiedConnectorHeaders(connectors, displayKey)
	} else {
		env = a.maskedConnectorEnv()
		for i := range connectors {
			connectors[i].Headers = nil
		}
	}
	return buildSixClientProfiles(
		gatewayURL,
		deriveAnthropicBaseURL(gatewayURL),
		session.Tenant.Name,
		chosenModel,
		session.ModelIDs(),
		displayKey,
		connectors,
		env,
	), nil
}

// DirectProbeGateway performs a real timed GET /gateway/v1/models request with the user's API key.
func (a *Agent) DirectProbeGateway(ctx context.Context) DirectGatewayProbeResult {
	session, err := a.LoadDirectSession()
	if err != nil {
		return DirectGatewayProbeResult{OK: false, Error: errDirectNotLoggedIn.Error()}
	}
	apiKey, err := a.DirectAPIKey()
	if err != nil {
		return DirectGatewayProbeResult{OK: false, Error: err.Error()}
	}
	gatewayURL := session.GatewayURL
	if gatewayURL == "" {
		gatewayURL = strings.TrimRight(session.PortalURL, "/") + "/gateway/v1"
	}
	normalized, err := allowedURLWithHTTP(gatewayURL, true, session.AllowHTTP)
	if err != nil {
		return DirectGatewayProbeResult{OK: false, GatewayURL: gatewayURL, Error: err.Error()}
	}

	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, normalized+"/models", nil)
	if err != nil {
		return DirectGatewayProbeResult{OK: false, GatewayURL: normalized, Error: err.Error()}
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("X-YUE-Client-Version", clientVersion())
	req.Header.Set("Accept", "application/json")

	start := time.Now()
	resp, err := a.httpClient().Do(req)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return DirectGatewayProbeResult{
			OK:         false,
			LatencyMS:  latency,
			GatewayURL: normalized,
			Error:      fmt.Sprintf("连接网关失败: %v", err),
		}
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if resp.StatusCode != http.StatusOK {
		return DirectGatewayProbeResult{
			OK:         false,
			StatusCode: resp.StatusCode,
			LatencyMS:  latency,
			GatewayURL: normalized,
			Error:      parseDirectHTTPError(resp.StatusCode, raw).Error(),
		}
	}
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return DirectGatewayProbeResult{
			OK:         false,
			StatusCode: resp.StatusCode,
			LatencyMS:  latency,
			GatewayURL: normalized,
			Error:      fmt.Sprintf("网关返回非标准模型列表: %v", err),
		}
	}
	return DirectGatewayProbeResult{
		OK:          true,
		StatusCode:  resp.StatusCode,
		LatencyMS:   latency,
		ModelsCount: len(list.Data),
		GatewayURL:  normalized,
	}
}

// sanitizeBootstrapConnectors strips the caller's raw API key from proxied MCP
// headers before persisting direct_session.json so credentials stay in keyring only.
func sanitizeBootstrapConnectors(in []DirectMCPConnector, apiKey string) []DirectMCPConnector {
	if len(in) == 0 {
		return in
	}
	out := make([]DirectMCPConnector, len(in))
	copy(out, in)
	trimmedKey := strings.TrimSpace(apiKey)
	for i := range out {
		if len(out[i].Headers) == 0 {
			continue
		}
		var cleaned map[string]string
		for k, v := range out[i].Headers {
			if trimmedKey != "" && (strings.Contains(v, trimmedKey) || (out[i].Proxied && strings.EqualFold(strings.TrimSpace(k), "Authorization"))) {
				continue
			}
			if cleaned == nil {
				cleaned = make(map[string]string, len(out[i].Headers))
			}
			cleaned[k] = v
		}
		out[i].Headers = cleaned
	}
	return out
}

// hydrateProxiedConnectorHeaders injects the live personal API key into proxied
// shared MCP connectors right before syncing client configs or exporting snippets.
func hydrateProxiedConnectorHeaders(connectors []ConnectorDescriptor, apiKey string) []ConnectorDescriptor {
	trimmedKey := strings.TrimSpace(apiKey)
	if len(connectors) == 0 || trimmedKey == "" {
		return connectors
	}
	out := make([]ConnectorDescriptor, len(connectors))
	copy(out, connectors)
	for i := range out {
		if !out[i].Proxied {
			continue
		}
		hdrs := maps.Clone(out[i].Headers)
		if hdrs == nil {
			hdrs = map[string]string{}
		}
		hdrs["Authorization"] = "Bearer " + trimmedKey
		out[i].Headers = hdrs
	}
	return out
}

// FormatMicroCNY formats micro-CNY (1 CNY = 1,000,000 micro_cny) into human-readable ¥ string.
func FormatMicroCNY(micro int64) string {
	val := float64(micro) / 1_000_000.0
	if micro != 0 && micro > -10_000 && micro < 10_000 {
		return fmt.Sprintf("¥%.4f", val)
	}
	return fmt.Sprintf("¥%.2f", val)
}
