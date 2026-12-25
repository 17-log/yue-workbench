package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
	"github.com/pelletier/go-toml/v2"
)

const modelEnv = "YUE_ENTERPRISE_MODEL_TOKEN"

type configurationEdit struct {
	old, next     []byte
	before, after map[string]any
	recovery      *configRecovery
	checkpoint    bool
	managedMCP    []string
	mcpSlugs      []string
}

func (a *Agent) prepareConfiguration(p Policy) (configurationEdit, error) {
	old, err := a.readProfileConfig()
	if err != nil {
		return configurationEdit{}, err
	}
	baseline := old
	var recovery *configRecovery
	doc, err := decodeConfig(baseline)
	if err != nil {
		baseline, recovery, err = a.configRecoveryBaseline(old, p)
		if err != nil {
			return configurationEdit{}, err
		}
		if doc, err = decodeConfig(baseline); err != nil {
			return configurationEdit{}, errConfigRecoveryMissing
		}
	}
	doc["model"] = p.Model
	if managed := p.Configuration; managed != nil {
		doc["sandbox_mode"] = managed.Sandbox
		if managed.Reasoning == "" {
			delete(doc, "model_reasoning_effort")
		} else {
			doc["model_reasoning_effort"] = managed.Reasoning
		}
	}
	doc["model_provider"] = "yue_enterprise"
	doc["web_search"] = "disabled"
	doc["check_for_update_on_startup"] = false
	environment, ok := doc["shell_environment_policy"].(map[string]any)
	if !ok && doc["shell_environment_policy"] != nil {
		return configurationEdit{}, errors.New("CFG_CONFLICT")
	}
	if environment == nil {
		environment = map[string]any{}
	}
	environment["inherit"] = "core"
	doc["shell_environment_policy"] = environment
	providers, ok := doc["model_providers"].(map[string]any)
	if !ok && doc["model_providers"] != nil {
		return configurationEdit{}, errors.New("CFG_CONFLICT")
	}
	if providers == nil {
		providers = map[string]any{}
	}
	provider, ok := providers["yue_enterprise"].(map[string]any)
	if !ok && providers["yue_enterprise"] != nil {
		return configurationEdit{}, errors.New("CFG_CONFLICT")
	}
	if provider == nil {
		provider = map[string]any{}
	}
	tenantName := ""
	if a.State.ImportedProfile != nil {
		tenantName = a.State.ImportedProfile.TenantName
	}
	provider["name"] = gatewayProviderDisplayName(tenantName)
	provider["base_url"] = p.Gateway
	provider["env_key"] = modelEnv
	provider["wire_api"] = "responses"
	provider["supports_websockets"] = false
	provider["request_max_retries"] = 0
	provider["stream_max_retries"] = 0
	providers["yue_enterprise"] = provider
	doc["model_providers"] = providers
	if p.Demo {
		doc["model_context_window"] = 8192
		features, ok := doc["features"].(map[string]any)
		if !ok && doc["features"] != nil {
			return configurationEdit{}, errors.New("CFG_CONFLICT")
		}
		if features == nil {
			features = map[string]any{}
		}
		features["code_mode"] = false
		features["apply_patch_freeform"] = true
		doc["features"] = features
	}
	ownership, _ := a.loadConfigOwnership(baseline)
	activeClaims := ownership.Claims
	if recovery != nil {
		activeClaims = recovery.Claims
	}
	var managedMCP []string
	var mcpSlugs []string
	addMCPSlug := func(s string) {
		if s != "" && !slices.Contains(mcpSlugs, s) {
			mcpSlugs = append(mcpSlugs, s)
		}
	}
	if len(p.Connectors) > 0 || len(activeClaims.MCPServers) > 0 {
		mcpServers, ok := doc["mcp_servers"].(map[string]any)
		if !ok && doc["mcp_servers"] != nil {
			return configurationEdit{}, errors.New("CFG_CONFLICT")
		}
		if mcpServers == nil {
			mcpServers = map[string]any{}
		}
		desiredSlugs := make(map[string]bool, len(p.Connectors))
		for _, c := range p.Connectors {
			if s := strings.TrimSpace(c.Slug); s != "" {
				desiredSlugs[s] = true
			}
		}
		for oldSlug, prevApplied := range activeClaims.MCPServers {
			addMCPSlug(oldSlug)
			if desiredSlugs[oldSlug] {
				continue
			}
			curEncoded, encErr := encodeMCPServerClaim(doc, oldSlug)
			if encErr == nil && curEncoded == prevApplied {
				delete(mcpServers, oldSlug)
			}
		}
		connEnv := a.LoadConnectorEnv()
		for _, c := range p.Connectors {
			slug := strings.TrimSpace(c.Slug)
			tbl := codexMCPServerTable(c, connEnv[slug])
			if slug == "" || tbl == nil {
				continue
			}
			addMCPSlug(slug)
			if _, exists := mcpServers[slug]; exists {
				if _, owned := activeClaims.MCPServers[slug]; !owned && !activeClaims.Legacy {
					continue
				}
			}
			mcpServers[slug] = tbl
			managedMCP = append(managedMCP, slug)
		}
		slices.Sort(managedMCP)
		slices.Sort(mcpSlugs)
		if len(mcpServers) > 0 {
			doc["mcp_servers"] = mcpServers
		} else {
			delete(doc, "mcp_servers")
		}
	}
	next, err := toml.Marshal(doc)
	if err != nil {
		return configurationEdit{}, err
	}
	var check map[string]any
	if err = toml.Unmarshal(next, &check); err != nil {
		return configurationEdit{}, err
	}
	before, err := decodeConfig(baseline)
	if err != nil {
		return configurationEdit{}, err
	}
	edit := configurationEdit{
		old: old, next: next, before: before, after: check,
		recovery: recovery, checkpoint: p.Configuration != nil,
		managedMCP: managedMCP, mcpSlugs: mcpSlugs,
	}
	changes, err := edit.changes()
	if err != nil {
		return configurationEdit{}, err
	}
	if len(changes) == 0 {
		edit.next = baseline
	}
	return edit, nil
}

func (edit configurationEdit) changes() ([]string, error) {
	changes := make([]string, 0, len(managedConfigLeaves))
	for _, field := range managedConfigLeaves {
		before, err := configLeaf(edit.before, field)
		if err != nil {
			return nil, err
		}
		after, err := configLeaf(edit.after, field)
		if err != nil {
			return nil, err
		}
		switch {
		case before == after:
		case before == "":
			changes = append(changes, "新增 "+field)
		case after == "":
			changes = append(changes, "移除 "+field)
		default:
			changes = append(changes, "更新 "+field)
		}
	}
	for _, slug := range edit.mcpSlugs {
		before, err := encodeMCPServerClaim(edit.before, slug)
		if err != nil {
			return nil, err
		}
		after, err := encodeMCPServerClaim(edit.after, slug)
		if err != nil {
			return nil, err
		}
		switch {
		case before == after:
		case before == "":
			changes = append(changes, "新增 mcp_servers."+slug)
		case after == "":
			changes = append(changes, "移除 mcp_servers."+slug)
		default:
			changes = append(changes, "更新 mcp_servers."+slug)
		}
	}
	return changes, nil
}

func (edit configurationEdit) checkExpected(p Policy) error {
	if !bytes.Equal(edit.old, edit.next) && p.ConfigPrecondition &&
		((edit.old == nil && p.ExpectedConfig != nil) ||
			(edit.old != nil && (p.ExpectedConfig == nil || protocol.SHA(edit.old) != *p.ExpectedConfig))) {
		return errors.New("CFG_CONFLICT: 当前配置摘要与任务前置状态不一致")
	}
	return nil
}

func (a *Agent) checkConfigurationSnapshot(edit configurationEdit) error {
	current, err := a.readProfileConfig()
	if err != nil {
		return err
	}
	if !bytes.Equal(current, edit.old) || (current == nil) != (edit.old == nil) {
		return errors.New("CFG_CONFLICT: 配置在预览后已变化，请重新核对")
	}
	return nil
}

func (a *Agent) configure(p Policy, boundary func() error) error {
	edit, err := a.prepareConfiguration(p)
	if err != nil {
		return err
	}
	if err = edit.checkExpected(p); err != nil {
		return err
	}
	return a.applyConfiguration(p.Gateway, edit, boundary)
}

func (a *Agent) applyConfiguration(gateway string, edit configurationEdit, boundary func() error) error {
	if err := a.checkConfigurationSnapshot(edit); err != nil {
		return err
	}
	for _, dir := range []string{a.codexHome(), a.workspace()} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
	}
	if bytes.Equal(edit.old, edit.next) && !edit.checkpoint {
		a.State.ApprovedGateway = gateway
		return nil
	}
	if err := boundary(); err != nil {
		return err
	}
	if err := a.checkConfigurationSnapshot(edit); err != nil {
		return err
	}
	if edit.recovery != nil {
		if err := a.preserveDamagedConfig(edit.old); err != nil {
			return err
		}
	} else if edit.old != nil && !bytes.Equal(edit.old, edit.next) {
		backup := filepath.Join(a.codexHome(), "config.previous.toml")
		previous, err := readRegularConfig(backup)
		if err != nil {
			return err
		}
		if err = atomic(backup, previous, edit.old); err != nil {
			return err
		}
	}
	config := filepath.Join(a.codexHome(), "config.toml")
	if err := a.applyConfigWithOwnership(config, edit); err != nil {
		return err
	}
	a.State.ApprovedGateway = gateway
	return nil
}

func (a *Agent) hostCommand(ctx context.Context, dir string, args ...string) (*exec.Cmd, error) {
	if err := a.checkRuntime(ctx); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errors.New("CLIENT_MISSING: 请先安装批准的 Codex")
		}
		return nil, errors.New("RUNTIME_INTEGRITY_INVALID: 请从工作台修复批准的 Codex 运行包")
	}
	if a.State.ModelExpiry.Before(time.Now()) {
		return nil, errors.New("MODEL_CREDENTIAL_EXPIRED: 模型凭证已过期，请先同步工作台")
	}
	gateway, err := a.configuredGateway()
	if err != nil {
		return nil, err
	}
	if gateway != a.State.ApprovedGateway {
		return nil, errModelGatewayUnapproved
	}
	target, _ := url.Parse(gateway)
	selected, err := currentAgentProxy().httpProxy()(&http.Request{URL: target})
	if err == nil {
		err = checkCodexProxy(selected)
	}
	if err != nil {
		return nil, networkDiagnosticError{Code: networkTransportCode(err, "unknown")}
	}
	if err := a.RequireCurrentBinding(); err != nil {
		return nil, err
	}
	token, err := a.loadToken(a.State.Device, "model")
	if err != nil {
		return nil, errors.New("MODEL_CREDENTIAL_MISSING: 无法读取模型凭证，请先同步工作台")
	}
	return a.codexCommand(ctx, dir, token, args...), nil
}

func (a *Agent) codexCommand(ctx context.Context, dir, token string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, a.executable(), args...)
	cmd.Dir = dir
	replaceEnv := map[string]string{
		"CODEX_HOME": a.codexHome(), modelEnv: token,
	}
	maps.Copy(replaceEnv, currentAgentProxy().codexProxyEnv(a.State.ApprovedGateway))
	var env []string
	for _, v := range os.Environ() {
		k, _, _ := strings.Cut(v, "=")
		if _, replace := replaceEnv[strings.ToUpper(k)]; !replace {
			env = append(env, v)
		}
	}
	for k, v := range replaceEnv {
		if v != "" {
			env = append(env, k+"="+v)
		}
	}
	cmd.Env = env
	return cmd
}

func (a *Agent) launch(ctx context.Context, requested string) error {
	cmd, err := a.hostCommand(ctx, a.workspace())
	if err != nil {
		return err
	}
	preferred, models, err := a.modelCatalog(ctx)
	switch {
	case err == nil:
		model, selectionErr := selectAuthorizedModel(preferred, requested, models)
		if selectionErr != nil {
			return selectionErr
		}
		cmd.Args = append(cmd.Args, "--model="+model)
		if model != preferred {
			fmt.Fprintf(a.Output, "本次会话使用企业模型 %s。\n", model)
		}
	case requested == "" && errors.Is(err, errGatewayUnavailable) && ctx.Err() == nil:
		fmt.Fprintln(a.Output, "模型网关暂不可用。仍可打开 Codex 查看本地会话。")
	default:
		return err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err = cmd.Start(); err != nil {
		return err
	}
	waitErr := cmd.Wait()
	if waitErr != nil {
		return errors.New("CLIENT_EXITED_WITH_ERROR")
	}
	return nil
}

func (a *Agent) VerifyLocal(ctx context.Context, requested string) error {
	if a.State.Device == "" {
		return errors.New("DEVICE_NOT_BOUND: 请先连接工作台")
	}
	if a.sampleUsagePending() && a.currentSample(a.sampleConfigDigest()) {
		token, err := a.deviceToken()
		if err != nil {
			return err
		}
		if !a.confirmSampleUsage(ctx, token) {
			return errSampleUsage
		}
		return a.save()
	}
	if err := a.validateSample(ctx, uuid.NewString(), requested, true); err != nil {
		if errors.Is(err, canceled) || errors.Is(err, ErrModelChoiceRequired) {
			return err
		}
		return errors.Join(err, a.save())
	}
	return nil
}

func (a *Agent) sampleModel(ctx context.Context, fixture sampleFixture, requested string, confirm bool) (string, error) {
	preferred, models, err := a.modelCatalog(ctx)
	if err != nil {
		return "", err
	}
	model, err := selectAuthorizedModel(preferred, requested, models)
	if err != nil {
		return "", err
	}
	if confirm && (a.Prompt == nil || !a.Prompt(fmt.Sprintf("使用模型 %s 运行合成%s样例。实际模型请求按企业规则计量", model, fixture.Label))) {
		return "", canceled
	}
	return model, nil
}

func (a *Agent) validateSample(ctx context.Context, run, requested string, confirm bool) error {
	model, err := a.sampleModel(ctx, meetingFixture, requested, confirm)
	if errors.Is(err, errGatewayUnavailable) {
		a.State.Result.Business = "blocked"
		a.State.Verification.Business = observedLayer("blocked", "MODEL_GATEWAY_UNAVAILABLE")
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(a.Output, "会议样例使用企业模型 %s。\n", model)
	a.State.Result.Tools = "unknown"
	a.State.Result.Business = "unknown"
	a.State.Verification.ToolChain = observedLayer("unknown", "")
	a.State.Verification.Business = observedLayer("unknown", "")
	a.State.LastSample = ""
	a.State.Sample = sampleProof{}
	token, err := a.deviceToken()
	if err != nil {
		return err
	}
	sample, err := a.runSkillSample(ctx, meetingFixture, run, model, &a.State.Result, &a.State.Verification)
	if err != nil {
		return err
	}
	a.State.LastSample, a.State.Sample = sample.Path, sample.Proof
	fmt.Fprintln(a.Output, "样例产物", a.State.LastSample)
	if !a.currentSample(a.sampleConfigDigest()) {
		return errSampleStale
	}
	if !a.confirmSampleUsage(ctx, token) {
		return errSampleUsage
	}
	return a.save()
}

func (a *Agent) runSkillSample(ctx context.Context, fixture sampleFixture, run, model string, checks *protocol.Validation, layers *protocol.ValidationLayers) (localSkillSample, error) {
	if a.State.ManagedSandbox == "read-only" {
		checks.Business = "blocked"
		layers.Business = observedLayer("blocked", "SAMPLE_WRITE_UNAVAILABLE")
		return localSkillSample{}, errors.New("SAMPLE_WRITE_UNAVAILABLE: 当前已批准配置只允许读取")
	}

	slug := fixture.Slug
	record, err := a.foundRecord(slug)
	if err != nil {
		return localSkillSample{}, err
	}
	if record == nil {
		return localSkillSample{}, fmt.Errorf("SAMPLE_SKILL_MISSING: 请先从技能中心安装%s助手", fixture.Label)
	}
	installed := a.installedDir(slug)
	if record.Manifest.Tenant != a.State.Tenant || record.Manifest.Slug != slug || checkDir(installed, record) != nil {
		return localSkillSample{}, fmt.Errorf("SAMPLE_SKILL_CONFLICT: 请先核对或修复已安装的%s助手", fixture.Label)
	}
	if slug == protocol.DocumentDigestSkillSlug && !protocol.DocumentDigestSmoke(slug, record.Manifest.Smoke) &&
		(record.Manifest.Smoke != nil || record.Manifest.Version != "1.0.0") {
		return localSkillSample{}, errors.New("SAMPLE_SKILL_UNAVAILABLE: 此版本没有批准的资料摘要样例")
	}
	skill, err := atomRead(filepath.Join(installed, "SKILL.md"))
	if err != nil || skill == nil {
		return localSkillSample{}, fmt.Errorf("SAMPLE_SKILL_MISSING: 无法读取已安装的%s助手", fixture.Label)
	}
	gateway, err := a.configuredGateway()
	if err != nil {
		return localSkillSample{}, err
	}
	if gateway != a.State.ApprovedGateway {
		return localSkillSample{}, errors.New("SAMPLE_GATEWAY_UNVERIFIED: 请同步工作台并核对已批准的企业网关")
	}
	configDigest := a.sampleConfigDigest()
	if configDigest == "" {
		return localSkillSample{}, errors.New("CFG_MODEL_INVALID: 无法读取本机企业模型配置")
	}

	samples := filepath.Join(a.workspace(), "validation")
	if err := os.MkdirAll(samples, 0700); err != nil {
		return localSkillSample{}, err
	}
	dir, err := os.MkdirTemp(samples, "sample-")
	if err != nil {
		return localSkillSample{}, err
	}
	if err = fixture.writeWorkspace(dir, skill); err != nil {
		return localSkillSample{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	nonce := protocol.Token()
	if err = os.WriteFile(filepath.Join(dir, ".yue-fixture"), []byte(protocol.SHA([]byte(nonce))), 0600); err != nil {
		return localSkillSample{}, err
	}
	self, err := os.Executable()
	if err != nil {
		return localSkillSample{}, err
	}
	toolArgs := []string{"-fixture-workspace", dir, "-fixture-nonce", nonce}
	if slug == protocol.DocumentDigestSkillSlug {
		toolArgs = append(toolArgs, "-fixture-kind", "document-digest")
	}
	helperArgv, err := json.Marshal(toolArgs)
	if err != nil {
		return localSkillSample{}, err
	}
	args := []string{"exec", "--model=" + model, "--json", "--skip-git-repo-check", "--sandbox", "workspace-write",
		"-c", "approval_policy=\"never\"",
		"-c", "model_providers.yue_enterprise.http_headers." + protocol.SampleRunHeader + "=" + strconv.Quote(run),
		"-c", "mcp_servers.yue_fixture.command=" + strconv.Quote(self),
		"-c", "mcp_servers.yue_fixture.args=" + string(helperArgv),
		"-c", "mcp_servers.yue_fixture.startup_timeout_sec=20",
		"-c", "mcp_servers.yue_fixture.required=true",
		"-c", "mcp_servers.yue_fixture.tools." + fixture.Write + ".approval_mode=\"approve\""}
	if runtime.GOOS == "windows" {
		args = append(args, "-c", "windows.sandbox=\"unelevated\"")
	}

	approvedSmoke := slug == protocol.DocumentDigestSkillSlug || protocol.MeetingSmoke(record.Manifest.Slug, record.Manifest.Smoke)
	if approvedSmoke {
		args = append(args, "-c", "model_providers.yue_enterprise.http_headers."+protocol.SampleSkillHeader+"="+strconv.Quote(record.ID))
	}
	cmd, err := a.hostCommand(ctx, dir, append(args, fixture.Prompt)...)
	if err != nil {
		return localSkillSample{}, err
	}
	if approvedSmoke {
		host, err := a.hostSkills(ctx, a.workspace())
		if err != nil || host.discovered(slug, filepath.Join(installed, record.Manifest.Entry)) != "yes" {
			return localSkillSample{}, fmt.Errorf("SAMPLE_SKILL_UNDISCOVERED: Codex 尚未发现此版本的%s助手", fixture.Label)
		}
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return localSkillSample{}, err
	}
	if err = cmd.Start(); err != nil {
		checks.Launch = "failed"
		layers.Launch = observedLayer("failed", "SAMPLE_LAUNCH_FAILED")
		return localSkillSample{}, errors.New("SAMPLE_LAUNCH_FAILED")
	}
	result, evidenceErr := fixture.parseExecution(out)
	waitErr := cmd.Wait()
	checks.Launch = "unknown"
	if result.started {
		checks.Launch = "passed"
	}
	layers.Launch = observedLayer(checks.Launch, "")
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		evidenceErr = errSampleTimeout
	case ctx.Err() != nil:
		return localSkillSample{}, ctx.Err()
	case evidenceErr != nil || waitErr != nil:
		if a.probeEndpoint(ctx, gateway+"/health", protocol.GatewayService).Status == "unavailable" {
			evidenceErr = errGatewayUnavailable
		} else if evidenceErr == nil {
			evidenceErr = errSampleModel
		}
	}
	if evidenceErr != nil {
		code := errorCode.FindString(evidenceErr.Error())
		if errors.Is(evidenceErr, errSampleTool) || errors.Is(evidenceErr, errSampleToolMissing) {
			checks.Tools = "failed"
			layers.ToolChain = observedLayer("failed", code)
		}
		checks.Business = "blocked"
		layers.Business = observedLayer("blocked", code)
		return localSkillSample{}, evidenceErr
	}
	if err = fixture.checkOutput(dir, result.outputDigest); err != nil {
		checks.Business = "failed"
		layers.Business = observedLayer("failed", errSampleOutput.Error())
		return localSkillSample{}, err
	}
	checks.Tools = "passed"
	layers.ToolChain = observedLayer("passed", "")
	return localSkillSample{Path: filepath.Join(dir, fixture.Output), Proof: sampleProof{
		Run: run, Digest: result.outputDigest, Config: configDigest, Model: model,
		SkillVersion: record.ID, SkillDigest: record.Manifest.Digest, Environment: sampleEnvironment(), Release: a.State.Release,
	}}, nil
}

type installRecord struct {
	ID       string
	Manifest skillpack.Manifest
}
type skillSwitch struct {
	Old                 *installRecord
	Next                *installRecord
	Slug, Stage, Backup string
}

func (a *Agent) skillFile(slug string) string {
	return filepath.Join(a.codexHome(), "inventory", slug+".json")
}
func (a *Agent) installedDir(slug string) string {
	return filepath.Join(a.workspace(), ".agents", "skills", slug)
}
func (a *Agent) skillJournal() string { return filepath.Join(a.codexHome(), "skill-switch.json") }
func (a *Agent) foundRecord(slug string) (*installRecord, error) {
	var old installRecord
	if err := readJSON(a.skillFile(slug), &old); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return &old, nil
}
func checkDir(dir string, rec *installRecord) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("SKILL_LOCAL_CONFLICT")
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer r.Close()
	return skillpack.CheckTree(rec.Manifest, r)
}
func (a *Agent) activate(ctx context.Context, t protocol.Task, p Policy, token string, boundary func() error) error {
	if err := a.recoverSkill(); err != nil {
		return err
	}
	pkg, err := a.downloadSkill(ctx, t, token)
	if err != nil {
		return err
	}
	m, err := skillpack.VerifyWithKeys(pkg.manifest, pkg.signature, pkg.archive, p.archiveKeys(), a.State.Tenant)
	if err != nil {
		return err
	}
	if m.Digest != t.Digest {
		return errors.New("SKILL_TASK_DIGEST_MISMATCH")
	}
	old, err := a.foundRecord(m.Slug)
	if err != nil {
		return err
	}
	dest := a.installedDir(m.Slug)
	if old != nil {
		if err = checkDir(dest, old); err != nil {
			return skillConflict(dest, old, err)
		}
		if old.ID == t.Skill {
			return nil
		}
	} else if _, err = os.Lstat(dest); err == nil || !errors.Is(err, os.ErrNotExist) {
		return errors.New("SKILL_LOCAL_CONFLICT: 已存在同名目录")
	}
	if t.CompareSkill {
		if (old == nil && t.ExpectedDigest != nil) ||
			(old != nil && (t.ExpectedDigest == nil || old.Manifest.Digest != *t.ExpectedDigest)) {
			return errors.New("SKILL_LOCAL_CONFLICT: 已安装技能摘要与任务前置状态不一致")
		}
	}
	workspace, err := a.openSkillWorkspace(true)
	if err != nil {
		return err
	}
	workspace.Close()
	if err = os.MkdirAll(filepath.Dir(a.skillFile(m.Slug)), 0700); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(a.workspace(), skillStagePrefix)
	if err != nil {
		return err
	}
	journaled := false
	defer func() {
		if !journaled && checkDir(stage, &installRecord{Manifest: m}) == nil {
			_ = os.RemoveAll(stage)
		}
	}()
	root, err := os.OpenRoot(stage)
	if err != nil {
		return err
	}
	err = skillpack.Extract(m, pkg.archive, root)
	root.Close()
	if err != nil {
		return err
	}
	if err = boundary(); err != nil {
		return err
	}
	_, err = a.call(ctx, "POST", a.devicePath()+"/skill-activation-check", token, map[string]any{"skill_version_id": t.Skill, "archive_sha256": m.Digest, "task_id": t.ID, "lease_generation": t.Generation}, nil)
	if err != nil {
		return err
	}
	switchPlan := skillSwitch{Old: old, Next: &installRecord{t.Skill, m}, Slug: m.Slug, Stage: stage, Backup: filepath.Join(a.workspace(), skillBackupPrefix+t.ID+"-"+t.Skill)}
	return a.switchSkill(switchPlan, &journaled)
}

func (a *Agent) removeSkill(target, task string, boundary func() error) error {
	return a.removeSkillByRecord(task, func(record *installRecord) (bool, error) {
		return record.ID == target, nil
	}, boundary)
}

func (a *Agent) removeSkillByRecord(task string, match func(*installRecord) (bool, error), boundary func() error) error {
	if err := a.recoverSkill(); err != nil {
		return err
	}
	entries, err := os.ReadDir(filepath.Dir(a.skillFile("inventory")))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		slug, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || e.IsDir() {
			continue
		}
		record, err := a.foundRecord(slug)
		if err != nil {
			return err
		}
		if record == nil {
			continue
		}
		matched, err := match(record)
		if err != nil {
			return err
		}
		if !matched {
			continue
		}
		dir := a.installedDir(slug)
		if err = checkDir(dir, record); err != nil {
			return skillConflict(dir, record, err)
		}
		if err = boundary(); err != nil {
			return err
		}
		plan := skillSwitch{Old: record, Slug: slug, Backup: filepath.Join(a.workspace(), skillDisabledPrefix+task)}
		return a.switchSkill(plan, nil)
	}
	return nil
}
