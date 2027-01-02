package agent

import (
	"cmp"
	"strings"
)

var officeDefaults = map[string]LocalConnectorStatus{
	"dingtalk_cli": {
		Preset: "dingtalk_cli",
		Slug:   "dingtalk-cli", Name: "钉钉办公 CLI (dws)", Command: "dws",
		Package: "dingtalk-workspace-cli", InstallHint: "npm install -g dingtalk-workspace-cli", AuthCommand: "dws auth login",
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
		Package: "@wecom/cli", InstallHint: "npm install -g @wecom/cli", AuthCommand: "wecom-cli auth init",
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
