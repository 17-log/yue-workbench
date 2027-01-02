package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

var buildVersion string

func clientVersion() string { return cmp.Or(buildVersion, protocol.ProductVersion) }

func cliPlatform() (string, string) {
	osName, arch := runtime.GOOS, runtime.GOARCH
	if osName == "darwin" {
		osName = "macos"
	}
	if arch == "amd64" {
		arch = "x64"
	}
	return osName, arch
}

type cliCommand struct {
	Name             string
	Aliases          []string
	AgentSafeAliases []string
	Args             string
	Summary          string
	Write            bool
	AgentSafe        bool
	Hidden           bool
	Flags            func(fs *flag.FlagSet, f *commandFlags)
	Output           []string
}

func installTargetFlags(fs *flag.FlagSet, f *commandFlags) {
	fs.StringVar(&f.targets, "targets", "codex,claude_code", "目标客户端，多个用逗号分隔")
}

var cliCommands = []cliCommand{
	{Name: "help", Summary: "查看命令帮助", Output: []string{"ok", "help"}},
	{Name: "version", Summary: "查看命令行版本", Output: []string{"ok", "version"}},
	{Name: "gui", Summary: "打开桌面助手"},
	{Name: "open-uri", Args: "<链接>", Summary: "打开工作台链接"},
	{Name: "auth login", Aliases: []string{"login"}, Summary: "登录企业工作台", Write: true,
		Flags: func(fs *flag.FlagSet, f *commandFlags) {
			if fs.Lookup("portal") == nil {
				fs.StringVar(&f.portal, "portal", "", "企业工作台地址")
			}
			fs.BoolVar(&f.start, "start", false, "开始设备登录，立即返回授权信息")
			fs.StringVar(&f.resume, "resume", "", "继续登录的流程 ID")
			fs.DurationVar(&f.wait, "wait", 45*time.Second, "继续登录时最多等待 0s 至 120s")
			fs.StringVar(&f.account, "account", "", "登录账号")
			fs.StringVar(&f.password, "password", "", "登录密码")
			fs.StringVar(&f.code, "code", "", "登录码")
			// Distinguish omitted flags from explicitly empty values (e.g. an unset CI secret).
			fs.Func("api-key", "已有的个人密钥", func(value string) error {
				f.apiKey = &value
				return nil
			})
			fs.Func("scopes", "申请的权限，多个用逗号分隔", func(value string) error {
				f.scopesSet = true
				f.scopes = splitCSV(value)
				return nil
			})
			fs.StringVar(&f.clientName, "client-name", defaultCLIClientName(), "授权时显示的客户端名称")
		},
		Output: []string{"ok", "user", "tenant", "portal_url", "gateway_url", "key_prefix", "quota", "model", "minted_by", "scope_mode", "scopes", "expires_at"}},
	{Name: "auth logout", Aliases: []string{"logout"}, Summary: "退出并尝试撤销登录时签发的密钥", Write: true, Output: []string{"ok", "server_revoked"}},
	{Name: "agent setup", Summary: "为 AI Agent 安装工作台技能和只读规则", Write: true,
		Flags: func(fs *flag.FlagSet, f *commandFlags) {
			fs.StringVar(&f.targets, "target", "", "目标客户端 codex、claude_code 或 cursor，多个用逗号分隔")
			fs.BoolVar(&f.apply, "apply", false, "应用更改，默认仅预览")
			fs.BoolVar(&f.previewOnly, "dry-run", false, "预览助手设置，不写文件")
		}, Output: []string{"ok", "applied", "targets", "next"}},
	{Name: "skills search", Args: "[关键词…]", Summary: "搜索团队技能", AgentSafe: true,
		Flags: func(fs *flag.FlagSet, f *commandFlags) {
			fs.IntVar(&f.limit, "limit", 20, "最多返回的技能数")
			fs.StringVar(&f.category, "category", "", "技能分类")
			fs.StringVar(&f.tags, "tags", "", "技能标签，多个用逗号分隔")
		}, Output: []string{"ok", "query", "total", "items"}},
	{Name: "skills show", Args: "<slug>", Summary: "查看技能内容", AgentSafe: true,
		Flags:  func(fs *flag.FlagSet, f *commandFlags) { fs.BoolVar(&f.raw, "raw", false, "输出技能原文") },
		Output: []string{"ok", "slug", "display_name", "version", "skill_md", "skill_md_clean", "install_command", "risk_level", "has_scripts"}},
	{Name: "skills list", Aliases: []string{"skills ls"}, AgentSafeAliases: []string{"skills ls"}, Summary: "列出团队技能和安装状态", AgentSafe: true, Output: []string{"ok", "total", "skills"}},
	{Name: "skills local", Summary: "扫描本机技能", AgentSafe: true, Output: []string{"ok", "total", "skills"}},
	{Name: "skills install", Args: "<slug>", Summary: "安装团队技能", Write: true, Flags: installTargetFlags,
		Output: []string{"ok", "slug", "display_name", "version", "targets", "installed_paths", "files_count", "prompt_hint", "notice"}},
	{Name: "skills sync", Summary: "同步团队技能", Write: true,
		Flags: func(fs *flag.FlagSet, f *commandFlags) {
			fs.BoolVar(&f.all, "all", false, "同步全部已发布技能")
			installTargetFlags(fs, f)
		}, Output: []string{"ok", "targets", "installed", "updated", "up_to_date", "pruned", "failed", "errors", "conflicts", "results"}},
	{Name: "skills remove", Aliases: []string{"skills rm", "skills uninstall"}, Args: "<slug>", Summary: "卸载受管技能", Write: true,
		Flags: func(fs *flag.FlagSet, f *commandFlags) {
			fs.StringVar(&f.targets, "targets", "", "卸载目标，默认检查全部受管目录")
		},
		Output: []string{"ok", "slug", "removed_targets"}},
	{Name: "skills resolve", Args: "<slug>", Summary: "处理本地技能冲突", Write: true,
		Flags: func(fs *flag.FlagSet, f *commandFlags) {
			fs.BoolVar(&f.keepLocal, "keep-local", false, "保留本地修改")
			fs.BoolVar(&f.useCompany, "use-company", false, "使用团队版本")
			fs.BoolVar(&f.forkLocal, "fork-local", false, "另存本地副本")
			fs.StringVar(&f.targets, "targets", "", "待处理的客户端列表")
		}, Output: []string{"ok", "slug", "action", "targets", "results"}},
	{Name: "skills push", Args: "<目录或标识>", Summary: "上传本地技能", Write: true,
		Flags: func(fs *flag.FlagSet, f *commandFlags) {
			fs.StringVar(&f.push.DisplayName, "name", "", "显示名称")
			fs.StringVar(&f.push.Slug, "slug", "", "技能标识")
			fs.StringVar(&f.push.Summary, "summary", "", "技能简介")
			fs.StringVar(&f.push.Scenario, "scenario", "", "使用场景")
			fs.StringVar(&f.push.Version, "version", "", "技能版本")
			fs.StringVar(&f.push.Visibility, "visibility", "tenant", "可见范围（tenant 或 department）")
			fs.BoolVar(&f.push.IsDefault, "default", false, "设为默认技能")
			fs.StringVar(&f.connectors, "connectors", "", "依赖的办公工具列表")
			fs.StringVar(&f.targets, "targets", "", "适用的客户端列表")
		}, Output: []string{"ok", "slug", "name", "version", "state", "share_url"}},
	{Name: "budget", Summary: "查看月度预算和余额", AgentSafe: true,
		Output: []string{"ok", "month", "currency", "billing_mode", "unlimited", "limit_micro", "spent_micro", "remaining_micro", "usage_pct", "can_request_budget"}},
	{Name: "usage", Summary: "查询最近用量", AgentSafe: true,
		Flags: func(fs *flag.FlagSet, f *commandFlags) {
			fs.IntVar(&f.days, "days", 7, "统计天数")
			fs.IntVar(&f.limit, "limit", 20, "最多返回的明细条数")
		}, Output: []string{"ok", "days", "currency", "totals", "by_model", "by_skill", "recent"}},
	{Name: "connectors", Summary: "检查办公工具和 MCP", AgentSafe: true, Output: []string{"ok", "cli_tools", "mcp_connectors"}},
	{Name: "doctor", Summary: "检查登录、网络、预算与本机配置", AgentSafe: true,
		Output: []string{"ok", "healthy", "server", "auth", "budget", "bridge", "skills", "clients", "office_cli", "cli", "issues", "update"}},
	{Name: "status", Summary: "查看登录、网关和客户端状态", AgentSafe: true, Output: []string{"ok", "logged_in", "session", "gateway_probe", "clients", "installed_skills", "update"}},
	{Name: "whoami", Aliases: []string{"me"}, AgentSafeAliases: []string{"me"}, Summary: "查看当前身份、权限与余额", AgentSafe: true, Output: []string{"ok", "user", "tenant", "portal_url", "token", "budget"}},
	{Name: "auth status", Summary: "快速查看登录和版本状态", AgentSafe: true, Output: []string{"ok", "logged_in", "user", "tenant", "portal_url", "token", "update"}},
	{Name: "discover", Summary: "查看本机命令和服务端能力", AgentSafe: true,
		Flags: func(fs *flag.FlagSet, f *commandFlags) {
			fs.BoolVar(&f.local, "local", false, "只查看本机命令，不访问网络")
		},
		Output: []string{"ok", "cli", "server"}},
	{Name: "schema", Args: "<命令…>", Summary: "查看命令参数和输出字段", AgentSafe: true,
		Output: []string{"ok", "name", "aliases", "args", "summary", "write", "agent_safe", "flags", "output_keys", "effects"}},
	{Name: "update", Write: true, Summary: "检查、升级或回退命令行，管理自动更新",
		Flags: func(fs *flag.FlagSet, f *commandFlags) {
			fs.BoolVar(&f.check, "check", false, "只检查版本")
			fs.BoolVar(&f.yes, "yes", false, "确认更新或回退")
			fs.BoolVar(&f.updateStatus, "status", false, "只读查看本机更新状态和回执")
			fs.BoolVar(&f.rollback, "rollback", false, "预览回退到上个版本，配合 --yes 执行")
			fs.StringVar(&f.autoMode, "auto", "", "自动更新 on、off 或 run（到期检查）")
			fs.BoolVar(&f.all, "all", false, "同时同步已配置客户端的团队技能，配合 --yes 执行")
			fs.StringVar(&f.targets, "targets", "", "配合 --all 指定目标客户端，多个用逗号分隔")
		}, Output: []string{"ok", "code", "current", "latest", "signature", "configured", "available"}},
	{Name: "diag", Summary: "查看桌面诊断信息", Output: []string{"ok", "version", "gateway_probe", "clients", "connectors", "gui_running", "bridge", "precheck_summary"}},
	{Name: "clients", Summary: "检查本机 AI 客户端", Output: []string{"ok", "gateway_url", "anthropic_base_url", "clients", "skills", "connectors", "platform_os"}},
	{Name: "sync", Aliases: []string{"sync-clients"}, Summary: "备份并同步客户端配置", Write: true,
		Flags: func(fs *flag.FlagSet, f *commandFlags) {
			fs.StringVar(&f.clients, "clients", "", "客户端列表，多个用逗号分隔")
			fs.StringVar(&f.model, "model", "", "使用的模型")
			fs.BoolVar(&f.mcp, "mcp", true, "同步企业 MCP")
			fs.BoolVar(&f.previewOnly, "dry-run", false, "离线查看拟修改路径、模型、技能与 MCP")
			fs.BoolVar(&f.strictSync, "strict", false, "技能同步部分失败时退出码为 3")
		}, Output: []string{"ok", "clients"}},
	{Name: "restore", Aliases: []string{"restore-client"}, Args: "<客户端>", Summary: "恢复客户端配置", Write: true, Output: []string{"ok", "restored", "client"}},
	{Name: "import", Args: "<文件或接入码>", Summary: "导入企业配置", Write: true, Output: []string{"ok", "tenant_name", "portal_url"}},
	{Name: "cleanup", Summary: "清理本机受管内容", Write: true, Output: []string{"ok", "cleaned"}},
	{Name: "unlink", Summary: "解除本机连接", Write: true, Output: []string{"ok", "unlinked", "config"}},
	{Name: "probe", Summary: "运行本机预检", Hidden: true},
	{Name: "network", Summary: "检查网络", Hidden: true},
	{Name: "desktop-probe", Summary: "检查桌面配置", Hidden: true},
	{Name: "desktop-profile", Summary: "输出桌面配置", Hidden: true},
	{Name: "desktop-credential", Summary: "向桌面进程提供凭证", Hidden: true},
}

func init() {
	cliCommands = append(cliCommands, workbenchCommands()...)
	cliCommands = append(cliCommands, taskCommands()...)
}

func lookupCLICommand(name string) (cliCommand, bool) {
	for _, cmd := range cliCommands {
		if cmd.Name == name || slices.Contains(cmd.Aliases, name) {
			return cmd, true
		}
	}
	return cliCommand{}, false
}

type cliFlagInfo struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Default string `json:"default"`
	Usage   string `json:"usage"`
}

func describeFlags(fs *flag.FlagSet) []cliFlagInfo {
	flags := []cliFlagInfo{}
	fs.VisitAll(func(f *flag.Flag) {
		kind := "string"
		if b, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() {
			kind = "bool"
		} else if g, ok := f.Value.(flag.Getter); ok {
			switch g.Get().(type) {
			case int, int64, uint, uint64:
				kind = "int"
			case float64:
				kind = "float"
			case time.Duration:
				kind = "duration"
			}
		}
		flags = append(flags, cliFlagInfo{f.Name, kind, f.DefValue, f.Usage})
	})
	return flags
}

func (cmd cliCommand) flags() []cliFlagInfo {
	fs := flag.NewFlagSet(cmd.Name, flag.ContinueOnError)
	if cmd.Flags != nil {
		cmd.Flags(fs, &commandFlags{})
	}
	return describeFlags(fs)
}

func (cmd cliCommand) schema() cliObject {
	return cliObject{"effects": cmd.effects(), "name": cmd.Name, "aliases": append([]string{}, cmd.Aliases...), "args": cmd.Args, "summary": cmd.Summary,
		"write": cmd.Write, "agent_safe": cmd.AgentSafe, "flags": cmd.flags(), "output_keys": append([]string{}, cmd.Output...)}
}

func globalCLIFlags() []cliFlagInfo {
	return describeFlags((&cliRunner{}).flags("yue"))
}

func (c *cliRunner) usage() {
	var b strings.Builder
	fmt.Fprintf(&b, "YUE Workbench %s\n用法  %s <命令> [--json | --compact]\n", clientVersion(), c.ProgName)
	for _, cmd := range cliCommands {
		if cmd.Hidden {
			continue
		}
		fmt.Fprintf(&b, "  %s %s", c.ProgName, cmd.Name)
		if cmd.Args != "" {
			fmt.Fprint(&b, " ", cmd.Args)
		}
		for _, f := range cmd.flags() {
			if f.Type == "bool" {
				fmt.Fprintf(&b, " [--%s]", f.Name)
			} else {
				fmt.Fprintf(&b, " [--%s <%s>]", f.Name, f.Usage)
			}
		}
		fmt.Fprintln(&b, "  ", cmd.Summary)
	}
	fmt.Fprintln(&b, "全局选项")
	for _, f := range globalCLIFlags() {
		fmt.Fprintf(&b, "  --%-22s %s\n", f.Name, f.Usage)
	}
	if c.DefaultGUI {
		fmt.Fprintln(&b, "不带命令时打开桌面助手。")
	}
	c.result = cliObject{"ok": true, "help": b.String()}
	fmt.Fprint(c.human, b.String())
}

func unknownCommand(name string) error {
	return cliCodeError{ExitCode: 1, Code: "UNKNOWN_COMMAND", Message: fmt.Sprintf("未知命令 %q", name), Hint: "运行 yue help 查看可用命令。"}
}

func (c *cliRunner) schema(pos []string) error {
	name := strings.ToLower(strings.Join(pos, " "))
	cmd, ok := lookupCLICommand(name)
	if !ok {
		return unknownCommand(name)
	}
	out := cmd.schema()
	out["ok"] = true
	c.result = out
	fmt.Fprintln(c.human, cmd.Name, cmd.Args, cmd.Summary)
	for _, f := range cmd.flags() {
		fmt.Fprintf(c.human, "  --%s (%s) %s，默认值 %q\n", f.Name, f.Type, f.Usage, f.Default)
	}
	fmt.Fprintln(c.human, "输出字段", strings.Join(cmd.Output, ", "))
	return nil
}

func (c *cliRunner) discover(ctx context.Context, a *Agent, local bool) {
	osName, arch := cliPlatform()
	commands := []cliObject{}
	summaries := cliObject{}
	fmt.Fprintf(c.human, "YUE %s (%s/%s)\n", clientVersion(), osName, arch)
	for _, cmd := range cliCommands {
		if !cmd.Hidden {
			if c.compact {
				summaries[cmd.Name] = cmd.Summary
			} else {
				commands = append(commands, cmd.schema())
			}
			fmt.Fprintf(c.human, "  %-20s %s\n", cmd.Name, cmd.Summary)
		}
	}
	cli := cliObject{"version": clientVersion(), "os": osName, "arch": arch, "global_flags": globalCLIFlags(), "commands": commands,
		"exit_codes": map[string]string{"0": "完成", "1": "参数、网络或本机错误", "2": "需要登录或权限不足", "3": "冲突或部分失败", "4": "清理保留了本地修改"}}
	if c.compact {
		cli = cliObject{"version": clientVersion(), "os": osName, "arch": arch, "commands": summaries,
			"read_only": readOnlyPrefixes(), "more": "yue schema <命令> --json"}
	}
	result := cliObject{"ok": true, "cli": cli, "server": nil}
	c.result = result
	if local {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var server cliObject
	err := a.directPlatformQuery(ctx, "capabilities", &server)
	if err == nil && server == nil {
		err = fmt.Errorf("工作台返回空响应")
	}
	if err != nil {
		_, code, hint := cliFailure(err)
		result["server_error"] = cliObject{"code": code, "hint": hint}
		fmt.Fprintln(c.human, hint)
		return
	}
	if c.compact {
		result["server"] = compactCapabilities(server)
		if raw, _ := json.Marshal(result); len(raw) >= 2560 {
			result["server"] = nil
			result["server_error"] = cliObject{"code": "CLI_ERROR", "hint": "服务端摘要过长，请运行 yue discover --json 查看完整内容。"}
		}
		return
	}
	result["server"] = server
	fmt.Fprintln(c.human, "服务端版本", fieldText(server, "server_version"))
}

func compactCapabilities(server cliObject) cliObject {
	pick := func(src cliObject, keys ...string) cliObject {
		dst := cliObject{}
		for _, k := range keys {
			if v, ok := src[k]; ok {
				dst[k] = v
			}
		}
		return dst
	}
	cli, _ := server["cli"].(cliObject)
	out := pick(cli, "latest_version", "update_available")
	scopes, _ := server["scopes"].(cliObject)
	skills, _ := server["skills"].(cliObject)
	if v, ok := server["server_version"]; ok {
		out["server_version"] = v
	}
	if v, ok := scopes["effective"]; ok {
		out["scopes"] = v
	}
	if v, ok := skills["total"]; ok {
		out["skills_total"] = v
	}
	if recent, ok := skills["recent"].([]any); ok {
		rows := []cliObject{}
		for _, r := range recent[:min(3, len(recent))] {
			if row, ok := r.(cliObject); ok {
				rows = append(rows, pick(row, "slug", "version"))
			}
		}
		out["recent_skills"] = rows
	}
	if v, ok := server["connectors"].(cliObject); ok {
		out["connectors"] = pick(v, "mcp", "cli_tools")
	}
	return out
}
