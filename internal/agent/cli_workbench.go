package agent

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

func workbenchCommands() []cliCommand {
	return []cliCommand{
		{Name: "setup", Summary: "连接工作台和助手", Write: true, Flags: func(fs *flag.FlagSet, f *commandFlags) {
			fs.StringVar(&f.targets, "target", "", "codex、claude_code、cursor，可用逗号分隔")
			fs.BoolVar(&f.apply, "apply", false, "确认配置助手，必要时发起浏览器授权")
			fs.BoolVar(&f.previewOnly, "dry-run", false, "仅预览，无网络和写入（默认）")
			fs.StringVar(&f.resume, "resume", "", "继续本次设备登录")
			fs.DurationVar(&f.wait, "wait", 45*time.Second, "继续登录时最多等待 0s 至 120s")
		}, Output: []string{"ok", "status", "applied", "portal_url", "targets", "next"}},
		{Name: "find", Args: "[关键词…]", Summary: "查找工具和技能", Flags: func(fs *flag.FlagSet, f *commandFlags) {
			fs.BoolVar(&f.local, "local", false, "只查本机内置工具")
			fs.IntVar(&f.limit, "limit", 20, "最多返回的团队技能数")
		}, Output: []string{"ok", "query", "total", "items", "team_status"}},
		{Name: "verify-connectors", Summary: "验证办公授权", Output: []string{"ok", "cli_tools", "mcp_connectors"}},
	}
}

// Only the explicit apply path may open a login flow. Setup never switches
// portals silently, writes a model profile or changes an MCP connection.
func (c *cliRunner) setup(ctx context.Context, a *Agent, f commandFlags) error {
	if f.previewOnly && f.apply || f.resume != "" && !f.apply || f.wait < 0 || f.wait > 120*time.Second {
		return errors.New("预览和应用不能同时使用，--resume 需要 --apply，等待时间为 0s 至 120s")
	}
	if len(splitCSV(f.targets)) == 0 {
		ov, err := a.InspectMultiClient(ctx)
		if err != nil {
			return err
		}
		var found []string
		for _, st := range ov.Clients {
			if st.Detected && (st.ID == "codex" || st.ID == "claude_code" || st.ID == "cursor") {
				found = append(found, st.ID)
			}
		}
		if len(found) != 1 {
			return cliCodeError{ExitCode: 1, Code: "AGENT_TARGET_REQUIRED", Message: "请明确选择要接入的助手", Hint: "例如 yue setup --target codex，支持 codex、claude_code、cursor。", Extra: cliObject{"detected": found}}
		}
		f.targets = found[0]
	}
	view := *c
	view.human = io.Discard
	preview := f
	preview.apply = false
	if err := view.agentSetup(a, preview); err != nil {
		return err
	}
	plan := view.result.(cliObject)
	rows := plan["targets"].([]cliObject)
	var ids []string
	for _, row := range rows {
		ids = append(ids, fieldText(row, "target"))
	}
	target := strings.Join(ids, ",")
	portal, allow := c.loginPortal(a)
	var pending pendingCLILogin
	if f.resume != "" {
		if readJSON(a.pendingLoginFile(), &pending) != nil || pending.FlowID != f.resume {
			return cliCodeError{ExitCode: 1, Code: "LOGIN_FLOW_NOT_FOUND", Message: "未找到本次授权", Hint: "重新运行 yue setup --target " + target + " --apply"}
		}
		if !time.Now().Before(pending.ExpiresAt) {
			pending.remove(a.pendingLoginFile())
			return errLoginExpired
		}
		if c.portal != "" && strings.TrimRight(c.portal, "/") != pending.Portal {
			return errors.New("工作台地址与待授权流程不一致")
		}
		portal, allow = pending.Portal, pending.AllowHTTP
	}
	if portal != "" {
		var err error
		portal, err = allowedURLWithHTTP(portal, false, allow)
		if err != nil {
			return err
		}
	}
	current, _ := a.LoadDirectSession()
	logged := a.HasDirectSession()
	if logged && current.PortalURL != portal {
		return cliCodeError{ExitCode: 3, Code: "PORTAL_CONFLICT", Message: "已登录其他工作台，未更改配置", Hint: "请先核对 yue auth status，确认切换后使用 yue auth login。"}
	}
	plan["portal_url"], plan["status"], plan["logged_in"] = portal, "preview", logged
	plan["model_changed"], plan["mcp_changed"] = false, false
	plan["next"] = "核对目标路径与工作台地址，确认后加 --apply。"
	if portal == "" {
		plan["next"] = "请用 --portal 指定工作台地址，确认后加 --apply。"
	}
	c.result = plan
	if !f.apply {
		fmt.Fprintln(c.human, "工作台", portal, "· 仅预览，不修改模型或 MCP")
		for _, row := range rows {
			fmt.Fprintln(c.human, row["target"], row["skill_paths"], row["allowlist"])
		}
		fmt.Fprintln(c.human, plan["next"])
		return nil
	}
	if portal == "" {
		return errors.New("请提供 --portal <工作台地址>")
	}
	if !logged || f.resume != "" {
		auth := *c
		auth.human = io.Discard
		auth.result = nil
		var err error
		if f.resume == "" {
			f.start = true
			err = auth.deviceLogin(ctx, a, portal, allow, f, defaultCLIClientName())
		} else {
			err = auth.pollDeviceLogin(ctx, a, pending, f)
		}
		if err != nil {
			c.result = nil
			return err
		}
		data, ok := auth.result.(cliObject)
		if !ok {
			return errors.New("无法读取授权结果")
		}
		if data["status"] == "pending" {
			// Display the canonical target IDs, never concatenate a raw argument.
			flow := fieldText(data, "flow_id")
			if flow == "" || strings.Trim(flow, "-_.0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ") != "" {
				return errors.New("工作台返回的登录流程编号无效")
			}
			next := c.loginContinuation(data, "setup --target "+target+" --apply --resume "+flow+" --json")
			data["applied"], data["targets"], data["portal_url"], data["next"], data["next_command"] = false, rows, portal, next, next
			c.result = data
			if f.resume == "" {
				fmt.Fprintln(c.human, "请本人打开", data["verification_url"], "并核对授权码", data["user_code"])
			}
			fmt.Fprintln(c.human, "等待授权后运行", next)
			return nil
		}
	}
	c.result = nil
	if _, err := a.fetchDirectBootstrap(ctx); err != nil {
		return err
	}
	if err := c.agentSetup(a, f); err != nil {
		return err
	}
	done := c.result.(cliObject)
	done["status"], done["portal_url"], done["logged_in"] = "configured", portal, true
	done["model_changed"], done["mcp_changed"] = false, false
	done["next_command"] = "yue find --compact"
	fmt.Fprintln(c.human, "运行 yue find 查看可用工具与团队技能。")
	return nil
}

func (c *cliRunner) find(ctx context.Context, a *Agent, pos []string, f commandFlags) error {
	query := strings.TrimSpace(strings.Join(pos, " "))
	if f.limit < 1 || f.limit > 50 {
		return errors.New("--limit 需介于 1 到 50 之间")
	}
	items := taskCatalog(query)
	for _, row := range items {
		row["kind"] = "tool"
		row["next"] = "yue tool schema " + fieldText(row, "slug")
		if c.compact {
			delete(row, "input")
		}
	}
	result := cliObject{"ok": true, "query": query, "team_status": "local_only"}
	if !f.local {
		ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
		defer cancel()
		data, err := a.DirectSearchSkills(ctx, query, "", "", f.limit)
		if err != nil {
			_, code, hint := cliFailure(err)
			result["team_status"], result["team_error"] = "unavailable", cliObject{"code": code, "hint": hint}
			fmt.Fprintln(c.human, "无法读取团队技能，当前仅显示内置工具。", hint)
		} else {
			result["team_status"], result["team_total"] = "ok", data["total"]
			rows, _ := data["items"].([]any)
			for _, raw := range rows {
				data, ok := raw.(cliObject)
				if !ok {
					continue
				}
				item := compactSkill(data)
				item["source"], item["kind"] = "portal", "skill"
				items = append(items, item)
			}
		}
	}
	result["items"], result["total"] = items, len(items)
	c.result = result
	for _, row := range items {
		fmt.Fprintf(c.human, "%s  %v  %v  %v\n", row["kind"], row["slug"], row["name"], row["summary"])
	}
	if len(items) == 0 {
		fmt.Fprintln(c.human, "没有匹配项，试试更短的关键词。")
	}
	return nil
}

func (c *cliRunner) previewSync(ctx context.Context, a *Agent, clients []string, f commandFlags) error {
	ids, err := a.resolveDirectSyncTargets(ctx, clients)
	if err != nil {
		return err
	}
	ov, err := a.InspectMultiClient(ctx)
	if err != nil {
		return err
	}
	home, err := a.userHomeDir()
	if err != nil {
		return err
	}
	rows := []cliObject{}
	for _, st := range ov.Clients {
		if !slices.Contains(ids, st.ID) {
			continue
		}
		paths := a.pathsForClient(home, st.ID)
		files := slices.Concat(paths.configFiles, paths.skillRoots)
		model := strings.TrimSpace(f.model)
		if model == "" {
			model = ov.SelectedModel
		}
		if st.ID == "cursor" {
			model = ""
		}
		action := "sync_managed"
		if !f.mcp {
			action = "remove_managed"
		}
		if st.Mode == "export" {
			action = "export_profile"
		}
		row := cliObject{"id": st.ID, "mode": st.Mode, "detected": st.Detected,
			"model": model, "model_write": st.ID != "cursor", "skills": st.SupportsSkills,
			"mcp": st.SupportsMCP && f.mcp, "mcp_action": action}
		if st.SupportsSkills {
			if _, _, root, ok := a.resolveSkillTargetDir(home, st.ID); ok {
				meta, _, err := a.setupMetaSkill(home, st.ID, root, false)
				if err != nil {
					return err
				}
				row["meta_skill_paths"] = meta
				files = append(files, meta...)
			}
		}
		if os.Getenv("YUE_NO_CLI_ALLOWLIST") != "1" {
			switch st.ID {
			case "codex":
				row["allowlist"] = codexRulesPath(home)
				files = append(files, codexRulesPath(home))
			case "claude_code":
				row["allowlist"] = filepath.Join(home, ".claude", "settings.json")
			}
		}
		row["paths"] = files
		rows = append(rows, row)
		fmt.Fprintln(c.human, st.Title, files, "模型", model, "技能", row["skills"], "MCP", action)
		if action == "remove_managed" {
			fmt.Fprintln(c.human, "将清除受管 MCP 项，保留其他项，可能新建配置文件。")
		}
		if row["allowlist"] != nil {
			fmt.Fprintln(c.human, "只读命令规则", row["allowlist"])
		}
	}
	c.result = cliObject{"ok": true, "applied": false, "network": false, "clients": rows, "next": "确认路径并移除 --dry-run 后执行同步。"}
	fmt.Fprintln(c.human, "仅预览，未修改文件。")
	return nil
}

// Describe conditional effects separately from the conservative write bit.
// This metadata never grants a command permission to run unattended.
func (cmd cliCommand) effects() cliObject {
	e := cliObject{"source": "builtin", "platforms": []string{"linux", "macos", "windows"}}
	switch cmd.Name {
	case "update":
		e["source"] = "portal"
		e["read_only"] = []string{"--check", "--status", "--rollback", "--all"}
		e["writes"] = cliObject{"--yes": "executable_and_receipt", "--rollback --yes": "restore_executable_and_disable_auto", "--auto on|off": "local_policy", "--auto run": "eligible_executable_and_receipt", "--all --yes": "executable_receipt_and_team_skills"}
		e["interactive_confirmation"] = true
	case "setup", "agent setup":
		e["default"] = "local_preview"
		e["--apply"] = "assistant_skill_and_read_rules"
		e["device_authorization"] = cmd.Name == "setup"
	case "sync":
		e["--dry-run"] = "local_preview"
		e["writes"] = []string{"model", "skills", "mcp_unless_disabled"}
		e["--strict"] = "exit_3_on_partial_sync"
	case "run", "tool run", "resume", "tool prepare", "result":
		e["external_write"] = false
		e["source"] = "local_file"
		if cmd.Name != "result" {
			e["--dingtalk-sheet"] = "explicit_read_only_range"
		}
		if cmd.Write {
			e["writes"] = "local_receipt"
		}
		if cmd.Name == "run" || cmd.Name == "tool run" {
			e["--dry-run"] = "local_preview"
		}
	case "find":
		e["source"] = "builtin_and_portal"
		e["--local"] = "builtin_only"
	case "verify-connectors":
		e["source"] = "portal_and_office_cli"
		e["executes"] = "office_auth_status"
	}
	if autoUpdateTrigger(cmd.Name) {
		e["background_update"] = "only_if_enabled_and_due"
	}
	return e
}

// Use argv for automation. Quote user-selected paths only for the local shell.
func (c *cliRunner) loginContinuation(data cliObject, suffix string) string {
	if !c.explicitState {
		return "yue " + suffix
	}
	data["next_args"] = append([]string{"--state-dir", c.StateDir}, strings.Fields(suffix)...)
	path := strings.ReplaceAll(c.StateDir, "'", "'\\''")
	if runtime.GOOS == "windows" {
		path = strings.ReplaceAll(c.StateDir, "'", "''")
	}
	return "yue --state-dir '" + path + "' " + suffix
}
