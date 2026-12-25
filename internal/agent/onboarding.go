package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/17-log/yue-workbench/protocol"
)

const onboardingFilename = "yue-onboard.json"

// ImportOnboarding validates and persists an enterprise onboarding profile
// (either raw JSON bytes or a compact yue1:... token) into local agent state.
func (a *Agent) ImportOnboarding(raw []byte) (protocol.OnboardingProfile, error) {
	profile, err := protocol.ParseOnboarding(raw)
	if err != nil {
		return protocol.OnboardingProfile{}, err
	}
	if a.State.Device != "" && a.State.Portal != "" && a.State.Portal != profile.PortalURL {
		return protocol.OnboardingProfile{}, errors.New("ALREADY_BOUND_OTHER_PORTAL: 当前设备已绑定其他工作台，请先解除原企业绑定后再导入新配置")
	}
	pCopy := profile
	a.State.ImportedProfile = &pCopy
	if a.State.Device == "" {
		if protocol.EmbeddedTrustRoot == "" && profile.TrustRoot != "" {
			a.State.TrustRoot = profile.TrustRoot
		}
		a.State.AllowHTTP = profile.AllowHTTP
	}
	if err := a.save(); err != nil {
		return protocol.OnboardingProfile{}, err
	}
	return profile, nil
}

// ImportOnboardingFileOrToken accepts either a file path to yue-onboard.json
// or a direct yue1:... token / inline JSON string.
func (a *Agent) ImportOnboardingFileOrToken(input string) (protocol.OnboardingProfile, error) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return protocol.OnboardingProfile{}, errors.New("ONBOARDING_INPUT_EMPTY: 请提供 yue-onboard.json 文件路径或 yue1: 接入码")
	}
	if strings.HasPrefix(trimmed, protocol.OnboardingTokenPrefix) || strings.HasPrefix(trimmed, "{") {
		return a.ImportOnboarding([]byte(trimmed))
	}
	data, err := os.ReadFile(trimmed)
	if err != nil {
		return protocol.OnboardingProfile{}, fmt.Errorf("无法读取接入配置文件: %w", err)
	}
	return a.ImportOnboarding(data)
}

// DiscoverOnboarding locates an already-imported profile or a sidecar
// yue-onboard.json placed beside the installer / macOS .app bundle / Downloads.
func (a *Agent) DiscoverOnboarding() (string, *protocol.OnboardingProfile) {
	if a.State.ImportedProfile != nil {
		if err := a.State.ImportedProfile.Validate(); err == nil {
			cp := *a.State.ImportedProfile
			return "已导入配置", &cp
		}
	}
	candidates := onboardingSearchPaths()
	for _, path := range candidates {
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		profile, err := protocol.ParseOnboarding(raw)
		if err != nil {
			continue
		}
		return path, &profile
	}
	return "", nil
}

func onboardingSearchPaths() []string {
	var paths []string
	seen := map[string]bool{}
	add := func(p string) {
		if p == "" {
			return
		}
		clean := filepath.Clean(p)
		if !seen[clean] {
			seen[clean] = true
			paths = append(paths, clean)
		}
	}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		add(filepath.Join(exeDir, onboardingFilename))
		// Inside macOS .app/Contents/MacOS -> check beside the .app bundle.
		if filepath.Base(exeDir) == "MacOS" && filepath.Base(filepath.Dir(exeDir)) == "Contents" {
			appBundle := filepath.Dir(filepath.Dir(exeDir))
			add(filepath.Join(filepath.Dir(appBundle), onboardingFilename))
		}
		add(filepath.Join(filepath.Dir(exeDir), onboardingFilename))
	}
	if cwd, err := os.Getwd(); err == nil {
		add(filepath.Join(cwd, onboardingFilename))
	}
	if home, err := os.UserHomeDir(); err == nil {
		add(filepath.Join(home, "Downloads", onboardingFilename))
	}
	return paths
}

// BindFromProfile persists non-secret bootstrap settings from an onboarding
// profile, submits optional precheck telemetry, and completes browser-confirmed binding.
func (a *Agent) BindFromProfile(ctx context.Context, profile protocol.OnboardingProfile) error {
	if err := profile.Validate(); err != nil {
		return err
	}
	if _, err := a.ImportOnboarding(mustJSON(profile)); err != nil {
		return err
	}
	code := profile.DeploymentCode
	if code != "" {
		resolvedCode, preErr := a.prepareDeploymentForBind(ctx, profile.PortalURL, code, profile.AllowHTTP, true)
		if preErr != nil {
			return preErr
		}
		code = resolvedCode
	}
	err := a.BindWithOptions(ctx, profile.PortalURL, code, profile.AllowHTTP)
	if err != nil && code != "" {
		var apiErr apiError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusConflict && apiErr.Code != protocol.DeviceLimitReached {
			return a.BindWithOptions(ctx, profile.PortalURL, "", profile.AllowHTTP)
		}
	}
	return err
}

func (a *Agent) prepareDeploymentForBind(ctx context.Context, portalURL, code string, allowHTTP, tolerateConflict bool) (string, error) {
	if strings.TrimSpace(code) == "" {
		return "", nil
	}
	report, err := reportDeploymentWithClient(ctx, a.Dir, portalURL, code, allowHTTP, a.Client)
	if err != nil {
		var apiErr apiError
		if errors.As(err, &apiErr) {
			if apiErr.Status == http.StatusConflict {
				// Attempt may already be prechecked (or already bound; bind fallback handles bound attempts).
				return code, nil
			}
			if tolerateConflict && apiErr.Status == http.StatusNotFound {
				// Imported bundle's daily continuation code expired; proceed with direct device authorization.
				return "", nil
			}
		}
		if report.Code != "" {
			return "", fmt.Errorf("部署预检未通过（%s）: %w", report.Code, err)
		}
		return "", err
	}
	if report.Result != "candidate" {
		if tolerateConflict && report.Code == "INSTALLER_TARGET_MISMATCH" {
			return "", nil
		}
		return "", fmt.Errorf("环境预检未通过：%s（部署编号 %s）", report.Code, report.DeploymentID)
	}
	return code, nil
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// ConnectorDescriptor represents an enterprise MCP connector visible to this bound device.
type ConnectorDescriptor struct {
	ID          string            `json:"id"`
	Slug        string            `json:"slug"`
	Name        string            `json:"name"`
	Summary     string            `json:"summary"`
	Kind        string            `json:"kind,omitempty"`
	Preset      string            `json:"preset,omitempty"`
	AuthMode    string            `json:"auth_mode,omitempty"`
	InstallHint string            `json:"install_hint,omitempty"`
	AuthCommand string            `json:"auth_command,omitempty"`
	DocsURL     string            `json:"docs_url,omitempty"`
	Proxied     bool              `json:"proxied,omitempty"`
	Transport   string            `json:"transport"`
	EndpointURL string            `json:"endpoint_url,omitempty"`
	Command     string            `json:"command,omitempty"`
	Args        []string          `json:"args,omitempty"`
	EnvKeys     []string          `json:"env_keys,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
}

func isCLIToolConnector(kind, preset, transport, command string) bool {
	return strings.EqualFold(strings.TrimSpace(kind), "cli_tool") ||
		officePreset(preset, "") != "" ||
		(strings.EqualFold(strings.TrimSpace(transport), "stdio") && isOfficeCLICommand(command))
}

func (c ConnectorDescriptor) IsCLITool() bool {
	return isCLIToolConnector(c.Kind, c.Preset, c.Transport, c.Command)
}

func (a *Agent) FetchConnectors(ctx context.Context) ([]ConnectorDescriptor, error) {
	token, err := a.deviceToken()
	if err != nil {
		return nil, err
	}
	var resp struct {
		Items []ConnectorDescriptor `json:"items"`
	}
	status, err := a.call(ctx, http.MethodGet, "/api/v1/connectors", token, nil, &resp)
	if err != nil {
		if status == http.StatusNotFound {
			return nil, nil
		}
		return nil, err
	}
	return resp.Items, nil
}

// RefreshConnectors fetches visible enterprise MCP connectors from the server
// and persists them into State.CachedConnectors for offline/desktop use.
func (a *Agent) RefreshConnectors(ctx context.Context) ([]ConnectorDescriptor, error) {
	if a.Client == nil || a.State.Device == "" || a.State.Portal == "" {
		return a.State.CachedConnectors, nil
	}
	items, err := a.FetchConnectors(ctx)
	if err != nil {
		return a.State.CachedConnectors, err
	}
	if items == nil {
		items = []ConnectorDescriptor{}
	}
	a.State.CachedConnectors = items
	_ = a.save()
	return items, nil
}

func (a *Agent) connectorEnvFile() string {
	return filepath.Join(a.Dir, "connector-env.json")
}

func (a *Agent) LoadConnectorEnv() map[string]map[string]string {
	var out map[string]map[string]string
	if err := readJSON(a.connectorEnvFile(), &out); err != nil || out == nil {
		return map[string]map[string]string{}
	}
	return out
}

func (a *Agent) SaveConnectorEnv(env map[string]map[string]string) error {
	if env == nil {
		env = map[string]map[string]string{}
	}
	return writeJSON(a.connectorEnvFile(), env)
}

// codexMCPServerTable normalizes an enterprise ConnectorDescriptor into a
// go-toml/v2-compatible map for [mcp_servers.<slug>] in Codex config.toml.
func codexMCPServerTable(c ConnectorDescriptor, personalEnv map[string]string) map[string]any {
	if c.IsCLITool() {
		return nil
	}
	slug := strings.TrimSpace(c.Slug)
	if slug == "" {
		return nil
	}
	entry := map[string]any{}
	switch strings.ToLower(strings.TrimSpace(c.Transport)) {
	case "stdio":
		cmd := strings.TrimSpace(c.Command)
		if cmd == "" {
			return nil
		}
		entry["command"] = cmd
		if len(c.Args) > 0 {
			args := make([]any, 0, len(c.Args))
			for _, arg := range c.Args {
				args = append(args, arg)
			}
			entry["args"] = args
		}
		if len(c.EnvKeys) > 0 {
			keys := slices.Clone(c.EnvKeys)
			slices.Sort(keys)
			envVars := make([]any, 0, len(keys))
			envLiterals := map[string]any{}
			for _, k := range keys {
				k = strings.TrimSpace(k)
				if k == "" {
					continue
				}
				if val := strings.TrimSpace(personalEnv[k]); val != "" {
					envLiterals[k] = val
				} else {
					envVars = append(envVars, k)
				}
			}
			if len(envVars) > 0 {
				entry["env_vars"] = envVars
			}
			if len(envLiterals) > 0 {
				entry["env"] = envLiterals
			}
		}
	default:
		endpoint := strings.TrimSpace(c.EndpointURL)
		if endpoint == "" {
			return nil
		}
		entry["url"] = endpoint
		if len(c.Headers) > 0 {
			hdrs := map[string]any{}
			for k, v := range c.Headers {
				if strings.TrimSpace(k) != "" {
					hdrs[k] = v
				}
			}
			if len(hdrs) > 0 {
				entry["http_headers"] = hdrs
			}
		}
	}
	return entry
}
