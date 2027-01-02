package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/pelletier/go-toml/v2"
)

const multiClientLedgerFilename = "multi-client-sync.json"

// codexSkillsDir returns the single canonical user Codex skills root
// (~/.codex/skills by default, overridable via YUE_CODEX_SKILLS_DIR).
func codexSkillsDir(home string) string {
	if override := strings.TrimSpace(os.Getenv("YUE_CODEX_SKILLS_DIR")); override != "" {
		if override == "~" {
			return home
		}
		if strings.HasPrefix(override, "~/") || strings.HasPrefix(override, `~\`) {
			return filepath.Join(home, override[2:])
		}
		return filepath.Clean(override)
	}
	return filepath.Join(home, ".codex", "skills")
}

func codexSkillsDisplayPath(home string) string {
	if override := strings.TrimSpace(os.Getenv("YUE_CODEX_SKILLS_DIR")); override != "" {
		return override
	}
	return "~/.codex/skills/"
}

// gatewayProviderDisplayName resolves a clean configurable display label for
// Codex / OpenCode / Cherry Studio provider blocks (no hardcoded Chinese brand).
func gatewayProviderDisplayName(tenantName string) string {
	if envName := strings.TrimSpace(os.Getenv("YUE_GATEWAY_PROVIDER_NAME")); envName != "" {
		return envName
	}
	if name := strings.TrimSpace(tenantName); name != "" {
		return name
	}
	return "YUE AI Gateway"
}

var SupportedClientIDs = []string{
	"claude_code",
	"codex",
	"qwen_code",
	"opencode",
	"cursor",
	"gemini_cli",
	"cherry_studio",
}

// SyncCredentials holds resolved enterprise gateway, model, MCP, and skill metadata
// to apply across one or more local AI coding/desktop clients.
type SyncCredentials struct {
	GatewayURL       string
	AnthropicBaseURL string
	APIKey           string
	TenantName       string
	Model            string
	Models           []string
	Connectors       []ConnectorDescriptor
	Skills           []EnterpriseSkillSummary
	SkipSkillSync    bool
}

// ClientSyncStatus describes detection, gateway connection, backup, and synced asset state
// for a single local AI tool card in the cc-switch-style switcher UI.
type ClientSyncStatus struct {
	SkillSyncStatus string   `json:"skill_sync_status,omitempty"`
	ID              string   `json:"id"`
	Title           string   `json:"title"`
	Subtitle        string   `json:"subtitle"`
	Mode            string   `json:"mode"` // "sync" or "export"
	Detected        bool     `json:"detected"`
	DetectedReason  string   `json:"detected_reason,omitempty"`
	Connected       bool     `json:"connected"`
	HasBackup       bool     `json:"has_backup"`
	ConfigPaths     []string `json:"config_paths"`
	SupportsSkills  bool     `json:"supports_skills"`
	SupportsMCP     bool     `json:"supports_mcp"`
	SyncedModel     string   `json:"synced_model,omitempty"`
	SyncedSkills    int      `json:"synced_skills"`
	SyncedMCP       int      `json:"synced_mcp"`
	UpdatedAt       string   `json:"updated_at,omitempty"`
}

// MultiClientOverview aggregates all supported local AI tool statuses plus available skills & MCPs.
type MultiClientOverview struct {
	GatewayURL       string                       `json:"gateway_url"`
	AnthropicBaseURL string                       `json:"anthropic_base_url"`
	SelectedModel    string                       `json:"selected_model,omitempty"`
	Clients          []ClientSyncStatus           `json:"clients"`
	Skills           []EnterpriseSkillSummary     `json:"skills"`
	Connectors       []ConnectorDescriptor        `json:"connectors"`
	ConnectorEnv     map[string]map[string]string `json:"connector_env,omitempty"`
	PlatformOS       string                       `json:"platform_os"`
}

type syncedFileRecord struct {
	Path          string   `json:"path"`
	ExistedBefore bool     `json:"existed_before"`
	BackupPath    string   `json:"backup_path"`
	ResyncBackups []string `json:"resync_backups,omitempty"`
}

type syncedSkillRecord struct {
	Slug      string `json:"slug"`
	DestDir   string `json:"dest_dir"`
	HadBackup bool   `json:"had_backup"`
	BackupDir string `json:"backup_dir,omitempty"`
}

type syncClientRecord struct {
	CLIGrants     []string            `json:"cli_grants,omitempty"`
	Applied       bool                `json:"applied"`
	UpdatedAt     string              `json:"updated_at,omitempty"`
	Model         string              `json:"model,omitempty"`
	SyncedMCPKeys []string            `json:"synced_mcp_keys,omitempty"`
	Files         []syncedFileRecord  `json:"files,omitempty"`
	SkillDirs     []syncedSkillRecord `json:"skill_dirs,omitempty"`
}

type multiClientLedger struct {
	Schema        int                          `json:"schema"`
	SelectedModel string                       `json:"selected_model,omitempty"`
	Clients       map[string]*syncClientRecord `json:"clients"`
}

func (a *Agent) multiClientLedgerPath() string {
	return filepath.Join(a.Dir, multiClientLedgerFilename)
}

func (a *Agent) loadMultiClientLedger() multiClientLedger {
	ledger, _ := a.readMultiClientLedger()
	return ledger
}

// Writers must not overwrite the only record of original backups on a read error.
func (a *Agent) readMultiClientLedger() (multiClientLedger, error) {
	empty := multiClientLedger{Schema: 1, Clients: map[string]*syncClientRecord{}}
	var ledger multiClientLedger
	if err := readJSON(a.multiClientLedgerPath(), &ledger); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return empty, nil
		}
		return empty, err
	}
	if ledger.Schema != 1 {
		return empty, errors.New("无法识别客户端同步记录版本")
	}
	if ledger.Clients == nil {
		ledger.Clients = map[string]*syncClientRecord{}
	}
	return ledger, nil
}

func (a *Agent) saveMultiClientLedger(ledger multiClientLedger) error {
	ledger.Schema = 1
	if ledger.Clients == nil {
		ledger.Clients = map[string]*syncClientRecord{}
	}
	return writeJSON(a.multiClientLedgerPath(), ledger)
}

type clientPaths struct {
	detectDirs   []string
	detectFiles  []string
	detectBins   []string
	configFiles  []string
	displayPaths []string
	skillRoots   []string
}

func (a *Agent) pathsForClient(home, clientID string) clientPaths {
	switch clientID {
	case "claude_code":
		return clientPaths{
			detectDirs:   []string{filepath.Join(home, ".claude")},
			detectFiles:  []string{filepath.Join(home, ".claude.json")},
			detectBins:   []string{"claude"},
			configFiles:  []string{filepath.Join(home, ".claude", "settings.json"), filepath.Join(home, ".claude.json")},
			displayPaths: []string{"~/.claude/settings.json", "~/.claude.json", "~/.claude/skills/"},
			skillRoots:   []string{filepath.Join(home, ".claude", "skills")},
		}
	case "codex":
		return clientPaths{
			detectDirs:   []string{filepath.Join(home, ".codex")},
			detectFiles:  []string{filepath.Join(home, ".codex", "config.toml")},
			detectBins:   []string{"codex"},
			configFiles:  []string{filepath.Join(home, ".codex", "config.toml")},
			displayPaths: []string{"~/.codex/config.toml", codexSkillsDisplayPath(home)},
			skillRoots:   []string{codexSkillsDir(home)},
		}
	case "qwen_code":
		return clientPaths{
			detectDirs:   []string{filepath.Join(home, ".qwen")},
			detectFiles:  []string{filepath.Join(home, ".qwen", "settings.json")},
			detectBins:   []string{"qwen"},
			configFiles:  []string{filepath.Join(home, ".qwen", "settings.json")},
			displayPaths: []string{"~/.qwen/settings.json", "~/.qwen/skills/"},
			skillRoots:   []string{filepath.Join(home, ".qwen", "skills")},
		}
	case "opencode":
		return clientPaths{
			detectDirs:   []string{filepath.Join(home, ".config", "opencode")},
			detectFiles:  []string{filepath.Join(home, ".config", "opencode", "opencode.json")},
			detectBins:   []string{"opencode"},
			configFiles:  []string{filepath.Join(home, ".config", "opencode", "opencode.json")},
			displayPaths: []string{"~/.config/opencode/opencode.json", "~/.config/opencode/skills/"},
			skillRoots:   []string{filepath.Join(home, ".config", "opencode", "skills")},
		}
	case "cursor":
		dirs := []string{filepath.Join(home, ".cursor")}
		if runtime.GOOS == "darwin" {
			dirs = append(dirs, "/Applications/Cursor.app")
		}
		return clientPaths{
			detectDirs:   dirs,
			detectFiles:  []string{filepath.Join(home, ".cursor", "mcp.json")},
			detectBins:   []string{"cursor"},
			configFiles:  []string{filepath.Join(home, ".cursor", "mcp.json")},
			displayPaths: []string{"~/.cursor/mcp.json", "~/.cursor/skills/", "~/.cursor/rules/"},
			skillRoots:   []string{filepath.Join(home, ".cursor", "skills")},
		}
	case "gemini_cli":
		dir := filepath.Join(home, ".gemini")
		settings := filepath.Join(dir, "settings.json")
		return clientPaths{
			detectDirs: []string{dir}, detectFiles: []string{settings}, detectBins: []string{"gemini"},
			configFiles: []string{settings}, displayPaths: []string{"~/.gemini/settings.json", "~/.gemini/skills/"},
			skillRoots: []string{filepath.Join(dir, "skills")},
		}
	case "cherry_studio":
		cherryDir := filepath.Join(home, ".config", "CherryStudio")
		if runtime.GOOS == "darwin" {
			cherryDir = filepath.Join(home, "Library", "Application Support", "CherryStudio")
		} else if runtime.GOOS == "windows" {
			if strings.TrimSpace(a.HomeDir) != "" {
				cherryDir = filepath.Join(home, "AppData", "Roaming", "CherryStudio")
			} else if appData := os.Getenv("APPDATA"); appData != "" {
				cherryDir = filepath.Join(appData, "CherryStudio")
			}
		}
		profileFile := filepath.Join(cherryDir, "yue-enterprise-profile.json")
		return clientPaths{
			detectDirs:   []string{cherryDir},
			detectFiles:  []string{profileFile},
			configFiles:  []string{profileFile},
			displayPaths: []string{"Cherry Studio JSON 配置文件"},
		}
	default:
		return clientPaths{}
	}
}

func clientMeta(clientID string) (title, subtitle, mode string, supportsSkills bool) {
	switch clientID {
	case "claude_code":
		return "Claude Code", "终端编程助手 · Anthropic 原生协议网关 + MCP + 技能", "sync", true
	case "codex":
		return "Codex", "OpenAI 编程终端与桌面版 · 网关配置 + MCP + 技能", "sync", true
	case "qwen_code":
		return "Qwen Code", "通义千问命令行编程工具 · 网关配置 + MCP + 技能", "sync", true
	case "opencode":
		return "OpenCode", "开源多模型终端工具 · 自动同步已授权模型、MCP 与技能", "sync", true
	case "cursor":
		return "Cursor", "AI 代码编辑器 · 一键写入 MCP 与技能并复制网关配置", "sync", true
	case "gemini_cli":
		return "Gemini CLI", "Google 编程终端 · 网关配置 + MCP + 技能", "sync", true
	case "cherry_studio":
		return "Cherry Studio", "桌面对话与知识库客户端 · 一键导出或复制企业配置 JSON", "export", false
	default:
		return clientID, "", "export", false
	}
}

func filterMCPConnectors(connectors []ConnectorDescriptor) []ConnectorDescriptor {
	out := make([]ConnectorDescriptor, 0, len(connectors))
	for _, c := range connectors {
		if !c.IsCLITool() {
			out = append(out, c)
		}
	}
	return out
}

func maskSecretValue(v string) string {
	runes := []rune(v)
	n := len(runes)
	switch {
	case n == 0:
		return ""
	case n <= 4:
		return "****"
	case n <= 8:
		return "***" + string(runes[n-2:])
	case strings.HasPrefix(v, "sk-"):
		return "sk-***" + string(runes[n-4:])
	default:
		return string(runes[:2]) + "***" + string(runes[n-4:])
	}
}

func (a *Agent) maskedConnectorEnv() map[string]map[string]string {
	env := a.LoadConnectorEnv()
	for _, entries := range env {
		for k, v := range entries {
			entries[k] = maskSecretValue(v)
		}
	}
	return env
}

// InspectMultiClient inspects all supported AI clients on the local machine without mutating disk.
func (a *Agent) InspectMultiClient(ctx context.Context) (MultiClientOverview, error) {
	home, err := a.userHomeDir()
	if err != nil {
		return MultiClientOverview{}, err
	}
	ledger := a.loadMultiClientLedger()
	gatewayURL := a.State.ApprovedGateway
	if gatewayURL == "" && a.State.ImportedProfile != nil && a.State.ImportedProfile.GatewayURL != "" {
		gatewayURL = a.State.ImportedProfile.GatewayURL
	}
	if gatewayURL == "" && a.State.Portal != "" {
		gatewayURL = strings.TrimRight(a.State.Portal, "/") + "/gateway/v1"
	}
	selectedModel := ledger.SelectedModel
	if selectedModel == "" {
		selectedModel = a.State.DefaultModel
	}
	connectors := filterMCPConnectors(a.State.CachedConnectors)
	if ds, dsErr := a.LoadDirectSession(); dsErr == nil && ds.PortalURL != "" {
		if ds.GatewayURL != "" {
			gatewayURL = ds.GatewayURL
		} else {
			gatewayURL = strings.TrimRight(ds.PortalURL, "/") + "/gateway/v1"
		}
		if ds.SelectedModel != "" {
			selectedModel = ds.SelectedModel
		} else if selectedModel == "" {
			selectedModel = ds.DefaultModel
		}
		connectors = ds.EnabledConnectorDescriptors()
	}
	anthropicURL := deriveAnthropicBaseURL(gatewayURL)

	skills := a.ListEnterpriseSkills()
	// Diagnostic views do not need the request credentials used during sync.
	for i := range connectors {
		connectors[i].Headers = nil
	}

	statuses := make([]ClientSyncStatus, 0, len(SupportedClientIDs))
	for _, id := range SupportedClientIDs {
		statuses = append(statuses, a.inspectSingleClient(ctx, home, id, gatewayURL, anthropicURL, ledger.Clients[id]))
	}

	return MultiClientOverview{
		GatewayURL:       gatewayURL,
		AnthropicBaseURL: anthropicURL,
		SelectedModel:    selectedModel,
		Clients:          statuses,
		Skills:           skills,
		Connectors:       connectors,
		ConnectorEnv:     a.maskedConnectorEnv(),
		PlatformOS:       runtime.GOOS,
	}, nil
}

func (a *Agent) inspectSingleClient(ctx context.Context, home, clientID, gatewayURL, anthropicURL string, rec *syncClientRecord) ClientSyncStatus {
	title, subtitle, mode, supportsSkills := clientMeta(clientID)
	paths := a.pathsForClient(home, clientID)
	detected := false
	detectedReason := ""

	for _, d := range paths.detectDirs {
		if info, err := os.Stat(d); err == nil && info.IsDir() {
			detected = true
			detectedReason = "已检测到配置目录"
			break
		}
	}
	if !detected {
		for _, f := range paths.detectFiles {
			if info, err := os.Stat(f); err == nil && info.Mode().IsRegular() {
				detected = true
				detectedReason = "已检测到配置文件"
				break
			}
		}
	}
	// Only probe system PATH when using real OS home directory (keeps custom HomeDir tests hermetic).
	if !detected && strings.TrimSpace(a.HomeDir) == "" {
		for _, bin := range paths.detectBins {
			if _, err := exec.LookPath(bin); err == nil {
				detected = true
				detectedReason = "已检测到命令行程序"
				break
			}
		}
		if !detected && clientID == "codex" && a.version(ctx) != "" {
			detected = true
			detectedReason = "已安装受管运行包"
		}
	}

	hasBackup := rec != nil && rec.Applied
	if !hasBackup {
		for _, cf := range paths.configFiles {
			if firstConfigBackup(cf) != "" {
				hasBackup = true
				break
			}
		}
	}

	connected := a.checkClientConnected(home, clientID, gatewayURL, anthropicURL, rec)
	status := ClientSyncStatus{
		ID:             clientID,
		Title:          title,
		Subtitle:       subtitle,
		Mode:           mode,
		Detected:       detected,
		DetectedReason: detectedReason,
		Connected:      connected,
		HasBackup:      hasBackup,
		ConfigPaths:    paths.displayPaths,
		SupportsSkills: supportsSkills,
		SupportsMCP:    true,
	}
	if rec != nil {
		status.SyncedModel = rec.Model
		status.UpdatedAt = rec.UpdatedAt
		status.SyncedMCP = len(rec.SyncedMCPKeys)
	}
	var inventory syncClientRecord
	if rec != nil {
		inventory.SkillDirs = rec.SkillDirs
	}
	a.recordClientManagedSkills(home, clientID, &inventory)
	// Older ledger entries can predate readable YUE markers.
	if rec != nil {
		for _, sd := range rec.SkillDirs {
			if st, err := os.Lstat(sd.DestDir); err == nil && st.IsDir() && !linkedPath(home, sd.DestDir) {
				inventory.SkillDirs = append(inventory.SkillDirs, sd)
			}
		}
	}
	status.SyncedSkills = managedSkillCount(&inventory)
	if connected {
		if liveModel := a.readConfiguredClientModel(home, clientID); liveModel != "" {
			status.SyncedModel = liveModel
		}
	}
	return status
}

func (a *Agent) checkClientConnected(home, clientID, gatewayURL, anthropicURL string, rec *syncClientRecord) bool {
	if gatewayURL == "" && anthropicURL == "" {
		return false
	}
	switch clientID {
	case "claude_code":
		var doc map[string]any
		if readJSON(filepath.Join(home, ".claude", "settings.json"), &doc) != nil {
			return false
		}
		env, _ := doc["env"].(map[string]any)
		got, _ := env["ANTHROPIC_BASE_URL"].(string)
		return got != "" && strings.TrimRight(got, "/") == strings.TrimRight(anthropicURL, "/")
	case "codex":
		raw, err := atomRead(filepath.Join(home, ".codex", "config.toml"))
		if err != nil || len(raw) == 0 {
			return false
		}
		doc, err := decodeConfig(raw)
		if err != nil {
			return false
		}
		provName, _ := doc["model_provider"].(string)
		if provName != "yue" && provName != desktopProvider {
			return false
		}
		provs, _ := doc["model_providers"].(map[string]any)
		prov, _ := provs[provName].(map[string]any)
		base, _ := prov["base_url"].(string)
		return base != "" && strings.TrimRight(base, "/") == strings.TrimRight(gatewayURL, "/")
	case "qwen_code":
		var doc map[string]any
		if readJSON(filepath.Join(home, ".qwen", "settings.json"), &doc) != nil {
			return false
		}
		got, _ := doc["OPENAI_BASE_URL"].(string)
		if got == "" {
			if env, ok := doc["env"].(map[string]any); ok {
				got, _ = env["OPENAI_BASE_URL"].(string)
			}
		}
		return got != "" && strings.TrimRight(got, "/") == strings.TrimRight(gatewayURL, "/")
	case "opencode":
		var doc map[string]any
		if readJSON(filepath.Join(home, ".config", "opencode", "opencode.json"), &doc) != nil {
			return false
		}
		provs, _ := doc["provider"].(map[string]any)
		yue, _ := provs["yue"].(map[string]any)
		opts, _ := yue["options"].(map[string]any)
		base, _ := opts["baseURL"].(string)
		return base != "" && strings.TrimRight(base, "/") == strings.TrimRight(gatewayURL, "/")
	case "gemini_cli":
		var doc map[string]any
		if readJSON(filepath.Join(home, ".gemini", "settings.json"), &doc) != nil {
			return false
		}
		env, _ := doc["env"].(map[string]any)
		got, _ := env["GEMINI_API_BASE_URL"].(string)
		return got != "" && strings.TrimRight(got, "/") == strings.TrimRight(gatewayURL, "/")
	case "cursor":
		var expected []string
		if rec != nil {
			expected = rec.SyncedMCPKeys
		}
		if len(expected) == 0 {
			connectors := filterMCPConnectors(a.State.CachedConnectors)
			if session, err := a.LoadDirectSession(); err == nil {
				connectors = nil
				if session.IncludeMCPEnabled() {
					connectors = session.EnabledConnectorDescriptors()
				}
			}
			expected = collectMapKeys(buildMCPMapForClient("cursor", connectors, nil))
		}
		if len(expected) > 0 {
			var doc map[string]any
			if readJSON(filepath.Join(home, ".cursor", "mcp.json"), &doc) != nil {
				return false
			}
			servers, _ := doc["mcpServers"].(map[string]any)
			for _, slug := range expected {
				entry, _ := servers[slug].(map[string]any)
				cmd, _ := entry["command"].(string)
				uri, _ := entry["url"].(string)
				if isOfficeCLICommand(cmd) || (strings.TrimSpace(cmd) == "" && strings.TrimSpace(uri) == "") {
					return false
				}
			}
			return true
		}
		if rec != nil {
			for _, sd := range rec.SkillDirs {
				if info, err := os.Lstat(sd.DestDir); err == nil && info.IsDir() {
					return true
				}
			}
		}
		return false
	case "cherry_studio":
		paths := a.pathsForClient(home, "cherry_studio")
		if len(paths.configFiles) == 0 {
			return false
		}
		var doc map[string]any
		if readJSON(paths.configFiles[0], &doc) != nil {
			return false
		}
		prov, _ := doc["provider"].(map[string]any)
		host, _ := prov["apiHost"].(string)
		return host != "" && strings.TrimRight(host, "/") == strings.TrimRight(gatewayURL, "/")
	default:
		return false
	}
}

func (a *Agent) readConfiguredClientModel(home, clientID string) string {
	switch clientID {
	case "claude_code":
		var doc map[string]any
		if readJSON(filepath.Join(home, ".claude", "settings.json"), &doc) != nil {
			return ""
		}
		env, _ := doc["env"].(map[string]any)
		m, _ := env["ANTHROPIC_MODEL"].(string)
		return strings.TrimSpace(m)
	case "codex":
		raw, err := atomRead(filepath.Join(home, ".codex", "config.toml"))
		if err != nil || len(raw) == 0 {
			return ""
		}
		doc, err := decodeConfig(raw)
		if err != nil {
			return ""
		}
		m, _ := doc["model"].(string)
		return strings.TrimSpace(m)
	case "qwen_code":
		var doc map[string]any
		if readJSON(filepath.Join(home, ".qwen", "settings.json"), &doc) != nil {
			return ""
		}
		if m, _ := doc["OPENAI_MODEL"].(string); strings.TrimSpace(m) != "" {
			return strings.TrimSpace(m)
		}
		env, _ := doc["env"].(map[string]any)
		m, _ := env["OPENAI_MODEL"].(string)
		return strings.TrimSpace(m)
	case "opencode":
		var doc map[string]any
		if readJSON(filepath.Join(home, ".config", "opencode", "opencode.json"), &doc) != nil {
			return ""
		}
		m, _ := doc["model"].(string)
		return strings.TrimSpace(strings.TrimPrefix(m, "yue/"))
	case "gemini_cli":
		var doc map[string]any
		if readJSON(filepath.Join(home, ".gemini", "settings.json"), &doc) != nil {
			return ""
		}
		env, _ := doc["env"].(map[string]any)
		model, _ := env["GEMINI_MODEL"].(string)
		return strings.TrimSpace(model)
	case "cherry_studio":
		paths := a.pathsForClient(home, "cherry_studio")
		if len(paths.configFiles) == 0 {
			return ""
		}
		var doc map[string]any
		if readJSON(paths.configFiles[0], &doc) != nil {
			return ""
		}
		prov, _ := doc["provider"].(map[string]any)
		if models, ok := prov["models"].([]any); ok && len(models) > 0 {
			if first, ok := models[0].(map[string]any); ok {
				m, _ := first["id"].(string)
				return strings.TrimSpace(m)
			}
		}
		return ""
	default:
		return ""
	}
}

// ResolveSyncCredentials fetches fresh credentials/connectors/models when online,
// falling back gracefully to local cached state when offline.
func (a *Agent) ResolveSyncCredentials(ctx context.Context, preferredModel string) (SyncCredentials, error) {
	if a.Client != nil && a.State.Device != "" && a.State.Portal != "" {
		if setup, err := a.ExportClientSetupForModel(ctx, true, preferredModel); err == nil && setup.APIKey != "" {
			chosen := strings.TrimSpace(preferredModel)
			if chosen == "" {
				chosen = setup.DefaultModel
			}
			return SyncCredentials{
				GatewayURL:       setup.GatewayURL,
				AnthropicBaseURL: setup.AnthropicBaseURL,
				APIKey:           setup.APIKey,
				TenantName:       setup.TenantName,
				Model:            chosen,
				Models:           setup.Models,
				Connectors:       setup.Connectors,
				Skills:           setup.Skills,
			}, nil
		}
	}
	if a.State.Device == "" {
		return SyncCredentials{}, errors.New("DEVICE_NOT_BOUND: 请先连接企业工作台后再执行一键接入")
	}
	modelToken, err := a.loadToken(a.State.Device, "model")
	if err != nil || strings.TrimSpace(modelToken) == "" {
		return SyncCredentials{}, errors.New("MODEL_CREDENTIAL_MISSING: 无法读取模型凭证，请先点击「一键同步」")
	}
	gatewayURL := a.State.ApprovedGateway
	if gatewayURL == "" && a.State.Portal != "" {
		gatewayURL = strings.TrimRight(a.State.Portal, "/") + "/gateway/v1"
	}
	if gatewayURL == "" {
		return SyncCredentials{}, errors.New("MODEL_GATEWAY_UNCONFIGURED: 未找到企业网关地址")
	}
	chosen := strings.TrimSpace(preferredModel)
	if chosen == "" {
		chosen = a.State.DefaultModel
	}
	var models []string
	if chosen != "" {
		models = []string{chosen}
	}
	tenantName := ""
	if a.State.ImportedProfile != nil {
		tenantName = a.State.ImportedProfile.TenantName
	}
	return SyncCredentials{
		GatewayURL:       gatewayURL,
		AnthropicBaseURL: deriveAnthropicBaseURL(gatewayURL),
		APIKey:           modelToken,
		TenantName:       tenantName,
		Model:            chosen,
		Models:           models,
		Connectors:       a.State.CachedConnectors,
		Skills:           a.ListEnterpriseSkills(),
	}, nil
}

// ApplyClientSync resolves credentials and applies 1-click config, MCP, and skill sync to clientID.
func (a *Agent) ApplyClientSync(ctx context.Context, clientID, preferredModel string) (ClientSyncStatus, error) {
	creds, err := a.ResolveSyncCredentials(ctx, preferredModel)
	if err != nil {
		return ClientSyncStatus{}, err
	}
	return a.ApplyClientSyncWithCredentials(ctx, clientID, creds)
}

// ApplyAllDetectedClients applies 1-click sync to all locally detected sync-capable AI tools.
func (a *Agent) ApplyAllDetectedClients(ctx context.Context, preferredModel string) ([]ClientSyncStatus, error) {
	creds, err := a.ResolveSyncCredentials(ctx, preferredModel)
	if err != nil {
		return nil, err
	}
	overview, err := a.InspectMultiClient(ctx)
	if err != nil {
		return nil, err
	}
	var applied []ClientSyncStatus
	for _, st := range overview.Clients {
		if st.Mode != "sync" || !st.Detected {
			continue
		}
		updated, applyErr := a.ApplyClientSyncWithCredentials(ctx, st.ID, creds)
		if applyErr != nil {
			return applied, applyErr
		}
		applied = append(applied, updated)
	}
	return applied, nil
}

// ApplyClientSyncWithCredentials writes/merges client configuration, MCP servers, and skills
// with timestamped backups for safe 1-click restoration.
func (a *Agent) ApplyClientSyncWithCredentials(ctx context.Context, clientID string, creds SyncCredentials) (ClientSyncStatus, error) {
	if !slices.Contains(SupportedClientIDs, clientID) {
		return ClientSyncStatus{}, fmt.Errorf("UNSUPPORTED_CLIENT: 不支持的客户端标识 %s", clientID)
	}
	if strings.TrimSpace(creds.GatewayURL) == "" || strings.TrimSpace(creds.APIKey) == "" {
		return ClientSyncStatus{}, errors.New("SYNC_CREDENTIALS_INCOMPLETE: 缺少企业网关地址或模型凭证")
	}
	if creds.AnthropicBaseURL == "" {
		creds.AnthropicBaseURL = deriveAnthropicBaseURL(creds.GatewayURL)
	}
	home, err := a.userHomeDir()
	if err != nil {
		return ClientSyncStatus{}, err
	}

	ledger, err := a.readMultiClientLedger()
	if err != nil {
		return ClientSyncStatus{}, err
	}
	if creds.Model != "" {
		ledger.SelectedModel = creds.Model
	}
	rec := ledger.Clients[clientID]
	if rec == nil {
		rec = &syncClientRecord{}
	}
	connEnv := a.LoadConnectorEnv()
	providerLabel := gatewayProviderDisplayName(creds.TenantName)

	switch clientID {
	case "claude_code":
		if err := a.applyClaudeCode(home, creds, connEnv, rec); err != nil {
			return ClientSyncStatus{}, err
		}
	case "codex":
		if err := a.applyCodexClient(home, providerLabel, creds, connEnv, rec); err != nil {
			return ClientSyncStatus{}, err
		}
	case "qwen_code":
		if err := a.applyQwenCode(home, creds, connEnv, rec); err != nil {
			return ClientSyncStatus{}, err
		}
	case "opencode":
		if err := a.applyOpenCode(home, providerLabel, creds, connEnv, rec); err != nil {
			return ClientSyncStatus{}, err
		}
	case "cursor":
		if err := a.applyCursorClient(home, creds, connEnv, rec); err != nil {
			return ClientSyncStatus{}, err
		}
	case "gemini_cli":
		if err := a.applyGeminiCLI(home, creds, connEnv, rec); err != nil {
			return ClientSyncStatus{}, err
		}
	case "cherry_studio":
		if err := a.applyCherryStudio(home, providerLabel, creds, connEnv, rec); err != nil {
			return ClientSyncStatus{}, err
		}
	}

	rec.Applied = true
	rec.Model = creds.Model
	rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	ledger.Clients[clientID] = rec
	if err := a.saveMultiClientLedger(ledger); err != nil {
		return ClientSyncStatus{}, err
	}
	return a.inspectSingleClient(ctx, home, clientID, creds.GatewayURL, creds.AnthropicBaseURL, rec), nil
}

func (a *Agent) applyClaudeCode(home string, creds SyncCredentials, connEnv map[string]map[string]string, rec *syncClientRecord) error {
	// 1. ~/.claude/settings.json
	settingsPath := filepath.Join(home, ".claude", "settings.json")
	doc, err := readExistingJSONMap(settingsPath)
	if err != nil {
		return fmt.Errorf("无法解析 %s: %w", settingsPath, err)
	}
	envMap, ok := doc["env"].(map[string]any)
	if !ok {
		envMap = map[string]any{}
	}
	envMap["ANTHROPIC_BASE_URL"] = creds.AnthropicBaseURL
	envMap["ANTHROPIC_AUTH_TOKEN"] = creds.APIKey
	if creds.Model != "" {
		envMap["ANTHROPIC_MODEL"] = creds.Model
	}
	doc["env"] = envMap
	mergeClaudeRules(doc, rec)
	if err := backupAndWriteJSON(settingsPath, doc, rec); err != nil {
		return err
	}

	// 2. ~/.claude.json (mcpServers)
	claudeJSONPath := filepath.Join(home, ".claude.json")
	cDoc, err := readExistingJSONMap(claudeJSONPath)
	if err != nil {
		return fmt.Errorf("无法解析 %s: %w", claudeJSONPath, err)
	}
	newMCP := buildMCPMapForClient("claude_code", filterMCPConnectors(creds.Connectors), connEnv)
	mergeManagedMapKey(cDoc, "mcpServers", newMCP, rec)
	if err := backupAndWriteJSON(claudeJSONPath, cDoc, rec); err != nil {
		return err
	}

	// 3. ~/.claude/skills/<slug>
	if creds.SkipSkillSync {
		return nil
	}
	return a.syncSkillsIntoRoots("claude_code", creds.Skills, []string{filepath.Join(home, ".claude", "skills")}, rec)
}

func (a *Agent) applyCodexClient(home, providerLabel string, creds SyncCredentials, connEnv map[string]map[string]string, rec *syncClientRecord) error {
	cfgPath := filepath.Join(home, ".codex", "config.toml")
	raw, err := readRegularFileOptional(cfgPath)
	if err != nil {
		return err
	}
	doc := map[string]any{}
	if len(raw) > 0 {
		if err := toml.Unmarshal(raw, &doc); err != nil {
			return fmt.Errorf("无法解析 ~/.codex/config.toml（保留原文件未修改）: %w", err)
		}
	}
	if creds.Model != "" {
		doc["model"] = creds.Model
	}
	doc["model_provider"] = "yue"
	providers, ok := doc["model_providers"].(map[string]any)
	if !ok {
		providers = map[string]any{}
	}
	providers["yue"] = map[string]any{
		"name":                 providerLabel,
		"base_url":             creds.GatewayURL,
		"wire_api":             "responses",
		"requires_openai_auth": false,
		"supports_websockets":  false,
		"http_headers": map[string]any{
			"Authorization": "Bearer " + creds.APIKey,
		},
	}
	doc["model_providers"] = providers

	newMCP := map[string]any{}
	for _, c := range filterMCPConnectors(creds.Connectors) {
		if tbl := codexMCPServerTable(c, connEnv[c.Slug]); tbl != nil {
			newMCP[c.Slug] = tbl
		}
	}
	oldManaged := rec.SyncedMCPKeys
	mergeManagedMapKey(doc, "mcp_servers", newMCP, rec)
	encoded, err := patchCodexConfigTOML(raw, doc, creds.Model != "", slices.Concat(oldManaged, rec.SyncedMCPKeys))
	if err != nil {
		return err
	}
	if err := backupAndWriteBytes(cfgPath, encoded, rec); err != nil {
		return err
	}
	if _, err := updateCodexRules(home, false); err != nil {
		return err
	}

	if creds.SkipSkillSync {
		return nil
	}
	return a.syncSkillsIntoRoots("codex", creds.Skills, []string{codexSkillsDir(home)}, rec)
}

func (a *Agent) applyQwenCode(home string, creds SyncCredentials, connEnv map[string]map[string]string, rec *syncClientRecord) error {
	settingsPath := filepath.Join(home, ".qwen", "settings.json")
	doc, err := readExistingJSONMap(settingsPath)
	if err != nil {
		return fmt.Errorf("无法解析 %s: %w", settingsPath, err)
	}
	doc["OPENAI_BASE_URL"] = creds.GatewayURL
	doc["OPENAI_API_KEY"] = creds.APIKey
	if creds.Model != "" {
		doc["OPENAI_MODEL"] = creds.Model
	}
	envMap, ok := doc["env"].(map[string]any)
	if !ok {
		envMap = map[string]any{}
	}
	envMap["OPENAI_BASE_URL"] = creds.GatewayURL
	envMap["OPENAI_API_KEY"] = creds.APIKey
	if creds.Model != "" {
		envMap["OPENAI_MODEL"] = creds.Model
	}
	doc["env"] = envMap

	newMCP := buildMCPMapForClient("qwen_code", filterMCPConnectors(creds.Connectors), connEnv)
	mergeManagedMapKey(doc, "mcpServers", newMCP, rec)
	if err := backupAndWriteJSON(settingsPath, doc, rec); err != nil {
		return err
	}
	if creds.SkipSkillSync {
		return nil
	}
	return a.syncSkillsIntoRoots("qwen_code", creds.Skills, []string{filepath.Join(home, ".qwen", "skills")}, rec)
}

func (a *Agent) applyGeminiCLI(home string, creds SyncCredentials, connEnv map[string]map[string]string, rec *syncClientRecord) error {
	paths := a.pathsForClient(home, "gemini_cli")
	settings := paths.configFiles[0]
	doc, err := readExistingJSONMap(settings)
	if err != nil {
		return fmt.Errorf("无法解析 %s: %w", settings, err)
	}
	env, ok := doc["env"].(map[string]any)
	if !ok {
		env = map[string]any{}
	}
	maps.Copy(env, geminiEnv(creds.GatewayURL, creds.APIKey, creds.Model))
	doc["env"] = env
	mcp := buildMCPMapForClient("gemini_cli", filterMCPConnectors(creds.Connectors), connEnv)
	mergeManagedMapKey(doc, "mcpServers", mcp, rec)
	if err := backupAndWriteJSON(settings, doc, rec); err != nil {
		return err
	}
	if creds.SkipSkillSync {
		return nil
	}
	return a.syncSkillsIntoRoots("gemini_cli", creds.Skills, paths.skillRoots, rec)
}

func (a *Agent) applyOpenCode(home, providerLabel string, creds SyncCredentials, connEnv map[string]map[string]string, rec *syncClientRecord) error {
	cfgPath := filepath.Join(home, ".config", "opencode", "opencode.json")
	doc, err := readExistingJSONMap(cfgPath)
	if err != nil {
		return fmt.Errorf("无法解析 %s: %w", cfgPath, err)
	}
	if _, hasSchema := doc["$schema"]; !hasSchema {
		doc["$schema"] = "https://opencode.ai/config.json"
	}
	if creds.Model != "" {
		doc["model"] = "yue/" + creds.Model
	}
	modelsMap := map[string]any{}
	for _, m := range creds.Models {
		if m != "" {
			modelsMap[m] = map[string]any{"name": m}
		}
	}
	if creds.Model != "" && modelsMap[creds.Model] == nil {
		modelsMap[creds.Model] = map[string]any{"name": creds.Model}
	}
	providers, ok := doc["provider"].(map[string]any)
	if !ok {
		providers = map[string]any{}
	}
	providers["yue"] = map[string]any{
		"npm":  "@ai-sdk/openai-compatible",
		"name": providerLabel,
		"options": map[string]any{
			"baseURL": creds.GatewayURL,
			"apiKey":  creds.APIKey,
		},
		"models": modelsMap,
	}
	doc["provider"] = providers

	newMCP := buildMCPMapForClient("opencode", filterMCPConnectors(creds.Connectors), connEnv)
	mergeManagedMapKey(doc, "mcp", newMCP, rec)
	if err := backupAndWriteJSON(cfgPath, doc, rec); err != nil {
		return err
	}
	if creds.SkipSkillSync {
		return nil
	}
	return a.syncSkillsIntoRoots("opencode", creds.Skills, []string{filepath.Join(home, ".config", "opencode", "skills")}, rec)
}

func (a *Agent) applyCursorClient(home string, creds SyncCredentials, connEnv map[string]map[string]string, rec *syncClientRecord) error {
	mcpPath := filepath.Join(home, ".cursor", "mcp.json")
	doc, err := readExistingJSONMap(mcpPath)
	if err != nil {
		return fmt.Errorf("无法解析 %s: %w", mcpPath, err)
	}
	newMCP := buildMCPMapForClient("cursor", filterMCPConnectors(creds.Connectors), connEnv)
	mergeManagedMapKey(doc, "mcpServers", newMCP, rec)
	if doc["mcpServers"] == nil {
		doc["mcpServers"] = map[string]any{}
	}
	if err := backupAndWriteJSON(mcpPath, doc, rec); err != nil {
		return err
	}
	if creds.SkipSkillSync {
		return nil
	}
	return a.syncSkillsIntoRoots("cursor", creds.Skills, []string{filepath.Join(home, ".cursor", "skills")}, rec)
}

func (a *Agent) applyCherryStudio(home, providerLabel string, creds SyncCredentials, connEnv map[string]map[string]string, rec *syncClientRecord) error {
	paths := a.pathsForClient(home, "cherry_studio")
	if len(paths.configFiles) == 0 {
		return errors.New("CHERRY_PATH_UNAVAILABLE")
	}
	modelsList := make([]map[string]any, 0, max(1, len(creds.Models)))
	for _, m := range creds.Models {
		if m != "" {
			modelsList = append(modelsList, map[string]any{"id": m, "name": m, "provider": "yue"})
		}
	}
	if len(modelsList) == 0 && creds.Model != "" {
		modelsList = append(modelsList, map[string]any{"id": creds.Model, "name": creds.Model, "provider": "yue"})
	}
	doc := map[string]any{
		"schema": "yue.cherrystudio.v1",
		"provider": map[string]any{
			"id":      "yue",
			"name":    providerLabel,
			"type":    "openai",
			"apiHost": creds.GatewayURL,
			"apiKey":  creds.APIKey,
			"enabled": true,
			"models":  modelsList,
		},
		"mcpServers": buildMCPMapForClient("cherry_studio", filterMCPConnectors(creds.Connectors), connEnv),
	}
	rec.SyncedMCPKeys = collectMapKeys(doc["mcpServers"].(map[string]any))
	return backupAndWriteJSON(paths.configFiles[0], doc, rec)
}

func managedSkillCount(rec *syncClientRecord) int {
	slugs := map[string]bool{}
	for _, sd := range rec.SkillDirs {
		if sd.Slug != "" {
			slugs[sd.Slug] = true
		}
	}
	return len(slugs)
}

// Include tracked destinations outside the current roots (e.g. after a
// change to YUE_CODEX_SKILLS_DIR), but never traverse a linked directory.
func (a *Agent) clientSkillDirs(home, id string, rec *syncClientRecord) ([]syncedSkillRecord, error) {
	byPath := map[string]syncedSkillRecord{}
	for _, sd := range rec.SkillDirs {
		dir := filepath.Clean(sd.DestDir)
		if filepath.Base(dir) != sd.Slug || !validLocalSkillSlug(sd.Slug) {
			continue
		}
		sd.DestDir = dir
		byPath[dir] = sd
	}
	for _, root := range a.pathsForClient(home, id).skillRoots {
		if linkedPath(home, root) {
			continue
		}
		entries, err := readCleanupDirectory(root)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			dir := filepath.Join(root, e.Name())
			if _, ok := byPath[dir]; !ok && isManagedSkillMarkerDir(dir) {
				byPath[dir] = syncedSkillRecord{Slug: e.Name(), DestDir: dir}
			}
		}
	}
	var dirs []syncedSkillRecord
	for _, path := range slices.Sorted(maps.Keys(byPath)) {
		dirs = append(dirs, byPath[path])
	}
	return dirs, nil
}

func (a *Agent) recordClientManagedSkills(home, clientID string, rec *syncClientRecord) {
	dirs, err := a.clientSkillDirs(home, clientID, rec)
	if err != nil {
		return
	}
	rec.SkillDirs = nil
	for _, sd := range dirs {
		if linkedPath(home, sd.DestDir) {
			continue
		}
		m, _ := readLocalSkillMeta(sd.DestDir)
		if m == nil {
			continue
		}
		if m.BackupDir != "" {
			sd.HadBackup = true
			sd.BackupDir = m.BackupDir
		}
		rec.SkillDirs = append(rec.SkillDirs, sd)
	}
}

// RestoreClientSync restores the pre-YUE configuration (original backup) and removes YUE-synced skills for clientID.
func (a *Agent) RestoreClientSync(ctx context.Context, clientID string) (bool, ClientSyncStatus, error) {
	a.skillSyncMu.Lock()
	defer a.skillSyncMu.Unlock()
	if !slices.Contains(SupportedClientIDs, clientID) {
		return false, ClientSyncStatus{}, fmt.Errorf("UNSUPPORTED_CLIENT: 不支持的客户端标识 %s", clientID)
	}
	home, err := a.userHomeDir()
	if err != nil {
		return false, ClientSyncStatus{}, err
	}
	ledger, err := a.readMultiClientLedger()
	if err != nil {
		return false, ClientSyncStatus{}, err
	}
	rec := ledger.Clients[clientID]
	paths := a.pathsForClient(home, clientID)

	if rec == nil {
		rec = &syncClientRecord{}
	}
	handledPaths := map[string]bool{}
	for _, f := range rec.Files {
		handledPaths[filepath.Clean(f.Path)] = true
	}
	count, err := a.restoreClientConfigs(home, clientID, rec)
	if err != nil {
		return count > 0, ClientSyncStatus{}, err
	}
	result := CleanupResult{Config: count}
	err = a.restoreClientSkills(ctx, home, clientID, rec, &result)
	restoredAny := result.Config > 0 || result.Skills > 0
	if err != nil {
		return restoredAny, ClientSyncStatus{}, err
	}
	// Fallback: also restore timestamped or legacy backups on canonical client paths even if ledger was cleared.
	for _, cf := range paths.configFiles {
		cleanCF := filepath.Clean(cf)
		if handledPaths[cleanCF] || linkedPath(home, cleanCF) {
			continue
		}
		if bak := firstConfigBackup(cleanCF); bak != "" {
			changed, rErr := restoreSingleFile(cleanCF, bak, true)
			if rErr != nil {
				return restoredAny, ClientSyncStatus{}, rErr
			}
			if changed {
				restoredAny = true
			}
		}
	}

	if len(rec.SkillDirs) == 0 {
		delete(ledger.Clients, clientID)
	} else {
		ledger.Clients[clientID] = rec
	}
	if err := a.saveMultiClientLedger(ledger); err != nil {
		return restoredAny, ClientSyncStatus{}, err
	}

	gatewayURL := a.State.ApprovedGateway
	if gatewayURL == "" && a.State.Portal != "" {
		gatewayURL = strings.TrimRight(a.State.Portal, "/") + "/gateway/v1"
	}
	if ds, dsErr := a.LoadDirectSession(); dsErr == nil && ds.PortalURL != "" {
		if ds.GatewayURL != "" {
			gatewayURL = ds.GatewayURL
		} else {
			gatewayURL = strings.TrimRight(ds.PortalURL, "/") + "/gateway/v1"
		}
	}
	status := a.inspectSingleClient(ctx, home, clientID, gatewayURL, deriveAnthropicBaseURL(gatewayURL), nil)
	return restoredAny, status, nil
}

// refreshSyncedClientSkillsBestEffort refreshes enterprise skills for any client already synced via MultiClientSync.
func (a *Agent) refreshSyncedClientSkillsBestEffort() {
	ledger := a.loadMultiClientLedger()
	if len(ledger.Clients) == 0 {
		return
	}
	home, err := a.userHomeDir()
	if err != nil {
		return
	}
	skills := a.ListEnterpriseSkills()
	dirty := false
	for clientID, rec := range ledger.Clients {
		if rec == nil || !rec.Applied {
			continue
		}
		paths := a.pathsForClient(home, clientID)
		if len(paths.skillRoots) == 0 {
			continue
		}
		if a.syncSkillsIntoRoots(clientID, skills, paths.skillRoots, rec) == nil {
			rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			dirty = true
		}
	}
	if dirty {
		_ = a.saveMultiClientLedger(ledger)
	}
}

func mergeManagedMapKey(doc map[string]any, field string, nextEntries map[string]any, rec *syncClientRecord) {
	existing, ok := doc[field].(map[string]any)
	if !ok {
		existing = map[string]any{}
	} else {
		existing = maps.Clone(existing)
	}
	for _, oldKey := range rec.SyncedMCPKeys {
		if _, stillPresent := nextEntries[oldKey]; !stillPresent {
			delete(existing, oldKey)
		}
	}
	for k, v := range nextEntries {
		existing[k] = v
	}
	rec.SyncedMCPKeys = collectMapKeys(nextEntries)
	if len(existing) > 0 {
		doc[field] = existing
	} else if _, had := doc[field]; had {
		doc[field] = map[string]any{}
	}
}

func collectMapKeys(m map[string]any) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func readRegularFileOptional(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("目标路径非常规文件: %s", path)
	}
	return atomRead(path)
}

func readExistingJSONMap(path string) (map[string]any, error) {
	raw, err := readRegularFileOptional(path)
	if err != nil {
		return nil, err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return map[string]any{}, nil
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	if doc == nil {
		doc = map[string]any{}
	}
	return doc, nil
}

func backupAndWriteJSON(path string, doc map[string]any, rec *syncClientRecord) error {
	encoded, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	return backupAndWriteBytes(path, encoded, rec)
}

var configBackupName = regexp.MustCompile(`^[0-9]{8}-[0-9]{6}(-[0-9]+)?\.bak$`)

// Directory entries are sorted. The first timestamp is the pre-sync copy.
func firstConfigBackup(path string) string {
	if info, err := os.Lstat(path + ".yue.bak"); err == nil && info.Mode().IsRegular() {
		return path + ".yue.bak"
	}
	prefix := filepath.Base(path) + ".yue."
	entries, _ := os.ReadDir(filepath.Dir(path))
	var first string
	for _, entry := range entries {
		suffix, ok := strings.CutPrefix(entry.Name(), prefix)
		if !ok || !configBackupName.MatchString(suffix) {
			continue
		}
		if info, err := entry.Info(); err != nil || !info.Mode().IsRegular() {
			continue
		}
		if first == "" {
			first = suffix
		}
		// A suffix like -1 sorts before the unsuffixed .bak for the same second.
		if suffix == first[:15]+".bak" {
			first = suffix
			break
		}
	}
	if first == "" {
		return ""
	}
	return path + ".yue." + first
}

func writeConfigBackup(path string, original []byte) (string, error) {
	base := path + ".yue." + time.Now().Format("20060102-150405")
	for i := 0; ; i++ {
		name := base + ".bak"
		if i > 0 {
			name = fmt.Sprintf("%s-%d.bak", base, i)
		}
		f, err := os.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if _, err = f.Write(original); err == nil {
			err = f.Sync()
		}
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			_ = os.Remove(name)
			return "", err
		}
		syncDirectory(filepath.Dir(path))
		return name, nil
	}
}

func backupAndWriteBytes(path string, content []byte, rec *syncClientRecord) error {
	cleanPath := filepath.Clean(path)
	origBytes, err := readRegularFileOptional(cleanPath)
	if err != nil {
		return err
	}
	var bak string
	if origBytes != nil {
		bak, err = writeConfigBackup(cleanPath, origBytes)
		if err != nil {
			return err
		}
	}
	idx := slices.IndexFunc(rec.Files, func(f syncedFileRecord) bool { return filepath.Clean(f.Path) == cleanPath })
	if idx < 0 {
		rec.Files = append(rec.Files, syncedFileRecord{Path: cleanPath, ExistedBefore: origBytes != nil, BackupPath: bak})
	} else if bak != "" {
		rec.Files[idx].ResyncBackups = append(rec.Files[idx].ResyncBackups, bak)
	}
	return writeAtomic0600(cleanPath, content)
}

func writeAtomic0600(path string, content []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".yue-sync-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := replace(tmpName, path); err != nil {
		return err
	}
	syncDirectory(dir)
	return nil
}

func restoreSingleFile(path, bakPath string, existedBefore bool) (bool, error) {
	if bakPath != "" {
		bakBytes, err := readRegularFileOptional(bakPath)
		if err != nil {
			return false, err
		}
		if bakBytes != nil {
			if wErr := writeAtomic0600(path, bakBytes); wErr != nil {
				return false, wErr
			}
			if err := os.Remove(bakPath); err != nil {
				return true, err
			}
			syncDirectory(filepath.Dir(path))
			return true, nil
		}
	}
	if !existedBefore {
		if _, err := os.Lstat(path); err == nil {
			if rErr := os.Remove(path); rErr != nil && !errors.Is(rErr, os.ErrNotExist) {
				return false, rErr
			}
			syncDirectory(filepath.Dir(path))
			return true, nil
		}
	}
	return false, nil
}

func (a *Agent) externalSkillBackupDir(target, slug string) string {
	base := strings.TrimSpace(a.Dir)
	if base == "" {
		base = os.TempDir()
	}
	ts := time.Now().UTC().Format("20060102T150405.000000000Z")
	return filepath.Join(base, "skill-backups", target, slug+"-"+ts)
}

func isManagedSkillMarkerDir(dir string) bool {
	for _, marker := range []string{directSkillMetaFile, ".yue-managed.json"} {
		info, err := os.Lstat(filepath.Join(dir, marker))
		if err == nil && info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
			return true
		}
	}
	return false
}

func moveDirSafely(src, dst string) error {
	parent := filepath.Dir(dst)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	if _, err := os.Lstat(dst); err == nil {
		return os.ErrExist
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	// On different volumes, finish the entire private copy before publishing
	// it. A failed copy must never delete the source or merge into another tree.
	tmp, err := os.MkdirTemp(parent, ".yue-move-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := os.CopyFS(tmp, os.DirFS(src)); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	return os.RemoveAll(src)
}

func (a *Agent) syncSkillsIntoRoots(clientID string, skills []EnterpriseSkillSummary, roots []string, rec *syncClientRecord) error {
	a.skillSyncMu.Lock()
	defer a.skillSyncMu.Unlock()
	desiredSlugs := map[string]bool{}
	for _, sk := range skills {
		desiredSlugs[sk.Slug] = true
	}

	// Remove stale YUE-synced skills that are no longer in the enterprise skill set.
	var kept []syncedSkillRecord
	for _, prev := range rec.SkillDirs {
		m, _ := readLocalSkillMeta(prev.DestDir)
		// Direct portal skills and the built-in helper have separate update policies.
		if m != nil && (m.PortalURL != "" || m.BuiltinMeta || m.UpdateConflict) {
			kept = append(kept, prev)
			continue
		}
		if m != nil && !desiredSlugs[prev.Slug] && skillDirModified(prev.DestDir, *m) {
			if err := a.markConflict(prev.DestDir, clientID, m, nil); err != nil {
				return err
			}
			kept = append(kept, prev)
			continue
		}
		if desiredSlugs[prev.Slug] {
			kept = append(kept, prev)
			continue
		}
		if clientID == "cursor" {
			if err := removeCursorRule(prev.DestDir, prev.Slug); err != nil {
				return err
			}
		}
		if m != nil {
			if err := a.retireSkill(prev.DestDir, clientID, *m); err != nil {
				return err
			}
		}
		restoreSingleSkillDir(prev)
	}
	rec.SkillDirs = kept

	for _, rootDir := range roots {
		if strings.TrimSpace(rootDir) == "" {
			continue
		}
		if err := os.MkdirAll(rootDir, 0700); err != nil {
			return err
		}
		for _, sk := range skills {
			dest := filepath.Join(rootDir, sk.Slug)

			if !validLocalSkillSlug(sk.Slug) {
				return errSkillConflict
			}
			live, personal := readLocalSkillMeta(dest)
			if live != nil && (live.PortalURL != "" || (live.IgnoredVersion != "" && live.IgnoredVersion == sk.Version)) {
				continue
			}
			if personal && personalSlug.MatchString(sk.Slug) {
				continue
			}
			trackedIdx := slices.IndexFunc(rec.SkillDirs, func(r syncedSkillRecord) bool {
				return filepath.Clean(r.DestDir) == filepath.Clean(dest)
			})
			hadBackup := false
			bak := ""
			if trackedIdx >= 0 {
				hadBackup = rec.SkillDirs[trackedIdx].HadBackup
				bak = rec.SkillDirs[trackedIdx].BackupDir
			} else if info, err := os.Lstat(dest); err == nil {
				if info.Mode()&os.ModeSymlink != 0 {
					continue
				}
				if !isManagedSkillMarkerDir(dest) {
					// Move colliding personal skill OUT of live skills/ root into agent state backup dir.
					bak = a.externalSkillBackupDir(clientID, sk.Slug)
					if err := moveDirSafely(dest, bak); err != nil {
						return err
					}
					hadBackup = true
				}
			}
			meta := LocalSkillMeta{
				ManagedBy:   "yue-workbench",
				Slug:        sk.Slug,
				Name:        sk.Name,
				Version:     sk.Version,
				InstalledAt: time.Now().UTC().Format(time.RFC3339),
				BackupDir:   bak,
			}
			conflict, err := a.copySkillDirectoryTreeWithMeta(sk.Dir, dest, meta, sk.Summary, clientID)
			if conflict != nil {
				continue
			}
			if err != nil {
				if hadBackup && bak != "" && trackedIdx < 0 {
					_ = moveDirSafely(bak, dest)
				}
				return err
			}
			if clientID == "cursor" {
				if err := writeCursorRule(dest, sk.Slug, sk.Summary); err != nil {
					return err
				}
			}
			entry := syncedSkillRecord{
				Slug:      sk.Slug,
				DestDir:   dest,
				HadBackup: hadBackup,
				BackupDir: bak,
			}
			if trackedIdx >= 0 {
				rec.SkillDirs[trackedIdx] = entry
			} else {
				rec.SkillDirs = append(rec.SkillDirs, entry)
			}
		}
	}
	return nil
}

func restoreSingleSkillDir(sd syncedSkillRecord) bool {
	changed := false
	if m, _ := readLocalSkillMeta(sd.DestDir); m != nil && !m.UpdateConflict && !skillDirModified(sd.DestDir, *m) {
		if os.RemoveAll(sd.DestDir) == nil {
			changed = true
		}
	}
	if sd.HadBackup && sd.BackupDir != "" {
		if _, err := os.Lstat(sd.BackupDir); err == nil {
			if _, dstErr := os.Lstat(sd.DestDir); errors.Is(dstErr, os.ErrNotExist) {
				if moveDirSafely(sd.BackupDir, sd.DestDir) == nil {
					changed = true
				}
			}
		}
	}
	return changed
}

// ensureOpenAIYAMLInDir guarantees Codex's standard agents/openai.yaml exists
// in dir so Chinese/localized display names always render cleanly.
func ensureOpenAIYAMLInDir(dir, slug, displayName, summary string, connectors []string) error {
	target := filepath.Join(dir, filepath.FromSlash(skillpack.OpenAIYAMLPath))
	if info, err := os.Lstat(target); err == nil && info.Mode().IsRegular() {
		return nil
	}
	name := strings.TrimSpace(displayName)
	desc := strings.TrimSpace(summary)
	if name == "" || desc == "" {
		if rawMD, err := os.ReadFile(filepath.Join(dir, "SKILL.md")); err == nil {
			if fm, body, _, pErr := skillpack.ParseSkillMarkdown(rawMD); pErr == nil {
				if name == "" {
					for _, line := range strings.Split(body, "\n") {
						t := strings.TrimSpace(line)
						if strings.HasPrefix(t, "#") {
							name = strings.TrimSpace(strings.TrimLeft(t, "#"))
							break
						}
					}
				}
				if name == "" {
					name = fm.Name
				}
				if desc == "" {
					desc = fm.Description
				}
			}
		}
	}
	if name == "" {
		name = slug
	}
	if desc == "" {
		desc = name
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	return os.WriteFile(target, skillpack.BuildOpenAIYAML(name, desc, "", connectors), 0o600)
}
