package agent

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
)

type CLIOptions struct {
	Stdout, Stderr    io.Writer
	Stdin             io.Reader
	ProgName          string
	DefaultGUI        bool
	StateDir, HomeDir string
}

type cliRunner struct {
	explicitState bool
	CLIOptions
	asJSON, compact, allowHTTP, noBrowser, confirm, once, help bool
	portal, desktopConfig                                      string
	human                                                      io.Writer
	result                                                     any
}

type cliObject = map[string]any

var errCLIPartial = errors.New("部分操作未完成，已保留本地修改或失败项目")

type cliCodeError struct {
	ExitCode            int
	Code, Message, Hint string
	Extra               map[string]any
}

func (e cliCodeError) Error() string { return e.Message }

func authFailure(err error) bool {
	var e apiError
	errors.As(err, &e)
	switch e.Code {
	case "INSUFFICIENT_SCOPE", "SCOPE_EXCEEDS_ROLE", "INVALID_SCOPE":
		return false
	}
	return errors.Is(err, errDirectNotLoggedIn) || e.Status == 401 || e.Status == 403 || e.Code == "UNAUTHORIZED" || e.Code == "AUTH_EXPIRED"
}

func cliErrorFields(err error) cliObject {
	var local cliCodeError
	if errors.As(err, &local) {
		return local.Extra
	}
	var remote directAPIError
	if !errors.As(err, &remote) {
		var e apiError
		if errors.As(err, &e) && e.Status == 422 {
			if findings := extractRedactedPushFindings(e.Message); len(findings) > 0 {
				return cliObject{"details": cliObject{"findings": findings}, "findings": findings}
			}
		}
		return nil
	}
	if remote.Details == nil {
		return nil
	}
	if remote.Status == 422 {
		fields := cliObject{"details": remote.Details}
		if v, ok := remote.Details["findings"]; ok {
			fields["findings"] = v
		}
		return fields
	}
	switch remote.Code {
	case "INSUFFICIENT_SCOPE":
		fields := cliObject{}
		for _, k := range []string{"required_scope", "granted_scopes", "role_allows"} {
			if v, ok := remote.Details[k]; ok {
				fields[k] = v
			}
		}
		return fields
	case "INVALID_SCOPE", "SCOPE_EXCEEDS_ROLE":
		return cliObject{"details": remote.Details}
	}
	return nil
}

func cliFailure(err error) (int, string, string) {
	var local cliCodeError
	if errors.As(err, &local) {
		return local.ExitCode, local.Code, local.Hint
	}
	var e apiError
	errors.As(err, &e)
	var remote directAPIError
	errors.As(err, &remote)
	hint := fieldText(remote.Details, "hint")
	switch e.Code {
	case "INSUFFICIENT_SCOPE":
		return 2, e.Code, cmp.Or(hint, "当前令牌缺少权限，请运行 yue whoami --json 查看权限。")
	case "SCOPE_EXCEEDS_ROLE":
		return 2, e.Code, cmp.Or(hint, "请求的权限超出当前角色允许范围，请联系企业管理员。")
	case "INVALID_SCOPE":
		return 1, e.Code, "权限参数无效，请运行 yue discover --json 查看可用权限。"
	case "CLI_RELEASE_MISMATCH":
		return 1, e.Code, "发布文件与清单不符，请联系企业管理员重新发布。"
	case "ACCESS_DENIED":
		return 2, e.Code, cmp.Or(hint, "授权已被拒绝，请重新运行 yue auth login。")
	case "DEVICE_LOGIN_EXPIRED":
		return 2, e.Code, "授权已过期，请重新运行 yue auth login。"
	}
	switch {
	case errors.Is(err, errDirectNotLoggedIn):
		return 2, "DIRECT_NOT_LOGGED_IN", "请运行 yue auth login 登录企业工作台。"
	case errors.Is(err, ErrCleanupRetained):
		return 4, "CLEANUP_RETAINED", "请检查保留的本机修改。"
	case errors.Is(err, ErrAgentBusy):
		return 1, "AGENT_BUSY", "请先退出 YUE 桌面助手或等待其他写入操作结束后重试。"
	case authFailure(err):
		return 2, cmp.Or(e.Code, "DIRECT_NOT_LOGGED_IN"), "请运行 yue login 或打开 yue gui 重新登录。"
	case e.Status == 409 && e.Code == "API_KEY_LIMIT_REACHED":
		return 1, e.Code, "个人有效密钥已达上限，请在工作台「密钥与用量」吊销不再使用的旧密钥后重试。"
	case errors.Is(err, errCLIPartial), errors.Is(err, errSkillConflict),
		e.Status == 409 && (e.Code == "VERSION_CONFLICT" || e.Code == "IMPORT_CONFLICT" || e.Code == "ACTIVE_SKILL_VERSION"),
		strings.HasPrefix(err.Error(), "SKILL_LOCAL_CONFLICT"), strings.HasPrefix(err.Error(), "SKILL_LOCAL_SYMLINK_CONFLICT"):
		return 3, cmp.Or(e.Code, "SKILL_CONFLICT"), "请检查失败项目，在 yue gui 中处理本地修改后重试。"
	case e.Status == 409:
		return 3, e.Code, "状态已变化，请刷新后重试。"
	}
	return 1, cmp.Or(e.Code, "CLI_ERROR"), "请检查命令参数，或运行 yue doctor 查看连接状态。"
}

// RunCLI runs one invocation without changing process-wide flags or streams.
func RunCLI(ctx context.Context, args []string, opts CLIOptions) int {
	enableUTF8Console()
	if opts.Stdout == nil {
		opts.Stdout = os.Stdout
	}
	if opts.Stderr == nil {
		opts.Stderr = os.Stderr
	}
	if opts.Stdin == nil {
		opts.Stdin = os.Stdin
	}
	opts.ProgName = cmp.Or(opts.ProgName, "yue")
	c := cliRunner{CLIOptions: opts}
	err := c.run(ctx, args)
	code := 0
	if err != nil {
		// A malformed flag may have stopped parsing before the output option.
		for _, arg := range args {
			if arg == "--" {
				break
			}
			switch arg {
			case "-json", "--json", "-json=true", "--json=true":
				c.asJSON = true
			case "-compact", "--compact", "-compact=true", "--compact=true":
				c.compact = true
			}
		}
		var name, hint string
		code, name, hint = cliFailure(err)
		if !c.machine() {
			fmt.Fprintln(c.Stderr, err)
			fmt.Fprintln(c.Stderr, hint)
			return code
		}
		data, _ := c.result.(cliObject)
		if data == nil {
			data = cliObject{}
		}
		maps.Copy(data, cliErrorFields(err))
		data["ok"], data["code"], data["error"], data["hint"] = false, name, err.Error(), hint
		c.result = data
	}
	if c.machine() {
		if c.result == nil {
			c.result = cliObject{"ok": true}
		}
		enc := json.NewEncoder(c.Stdout)
		enc.SetEscapeHTML(false)
		if !c.compact {
			enc.SetIndent("", "  ")
		}
		if err := enc.Encode(c.result); err != nil {
			fmt.Fprintln(c.Stderr, err)
			return 1
		}
	}
	return code
}

func (c *cliRunner) machine() bool { return c.asJSON || c.compact }

func (c *cliRunner) flags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.BoolVar(&c.asJSON, "json", c.asJSON, "输出 JSON")
	fs.BoolVar(&c.compact, "compact", c.compact, "输出单行精简 JSON")
	fs.StringVar(&c.StateDir, "state-dir", c.StateDir, "本机状态目录")
	fs.StringVar(&c.portal, "portal", c.portal, "企业工作台地址")
	fs.StringVar(&c.desktopConfig, "desktop-config", c.desktopConfig, "桌面配置文件路径")
	fs.BoolVar(&c.noBrowser, "no-browser", c.noBrowser, "不自动打开浏览器")
	fs.BoolVar(&c.allowHTTP, "allow-http", c.allowHTTP, "允许通过 HTTP 访问可信内网")
	fs.BoolVar(&c.once, "once", c.once, "旧设备只同步一次，继续登录时只轮询一次")
	fs.BoolVar(&c.confirm, "confirm-clean-managed", c.confirm, "确认清理受管内容")
	fs.BoolVar(&c.help, "help", c.help, "显示帮助")
	fs.BoolVar(&c.help, "h", c.help, "显示帮助")
	return fs
}

func (c *cliRunner) run(ctx context.Context, args []string) (runErr error) {
	fs := c.flags(c.ProgName)
	gui := fs.Bool("gui", false, "打开桌面助手")
	version := fs.Bool("version", false, "显示版本")
	fixture := fs.String("fixture-workspace", "", "样例工作目录")
	nonce := fs.String("fixture-nonce", "", "样例校验值")
	record := fs.Bool("fixture-record-output", false, "记录样例输出")
	kind := fs.String("fixture-kind", "", "样例类型")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *fixture != "" {
		return RunSampleTools(ctx, *fixture, *nonce, *record, *kind)
	}
	command := fs.Arg(0)
	rest := fs.Args()[min(1, fs.NArg()):]
	if *version {
		command = "version"
	} else if *gui || command == "" && c.DefaultGUI {
		command = "gui"
	}
	if command == "" {
		command = "help"
	}
	var group *flag.FlagSet
	if command == "skills" || command == "auth" || command == "agent" || command == "tool" {
		group = c.flags(command)
		if err := group.Parse(rest); err != nil {
			return err
		}
		command = strings.TrimSpace(command + " " + strings.ToLower(group.Arg(0)))
		rest = group.Args()[min(1, group.NArg()):]
	}
	if c.help {
		command = "help"
	}
	if strings.HasPrefix(strings.ToLower(command), "yue://") {
		rest = append([]string{command}, rest...)
		command = "open-uri"
	}
	invoked := command
	cmd, ok := lookupCLICommand(command)
	if !ok {
		return unknownCommand(command)
	}
	command = cmd.Name
	sub := c.flags(command)
	var options commandFlags
	if cmd.Flags != nil {
		cmd.Flags(sub, &options)
	}
	pos, err := parseSubFlags(sub, rest)
	if err != nil {
		return fmt.Errorf("%s 参数错误: %w", command, err)
	}
	visit := func(f *flag.Flag) {
		switch f.Name {
		case "state-dir", "portal", "allow-http", "desktop-config":
			if cmd.AgentSafe {
				err = cliCodeError{ExitCode: 2, Code: "AGENT_SAFE_FLAG_REJECTED", Message: "只读命令不接受全局路径或地址参数", Hint: "只读命令不接受 --state-dir/--portal/--allow-http/--desktop-config；如确需，请将全局参数放在命令之前并由用户确认。"}
			}
		case "client-name":
			options.clientNameSet = true
		case "api-key", "account", "password", "code":
			if options.start || options.resume != "" {
				err = errors.New("--start 或 --resume 不能与登录凭据同时使用")
			}
		case "resume":
			if options.start || options.resume == "" {
				err = errors.New("--resume 需要流程 ID，不能与 --start 同时使用")
			}
		}
	}
	markState := func(f *flag.Flag) {
		if f.Name == "state-dir" && c.StateDir != "" {
			c.explicitState = true
		}
	}
	fs.Visit(markState)
	sub.Visit(markState)
	if group != nil {
		group.Visit(markState)
		group.Visit(visit)
	}
	sub.Visit(visit)
	if err != nil {
		return err
	}
	// A missing value such as "--model --dry-run" must never silently
	// convert a requested preview into a real write.
	for _, arg := range args {
		if arg == "--" {
			break
		}
		key, value, hasValue := strings.Cut(arg, "=")
		if key != "--dry-run" && key != "-dry-run" {
			continue
		}
		if hasValue && (value == "0" || strings.EqualFold(value, "false") || strings.EqualFold(value, "f")) {
			continue
		}
		if !options.previewOnly && !options.taskDryRun {
			return errors.New("未能解析 --dry-run，请检查前一参数是否缺值")
		}
	}
	c.human = c.Stdout
	if c.machine() {
		c.human = io.Discard
	}
	if c.confirm && command != "cleanup" {
		return errors.New("仅 cleanup 可使用 -confirm-clean-managed")
	}
	if c.help {
		c.usage()
		return nil
	}
	if command == "version" {
		c.result = cliObject{"ok": true, "version": clientVersion()}
		fmt.Fprintln(c.human, "YUE Workbench", clientVersion())
		return nil
	}
	if command == "gui" || command == "open-uri" {
		raw := command
		if command == "gui" {
			raw = "yue://open"
		}
		if command == "open-uri" {
			if len(pos) != 1 {
				return errors.New("用法：yue open-uri <yue://...>")
			}
			raw = pos[0]
		}
		return HandleYUEURI(ctx, c.StateDir, raw, c.noBrowser, c.allowHTTP, c.human)
	}

	open := OpenReadOnly
	deviceFlow := command == "auth login" && (options.start || options.resume != "")
	if options.previewOnly && options.apply {
		return errors.New("--dry-run 不能与 --apply 同用")
	}
	preview := (command == "agent setup" || command == "setup") && !options.apply || options.previewOnly || options.taskDryRun
	if command == "update" {
		if err := options.validateUpdate(pos); err != nil {
			return err
		}
		preview = options.check || options.updateStatus || ((options.rollback || options.all) && !options.yes)
	}
	if cmd.Write && !deviceFlow && !preview {
		open = Open
	}
	a, err := open(c.StateDir, c.human)
	// A busy desktop need not prevent reporting that nothing is available.
	// Actual installations always require the writer lock.
	if errors.Is(err, ErrAgentBusy) && command == "update" && options.yes && !options.all && !options.rollback {
		a, err = OpenReadOnly(c.StateDir, c.human)
	}
	if err != nil {
		return err
	}
	defer a.Close()
	a.HomeDir = c.HomeDir
	a.NoBrowser = c.noBrowser
	a.AllowHTTPDefault = c.allowHTTP
	if autoUpdateTrigger(command) {
		defer func() {
			if runErr == nil {
				c.scheduleCLIUpdate(a)
			}
		}()
	}
	scanner := bufio.NewScanner(c.Stdin)
	a.Prompt = func(prompt string) bool {
		fmt.Fprintf(c.human, "%s？[y/N] ", prompt)
		return scanner.Scan() && strings.EqualFold(strings.TrimSpace(scanner.Text()), "y")
	}
	switch command {
	case "help":
		c.usage()
	case "version":
		c.result = cliObject{"ok": true, "version": clientVersion()}
		fmt.Fprintln(c.human, "YUE Workbench", clientVersion())
	case "probe":
		c.compact = true
		c.result = Probe(ctx, c.StateDir)
	case "network":
		c.compact = true
		c.result = InspectNetworkWithOptions(ctx, c.StateDir, c.portal, c.allowHTTP)
	case "desktop-probe":
		c.compact = true
		c.result = InspectDesktop(ctx, c.StateDir, c.desktopConfig)
	case "desktop-profile":
		if !c.machine() {
			return WriteDesktopProfile(c.StateDir, c.desktopConfig, c.human)
		}
		var buf bytes.Buffer
		if err := WriteDesktopProfile(c.StateDir, c.desktopConfig, &buf); err != nil {
			return err
		}
		c.result = cliObject{"ok": true, "profile": buf.String()}
	case "desktop-credential":
		out, ok := c.Stdout.(*os.File)
		if !ok || c.machine() {
			return errors.New("DESKTOP_CREDENTIAL_PIPE_REQUIRED")
		}
		return DesktopCredential(c.StateDir, c.desktopConfig, out)
	case "setup", "agent setup":
		if len(pos) != 0 {
			return errors.New("配置助手请用 --target 指定目标")
		}
		if command == "setup" {
			return c.setup(ctx, a, options)
		}
		return c.agentSetup(a, options)
	case "find":
		return c.find(ctx, a, pos, options)
	case "verify-connectors":
		options.verify = true
		return c.command(ctx, a, "connectors", pos, options)
	case "tool list", "tool schema", "tool status", "tool prepare", "tool run", "run", "resume", "result":
		return c.executeTask(ctx, a, command, pos, options)
	case "auth login":
		return c.login(ctx, a, options)
	case "auth logout":
		return c.logout(ctx, a)
	case "auth status":
		c.authStatus(ctx, a)
	case "whoami":
		return c.whoami(ctx, a)
	case "discover":
		c.discover(ctx, a, options.local)
	case "schema":
		return c.schema(pos)
	case "update":
		return c.update(ctx, a, options)
	case "diag":
		return c.diagnostics(ctx, a)
	case "status":
		return c.status(ctx, a)
	case "clients":
		overview, err := a.InspectMultiClient(ctx)
		if err != nil {
			return err
		}
		c.result = struct {
			OK bool `json:"ok"`
			MultiClientOverview
		}{true, overview}
		installed := map[bool]string{true: "已安装", false: "未安装"}
		synced := map[bool]string{true: "已同步", false: "未同步"}
		for _, client := range overview.Clients {
			fmt.Fprintf(c.human, "%s  %s  %s\n", client.Title, installed[client.Detected], synced[client.Connected])
		}
		if c.compact {
			c.result = compactClients(overview.Clients)
		}
	case "restore":
		if len(pos) != 1 {
			return errors.New("用法：yue restore <客户端>")
		}
		restored, st, err := a.RestoreClientSync(ctx, strings.TrimSpace(pos[0]))
		if err != nil {
			return err
		}
		c.result = cliObject{"ok": true, "restored": restored, "client": st}
		if restored {
			fmt.Fprintf(c.human, "已还原 %s 的原始本地配置。\n", st.Title)
		} else {
			fmt.Fprintf(c.human, "%s 暂无可还原的备份。\n", st.Title)
		}
	case "import":
		if len(pos) != 1 {
			return errors.New("用法：yue import <yue-onboard.json路径或yue1:接入码>")
		}
		p, err := a.ImportOnboardingFileOrToken(pos[0])
		if err != nil {
			return err
		}
		c.result = cliObject{"ok": true, "tenant_name": p.TenantName, "portal_url": p.PortalURL}
		fmt.Fprintf(c.human, "已导入企业配置：%s (%s)\n", p.TenantName, p.PortalURL)
	case "sync":
		return c.syncClients(ctx, a, invoked, pos, options)
	case "cleanup":
		fmt.Fprintln(c.human, "清理受管配置、技能和本机绑定凭证，保留个人文档与自建技能。")
		if !c.confirm && (c.machine() || !a.Prompt("确认清理本机受管内容")) {
			c.result = cliObject{"ok": true, "cleaned": false}
			fmt.Fprintln(c.human, "已保留本机受管内容。")
			return nil
		}
		result, err := a.CleanManaged(ctx)
		c.result = cliObject{"ok": true, "cleaned": err == nil, "result": result}
		fmt.Fprintln(c.human, result.Summary())
		if err == nil && result.Retained > 0 {
			return ErrCleanupRetained
		}
		return err
	case "unlink":
		count, err := a.cleanSyncedClientConfigs(ctx)
		if err != nil {
			return err
		}
		if err := a.DirectLogout(); err != nil {
			return err
		}
		if a.State.Device != "" {
			if err := a.Unlink(ctx); err != nil {
				return err
			}
		}
		c.result = cliObject{"ok": true, "unlinked": true, "config": count}
		fmt.Fprintf(c.human, "已解除本机连接，恢复 %d 项配置。\n", count)
	default:
		return c.command(ctx, a, command, pos, options)
	}
	return nil
}

func splitCSV(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// parseSubFlags parses flags from args even when flags appear after positional arguments
// (e.g. `skills install meeting-notes -targets codex`).
func parseSubFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	var flagArgs, posArgs []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			posArgs = append(posArgs, args[i+1:]...)
			break
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			flagArgs = append(flagArgs, arg)
			if !strings.Contains(arg, "=") {
				name := strings.TrimLeft(arg, "-")
				if f := fs.Lookup(name); f != nil {
					if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); !ok || !bf.IsBoolFlag() {
						if i+1 < len(args) {
							i++
							flagArgs = append(flagArgs, args[i])
						}
					}
				}
			}
			continue
		}
		posArgs = append(posArgs, arg)
	}
	if err := fs.Parse(flagArgs); err != nil {
		return nil, err
	}
	posArgs = append(posArgs, fs.Args()...)
	return posArgs, nil
}

func (c *cliRunner) diagnostics(ctx context.Context, a *Agent) error {
	report, err := a.Diagnostics(ctx)
	if err != nil {
		return err
	}
	c.result = struct {
		OK bool `json:"ok"`
		Diagnostics
	}{true, report}
	if c.compact {
		short := compactClients(report.Clients)
		short["version"], short["gateway_probe"], short["gui_running"], short["bridge"] = report.Version, report.GatewayProbe, report.GUIRunning, report.Bridge
		c.result = short
	}
	fmt.Fprint(c.human, report.PrecheckSummary)
	probe := report.GatewayProbe
	if probe.OK {
		fmt.Fprintf(c.human, "模型入口已连接，%d ms，%d 个模型\n", probe.LatencyMS, probe.ModelsCount)
	} else {
		fmt.Fprintln(c.human, "模型入口未连接", probe.Error)
	}
	fmt.Fprintf(c.human, "本地助手运行中 %t，桥接监听中 %t %s\n", report.GUIRunning, report.Bridge.Listening, report.Bridge.URL)
	for _, client := range report.Clients {
		fmt.Fprintf(c.human, "%-14s 检测到 %t，已配置 %t\n", client.Title, client.Detected, client.Connected)
	}
	for _, client := range report.Connectors {
		fmt.Fprintf(c.human, "%s  %s\n", client.Name, client.Detail)
	}
	return nil
}

func (c *cliRunner) status(ctx context.Context, a *Agent) error {
	if !a.HasDirectSession() {
		c.result = cliObject{"ok": true, "logged_in": false, "update": a.checkCLIUpdateSummary(ctx)}
		fmt.Fprintln(c.human, "当前未登录企业工作台。请运行 yue login 或打开 yue gui 登录。")
		return nil
	}
	session, err := a.fetchDirectBootstrap(ctx)
	if err != nil {
		if authFailure(err) {
			return err
		}
		session, err = a.LoadDirectSession()
		if err != nil {
			return err
		}
	}
	for _, list := range [][]DirectMCPConnector{session.MCPConnectors, session.CLITools} {
		for i := range list {
			list[i].Headers = nil
		}
	}
	probe := a.DirectProbeGateway(ctx)
	clients, err := a.InspectMultiClient(ctx)
	if err != nil {
		return err
	}
	installedSkills := a.DirectListLocalInstalledSkills()
	c.result = cliObject{
		"ok": true, "logged_in": true, "session": session, "gateway_probe": probe,
		"clients": clients.Clients, "installed_skills": installedSkills,
	}
	if c.compact {
		c.result = cliObject{
			"ok": true, "logged_in": true, "user": cmp.Or(session.User.DisplayName, session.User.Username),
			"tenant": session.Tenant.Name, "gateway_ok": probe.OK, "model": session.EffectiveModel(""),
			"installed_count": len(installedSkills), "unlimited": session.HasQuota && session.Quota.Unlimited,
			"remaining": cliRemaining(session),
		}
	}
	c.result.(cliObject)["update"] = a.checkCLIUpdateSummary(ctx)
	if advisory := clientVersionAdvisory(session); advisory != nil {
		c.result.(cliObject)["version_advisory"] = advisory
		fmt.Fprintln(c.human, "版本提醒", advisory.Message, advisory.Hint)
	}
	userLabel := session.User.DisplayName
	if userLabel == "" {
		userLabel = session.User.Username
	}
	if session.User.DepartmentName != "" {
		userLabel += " · " + session.User.DepartmentName
	}
	quotaText := "不限额"
	if !session.HasQuota {
		quotaText = missingQuotaText
	} else if !session.Quota.Unlimited {
		quotaText = fmt.Sprintf("剩余 %s / 预算 %s（已用 %s）",
			FormatMicroCNY(session.Quota.RemainingMicroCNY),
			FormatMicroCNY(session.Quota.BudgetMicroCNY),
			FormatMicroCNY(session.Quota.SpentMicroCNY))
	}

	fmt.Fprintf(c.human, "企业：%s\n账号：%s\n工作台：%s\n密钥：%s\n额度：%s\n",
		session.Tenant.Name, userLabel, session.PortalURL, session.KeyPrefix, quotaText)
	if probe.OK {
		fmt.Fprintf(c.human, "网关：正常 (HTTP %d · %dms · %d 个模型) %s\n", probe.StatusCode, probe.LatencyMS, probe.ModelsCount, probe.GatewayURL)
	} else {
		fmt.Fprintf(c.human, "网关：异常 (%s) %s\n", probe.Error, probe.GatewayURL)
	}

	fmt.Fprintln(c.human, "\n本地 AI 客户端状态：")
	for _, client := range clients.Clients {
		stateText := "未配置"
		if client.Connected {
			stateText = "已配置"
			if client.SyncedModel != "" {
				stateText += " · " + client.SyncedModel
			}
		}
		bakText := ""
		if client.HasBackup {
			bakText = " [含备份]"
		}
		fmt.Fprintf(c.human, "  %-14s %-22s %s%s\n", client.ID, stateText, strings.Join(client.ConfigPaths, ", "), bakText)
	}

	fmt.Fprintf(c.human, "\n已安装的企业技能（%d 项）：\n", len(installedSkills))
	if len(installedSkills) == 0 {
		fmt.Fprintln(c.human, "  （暂无，运行 `yue skills sync` 一键同步）")
	} else {
		for _, sk := range installedSkills {
			fmt.Fprintf(c.human, "  %-24s v%-10s [%s]\n", sk.Slug, sk.Version, strings.Join(sk.Targets, ", "))
		}
	}
	return nil
}

func compactClients(clients []ClientSyncStatus) cliObject {
	items := make([]cliObject, 0, len(clients))
	for _, client := range clients {
		item := cliObject{"id": client.ID, "detected": client.Detected, "connected": client.Connected}
		if client.SyncedModel != "" {
			item["model"] = client.SyncedModel
		}
		if client.SkillSyncStatus != "" {
			item["skill_sync_status"] = client.SkillSyncStatus
		}
		items = append(items, item)
	}
	return cliObject{"ok": true, "clients": items}
}

func (c *cliRunner) syncClients(ctx context.Context, a *Agent, command string, pos []string, f commandFlags) error {
	if command == "sync" && !a.HasDirectSession() && a.State.Device != "" && f.clients == "" && f.model == "" && len(pos) == 0 {
		if f.previewOnly {
			c.result = cliObject{"ok": true, "applied": false, "network": false, "mode": "device_tasks", "once": c.once, "next": "旧设备同步会联网领取并处理任务，指定 --once 可只运行一轮。"}
			fmt.Fprintln(c.human, c.result.(cliObject)["next"])
			return nil
		}
		return a.Sync(ctx, c.once)
	}
	clients := splitCSV(f.clients)
	if command == "sync-clients" {
		if len(pos) > 0 {
			clients = splitCSV(pos[0])
		}
		if len(pos) > 1 {
			f.model = strings.TrimSpace(pos[1])
		}
	} else if len(clients) == 0 {
		clients = splitCSV(strings.Join(pos, ","))
	}
	if f.previewOnly {
		if command == "sync-clients" && !a.HasDirectSession() {
			return errors.New("旧设备的 sync-clients 不支持客户端预览，请先登录并使用 sync --clients <目标> --dry-run")
		}
		return c.previewSync(ctx, a, clients, f)
	}
	var synced []ClientSyncStatus
	var err error
	switch {
	case command == "sync" || a.HasDirectSession():
		synced, err = a.DirectSyncClients(ctx, clients, strings.TrimSpace(f.model), f.mcp)
	case len(clients) == 0 || len(clients) == 1 && clients[0] == "all":
		synced, err = a.ApplyAllDetectedClients(ctx, f.model)
	default:
		var st ClientSyncStatus
		st, err = a.ApplyClientSync(ctx, clients[0], f.model)
		if err == nil {
			synced = []ClientSyncStatus{st}
		}
	}
	if err != nil {
		if authFailure(err) {
			return err
		}
		if len(synced) > 0 {
			c.result = cliObject{"clients": synced}
			return errors.Join(errCLIPartial, err)
		}
		return err
	}
	c.result = cliObject{"ok": true, "clients": synced}
	if c.compact {
		c.result = compactClients(synced)
	}
	partial := slices.ContainsFunc(synced, func(st ClientSyncStatus) bool {
		return st.SkillSyncStatus == "error" || st.SkillSyncStatus == "partial"
	})
	if partial {
		c.result.(cliObject)["partial"] = true
		c.result.(cliObject)["hint"] = "请运行 yue doctor 查看技能冲突，或重新执行 yue skills sync。"
		fmt.Fprintln(c.human, "部分技能未能同步，请检查技能冲突或连接状态。")
		if f.strictSync {
			return errCLIPartial
		}
	}
	if len(synced) == 0 {
		fmt.Fprintln(c.human, "未检测到已安装的本地客户端目录。可通过 `-clients codex,claude_code` 显式指定写入目标。")
		return nil
	}
	for _, st := range synced {
		modelText := ""
		if st.SyncedModel != "" {
			modelText = " · 模型 " + st.SyncedModel
		}
		fmt.Fprintf(c.human, "已写入 %-14s (%s)%s（原配置按时间备份）\n", st.Title, strings.Join(st.ConfigPaths, ", "), modelText)
	}

	return nil
}
