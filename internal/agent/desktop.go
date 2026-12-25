package agent

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/pelletier/go-toml/v2"
)

const desktopProvider = "yue_enterprise_desktop"

var (
	errDesktopMissing  = errors.New("DESKTOP_CONFIG_MISSING: 待应用桌面配置")
	errDesktopConflict = errors.New("DESKTOP_CONFIG_CONFLICT: 桌面配置存在其他模型设置或与当前企业配置不一致，请由配置负责人审核合并")
	errDesktopExpired  = errors.New("DESKTOP_CREDENTIAL_EXPIRED: 请在部署器中同步企业凭证")
)

type DesktopReport struct {
	Installation string `json:"installation"`
	Version      string `json:"version,omitempty"`
	Profile      string `json:"profile"`
	Evidence     string `json:"desktop_evidence"`
	Workspace    string `json:"workspace_open"`
	Issue        string `json:"issue,omitempty"`
}

func (r DesktopReport) Summary() string {
	install := map[string]string{
		"observed":  "已发现官方 Codex 桌面安装",
		"not_found": "标准位置未发现 Codex 桌面安装",
		"unknown":   "桌面安装待检查",
	}[r.Installation]
	profile := map[string]string{"configured": "企业配置匹配", "stageable": "可配置企业网关", "review_required": "需人工审核", "unavailable": "企业配置未就绪"}[r.Profile]
	line := install
	if r.Version != "" {
		line += " " + r.Version
	}
	line += " · " + profile + "\n桌面业务验收待完成\n"
	if r.Installation == "observed" && r.Workspace != "available" {
		line += "未确认工作区直达，可在 Codex 桌面手动打开样例目录。\n"
	}
	if r.Issue != "" {
		line += r.Issue + "\n"
	}
	return line
}

func InspectDesktop(ctx context.Context, dir, target string) DesktopReport {
	installation, version := desktopInstallation(ctx)
	report := DesktopReport{Installation: installation, Version: version, Evidence: "awaiting_verification", Workspace: "unavailable"}
	if installation == "observed" {
		report.Workspace = desktopWorkspaceSupport(ctx)
	}
	plan, err := planDesktop(dir, target)
	if err != nil {
		report.Profile, report.Issue = "unavailable", err.Error()
		return report
	}
	if change, err := plan.prepare(); err != nil {
		report.Profile, report.Issue = "review_required", err.Error()
	} else if change.patch == nil {
		report.Profile = "configured"
	} else {
		report.Profile = "stageable"
	}
	if report.Issue == "" && !plan.credentialsCurrent() {
		report.Issue = errDesktopExpired.Error()
	}
	return report
}

type desktopPlan struct {
	state      State
	dir        string
	target     string
	config     map[string]any
	provider   map[string]any
	mcpServers map[string]map[string]any
}

func defaultDesktopConfig() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errors.New("DESKTOP_HOME_UNAVAILABLE")
	}
	return filepath.Join(home, ".codex", "config.toml"), nil
}

func desktopWorkspaceURL(dir string) string {
	return "codex://threads/new?" + url.Values{"path": {dir}}.Encode()
}

func planDesktop(dir, target string) (desktopPlan, error) {
	var plan desktopPlan
	if target == "" {
		var err error
		target, err = defaultDesktopConfig()
		if err != nil {
			return plan, err
		}
	}
	if !filepath.IsAbs(target) {
		return plan, errors.New("DESKTOP_CONFIG_PATH: 请使用桌面配置的绝对路径")
	}
	target = filepath.Clean(target)
	absolute, _, err := stateDirectory(dir)
	if err != nil {
		return plan, errors.New("DESKTOP_STATE_UNAVAILABLE")
	}
	a := Agent{Dir: absolute}
	if err = readJSON(a.stateFile(), &a.State); err != nil {
		return plan, errors.New("DESKTOP_STATE_UNAVAILABLE: 请先连接工作台并应用企业配置")
	}
	for _, id := range []string{a.State.Device, a.State.Tenant, a.State.Member} {
		parsed, err := uuid.Parse(id)
		if err != nil || parsed.String() != id || parsed == uuid.Nil {
			return plan, errors.New("DESKTOP_BINDING_INVALID: 请核对当前用户的企业设备绑定")
		}
	}
	model, gateway, err := a.configuredModel()
	if errors.Is(err, errGatewayUnconfigured) && a.State.SelfHosted && a.State.ApprovedGateway != "" && a.State.DefaultModel != "" {
		if gw, gwErr := allowedURLWithHTTP(a.State.ApprovedGateway, true, a.State.AllowHTTP); gwErr == nil {
			model, gateway, err = a.State.DefaultModel, gw, nil
		}
	}
	if err != nil {
		return plan, err
	}
	if gateway != a.State.ApprovedGateway {
		return plan, errors.New("DESKTOP_GATEWAY_MISMATCH: 本机网关与已批准网关不一致")
	}
	if strings.TrimSpace(model) == "" {
		return plan, errors.New("DESKTOP_MODEL_INVALID: 无法确认当前企业模型")
	}
	exe, err := os.Executable()
	if err != nil {
		return plan, errors.New("DESKTOP_HELPER_UNAVAILABLE")
	}
	plan.target = target
	plan.dir = absolute
	plan.state = a.State
	tenantName := ""
	if a.State.ImportedProfile != nil {
		tenantName = a.State.ImportedProfile.TenantName
	}
	plan.provider = map[string]any{
		"name": gatewayProviderDisplayName(tenantName), "base_url": gateway, "wire_api": "responses",
		"requires_openai_auth": false, "supports_websockets": false,
		"auth": map[string]any{
			"command": exe, "args": []any{"-state-dir", absolute, "-desktop-config", target, "desktop-credential"},
			"timeout_ms": int64(10000), "refresh_interval_ms": int64(300000),
		},
	}
	if len(a.State.CachedConnectors) > 0 {
		connEnv := a.LoadConnectorEnv()
		mcp := make(map[string]map[string]any, len(a.State.CachedConnectors))
		for _, c := range a.State.CachedConnectors {
			slug := strings.TrimSpace(c.Slug)
			if tbl := codexMCPServerTable(c, connEnv[slug]); slug != "" && tbl != nil {
				mcp[slug] = tbl
			}
		}
		if len(mcp) > 0 {
			plan.mcpServers = mcp
		}
	}
	plan.config = map[string]any{
		"model": model, "model_provider": desktopProvider, "web_search": "disabled",
		"model_providers": map[string]any{desktopProvider: plan.provider},
	}
	if len(plan.mcpServers) > 0 {
		mcpAny := make(map[string]any, len(plan.mcpServers))
		for k, v := range plan.mcpServers {
			mcpAny[k] = v
		}
		plan.config["mcp_servers"] = mcpAny
	}
	return plan, nil
}

func (p desktopPlan) credentialsCurrent() bool {
	now := time.Now()
	return p.state.ModelExpiry.After(now) && p.state.DeviceExpiry.After(now)
}

func (p desktopPlan) check() error {
	raw, err := atomRead(p.target)
	if err != nil {
		return errors.New("DESKTOP_CONFIG_UNREADABLE: 无法读取桌面配置")
	}
	return p.checkRaw(raw)
}

func (p desktopPlan) checkRaw(raw []byte) error {
	if raw == nil {
		return errDesktopMissing
	}
	var cfg struct {
		Model      string                    `toml:"model"`
		Selected   string                    `toml:"model_provider"`
		WebSearch  string                    `toml:"web_search"`
		Providers  map[string]map[string]any `toml:"model_providers"`
		MCPServers map[string]map[string]any `toml:"mcp_servers"`
	}
	if err := toml.Unmarshal(raw, &cfg); err != nil ||
		cfg.Model != p.config["model"] || cfg.Selected != desktopProvider ||
		cfg.WebSearch != p.config["web_search"] {
		return errDesktopConflict
	}
	if !reflect.DeepEqual(cfg.Providers[desktopProvider], p.provider) {
		return errDesktopConflict
	}
	for slug, wantTbl := range p.mcpServers {
		if !reflect.DeepEqual(cfg.MCPServers[slug], wantTbl) {
			return errDesktopConflict
		}
	}
	return nil
}

// WriteDesktopProfile writes the workbench-owned TOML settings to out for IT review.
func WriteDesktopProfile(dir, target string, out io.Writer) error {
	plan, err := planDesktop(dir, target)
	if err != nil {
		return err
	}
	if err = plan.check(); err != nil && !errors.Is(err, errDesktopMissing) {
		return err
	}
	raw, err := toml.Marshal(plan.config)
	if err != nil {
		return errors.New("DESKTOP_PROFILE_INVALID")
	}
	_, err = out.Write(raw)
	return err
}

// DesktopCredential runs without the agent's write lock. The official Codex
// credential command receives the token directly on a child-process pipe.
func DesktopCredential(dir, target string, out *os.File) error {
	info, err := out.Stat()
	if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		return errors.New("DESKTOP_CREDENTIAL_PIPE_REQUIRED")
	}
	plan, err := planDesktop(dir, target)
	if err != nil {
		return err
	}
	if err = plan.check(); err != nil {
		return err
	}
	if !plan.credentialsCurrent() {
		return errDesktopExpired
	}
	a := Agent{Dir: plan.dir, State: plan.state}
	if err = a.RequireCurrentBinding(); err != nil {
		return err
	}
	token, err := loadTokenInDir(plan.dir, plan.state.Device, "model")
	if err != nil {
		return errors.New("DESKTOP_CREDENTIAL_UNAVAILABLE: 请在当前系统用户下同步企业凭证")
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || len(raw) != 32 || len(token) != 43 {
		return errors.New("DESKTOP_CREDENTIAL_INVALID")
	}
	if _, err = fmt.Fprintln(out, token); err != nil {
		return errors.New("DESKTOP_CREDENTIAL_OUTPUT_FAILED")
	}
	return nil
}
