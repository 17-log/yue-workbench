package management

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

func setupToken(raw string) string {
	token := strings.TrimSpace(raw)
	if !strings.HasPrefix(token, personalKeyPrefix) || strings.ContainsAny(token, "\r\n\"'\\") || len(token) > 200 {
		return "<YOUR_YUE_API_KEY>"
	}
	return token
}

func (s *Server) clientSetup(w http.ResponseWriter, r *http.Request, i Identity) error {
	return s.writeClientSetup(w, r, i, r.URL.Query().Get("model"), setupToken(""))
}

func (s *Server) clientSetupPost(w http.ResponseWriter, r *http.Request, i Identity) error {
	var input struct {
		Model string `json:"model"`
		Token string `json:"token"`
	}
	if err := decode(w, r, &input); err != nil {
		return err
	}
	return s.writeClientSetup(w, r, i, input.Model, setupToken(input.Token))
}

func (s *Server) writeClientSetup(w http.ResponseWriter, r *http.Request, i Identity, model, token string) error {
	if !deploymentParticipant(i) {
		return denied
	}
	ctx := r.Context()
	grants, err := s.readModelGrant(ctx, s.DB, i.Tenant, i.Member)
	if err != nil {
		return err
	}
	registered, err := s.registeredModelsForTenant(ctx, s.DB, i.Tenant)
	if err != nil {
		return err
	}

	available := make([]string, 0, len(registered))
	routeLimits := make(map[string][2]int64, len(registered))
	routeDisplays := make(map[string]string, len(registered))
	for _, route := range registered {
		if slices.Contains(grants.Effective, makeModelID(route.Name)) {
			available = append(available, route.Name)
			routeLimits[route.Name] = [2]int64{route.InputLimit, route.OutputLimit}
			routeDisplays[route.Name] = route.Display
		}
	}

	requestedModel := strings.TrimSpace(model)
	recommended := "deepseek-chat"
	if requestedModel != "" && (slices.Contains(available, requestedModel) || len(available) == 0) {
		recommended = requestedModel
	} else if len(available) > 0 {
		recommended = available[0]
	}

	gatewayOrigin := strings.TrimRight(s.Config.GatewayURL, "/")
	if gatewayOrigin == "" {
		gatewayOrigin = strings.TrimRight(s.Config.PublicURL, "/")
	}
	gatewayBaseURL := gatewayOrigin + "/gateway/v1"
	anthropicBaseURL := gatewayOrigin + "/gateway"

	views, err := s.connectorViews(r, i, false, token)
	if err != nil {
		return err
	}
	connectors := views.MCP
	mcpStandardJSON := formatMCPServersJSON(connectors, "http")
	mcpStreamableJSON := formatMCPServersJSON(connectors, "streamable_http")

	// 1. Claude Code
	claudeSettingsMap := map[string]any{
		"env": map[string]string{
			"ANTHROPIC_BASE_URL":   anthropicBaseURL,
			"ANTHROPIC_AUTH_TOKEN": token,
			"ANTHROPIC_MODEL":      recommended,
		},
	}
	claudeSettingsRaw, _ := json.MarshalIndent(claudeSettingsMap, "", "  ")
	claudeShell := fmt.Sprintf("export ANTHROPIC_BASE_URL=%q\nexport ANTHROPIC_AUTH_TOKEN=%q\nexport ANTHROPIC_MODEL=%q",
		anthropicBaseURL, token, recommended)
	claudePS := fmt.Sprintf("$env:ANTHROPIC_BASE_URL = %q\n$env:ANTHROPIC_AUTH_TOKEN = %q\n$env:ANTHROPIC_MODEL = %q",
		anthropicBaseURL, token, recommended)
	claudeSetupBash := oneClickBashWriteFile("$HOME/.claude", "settings.json", string(claudeSettingsRaw), "Claude Code")
	claudeSetupPS := oneClickPSWriteFile(".claude", "settings.json", string(claudeSettingsRaw), "Claude Code")

	// 2. Codex
	codexTOML := formatCodexTOML(i.TenantName, gatewayBaseURL, recommended, "", connectors)
	codexDirectTOML := formatCodexTOML(i.TenantName, gatewayBaseURL, recommended, token, connectors)
	codexShell := fmt.Sprintf("export YUE_API_KEY=%q\nexport OPENAI_BASE_URL=%q\nexport OPENAI_API_KEY=%q",
		token, gatewayBaseURL, token)
	codexPS := fmt.Sprintf("$env:YUE_API_KEY = %q\n$env:OPENAI_BASE_URL = %q\n$env:OPENAI_API_KEY = %q",
		token, gatewayBaseURL, token)
	codexSetupBash := oneClickBashWriteFile("$HOME/.codex", "config.toml", codexDirectTOML, "Codex")
	codexSetupPS := oneClickPSWriteFile(".codex", "config.toml", codexDirectTOML, "Codex")

	// 3. Qwen Code
	qwenShell := fmt.Sprintf("export OPENAI_BASE_URL=%q\nexport OPENAI_API_KEY=%q\nexport OPENAI_MODEL=%q",
		gatewayBaseURL, token, recommended)
	qwenPS := fmt.Sprintf("$env:OPENAI_BASE_URL = %q\n$env:OPENAI_API_KEY = %q\n$env:OPENAI_MODEL = %q",
		gatewayBaseURL, token, recommended)
	qwenSettings := map[string]any{
		"env": map[string]string{
			"OPENAI_BASE_URL": gatewayBaseURL,
			"OPENAI_API_KEY":  token,
			"OPENAI_MODEL":    recommended,
		},
	}
	if len(connectors) > 0 {
		var parsed map[string]any
		if json.Unmarshal([]byte(mcpStandardJSON), &parsed) == nil {
			qwenSettings["mcpServers"] = parsed["mcpServers"]
		}
	}
	qwenSettingsRaw, _ := json.MarshalIndent(qwenSettings, "", "  ")
	qwenSetupBash := oneClickBashWriteFile("$HOME/.qwen", "settings.json", string(qwenSettingsRaw), "Qwen Code")
	qwenSetupPS := oneClickPSWriteFile(".qwen", "settings.json", string(qwenSettingsRaw), "Qwen Code")

	// 4. OpenCode
	opencodeModels := map[string]any{}
	modelListForOpenCode := available
	if len(modelListForOpenCode) == 0 {
		modelListForOpenCode = []string{recommended}
	}
	for _, mName := range modelListForOpenCode {
		limits := routeLimits[mName]
		if limits[0] <= 0 {
			limits[0] = 128000
		}
		if limits[1] <= 0 {
			limits[1] = 8192
		}
		disp := routeDisplays[mName]
		if disp == "" {
			disp = mName
		}
		opencodeModels[mName] = map[string]any{
			"name": disp,
			"limit": map[string]int64{
				"context": limits[0],
				"output":  limits[1],
			},
		}
	}
	opencodeCfg := map[string]any{
		"$schema": "https://opencode.ai/config.json",
		"model":   "yue/" + recommended,
		"provider": map[string]any{
			"yue": map[string]any{
				"npm":  "@ai-sdk/openai-compatible",
				"name": i.TenantName,
				"options": map[string]string{
					"baseURL": gatewayBaseURL,
					"apiKey":  token,
				},
				"models": opencodeModels,
			},
		},
	}
	opencodeRaw, _ := json.MarshalIndent(opencodeCfg, "", "  ")
	opencodeSetupBash := oneClickBashWriteFile("$HOME/.config/opencode", "opencode.json", string(opencodeRaw), "OpenCode")
	opencodeSetupPS := oneClickPSWriteFile(".config\\opencode", "opencode.json", string(opencodeRaw), "OpenCode")

	// 5. Cursor & 6. Cherry Studio
	modelSummary := recommended
	if len(available) > 0 {
		modelSummary = strings.Join(available, ", ")
	}
	cursorGuide := fmt.Sprintf("1. 打开 Cursor Settings → Models\n2. 开启 Override OpenAI Base URL，填入：%s\n3. 在 OpenAI API Key 填入个人密钥（%s）\n4. 添加自定义模型名称：%s\n5. 如需企业 MCP，将下方 JSON 保存到 ~/.cursor/mcp.json",
		gatewayBaseURL, token, modelSummary)
	cherryGuide := fmt.Sprintf("1. 打开 Cherry Studio → 设置 → 模型服务 → 添加「OpenAI」兼容服务\n2. API 地址填入：%s\n3. API 密钥填入：%s\n4. 点击「管理」即可自动拉取全部已授权模型（%s）\n5. 如需企业 MCP，在「MCP 服务器 → 从 JSON 导入」粘贴下方配置",
		gatewayBaseURL, token, modelSummary)

	directModels, _ := s.buildClientDirectModels(ctx, i.Tenant, registered, grants.Effective, nil)
	respond(w, http.StatusOK, map[string]any{
		"cli_tools": views.CLI, "mcp_connectors": connectors,
		"gateway_base_url":   gatewayBaseURL,
		"anthropic_base_url": anthropicBaseURL,
		"recommended_model":  recommended,
		"available_models":   available,
		"models":             directModels,
		"mcp_json":           mcpStandardJSON,
		"clients": map[string]any{
			"claude_code": map[string]any{
				"title":            "Claude Code",
				"shell":            claudeShell,
				"powershell":       claudePS,
				"setup_bash":       claudeSetupBash,
				"setup_powershell": claudeSetupPS,
				"settings_json":    string(claudeSettingsRaw),
				"mcp_json":         mcpStandardJSON,
			},
			"codex": map[string]any{
				"title":            "Codex",
				"config_toml":      codexTOML,
				"shell":            codexShell,
				"powershell":       codexPS,
				"setup_bash":       codexSetupBash,
				"setup_powershell": codexSetupPS,
			},
			"qwen_code": map[string]any{
				"title":            "Qwen Code",
				"shell":            qwenShell,
				"powershell":       qwenPS,
				"setup_bash":       qwenSetupBash,
				"setup_powershell": qwenSetupPS,
				"settings_json":    string(qwenSettingsRaw),
			},
			"opencode": map[string]any{
				"title":            "OpenCode",
				"opencode_json":    string(opencodeRaw),
				"shell":            qwenShell,
				"setup_bash":       opencodeSetupBash,
				"setup_powershell": opencodeSetupPS,
			},
			"cursor": map[string]any{
				"title":    "Cursor",
				"base_url": gatewayBaseURL,
				"guide":    cursorGuide,
				"mcp_json": mcpStandardJSON,
			},
			"cherry_studio": map[string]any{
				"title":    "Cherry Studio",
				"base_url": gatewayBaseURL,
				"guide":    cherryGuide,
				"mcp_json": mcpStreamableJSON,
			},
		},
	})
	return nil
}

func formatCodexTOML(tenantName, gatewayBaseURL, model, inlineToken string, connectors []connectorView) string {
	var b strings.Builder
	fmt.Fprintf(&b, "model = %q\nmodel_provider = \"yue\"\n\n[model_providers.yue]\nname = %q\nbase_url = %q\n",
		model, tenantName+" AI Gateway", gatewayBaseURL)
	if inlineToken != "" {
		fmt.Fprintf(&b, "wire_api = \"responses\"\nrequires_openai_auth = false\nsupports_websockets = false\nhttp_headers = { Authorization = %q }\n",
			"Bearer "+inlineToken)
	} else {
		fmt.Fprintf(&b, "env_key = \"YUE_API_KEY\"\nwire_api = \"responses\"\nrequires_openai_auth = false\nsupports_websockets = false\n")
	}
	for _, c := range connectors {
		enrichConnectorView(&c)
		if c.Kind != "mcp" {
			continue
		}
		fmt.Fprintf(&b, "\n[mcp_servers.%s]\n", c.Slug)
		if c.Transport == "stdio" {
			fmt.Fprintf(&b, "command = %q\n", c.Command)
			if len(c.Args) > 0 {
				fmt.Fprintf(&b, "args = %s\n", j(c.Args))
			}
			if len(c.EnvKeys) > 0 {
				keys := slices.Clone(c.EnvKeys)
				slices.Sort(keys)
				fmt.Fprintf(&b, "env_vars = %s\n", j(keys))
			}
		} else {
			fmt.Fprintf(&b, "url = %q\n", c.EndpointURL)
			if len(c.Headers) > 0 {
				keys := make([]string, 0, len(c.Headers))
				for k := range c.Headers {
					keys = append(keys, k)
				}
				slices.Sort(keys)
				pairs := make([]string, 0, len(keys))
				for _, k := range keys {
					pairs = append(pairs, fmt.Sprintf("%q = %q", k, c.Headers[k]))
				}
				fmt.Fprintf(&b, "http_headers = { %s }\n", strings.Join(pairs, ", "))
			}
		}
	}
	return b.String()
}

func oneClickBashWriteFile(dirExpr, filename, content, label string) string {
	target := dirExpr + "/" + filename
	trimmed := strings.TrimRight(content, "\n")
	return fmt.Sprintf("mkdir -p %s && { [ ! -f %s ] || [ -f %s.yue.bak ] || cp %s %s.yue.bak; } && cat <<'YUE_EOF' > %s\n%s\nYUE_EOF\necho \"✓ %s 已接入 YUE 企业网关（原配置已备份为 %s.yue.bak）\"",
		dirExpr, target, target, target, target, target, trimmed, label, filename)
}

func oneClickPSWriteFile(relDir, filename, content, label string) string {
	trimmed := strings.TrimRight(content, "\n")
	return fmt.Sprintf("$dir = Join-Path $HOME %q; New-Item -ItemType Directory -Force -Path $dir | Out-Null\n$cfg = Join-Path $dir %q; $bak = \"$cfg.yue.bak\"\nif ((Test-Path $cfg) -and -not (Test-Path $bak)) { Copy-Item $cfg $bak }\n$content = @'\n%s\n'@\n[System.IO.File]::WriteAllText($cfg, $content + \"`n\", (New-Object System.Text.UTF8Encoding($false)))\nWrite-Host \"%s 已接入 YUE 企业网关（原配置已备份为 %s.yue.bak）\"",
		relDir, filename, trimmed, label, filename)
}

func (s *Server) myMCPConfig(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !deploymentParticipant(i) {
		return denied
	}
	views, err := s.connectorViews(r, i, false, setupToken(""))
	if err != nil {
		return err
	}
	raw := formatMCPServersJSON(views.MCP, "http")
	var parsed map[string]any
	_ = json.Unmarshal([]byte(raw), &parsed)
	respond(w, http.StatusOK, map[string]any{
		"mcp_json":   raw,
		"mcpServers": parsed["mcpServers"],
		"items":      views.MCP,
		"cli_tools":  views.CLI,
	})
	return nil
}

func formatMCPServersJSON(connectors []connectorView, httpType string) string {
	mcpServers := map[string]any{}
	for _, c := range connectors {
		enrichConnectorView(&c)
		if c.Kind != "mcp" {
			continue
		}
		entry := map[string]any{}
		switch c.Transport {
		case "stdio":
			entry["command"] = c.Command
			if len(c.Args) > 0 {
				entry["args"] = c.Args
			}
			if len(c.EnvKeys) > 0 {
				envMap := map[string]string{}
				for _, k := range c.EnvKeys {
					envMap[k] = "${" + k + "}"
				}
				entry["env"] = envMap
			}
		case "sse":
			entry["type"] = "sse"
			entry["url"] = c.EndpointURL
			if len(c.Headers) > 0 {
				entry["headers"] = c.Headers
			}
		default:
			entry["type"] = httpType
			entry["url"] = c.EndpointURL
			if len(c.Headers) > 0 {
				entry["headers"] = c.Headers
			}
		}
		mcpServers[c.Slug] = entry
	}
	raw, _ := json.MarshalIndent(map[string]any{"mcpServers": mcpServers}, "", "  ")
	return string(raw)
}
