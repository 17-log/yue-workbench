package agent

import (
	"cmp"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

var officeDefaults = map[string]LocalConnectorStatus{
	"dingtalk_cli": {
		Preset: "dingtalk_cli",
		Slug:   "dingtalk-cli", Name: "钉钉办公 CLI (dws)", Command: "dws",
		Package: "@dingtalk-real-ai/dws", InstallHint: "npm install -g @dingtalk-real-ai/dws", AuthCommand: "dws auth login",
		DocsURL: "https://github.com/DingTalk-Real-AI/dingtalk-workspace-cli",
	},
	"feishu_cli": {
		Preset: "feishu_cli",
		Slug:   "feishu-cli", Name: "飞书办公 CLI", Command: "lark-cli",
		Package: "@larksuite/cli", InstallHint: "npm install -g @larksuite/cli", AuthCommand: "lark-cli auth login",
		DocsURL: "https://github.com/larksuite/cli",
	},
	"wecom_cli": {
		Preset: "wecom_cli",
		Slug:   "wecom-cli", Name: "企业微信 CLI (wecom-cli)", Command: "wecom-cli",
		Package: "@wecom/wecom-cli", InstallHint: "npm install -g @wecom/wecom-cli", AuthCommand: "wecom-cli auth login",
		DocsURL: "https://github.com/WecomTeam/wecom-cli",
	},
}

func officePreset(preset, command string) string {
	preset = strings.ToLower(strings.TrimSpace(preset))
	if _, ok := officeDefaults[preset]; ok {
		return preset
	}
	switch strings.ToLower(strings.TrimSpace(command)) {
	case "dws":
		return "dingtalk_cli"
	case "lark", "lark-cli", "feishu", "feishu-cli":
		return "feishu_cli"
	case "wecom-cli":
		return "wecom_cli"
	}
	return ""
}

func isOfficeCLICommand(cmd string) bool { return officePreset("", cmd) != "" }
func isOfficeCLIPresetOrCmd(c LocalConnectorStatus) bool {
	return officePreset(c.Preset, c.Command) != ""
}

func applyOfficeDefaults(c *LocalConnectorStatus) {
	def, ok := officeDefaults[c.Preset]
	if !ok {
		return
	}
	c.Kind = "cli_tool"
	c.Slug = cmp.Or(c.Slug, def.Slug)
	c.Name = cmp.Or(c.Name, def.Name)
	c.Command = cmp.Or(c.Command, def.Command)
	c.Package = cmp.Or(c.Package, def.Package)
	c.AuthMode = cmp.Or(c.AuthMode, "per_user")
	c.Transport = cmp.Or(c.Transport, "stdio")
	c.InstallHint = cmp.Or(c.InstallHint, def.InstallHint)
	c.AuthCommand = cmp.Or(c.AuthCommand, def.AuthCommand)
	c.DocsURL = cmp.Or(c.DocsURL, def.DocsURL)
}

func hasOfficeCLIAuthState(home string, c LocalConnectorStatus) bool {
	if home == "" {
		return false
	}
	var dirs []string
	switch officePreset(c.Preset, c.Command) {
	case "dingtalk_cli":
		dirs = []string{".dws", ".config/dws"}
	case "feishu_cli":
		dirs = []string{".lark", ".lark-cli", ".feishu", ".config/lark", ".config/feishu"}
	case "wecom_cli":
		dirs = []string{".wecom-cli", ".config/wecom-cli"}
	}
	for _, subdir := range dirs {
		dir := filepath.Join(home, subdir)
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
			continue
		}
		entries, _ := os.ReadDir(dir)
		for _, entry := range entries {
			name := strings.ToLower(entry.Name())
			if !isOfficeAuthFilename(name) {
				continue
			}
			info, err := entry.Info()
			if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > 4<<20 {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
			if err != nil {
				continue
			}
			if strings.HasSuffix(name, ".json") {
				var v any
				if json.Unmarshal(raw, &v) == nil {
					switch v.(type) {
					case []any, map[string]any:
						if meaningfulOfficeValue(v) {
							return true
						}
					}
				}
			} else if hasOfficeConfigValue(string(raw)) {
				return true
			}
		}
	}
	return false
}

func isOfficeAuthFilename(name string) bool {
	switch filepath.Ext(name) {
	case ".json", ".yaml", ".yml", ".toml":
		return true
	}
	for _, word := range []string{"token", "auth", "cred", "profile", "config", "session", "account"} {
		if strings.Contains(name, word) {
			return true
		}
	}
	return false
}

func meaningfulOfficeValue(v any) bool {
	switch val := v.(type) {
	case bool:
		return val
	case float64:
		return val != 0
	case string:
		return strings.TrimSpace(val) != ""
	case []any:
		for _, item := range val {
			if meaningfulOfficeValue(item) {
				return true
			}
		}
	case map[string]any:
		hasCredentials, hasValue := false, false
		for k, item := range val {
			switch strings.ToLower(k) {
			case "token", "access_token", "refresh_token", "auth_token", "cookie", "session", "api_key", "app_secret":
				hasCredentials = true
				if meaningfulOfficeValue(item) {
					return true
				}
			default:
				hasValue = hasValue || meaningfulOfficeValue(item)
			}
		}
		return !hasCredentials && hasValue
	}
	return false
}

func hasOfficeConfigValue(raw string) bool {
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "//") {
			continue
		}
		i := strings.IndexAny(line, ":=")
		if i <= 0 || strings.TrimSpace(line[:i]) == "" {
			continue
		}
		value, _, _ := strings.Cut(line[i+1:], "#")
		value = strings.TrimSpace(value)
		if strings.HasPrefix(value, ";") || strings.HasPrefix(value, "//") {
			continue
		}
		switch strings.TrimSpace(strings.Trim(value, "\"'")) {
		case "", "{}", "[]", "null":
			continue
		}
		return true
	}
	return false
}
