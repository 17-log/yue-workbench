package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
)

// ClientExportProfile provides ready-to-copy or downloadable configuration snippets
// tailored to a specific AI coding or desktop client.
type ClientExportProfile struct {
	ID            string `json:"id"`
	Title         string `json:"title"`
	BaseURL       string `json:"base_url,omitempty"`
	ConfigPath    string `json:"config_path,omitempty"`
	ConfigSnippet string `json:"config_snippet,omitempty"`
	MCPSnippet    string `json:"mcp_snippet,omitempty"`
	EnvBash       string `json:"env_bash,omitempty"`
	EnvPowerShell string `json:"env_powershell,omitempty"`
	Guide         string `json:"guide,omitempty"`
}

// ClientSetup contains ready-to-use OpenAI & Anthropic gateway, Skill, and MCP connector
// settings exported for third-party AI desktop or CLI clients (Claude Code, Codex,
// Qwen Code, OpenCode, Cursor, Cherry Studio, etc.).
type ClientSetup struct {
	PortalURL        string                         `json:"portal_url"`
	GatewayURL       string                         `json:"gateway_url"`
	AnthropicBaseURL string                         `json:"anthropic_base_url"`
	TenantName       string                         `json:"tenant_name,omitempty"`
	DefaultModel     string                         `json:"default_model,omitempty"`
	Models           []string                       `json:"models"`
	APIKey           string                         `json:"api_key,omitempty"`
	APIKeyExpires    string                         `json:"api_key_expires_at,omitempty"`
	Connectors       []ConnectorDescriptor          `json:"connectors"`
	Skills           []EnterpriseSkillSummary       `json:"skills"`
	EnvBash          string                         `json:"env_bash"`
	EnvPowerShell    string                         `json:"env_powershell"`
	MCPConfigJSON    string                         `json:"mcp_config_json"`
	Clients          map[string]ClientExportProfile `json:"clients,omitempty"`
}

func deriveAnthropicBaseURL(gatewayURL string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(gatewayURL), "/")
	if trimmed == "" {
		return ""
	}
	if strings.HasSuffix(trimmed, "/v1") {
		return strings.TrimSuffix(trimmed, "/v1")
	}
	if strings.HasSuffix(trimmed, "/gateway") {
		return trimmed
	}
	return trimmed + "/gateway"
}

// ExportClientSetup refreshes the device's model credential if needed and
// builds ready-to-paste configurations for universal OpenAI/Anthropic clients.
func (a *Agent) ExportClientSetup(ctx context.Context, includeKey bool) (ClientSetup, error) {
	return a.ExportClientSetupForModel(ctx, includeKey, "")
}

// ExportClientSetupForModel builds multi-client configuration snippets using an
// optional preferred model override.
func (a *Agent) ExportClientSetupForModel(ctx context.Context, includeKey bool, preferredModel string) (ClientSetup, error) {
	devToken, err := a.deviceToken()
	if err != nil {
		return ClientSetup{}, err
	}
	p, err := a.policy(ctx, devToken)
	if err != nil {
		return ClientSetup{}, err
	}
	if err := a.ensureModel(ctx, devToken); err != nil {
		return ClientSetup{}, err
	}
	gatewayURL := p.Gateway
	if gatewayURL == "" {
		gatewayURL = strings.TrimRight(a.State.Portal, "/") + "/gateway/v1"
	}
	if a.State.ApprovedGateway == "" {
		a.State.ApprovedGateway = gatewayURL
		_ = a.save()
	}
	modelToken, err := a.loadToken(a.State.Device, "model")
	if err != nil {
		return ClientSetup{}, errors.New("MODEL_CREDENTIAL_MISSING: 请先同步设备以获取模型凭证")
	}

	models := fetchGatewayModels(ctx, a.Client, gatewayURL, modelToken)
	connectors, connErr := a.RefreshConnectors(ctx)
	if connErr != nil && connectors == nil {
		connectors = []ConnectorDescriptor{}
	}
	connectors = filterMCPConnectors(connectors)
	skills := a.ListEnterpriseSkills()

	defaultModel := strings.TrimSpace(preferredModel)
	if defaultModel != "" && len(models) > 0 && !slices.Contains(models, defaultModel) {
		// Allow explicit override if gateway list was empty, otherwise keep valid choice.
		defaultModel = strings.TrimSpace(preferredModel)
	}
	if defaultModel == "" {
		if len(models) > 0 {
			defaultModel = models[0]
		} else if p.Model != "" && p.Model != "yue-unconfigured" {
			defaultModel = p.Model
		}
	}

	tenantName := ""
	if a.State.ImportedProfile != nil {
		tenantName = a.State.ImportedProfile.TenantName
	}

	displayKey := "<点击显示或运行 YUE-Workbench client-config 获取>"
	if includeKey {
		displayKey = modelToken
	}

	return buildClientSetupPayload(
		a.State.Portal,
		gatewayURL,
		tenantName,
		defaultModel,
		models,
		displayKey,
		includeKey,
		modelToken,
		a.State.ModelExpiry,
		connectors,
		skills,
		a.LoadConnectorEnv(),
	), nil
}

func buildClientSetupPayload(
	portalURL, gatewayURL, tenantName, defaultModel string,
	models []string,
	displayKey string,
	includeKey bool,
	rawToken string,
	expiry time.Time,
	connectors []ConnectorDescriptor,
	skills []EnterpriseSkillSummary,
	connEnv map[string]map[string]string,
) ClientSetup {
	anthropicBaseURL := deriveAnthropicBaseURL(gatewayURL)
	if models == nil {
		models = []string{}
	}
	connectors = filterMCPConnectors(connectors)
	if skills == nil {
		skills = []EnterpriseSkillSummary{}
	}

	var envBash strings.Builder
	fmt.Fprintf(&envBash, "export OPENAI_BASE_URL=%q\n", gatewayURL)
	fmt.Fprintf(&envBash, "export OPENAI_API_KEY=%q\n", displayKey)
	if defaultModel != "" {
		fmt.Fprintf(&envBash, "export OPENAI_MODEL=%q\n", defaultModel)
	}

	var envPS strings.Builder
	fmt.Fprintf(&envPS, "$env:OPENAI_BASE_URL = %q\n", gatewayURL)
	fmt.Fprintf(&envPS, "$env:OPENAI_API_KEY = %q\n", displayKey)
	if defaultModel != "" {
		fmt.Fprintf(&envPS, "$env:OPENAI_MODEL = %q\n", defaultModel)
	}

	genericMCP := buildMCPMapForClient("generic", connectors, connEnv)
	mcpRaw, _ := json.MarshalIndent(map[string]any{"mcpServers": genericMCP}, "", "  ")

	clients := buildSixClientProfiles(gatewayURL, anthropicBaseURL, tenantName, defaultModel, models, displayKey, connectors, connEnv)

	var expiresStr string
	if !expiry.IsZero() {
		expiresStr = expiry.UTC().Format(time.RFC3339)
	}

	setup := ClientSetup{
		PortalURL:        portalURL,
		GatewayURL:       gatewayURL,
		AnthropicBaseURL: anthropicBaseURL,
		TenantName:       tenantName,
		DefaultModel:     defaultModel,
		Models:           models,
		APIKeyExpires:    expiresStr,
		Connectors:       connectors,
		Skills:           skills,
		EnvBash:          envBash.String(),
		EnvPowerShell:    envPS.String(),
		MCPConfigJSON:    string(mcpRaw),
		Clients:          clients,
	}
	if includeKey {
		setup.APIKey = rawToken
	}
	return setup
}

func buildStdioEnvMap(keys []string, personal map[string]string, syntax string) map[string]string {
	if len(keys) == 0 {
		return nil
	}
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		if v := strings.TrimSpace(personal[k]); v != "" {
			out[k] = v
			continue
		}
		switch syntax {
		case "opencode":
			out[k] = "{env:" + k + "}"
		default:
			out[k] = "${" + k + "}"
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func buildMCPMapForClient(clientID string, connectors []ConnectorDescriptor, connEnv map[string]map[string]string) map[string]any {
	out := map[string]any{}
	for _, c := range connectors {
		if c.IsCLITool() {
			continue
		}
		slug := strings.TrimSpace(c.Slug)
		if slug == "" {
			continue
		}
		personal := connEnv[slug]
		transport := strings.ToLower(strings.TrimSpace(c.Transport))
		switch clientID {
		case "claude_code":
			entry := map[string]any{}
			if transport == "stdio" {
				if strings.TrimSpace(c.Command) == "" {
					continue
				}
				entry["type"] = "stdio"
				entry["command"] = c.Command
				if len(c.Args) > 0 {
					entry["args"] = c.Args
				}
				if env := buildStdioEnvMap(c.EnvKeys, personal, "claude"); len(env) > 0 {
					entry["env"] = env
				}
			} else {
				if strings.TrimSpace(c.EndpointURL) == "" {
					continue
				}
				if transport == "sse" {
					entry["type"] = "sse"
				} else {
					entry["type"] = "http"
				}
				entry["url"] = c.EndpointURL
				if len(c.Headers) > 0 {
					entry["headers"] = c.Headers
				}
			}
			out[slug] = entry
		case "qwen_code", "gemini_cli":
			entry := map[string]any{}
			if transport == "stdio" {
				if strings.TrimSpace(c.Command) == "" {
					continue
				}
				entry["command"] = c.Command
				if len(c.Args) > 0 {
					entry["args"] = c.Args
				}
				if env := buildStdioEnvMap(c.EnvKeys, personal, "qwen"); len(env) > 0 {
					entry["env"] = env
				}
			} else {
				if strings.TrimSpace(c.EndpointURL) == "" {
					continue
				}
				if transport == "sse" {
					entry["url"] = c.EndpointURL
				} else {
					entry["httpUrl"] = c.EndpointURL
					entry["url"] = c.EndpointURL
				}
				if len(c.Headers) > 0 {
					entry["headers"] = c.Headers
				}
			}
			out[slug] = entry
		case "opencode":
			entry := map[string]any{"enabled": true}
			if transport == "stdio" {
				if strings.TrimSpace(c.Command) == "" {
					continue
				}
				cmdArr := make([]string, 0, 1+len(c.Args))
				cmdArr = append(cmdArr, c.Command)
				cmdArr = append(cmdArr, c.Args...)
				entry["type"] = "local"
				entry["command"] = cmdArr
				if env := buildStdioEnvMap(c.EnvKeys, personal, "opencode"); len(env) > 0 {
					entry["environment"] = env
				}
			} else {
				if strings.TrimSpace(c.EndpointURL) == "" {
					continue
				}
				entry["type"] = "remote"
				entry["url"] = c.EndpointURL
				if len(c.Headers) > 0 {
					entry["headers"] = c.Headers
				}
			}
			out[slug] = entry
		case "cursor":
			// Cursor expects {"url": "..."} (without "type": "streamable_http") for HTTP/SSE MCP servers.
			entry := map[string]any{}
			if transport == "stdio" {
				if strings.TrimSpace(c.Command) == "" {
					continue
				}
				entry["command"] = c.Command
				if len(c.Args) > 0 {
					entry["args"] = c.Args
				}
				if env := buildStdioEnvMap(c.EnvKeys, personal, "cursor"); len(env) > 0 {
					entry["env"] = env
				}
			} else {
				if strings.TrimSpace(c.EndpointURL) == "" {
					continue
				}
				entry["url"] = c.EndpointURL
				if len(c.Headers) > 0 {
					entry["headers"] = c.Headers
				}
			}
			out[slug] = entry
		case "cherry_studio":
			entry := map[string]any{"name": c.Name}
			if entry["name"] == "" {
				entry["name"] = slug
			}
			if transport == "stdio" {
				if strings.TrimSpace(c.Command) == "" {
					continue
				}
				entry["type"] = "stdio"
				entry["command"] = c.Command
				if len(c.Args) > 0 {
					entry["args"] = c.Args
				}
				if env := buildStdioEnvMap(c.EnvKeys, personal, "cherry"); len(env) > 0 {
					entry["env"] = env
				}
			} else {
				if strings.TrimSpace(c.EndpointURL) == "" {
					continue
				}
				if transport == "sse" {
					entry["type"] = "sse"
				} else {
					entry["type"] = "streamableHttp"
				}
				entry["baseUrl"] = c.EndpointURL
				entry["url"] = c.EndpointURL
				if len(c.Headers) > 0 {
					entry["headers"] = c.Headers
				}
			}
			out[slug] = entry
		default:
			entry := map[string]any{}
			if transport == "stdio" {
				if strings.TrimSpace(c.Command) == "" {
					continue
				}
				entry["command"] = c.Command
				if len(c.Args) > 0 {
					entry["args"] = c.Args
				}
				if env := buildStdioEnvMap(c.EnvKeys, personal, "generic"); len(env) > 0 {
					entry["env"] = env
				}
			} else {
				if strings.TrimSpace(c.EndpointURL) == "" {
					continue
				}
				entry["url"] = c.EndpointURL
				entry["type"] = c.Transport
				if len(c.Headers) > 0 {
					entry["headers"] = c.Headers
				}
			}
			out[slug] = entry
		}
	}
	return out
}

func geminiEnv(gatewayURL, key, model string) map[string]any {
	env := map[string]any{
		"GEMINI_API_BASE_URL": gatewayURL, "GEMINI_API_KEY": key,
		"OPENAI_BASE_URL": gatewayURL, "OPENAI_API_KEY": key,
	}
	if model != "" {
		env["GEMINI_MODEL"] = model
	}
	return env
}

func buildSixClientProfiles(
	gatewayURL, anthropicBaseURL, tenantName, defaultModel string,
	models []string,
	displayKey string,
	connectors []ConnectorDescriptor,
	connEnv map[string]map[string]string,
) map[string]ClientExportProfile {
	providerLabel := gatewayProviderDisplayName(tenantName)

	// 1. Claude Code
	claudeEnv := map[string]string{
		"ANTHROPIC_BASE_URL":   anthropicBaseURL,
		"ANTHROPIC_AUTH_TOKEN": displayKey,
	}
	var claudeBash, claudePS strings.Builder
	fmt.Fprintf(&claudeBash, "export ANTHROPIC_BASE_URL=%q\nexport ANTHROPIC_AUTH_TOKEN=%q\n", anthropicBaseURL, displayKey)
	fmt.Fprintf(&claudePS, "$env:ANTHROPIC_BASE_URL = %q\n$env:ANTHROPIC_AUTH_TOKEN = %q\n", anthropicBaseURL, displayKey)
	if defaultModel != "" {
		claudeEnv["ANTHROPIC_MODEL"] = defaultModel
		fmt.Fprintf(&claudeBash, "export ANTHROPIC_MODEL=%q\n", defaultModel)
		fmt.Fprintf(&claudePS, "$env:ANTHROPIC_MODEL = %q\n", defaultModel)
	}
	claudeSettingsJSON, _ := json.MarshalIndent(map[string]any{"env": claudeEnv}, "", "  ")
	claudeMCPJSON, _ := json.MarshalIndent(map[string]any{
		"mcpServers": buildMCPMapForClient("claude_code", connectors, connEnv),
	}, "", "  ")

	// 2. Codex
	codexDoc := map[string]any{
		"model_provider": "yue",
		"model_providers": map[string]any{
			"yue": map[string]any{
				"name":                 providerLabel,
				"base_url":             gatewayURL,
				"wire_api":             "responses",
				"requires_openai_auth": false,
				"supports_websockets":  false,
				"http_headers": map[string]any{
					"Authorization": "Bearer " + displayKey,
				},
			},
		},
	}
	if defaultModel != "" {
		codexDoc["model"] = defaultModel
	}
	if len(connectors) > 0 {
		mcpTbl := map[string]any{}
		for _, c := range connectors {
			if tbl := codexMCPServerTable(c, connEnv[c.Slug]); tbl != nil {
				mcpTbl[c.Slug] = tbl
			}
		}
		if len(mcpTbl) > 0 {
			codexDoc["mcp_servers"] = mcpTbl
		}
	}
	codexTOML, _ := toml.Marshal(codexDoc)

	// 3. Qwen Code
	qwenSettings := map[string]any{
		"OPENAI_BASE_URL": gatewayURL,
		"OPENAI_API_KEY":  displayKey,
		"env": map[string]any{
			"OPENAI_BASE_URL": gatewayURL,
			"OPENAI_API_KEY":  displayKey,
		},
		"mcpServers": buildMCPMapForClient("qwen_code", connectors, connEnv),
	}
	var qwenBash, qwenPS strings.Builder
	fmt.Fprintf(&qwenBash, "export OPENAI_BASE_URL=%q\nexport OPENAI_API_KEY=%q\n", gatewayURL, displayKey)
	fmt.Fprintf(&qwenPS, "$env:OPENAI_BASE_URL = %q\n$env:OPENAI_API_KEY = %q\n", gatewayURL, displayKey)
	if defaultModel != "" {
		qwenSettings["OPENAI_MODEL"] = defaultModel
		qwenSettings["env"].(map[string]any)["OPENAI_MODEL"] = defaultModel
		fmt.Fprintf(&qwenBash, "export OPENAI_MODEL=%q\n", defaultModel)
		fmt.Fprintf(&qwenPS, "$env:OPENAI_MODEL = %q\n", defaultModel)
	}
	qwenJSON, _ := json.MarshalIndent(qwenSettings, "", "  ")

	// 4. OpenCode
	openCodeModels := map[string]any{}
	for _, m := range models {
		if m != "" {
			openCodeModels[m] = map[string]any{"name": m}
		}
	}
	if defaultModel != "" && openCodeModels[defaultModel] == nil {
		openCodeModels[defaultModel] = map[string]any{"name": defaultModel}
	}
	openCodeDoc := map[string]any{
		"$schema": "https://opencode.ai/config.json",
		"provider": map[string]any{
			"yue": map[string]any{
				"npm":  "@ai-sdk/openai-compatible",
				"name": providerLabel,
				"options": map[string]any{
					"baseURL": gatewayURL,
					"apiKey":  displayKey,
				},
				"models": openCodeModels,
			},
		},
	}
	if defaultModel != "" {
		openCodeDoc["model"] = "yue/" + defaultModel
	}
	if mcpMap := buildMCPMapForClient("opencode", connectors, connEnv); len(mcpMap) > 0 {
		openCodeDoc["mcp"] = mcpMap
	}
	openCodeJSON, _ := json.MarshalIndent(openCodeDoc, "", "  ")

	// 5. Cursor
	cursorMCPJSON, _ := json.MarshalIndent(map[string]any{
		"mcpServers": buildMCPMapForClient("cursor", connectors, connEnv),
	}, "", "  ")

	// 6. Cherry Studio
	cherryModels := make([]map[string]any, 0, max(1, len(models)))
	for _, m := range models {
		if m != "" {
			cherryModels = append(cherryModels, map[string]any{
				"id":       m,
				"name":     m,
				"provider": "yue",
			})
		}
	}
	if len(cherryModels) == 0 && defaultModel != "" {
		cherryModels = append(cherryModels, map[string]any{
			"id":       defaultModel,
			"name":     defaultModel,
			"provider": "yue",
		})
	}
	cherryDoc := map[string]any{
		"schema": "yue.cherrystudio.v1",
		"provider": map[string]any{
			"id":      "yue",
			"name":    providerLabel,
			"type":    "openai",
			"apiHost": gatewayURL,
			"apiKey":  displayKey,
			"enabled": true,
			"models":  cherryModels,
		},
		"mcpServers": buildMCPMapForClient("cherry_studio", connectors, connEnv),
	}
	cherryJSON, _ := json.MarshalIndent(cherryDoc, "", "  ")
	cherryMCPOnly, _ := json.MarshalIndent(map[string]any{
		"mcpServers": buildMCPMapForClient("cherry_studio", connectors, connEnv),
	}, "", "  ")

	geminiJSON, _ := json.MarshalIndent(map[string]any{
		"env":        geminiEnv(gatewayURL, displayKey, defaultModel),
		"mcpServers": buildMCPMapForClient("gemini_cli", connectors, connEnv),
	}, "", "  ")
	return map[string]ClientExportProfile{
		"gemini_cli": {
			ID: "gemini_cli", Title: "Gemini CLI", BaseURL: gatewayURL, ConfigPath: "~/.gemini/settings.json",
			ConfigSnippet: string(geminiJSON),
			Guide:         "合并网关和 MCP 设置，技能同步到 ~/.gemini/skills。",
		},
		"claude_code": {
			ID:            "claude_code",
			Title:         "Claude Code",
			BaseURL:       anthropicBaseURL,
			ConfigPath:    "~/.claude/settings.json & ~/.claude.json",
			ConfigSnippet: string(claudeSettingsJSON),
			MCPSnippet:    string(claudeMCPJSON),
			EnvBash:       claudeBash.String(),
			EnvPowerShell: claudePS.String(),
			Guide:         "支持一键写入 ~/.claude/settings.json（Anthropic 原生协议网关）、~/.claude.json（企业 MCP）及 ~/.claude/skills 企业技能，原配置按时间自动备份。",
		},
		"codex": {
			ID:            "codex",
			Title:         "Codex",
			BaseURL:       gatewayURL,
			ConfigPath:    "~/.codex/config.toml",
			ConfigSnippet: string(codexTOML),
			EnvBash:       fmt.Sprintf("export OPENAI_BASE_URL=%q\nexport OPENAI_API_KEY=%q\n", gatewayURL, displayKey),
			EnvPowerShell: fmt.Sprintf("$env:OPENAI_BASE_URL = %q\n$env:OPENAI_API_KEY = %q\n", gatewayURL, displayKey),
			Guide:         "支持一键合并写入 ~/.codex/config.toml（[model_providers.yue] + [mcp_servers.*]）并同步企业技能至 ~/.codex/skills。",
		},
		"qwen_code": {
			ID:            "qwen_code",
			Title:         "Qwen Code",
			BaseURL:       gatewayURL,
			ConfigPath:    "~/.qwen/settings.json",
			ConfigSnippet: string(qwenJSON),
			EnvBash:       qwenBash.String(),
			EnvPowerShell: qwenPS.String(),
			Guide:         "支持一键写入 ~/.qwen/settings.json（网关凭证与 MCP）并同步企业技能至 ~/.qwen/skills。",
		},
		"opencode": {
			ID:            "opencode",
			Title:         "OpenCode",
			BaseURL:       gatewayURL,
			ConfigPath:    "~/.config/opencode/opencode.json",
			ConfigSnippet: string(openCodeJSON),
			Guide:         "支持一键合并写入 ~/.config/opencode/opencode.json（provider.yue、已授权模型列表与远程/本地 MCP）。",
		},
		"cursor": {
			ID:            "cursor",
			Title:         "Cursor",
			BaseURL:       gatewayURL,
			ConfigPath:    "~/.cursor/mcp.json",
			ConfigSnippet: string(cursorMCPJSON),
			MCPSnippet:    string(cursorMCPJSON),
			Guide:         "点击「一键接入」自动写入 ~/.cursor/mcp.json（自动转换为 Cursor 兼容的 url 格式）；模型对话请在 Cursor Settings → Models 填入下方 Base URL 与 API Key。",
		},
		"cherry_studio": {
			ID:            "cherry_studio",
			Title:         "Cherry Studio",
			BaseURL:       gatewayURL,
			ConfigPath:    "YUE-CherryStudio-Profile.json",
			ConfigSnippet: string(cherryJSON),
			MCPSnippet:    string(cherryMCPOnly),
			Guide:         "可一键下载或复制企业供应商与 MCP 配置文件，在 Cherry Studio「设置 → 模型服务 → 添加自定义服务」填入 API 地址与密钥，并在「MCP 服务器 → 从 JSON 导入」粘贴 MCP 配置。",
		},
	}
}

func fetchGatewayModels(ctx context.Context, client *http.Client, gatewayURL, modelToken string) []string {
	if client == nil || gatewayURL == "" || modelToken == "" {
		return []string{}
	}
	cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, gatewayURL+"/models", nil)
	if err != nil {
		return []string{}
	}
	req.Header.Set("Authorization", "Bearer "+modelToken)
	resp, err := client.Do(req)
	if err != nil {
		return []string{}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return []string{}
	}
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 128<<10)).Decode(&list) != nil {
		return []string{}
	}
	out := make([]string, 0, len(list.Data))
	for _, item := range list.Data {
		if item.ID != "" {
			out = append(out, item.ID)
		}
	}
	return out
}
