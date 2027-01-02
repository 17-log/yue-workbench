package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/blang/semver/v4"
)

type commandFlags struct {
	taskFlags
	previewOnly, strictSync                             bool
	verify                                              bool
	updateStatus, rollback                              bool
	autoMode                                            string
	start, apply, scopesSet, clientNameSet              bool
	resume                                              string
	wait                                                time.Duration
	portal, clientName                                  string
	check, yes, local                                   bool
	keepLocal, useCompany, forkLocal                    bool
	account, password, code                             string
	apiKey                                              *string
	scopes                                              []string
	clients, model, targets, category, tags, connectors string
	mcp, all, raw                                       bool
	days, limit                                         int
	push                                                DirectPushSkillOptions
}

// Keep the server's complete payload, including unknown fields and exact JSON
// numbers in usage breakdowns and risk findings. Project only for compact output.
func (a *Agent) clientQuery(ctx context.Context, path string) (cliObject, error) {
	session, err := a.LoadDirectSession()
	if err != nil {
		return nil, errDirectNotLoggedIn
	}
	key, err := a.directSessionKey(session)
	if err != nil {
		return nil, err
	}
	var data cliObject
	_, err = a.directJSONCall(ctx, session.PortalURL, session.AllowHTTP, http.MethodGet, "/api/v1/client/"+path, key, nil, &data)
	if err != nil {
		return nil, err
	}
	if data == nil {
		return nil, errors.New("工作台返回空响应")
	}
	if data["ok"] == false {
		return nil, apiError{Code: fieldText(data, "code"), Message: cmp.Or(fieldText(data, "message"), fieldText(data, "error"), "工作台查询失败")}
	}
	data["ok"] = true
	return data, nil
}

func (a *Agent) DirectSearchSkills(ctx context.Context, query, category, tags string, limit int) (cliObject, error) {
	if limit <= 0 {
		return nil, errors.New("limit 必须大于 0")
	}
	q := url.Values{"q": {query}, "category": {category}, "tags": {tags}, "limit": {strconv.Itoa(limit)}}
	return a.clientQuery(ctx, "skills/search?"+q.Encode())
}

func (a *Agent) DirectShowSkill(ctx context.Context, slug string) (cliObject, error) {
	if !validLocalSkillSlug(slug) {
		return nil, errors.New("技能标识无效")
	}
	return a.clientQuery(ctx, "skills/"+url.PathEscape(slug)+"/show")
}

func (a *Agent) DirectGetBudget(ctx context.Context) (cliObject, error) {
	return a.clientQuery(ctx, "budget")
}

func (a *Agent) DirectGetUsage(ctx context.Context, days, limit int) (cliObject, error) {
	if days <= 0 || limit <= 0 {
		return nil, errors.New("days 和 limit 必须大于 0")
	}
	return a.clientQuery(ctx, fmt.Sprintf("usage?days=%d&limit=%d", days, limit))
}

func fieldText(data cliObject, key string) string {
	s, _ := data[key].(string)
	return s
}

func fieldFloat(data cliObject, key string) float64 {
	switch v := data[key].(type) {
	case json.Number:
		f, _ := v.Float64()
		return f
	case float64:
		return v
	case int64:
		return float64(v)
	case int:
		return float64(v)
	}
	return 0
}

func amount(data cliObject, key, currency string, fx float64) string {
	var micro int64
	switch v := data[key].(type) {
	case json.Number:
		if n, err := v.Int64(); err == nil {
			micro = n
		} else if f, err := v.Float64(); err == nil {
			micro = int64(math.Round(f))
		}
	case float64:
		micro = int64(math.Round(v))
	case int64:
		micro = v
	}
	if strings.EqualFold(currency, "USD") {
		if fx <= 0 {
			fx = 7.25
		}
		val := (float64(micro) / 1_000_000.0) / fx
		sign := ""
		if val < 0 {
			sign = "-"
			val = -val
		}
		if val != 0 && val < 0.01 {
			return fmt.Sprintf("%s$%.4f", sign, val)
		}
		return fmt.Sprintf("%s$%.2f", sign, val)
	}
	value := FormatMicroCNY(micro)
	if currency == "" || strings.EqualFold(currency, "CNY") {
		return value
	}
	return currency + " " + strings.TrimPrefix(value, "¥")
}

// Preserve the server's command for unconfigured and multi-client machines.
// A single managed assistant has an unambiguous target for the suggested command.
// The command line defaults and explicit --targets retain their existing behavior.
func (a *Agent) suggestSkillTarget(data cliObject) {
	slug := fieldText(data, "slug")
	command := fieldText(data, "install_command")
	if slug == "" || command != "yue skills install "+slug {
		return
	}
	targets, err := a.DirectSkillTargets()
	if err != nil {
		return
	}
	var selected string
	for _, target := range targets {
		meta, _ := readLocalSkillMeta(filepath.Join(target.AbsPath, metaSkillSlug))
		if meta == nil || !meta.BuiltinMeta || meta.ManagedBy != metaSkillSlug || meta.Slug != metaSkillSlug {
			continue
		}
		if selected != "" {
			return
		}
		selected = target.ID
	}
	if selected != "" {
		data["install_command"] = command + " --targets " + selected
	}
}

func compactSkill(data cliObject) cliObject {
	out := cliObject{
		"slug": data["slug"], "name": data["display_name"], "summary": data["summary"],
		"version": data["version"], "installed": data["installed_by_me"], "default": data["is_default"],
		"risk": data["risk_level"],
	}
	if deps, _ := data["required_connectors"].([]any); len(deps) > 0 {
		out["connectors"] = deps
	}
	for k, v := range out {
		if v == nil || v == "" {
			delete(out, k)
		}
	}
	if match, ok := data["match"]; ok {
		out["match"] = match
	}
	return out
}

func (c *cliRunner) command(ctx context.Context, a *Agent, cmd string, pos []string, f commandFlags) error {
	switch cmd {
	case "skills resolve", "skills show", "skills install", "skills remove", "skills push":
		if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
			return fmt.Errorf("用法：%s %s <技能标识或路径>", c.ProgName, cmd)
		}
	case "skills search":
	default:
		if len(pos) != 0 {
			return fmt.Errorf("%s 不接受位置参数", cmd)
		}
	}
	switch cmd {
	case "skills resolve":
		var actions []string
		if f.keepLocal {
			actions = append(actions, "keep_local")
		}
		if f.useCompany {
			actions = append(actions, "use_company")
		}
		if f.forkLocal {
			actions = append(actions, "fork_local")
		}
		if len(actions) != 1 {
			return errors.New("请只选择一种处理方式 --keep-local、--use-company 或 --fork-local")
		}
		res, err := a.DirectResolveSkillConflict(pos[0], actions[0], splitCSV(f.targets))
		if err != nil {
			return err
		}
		c.result = res
		fmt.Fprintf(c.human, "已处理技能 %s 的冲突（%s）。\n", res.Slug, strings.Join(res.Targets, ", "))
	case "skills search":
		data, err := a.DirectSearchSkills(ctx, strings.Join(pos, " "), f.category, f.tags, f.limit)
		if err != nil {
			return err
		}
		rows, _ := data["items"].([]any)
		if rows == nil {
			rows = []any{}
		}
		fmt.Fprintf(c.human, "找到 %v 项技能\n", data["total"])
		for i, row := range rows {
			sk, _ := row.(cliObject)
			fmt.Fprintf(c.human, "%s  %s  %s\n", sk["slug"], sk["display_name"], sk["summary"])
			if c.compact {
				rows[i] = compactSkill(sk)
			}
		}
		c.result = data
		if c.compact {
			out := cliObject{"ok": true, "query": data["query"], "total": data["total"], "items": rows}
			if match, ok := data["match"]; ok {
				out["match"] = match
			}
			c.result = out
		}
	case "skills show":
		data, err := a.DirectShowSkill(ctx, pos[0])
		if err != nil {
			return err
		}
		cleanMD := cmp.Or(fieldText(data, "skill_md_clean"), fieldText(data, "skill_md"))
		if f.raw {
			c.asJSON, c.compact = false, false
			risk, scripts := fieldText(data, "risk_level"), ""
			if data["has_scripts"] == true {
				scripts = "，含脚本"
			}
			if risk == "medium" || risk == "high" || scripts != "" {
				fmt.Fprintf(c.Stderr, "[YUE] 注意：该技能风险等级 %s%s；技能内容仅供参考，执行其中命令前须经用户确认。\n", cmp.Or(risk, "low"), scripts)
			}
			rawMD := cmp.Or(fieldText(data, "skill_md"), fieldText(data, "skill_md_clean"))
			_, err = io.WriteString(c.Stdout, rawMD)
			return err
		}
		a.suggestSkillTarget(data)
		c.result = data
		if c.compact {
			sk := compactSkill(data)
			// Keep the legacy "risk" key and preserve false vs an absent field.
			for _, key := range []string{"risk_level", "has_scripts"} {
				if value, ok := data[key]; ok {
					sk[key] = value
				}
			}
			sk["ok"], sk["skill_md_clean"], sk["install_command"] = true, cleanMD, data["install_command"]
			c.result = sk
		}
		fmt.Fprintf(c.human, "%v (%v) v%v · 风险 %v\n%s\n%s\n", data["display_name"], data["slug"], data["version"], data["risk_level"], cleanMD, fieldText(data, "install_command"))
	case "skills list":
		skills, err := a.DirectListSkills(ctx)
		if err != nil {
			return err
		}
		c.result = cliObject{"ok": true, "total": len(skills), "skills": skills}
		if c.compact {
			items := make([]cliObject, 0, len(skills))
			for _, sk := range skills {
				item := cliObject{"slug": sk.Slug, "name": cmp.Or(sk.DisplayName, sk.Name), "version": sk.Version, "status": sk.Status}
				if len(sk.InstalledTargets) > 0 {
					item["targets"] = sk.InstalledTargets
				}
				items = append(items, item)
			}
			c.result = cliObject{"ok": true, "total": len(items), "items": items}
		}
		if len(skills) == 0 {
			fmt.Fprintln(c.human, "技能中心暂无已发布的技能。")
			return nil
		}
		for _, sk := range skills {
			stLabel := "未安装"
			if sk.Status == "installed" {
				stLabel = "已安装 v" + sk.LocalVersion
			} else if sk.Status == "conflict" {
				stLabel = "有本地修改"
			} else if sk.Status == "update_available" {
				stLabel = fmt.Sprintf("有更新 (v%s -> v%s)", sk.LocalVersion, sk.Version)
			}
			extra := ""
			if sk.HasScripts {
				extra += " [含脚本]"
			}
			if len(sk.InstalledTargets) > 0 {
				extra += " (" + strings.Join(sk.InstalledTargets, ",") + ")"
			}
			fmt.Fprintf(c.human, "%-26s v%-9s %-22s %s%s\n", sk.Slug, sk.Version, stLabel, sk.Name, extra)
		}
		return nil

	case "skills local":
		items, err := a.ScanLocalSkills()
		if err != nil {
			return err
		}
		if items == nil {
			items = []LocalDiscoveredSkill{}
		}
		c.result = cliObject{"ok": true, "total": len(items), "skills": items}
		if c.compact {
			short := make([]cliObject, 0, len(items))
			for _, it := range items {
				short = append(short, cliObject{"source": it.Source, "slug": it.Slug, "name": it.DisplayName, "managed": it.Managed, "path": it.Path})
			}
			c.result = cliObject{"ok": true, "total": len(short), "items": short}
		}
		if len(items) == 0 {
			fmt.Fprintln(c.human, "未在本机客户端技能目录发现可用技能。")
			return nil
		}
		for _, it := range items {
			tag := "本地"
			if it.Managed {
				tag = "团队受管"
			}
			fmt.Fprintf(c.human, "%-12s %-24s %-16s [%s] %s\n", it.Source, it.Slug, it.DisplayName, tag, it.Path)
		}
		return nil

	case "skills install":
		res, err := a.DirectInstallSkill(ctx, pos[0], splitCSV(f.targets))
		if err != nil {
			if exit, _, _ := cliFailure(err); exit == 3 {
				c.result = cliObject{"slug": pos[0], "conflicts": []cliObject{{"slug": pos[0], "reason": err.Error()}}}
			}
			return err
		}
		notice := "请在客户端新建会话使用技能。"
		if len(res.Conflicts) > 0 {
			notice = "已保留有冲突的本地文件。"
		}
		out := cliObject{
			"ok": true, "slug": res.Slug, "display_name": res.Name, "version": res.Version,
			"targets": res.Targets, "installed_paths": res.Paths, "files_count": res.FilesCount,
			"prompt_hint": fmt.Sprintf("用「%s」这个技能帮我完成今天的任务", res.Name), "notice": notice,
		}
		c.result = out
		if len(res.Targets) > 0 {
			fmt.Fprintf(c.human, "已安装技能 %s (%s) v%s（%d 个文件）\n", res.Name, res.Slug, res.Version, res.FilesCount)
			for _, path := range res.Paths {
				fmt.Fprintln(c.human, path)
			}
		}
		if len(res.Conflicts) > 0 {
			out["conflicts"] = res.Conflicts
			return errCLIPartial
		}
	case "skills sync":
		summary, err := a.DirectSyncSkills(ctx, splitCSV(f.targets), DirectSkillSyncOptions{IncludeAll: f.all})
		if err != nil {
			return err
		}
		out := cliObject{
			"ok": true, "targets": summary.Targets, "installed": summary.Installed,
			"updated": summary.Updated, "up_to_date": summary.UpToDate, "pruned": summary.Pruned,
			"failed": summary.Failed,
		}
		partial := summary.Failed > 0 || len(summary.Conflicts) > 0
		if !c.compact || partial {
			out["errors"], out["conflicts"], out["results"] = summary.Errors, summary.Conflicts, summary.Results
		}
		c.result = out
		fmt.Fprintf(c.human, "企业技能同步（%s）新安装 %d 项，更新 %d 项，已是最新 %d 项，清理下架 %d 项，冲突 %d 项。\n", strings.Join(summary.Targets, ", "), summary.Installed, summary.Updated, summary.UpToDate, summary.Pruned, len(summary.Conflicts))
		if partial {
			if !c.machine() {
				for _, failure := range summary.Errors {
					fmt.Fprintf(c.Stderr, "%s（%s）：%s。%s\n", failure.Name, failure.Slug, failure.Message, failure.Hint)
				}
			}
			return errCLIPartial
		}
	case "skills remove":
		res, err := a.DirectRemoveSkill(pos[0], splitCSV(f.targets))
		if err != nil {
			return err
		}
		c.result = struct {
			OK bool `json:"ok"`
			DirectSkillRemoveResult
		}{true, res}
		if c.compact {
			out := cliObject{"ok": true, "slug": res.Slug, "removed_targets": res.RemovedTargets}
			if len(res.SkippedUnmanaged) > 0 {
				out["skipped_unmanaged"] = res.SkippedUnmanaged
			}
			c.result = out
		}
		if len(res.RemovedTargets) > 0 {
			fmt.Fprintf(c.human, "已卸载受管技能 %s（目标：%s）。\n", res.Slug, strings.Join(res.RemovedTargets, ", "))
		}
		if len(res.SkippedUnmanaged) > 0 {
			fmt.Fprintf(c.human, "已跳过非 YUE 受管的个人目录：%s\n", strings.Join(res.SkippedUnmanaged, ", "))
		}
		if len(res.RemovedTargets) == 0 && len(res.SkippedUnmanaged) == 0 {
			fmt.Fprintf(c.human, "未在目标目录中找到已安装的受管技能 %s。\n", res.Slug)
		}
		return nil

	case "skills push":
		f.push.RequiredConnectors = splitCSV(f.connectors)
		f.push.TargetClients = splitCSV(f.targets)
		res, err := a.DirectPushLocalSkill(ctx, pos[0], f.push)
		if err != nil {
			return err
		}
		sess, _ := a.LoadDirectSession()
		share := ""
		if sess.PortalURL != "" && res.Slug != "" {
			share = strings.TrimRight(sess.PortalURL, "/") + "/#skills?install=" + url.QueryEscape(res.Slug)
		}
		c.result = struct {
			OK       bool   `json:"ok"`
			ShareURL string `json:"share_url,omitempty"`
			DirectPushSkillResult
		}{true, share, res}
		if c.compact {
			out := cliObject{"ok": true, "slug": res.Slug, "name": cmp.Or(res.DisplayName, res.Name), "version": res.Version, "state": res.State}
			if share != "" {
				out["share_url"] = share
			}
			c.result = out
		}
		stateLabel := "已发布到团队共享"
		if res.State == "submitted" {
			stateLabel = "已提交管理员审核"
		}
		fmt.Fprintf(c.human, "上传成功：%s (%s) v%s — %s\n", res.Name, res.Slug, res.Version, stateLabel)
		return nil

	case "budget":
		data, err := a.DirectGetBudget(ctx)
		if err != nil {
			return err
		}
		c.result = data
		currency := fieldText(data, "currency")
		fx := fieldFloat(data, "fx_cny_per_usd")
		limit, remaining := "不限额", "不限额"
		if data["unlimited"] != true {
			limit, remaining = amount(data, "limit_micro", currency, fx), amount(data, "remaining_micro", currency, fx)
		}
		spent := amount(data, "spent_micro", currency, fx)
		if data["unlimited"] == true && spent == "¥0.00" {
			spent = "¥0"
		}
		if c.compact {
			out := cliObject{
				"ok": true, "month": data["month"], "currency": currency, "billing_mode": data["billing_mode"],
				"unlimited": data["unlimited"], "limit": limit, "spent": spent, "remaining": remaining,
				"usage_pct": data["usage_pct"], "can_request_budget": data["can_request_budget"],
			}
			if data["can_request_budget"] == true {
				sess, _ := a.LoadDirectSession()
				out["portal_budget_url"] = strings.TrimRight(sess.PortalURL, "/") + "/#keys?action=request-budget"
			}
			c.result = out
		}
		fmt.Fprintf(c.human, "%v  预算 %s，已用 %s，剩余 %s\n", data["month"], limit, spent, remaining)
	case "usage":
		data, err := a.DirectGetUsage(ctx, f.days, f.limit)
		if err != nil {
			return err
		}
		c.result = data
		totals, _ := data["totals"].(cliObject)
		currency := fieldText(data, "currency")
		fx := fieldFloat(data, "fx_cny_per_usd")
		actual := amount(totals, "actual_micro", currency, fx)
		if c.compact {
			short := cliObject{
				"requests": totals["requests"], "failed": totals["failed_requests"],
				"tokens": totals["total_tokens"], "cache_hit_rate": totals["cache_hit_rate"], "actual": actual,
				"avg_latency_ms": totals["avg_latency_ms"],
			}
			c.result = cliObject{
				"ok": true, "days": data["days"], "currency": currency, "totals": short,
				"by_model": data["by_model"], "by_skill": data["by_skill"],
			}
		}
		fmt.Fprintf(c.human, "近 %v 天  请求 %v 次，失败 %v 次，Token %v，实际费用 %s，平均延迟 %v ms\n", data["days"], totals["requests"], totals["failed_requests"], totals["total_tokens"], actual, totals["avg_latency_ms"])
	case "connectors":
		data, err := a.DirectGetConnectors(ctx)
		if err != nil {
			return err
		}
		if f.verify {
			for i := range data.CLITools {
				row := &data.CLITools[i]
				if row.Installed && row.Status == "unknown" && officeDefaults[row.Preset].Command != "" {
					row.officeStatus = checkDetectedOfficeStatus(ctx, row.Preset, row.Command, row.BinaryPath, a.office.read)
					row.Status, row.Detail = row.officeStatus.display()
				}
			}
		}
		if c.compact {
			for i := range data.CLITools {
				tool := &data.CLITools[i]
				tool.DirectMCPConnector = DirectMCPConnector{Slug: tool.Slug, Command: tool.Command, Name: tool.Name, Transport: tool.Transport}
			}
			for i := range data.MCPConnectors {
				m := &data.MCPConnectors[i]
				m.DirectMCPConnector = DirectMCPConnector{Slug: m.Slug, Name: m.Name, Transport: m.Transport}
			}
		}
		c.result = data
		for _, row := range data.CLITools {
			fmt.Fprintf(c.human, "%s  %s  %s\n", row.Command, row.Status, row.Detail)
		}
		for _, row := range data.MCPConnectors {
			fmt.Fprintf(c.human, "%s  %s  %s\n", row.Name, row.Status, row.Detail)
		}
	case "doctor":
		return c.doctor(ctx, a)
	}
	return nil
}

type CLIReadiness struct {
	DirectMCPConnector
	Installed  bool   `json:"installed"`
	BinaryPath string `json:"binary_path"`
	officeStatus
	EnabledByOrg bool   `json:"enabled_by_org"`
	Status       string `json:"status"`
	Detail       string `json:"detail"`
	InstallHint  string `json:"install_hint"`
	AuthCommand  string `json:"auth_command"`
}

type MCPReadiness struct {
	DirectMCPConnector
	Status         string   `json:"status"`
	Detail         string   `json:"detail"`
	Proxied        bool     `json:"proxied"`
	MissingEnvKeys []string `json:"missing_env_keys"`
}

type DirectConnectorReport struct {
	OK            bool           `json:"ok"`
	CLITools      []CLIReadiness `json:"cli_tools"`
	MCPConnectors []MCPReadiness `json:"mcp_connectors"`
}

func probeLocalOfficeCLIs(home string, session DirectSession, env map[string]map[string]string) []CLIReadiness {
	tools := session.EnabledCLITools()
	enabled := len(tools)
	for _, id := range []string{"dingtalk_cli", "feishu_cli", "wecom_cli"} {
		tools = append(tools, DirectMCPConnector{Preset: id, Command: officeDefaults[id].Command})
	}
	seen := map[string]bool{}
	var result []CLIReadiness
	for i, tool := range tools {
		preset := officePreset(tool.Preset, tool.Command)
		id := cmp.Or(preset, tool.EffectiveSlug(), tool.Command)
		if seen[id] {
			continue
		}
		seen[id] = true
		local := LocalConnectorStatus{
			Preset: cmp.Or(preset, tool.Preset), Slug: tool.Slug, Name: tool.Name, Command: tool.Command,
			AuthMode: tool.AuthMode, Transport: tool.Transport, InstallHint: tool.InstallHint,
			AuthCommand: tool.AuthCommand, DocsURL: tool.DocsURL,
		}
		applyOfficeDefaults(&local)
		tool.Headers, tool.Args = nil, nil
		tool.Kind, tool.Preset, tool.Command = "cli_tool", local.Preset, local.Command
		tool.Slug, tool.Name = cmp.Or(local.Slug, tool.EffectiveSlug()), cmp.Or(local.Name, local.Command)
		tool.AuthMode, tool.Transport, tool.DocsURL = local.AuthMode, local.Transport, local.DocsURL
		path := findLocalCommand(home, candidateCommandsForConnector(local)...)
		row := CLIReadiness{
			DirectMCPConnector: tool, Installed: path != "", BinaryPath: path,
			officeStatus: uncheckedOffice("unverified"), EnabledByOrg: i < enabled,
			InstallHint: local.InstallHint, AuthCommand: local.AuthCommand,
		}
		missing := missingConnectorEnvKeys(tool.Slug, tool.EnvKeys, env)
		switch {
		case path == "":
			row.Status, row.Detail = "not_installed", "未检测到本机命令"
			row.AuthState = "not_installed"
		case len(missing) > 0:
			row.Status, row.Detail = "needs_auth", "缺少凭据 "+strings.Join(missing, ", ")
			row.AuthState = "missing_credentials"
		case preset != "":
			row.Status, row.Detail = row.officeStatus.display()
		default:
			row.Status, row.Detail = "unknown", "已安装，尚未验证自定义工具"
		}
		result = append(result, row)
	}
	return result
}

func (a *Agent) DirectGetConnectors(ctx context.Context) (DirectConnectorReport, error) {
	var report DirectConnectorReport
	session, err := a.LoadDirectSession()
	if err != nil {
		return report, errDirectNotLoggedIn
	}
	key, err := a.directSessionKey(session)
	if err != nil {
		return report, err
	}
	var payload struct {
		OK      *bool                `json:"ok"`
		Code    string               `json:"code"`
		Message string               `json:"message"`
		CLI     []DirectMCPConnector `json:"cli_tools"`
		MCP     []DirectMCPConnector `json:"mcp_connectors"`
	}
	status, err := a.directJSONCall(ctx, session.PortalURL, session.AllowHTTP, http.MethodGet, "/api/v1/client/connectors", key, nil, &payload)
	if err == nil {
		if payload.OK != nil && !*payload.OK {
			return report, apiError{Code: payload.Code, Message: payload.Message}
		}
		session.CLITools, session.MCPConnectors = payload.CLI, payload.MCP
	} else if status != 404 {
		return report, err
	}
	home, err := a.userHomeDir()
	if err != nil {
		return report, err
	}
	env := a.LoadConnectorEnv()
	report.OK = true
	report.CLITools = probeLocalOfficeCLIs(home, session, env)
	report.MCPConnectors = []MCPReadiness{}
	for _, m := range session.MCPConnectors {
		if !m.IsEnabled() || m.IsCLITool() {
			continue
		}
		m.Headers, m.Args = nil, nil
		m.Slug = m.EffectiveSlug()
		missing := missingConnectorEnvKeys(m.Slug, m.EnvKeys, env)
		row := MCPReadiness{DirectMCPConnector: m, Proxied: m.Proxied, MissingEnvKeys: append([]string{}, missing...)}
		switch {
		case len(missing) > 0:
			row.Status, row.Detail = "needs_auth", "缺少凭据 "+strings.Join(missing, ", ")
		case m.Proxied:
			row.Status, row.Detail = "configured", "已配置网关代理，连通性与权限未验证"
		case strings.EqualFold(m.Transport, "stdio") && findLocalCommand(home, m.Command) == "":
			row.Status, row.Detail = "not_installed", "未检测到本机命令"
		case m.EffectiveEndpoint() == "" && m.Command == "":
			row.Status, row.Detail = "unknown", "尚未配置服务入口"
		default:
			row.Status, row.Detail = "configured", "已配置服务入口，连通性与权限未验证"
		}
		report.MCPConnectors = append(report.MCPConnectors, row)
	}
	return report, nil
}

type DoctorIssue struct {
	Severity string `json:"severity"`
	Code     string `json:"code"`
	Message  string `json:"message"`
	Hint     string `json:"hint"`
}

func (a *Agent) doctorBridge(ctx context.Context, portal string) cliObject {
	state, running := CheckRunningGUI(ctx, a.Dir)
	b := (&LocalGUI{agent: a}).bridgeStatusSnapshot()
	if running && state.BridgeURL != "" {
		b.Enabled, b.URL, b.Addr = true, state.BridgeURL, strings.TrimPrefix(state.BridgeURL, "http://")
	}
	b.Listening = false
	if (!running || state.BridgeURL != "") && b.Enabled && validGUIOrigin(b.URL) {
		ping, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ping, http.MethodGet, b.URL+"/bridge/ping", nil)
		if err == nil {
			if u, err := url.Parse(portal); err == nil && u.Host != "" {
				req.Header.Set("Origin", normalizeOriginURL(u))
			}
			if resp, err := localGUIClient.Do(req); err == nil {
				defer resp.Body.Close()
				var reply struct {
					OK bool
				}
				if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&reply) == nil {
					b.Listening = resp.StatusCode == http.StatusOK && reply.OK
				}
			}
		}
	}
	return cliObject{"gui_running": running, "enabled": b.Enabled, "listening": b.Listening, "url": b.URL, "addr": b.Addr}
}

func (c *cliRunner) doctor(ctx context.Context, a *Agent) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	home, err := a.userHomeDir()
	if err != nil {
		return err
	}
	clients, err := a.InspectMultiClient(ctx)
	if err != nil {
		return err
	}
	issues := []DoctorIssue{}
	healthy := true
	issue := func(severity, code, message, hint string) {
		issues = append(issues, DoctorIssue{severity, code, message, hint})
		if severity == "error" {
			healthy = false
		}
	}
	session, _ := a.LoadDirectSession()
	logged := a.HasDirectSession()
	var bootstrapErr error
	var advisory *ClientVersionAdvisory
	if logged {
		fresh, err := a.fetchDirectBootstrap(ctx)
		bootstrapErr = err
		if err == nil {
			session = fresh
		}
		if !authFailure(err) {
			advisory = clientVersionAdvisory(session)
			if advisory != nil {
				issue(advisory.Severity, advisory.Code, advisory.Message, advisory.Hint)
			}
		}
	}
	probe := a.DirectProbeGateway(ctx)
	valid := logged && (probe.OK || bootstrapErr == nil)
	gatewayScopeMissing := bootstrapErr == nil && session.ScopeMode == "scoped" && !slices.Contains(session.Scopes, "gateway:invoke") && probe.StatusCode == 401
	if !logged {
		issue("error", "NOT_LOGGED_IN", "尚未登录企业工作台", "运行 yue login 或打开 yue gui 登录。")
	} else if gatewayScopeMissing {
		issue("warn", "SCOPE_MISSING", "当前令牌缺少 gateway:invoke 权限", "如需调用模型，请在 yue auth login 时申请 gateway:invoke 权限。")
	} else if !probe.OK {
		issue("error", "GATEWAY_UNAVAILABLE", probe.Error, "检查网关地址和登录凭证。")
	}
	scopeWarning := func(err error) bool {
		var remote apiError
		if !errors.As(err, &remote) || remote.Code != "INSUFFICIENT_SCOPE" {
			return false
		}
		_, _, hint := cliFailure(err)
		issue("warn", "SCOPE_MISSING", remote.Message, hint)
		return true
	}
	budget, bErr := a.DirectGetBudget(ctx)
	health := "unavailable"
	if bErr == nil {
		health = "ok"
		remaining, _ := budget["remaining_micro"].(json.Number)
		balance, _ := remaining.Int64()
		pct, _ := budget["usage_pct"].(json.Number)
		usage, _ := pct.Float64()
		if budget["unlimited"] != true {
			if balance <= 0 {
				health = "exhausted"
				issue("error", "BUDGET_EXHAUSTED", "可用预算已用完", "请在企业工作台申请额度。")
			} else if usage >= 80 {
				health = "warning"
				issue("warn", "BUDGET_LOW", "预算已使用至少 80%", "请查看 yue budget。")
			}
		}
	} else if logged && !scopeWarning(bErr) {
		issue("warn", "BUDGET_UNAVAILABLE", "暂时无法查询预算", "检查工作台连接及版本。")
	}
	connectors, connErr := a.DirectGetConnectors(ctx)
	if connErr != nil {
		connectors.CLITools = probeLocalOfficeCLIs(home, session, a.LoadConnectorEnv())
		if logged && !scopeWarning(connErr) {
			issue("warn", "CONNECTORS_UNAVAILABLE", "暂时无法查询企业工具", "检查工作台连接。")
		}
	}
	if logged && (authFailure(bootstrapErr) || authFailure(bErr) || authFailure(connErr) || (probe.StatusCode == 401 && !gatewayScopeMissing) || probe.StatusCode == 403) {
		valid = false
		issue("error", "AUTH_EXPIRED", "工作台凭证无效或权限不足", "请重新登录或联系管理员。")
	} else if logged && bErr == nil {
		valid = true
	}
	bridge := a.doctorBridge(ctx, session.PortalURL)
	if bridge["gui_running"] == true && bridge["enabled"] == true && bridge["listening"] != true {
		issue("warn", "BRIDGE_UNAVAILABLE", "桌面桥接未监听", "检查本机端口或重启桌面助手。")
	}
	installed := a.DirectListLocalInstalledSkills()
	conflicts := a.localConflicts()
	if len(conflicts) > 0 {
		issue("warn", "SKILL_CONFLICT", "存在待处理的本地技能修改", "打开 yue gui 处理冲突。")
	}
	metaTargets := []string{}
	targets, _ := a.DirectSkillTargets()
	for _, target := range targets {
		if m, _ := readLocalSkillMeta(filepath.Join(target.AbsPath, metaSkillSlug)); m != nil && m.BuiltinMeta {
			metaTargets = append(metaTargets, target.ID)
		}
	}
	interval, _ := skillSyncTiming()
	path, _ := exec.LookPath("yue")
	agentPath, _ := exec.LookPath("yue-agent")
	if path == "" {
		issue("warn", "CLI_NOT_IN_PATH", "PATH 中未找到 yue", "将 yue 所在目录加入 PATH 后重开终端。")
	}
	update := a.checkCLIUpdateSummary(ctx)
	if update.Code == "UPDATE_AVAILABLE" {
		issue("warn", "CLI_UPDATE_AVAILABLE", "发现命令行新版本 "+update.Latest, "运行 yue update 升级。")
	}
	server := cliObject{
		"server_version": session.ServerVersion, "min_client_version": session.MinClientVersion, "latest_client_version": session.LatestClientVersion, "download_url": safeDownloadURL(session.DownloadURL),
		"portal_url": session.PortalURL, "gateway_url": cmp.Or(probe.GatewayURL, session.GatewayURL),
		"ok": probe.OK, "status_code": probe.StatusCode, "latency_ms": probe.LatencyMS,
		"models_count": probe.ModelsCount, "error": probe.Error,
	}
	auth := cliObject{
		"logged_in": logged, "username": session.User.Username,
		"display_name": session.User.DisplayName, "department_name": session.User.DepartmentName,
		"role": session.User.Role, "tenant_name": session.Tenant.Name, "key_prefix": session.KeyPrefix,
		"auth_valid": valid,
	}
	funds := cliObject{"available": bErr == nil, "health": health}
	if bErr == nil {
		for _, key := range []string{"unlimited", "currency", "billing_mode", "limit_micro", "spent_micro", "remaining_micro", "usage_pct"} {
			funds[key] = budget[key]
		}
	}
	skills := cliObject{
		"installed_count": len(installed), "meta_skill_installed": len(metaTargets) > 0,
		"conflicts_count": len(conflicts), "conflicts": conflicts,
		"autosync_interval_sec": int(interval.Seconds()),
	}
	cli := cliObject{
		"version": clientVersion(), "yue_in_path": path != "", "yue_path": path,
		"yue_agent_path": agentPath, "allowlist": inspectCLIAllowlist(home),
		"meta_skill_targets": metaTargets,
	}
	c.result = cliObject{
		"ok": true, "healthy": healthy, "server": server, "auth": auth, "budget": funds,
		"bridge": bridge, "skills": skills, "clients": clients.Clients,
		"office_cli": connectors.CLITools, "cli": cli, "issues": issues,
	}
	if c.compact {
		c.result = cliObject{
			"ok": true, "healthy": healthy, "logged_in": logged, "gateway_ok": probe.OK, "budget": health,
			"conflicts": len(conflicts), "issues": issues,
		}
	}
	c.result.(cliObject)["update"] = update
	if advisory != nil {
		c.result.(cliObject)["version_advisory"] = advisory
	}
	if session.ServerVersion != "" || session.MinClientVersion != "" || session.LatestClientVersion != "" {
		fmt.Fprintf(c.human, "服务端 %s，最低客户端版本 %s，最新客户端版本 %s\n", cmp.Or(session.ServerVersion, "未知"), cmp.Or(session.MinClientVersion, "未知"), cmp.Or(session.LatestClientVersion, "未知"))
	}
	fmt.Fprintf(c.human, "YUE %s  健康 %t，登录 %t，网关 %t，预算 %s，桥接监听 %t，已安装技能 %d 项\n", clientVersion(), healthy, logged, probe.OK, health, bridge["listening"], len(installed))
	for _, client := range clients.Clients {
		fmt.Fprintf(c.human, "%s  检测到 %t，已连接 %t\n", client.Title, client.Detected, client.Connected)
	}
	for _, tool := range connectors.CLITools {
		fmt.Fprintf(c.human, "%s  %s\n", tool.Command, tool.Detail)
	}
	for _, i := range issues {
		fmt.Fprintf(c.human, "[%s] %s  %s\n", i.Severity, i.Message, i.Hint)
	}
	return nil
}

type ClientVersionAdvisory struct {
	DoctorIssue
	ClientVersion       string `json:"client_version"`
	MinClientVersion    string `json:"min_client_version,omitempty"`
	LatestClientVersion string `json:"latest_client_version,omitempty"`
	DownloadURL         string `json:"download_url,omitempty"`
}

func safeDownloadURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}
	return u.String()
}

func compareSemVer(a, b string) int {
	left, err := semver.ParseTolerant(a)
	if err != nil {
		return 0
	}
	right, err := semver.ParseTolerant(b)
	if err != nil {
		return 0
	}
	return left.Compare(right)
}

func clientVersionAdvisory(s DirectSession) *ClientVersionAdvisory {
	issue := DoctorIssue{Severity: "warn", Hint: "请从企业工作台下载并升级客户端。"}
	switch {
	case compareSemVer(clientVersion(), s.MinClientVersion) < 0:
		issue.Code = "CLIENT_VERSION_UNSUPPORTED"
		issue.Message = fmt.Sprintf("当前客户端 %s 低于最低支持版本 %s，部分功能可能无法使用。", clientVersion(), s.MinClientVersion)
	case compareSemVer(clientVersion(), s.LatestClientVersion) < 0:
		issue.Code = "CLIENT_UPDATE_AVAILABLE"
		issue.Message = fmt.Sprintf("发现新版本 %s，当前客户端版本为 %s。", s.LatestClientVersion, clientVersion())
	default:
		return nil
	}
	download := safeDownloadURL(s.DownloadURL)
	if download != "" {
		issue.Hint = "请下载并升级客户端 " + download
	}
	return &ClientVersionAdvisory{DoctorIssue: issue, ClientVersion: clientVersion(), MinClientVersion: s.MinClientVersion, LatestClientVersion: s.LatestClientVersion, DownloadURL: download}
}
