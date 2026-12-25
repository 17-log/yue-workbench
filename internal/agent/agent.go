package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func (a *Agent) Sync(ctx context.Context, once bool) error {
	token, err := a.deviceToken()
	if err != nil {
		return err
	}
	backoff := time.Second
	for {
		err = a.syncTasks(ctx, token, once)
		if errors.Is(err, errSkillWaiting) {
			return nil
		}
		if once || err == nil || !retrySync(err) {
			return err
		}
		timer := time.NewTimer(backoff + time.Duration(rand.IntN(700))*time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

func retrySync(err error) bool {
	var networkCheck networkDiagnosticError
	if errors.As(err, &networkCheck) {
		return protocol.NetworkRetryable(networkCheck.Code)
	}
	var response apiError
	if errors.As(err, &response) {
		return response.Status == http.StatusTooManyRequests || response.Status >= 500 || response.Code == "LEASE_LOST"
	}
	var network *url.Error
	return errors.As(err, &network) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, leaseLost)
}

func (a *Agent) syncTasks(ctx context.Context, token string, once bool) error {
	var err error
	if err = a.recoverSkill(); err != nil {
		return err
	}
	var p Policy
	nextBeat := time.Time{}
	ticker := time.NewTicker(4 * time.Second)
	defer ticker.Stop()
	for {
		if time.Now().After(nextBeat) {
			if err = a.portalEndpoint(ctx, a.State.Portal).deploymentError(); err != nil {
				return err
			}
			p, err = a.policy(ctx, token)
			if err != nil {
				return err
			}
			delay, beatErr := a.heartbeat(ctx, token)
			if beatErr != nil {
				return beatErr
			}
			if nextBeat.IsZero() {
				if err = a.reconcileTaskReceipt(ctx, token); err != nil {
					return err
				}
			}
			if err = a.ensureModel(ctx, token); err != nil {
				return err
			}
			if conns, connErr := a.RefreshConnectors(ctx); connErr == nil {
				p.Connectors = conns
			} else {
				p.Connectors = a.State.CachedConnectors
			}
			if p.SelfHosted && a.State.Release == "" && p.Gateway != "" && p.Model != "" {
				if rawCfg, cfgErr := a.readProfileConfig(); cfgErr == nil && rawCfg == nil {
					_ = a.configure(p, func() error { return nil })
					_ = a.save()
				}
			}
			nextBeat = time.Now().Add(delay + time.Duration(rand.IntN(11)-5)*time.Second)
		}
		wait := 25
		if once {
			wait = 0
		}
		worked, err := a.one(ctx, &p, token, wait)
		if err != nil {
			return err
		}
		if once {
			return nil
		}
		if worked {
			continue
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

type taskRecord struct {
	ID, Action, Stage, Final, Code string
	Started, Finished              time.Time
	EventGeneration                int
	EventSequence                  int64
	PendingEvent                   *protocol.TaskEventInput
	FinalResult                    *protocol.TaskEventResult
	Target                         string
	Outcome                        *taskOutcome
}

func (a *Agent) one(ctx context.Context, p *Policy, token string, wait int) (bool, error) {
	var raw json.RawMessage
	var headers http.Header
	input := protocol.TaskLeaseInput{Wait: &wait, Versions: []int{protocol.TaskSchema}}
	status, err := a.callAccept(ctx, "POST", a.devicePath()+"/tasks/lease", token, protocol.RuntimeTaskAccept, input, &raw, &headers)
	if err != nil || status == 204 {
		return false, err
	}
	var current protocol.TaskLease
	if err = json.Unmarshal(raw, &current); err != nil {
		return false, err
	}
	var t protocol.Task
	binding := protocol.DeviceBinding(a.State.Device, a.State.Member, protocol.SHA([]byte(token)))
	verify := func() (protocol.Task, error) {
		if current.Generation != 0 {
			return current.Verify(p.trust.ActiveKey, binding, a.State.Device, a.State.Tenant, a.State.Member, time.Now())
		}
		var signed protocol.Lease
		if err := json.Unmarshal(raw, &signed); err != nil {
			return protocol.Task{}, err
		}
		return signed.Verify(p.trust.ActiveKey, a.State.Device)
	}
	matchesPolicy := func(t protocol.Task) bool {
		if current.Generation != 0 {
			return t.PolicyRevision == p.Revision
		}
		return t.TrustSequence == p.trust.Sequence
	}
	t, err = verify()
	if err != nil || !matchesPolicy(t) {
		refreshed, policyErr := a.policy(ctx, token)
		if policyErr != nil {
			return false, policyErr
		}
		*p = refreshed
		t, err = verify()
	}
	if err != nil {
		return false, err
	}
	if !matchesPolicy(t) || p.archiveKeys() == nil {
		return false, protocol.ErrTrust
	}
	if t.Tenant != a.State.Tenant || t.Member != a.State.Member {
		return false, errors.New("TASK_CONTEXT_INVALID")
	}
	if _, err = uuid.Parse(t.ID); err != nil {
		return false, errors.New("TASK_ID_INVALID")
	}
	if t.Release != "" {
		if id, parseErr := uuid.Parse(t.Release); parseErr != nil || id.String() != t.Release || !protocol.IsSHA256(t.Digest) {
			return false, errors.New("RELEASE_CONTEXT_INVALID")
		}
	}
	if t.SupportCase != "" {
		id, parseErr := uuid.Parse(t.SupportCase)
		collect := t.Action == "collect_diagnostics" && protocol.ValidDiagnosticProfile(t.Profile)
		verify := t.Action == "validate_sample" && t.Profile == ""
		if parseErr != nil || id.String() != t.SupportCase || (!collect && !verify) || t.Release != "" {
			return false, errors.New("SUPPORT_TASK_INVALID")
		}
	}
	if t.Skill != "" {
		if _, err = uuid.Parse(t.Skill); err != nil {
			return false, errors.New("TASK_SKILL_INVALID")
		}
	}
	if t.LastEventSequence, err = strconv.ParseInt(headers.Get(protocol.TaskEventSequenceHeader), 10, 64); err != nil || t.LastEventSequence < 0 {
		return false, errors.New("TASK_EVENT_SEQUENCE_INVALID")
	}
	runErr := a.execute(ctx, t, *p, token)
	if runErr != nil && !errors.Is(runErr, errSkillWaiting) {
		return true, runErr
	}
	if _, err = a.heartbeat(ctx, token); err != nil {
		return true, err
	}
	return true, runErr
}

var errorCode = regexp.MustCompile(`^[A-Z][A-Z0-9_]{2,75}`)
var canceled = errors.New("TASK_CANCELED")
var leaseLost = errors.New("TASK_LEASE_LOST")

func (a *Agent) execute(ctx context.Context, t protocol.Task, p Policy, token string) error {
	fmt.Fprintf(a.Output, "\n任务 %s · %s\n", t.Action, t.ID[:8])
	dir := filepath.Join(a.Dir, "journal")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	file := filepath.Join(dir, t.ID+".json")
	var rec taskRecord
	if err := readJSON(file, &rec); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	event := func(state, stage, code string) error {
		return a.taskEvent(ctx, t, token, file, &rec, state, stage, code)
	}
	target := taskTarget(t)
	if (rec.ID != "" && rec.ID != t.ID) || (rec.Action != "" && rec.Action != t.Action) || (rec.Target != "" && rec.Target != target) {
		return errors.New("TASK_TARGET_CHANGED: 任务目标与本机执行记录不一致")
	}
	if rec.Final != "" {
		if rec.Final == "succeeded" && rec.EventGeneration != t.Generation && rec.Outcome != nil {
			verifyErr := a.verifyTaskOutcome(ctx, rec.Outcome)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if verifyErr != nil {
				rec.Final, rec.Stage, rec.Code = "failed", "needs_support", protocol.TaskOutcomeChanged
				rec.Finished, rec.FinalResult = time.Now().UTC(), nil
				rec.PendingEvent = nil
				a.State.Result.Tools, a.State.Result.Business = "unknown", "unknown"
				a.State.Verification.ToolChain = protocol.ValidationLayer{}
				a.State.Verification.Business = protocol.ValidationLayer{}
				if err := a.save(); err != nil {
					return err
				}
				if err := writeJSON(file, rec); err != nil {
					return err
				}
				fmt.Fprintln(a.Output, protocol.EventError(rec.Code, t.ID).Message)
			} else {
				fmt.Fprintln(a.Output, "已核对本机状态，补报任务结果。")
			}
		}
		return event(rec.Final, rec.Stage, rec.Code)
	}
	rec.ID, rec.Action, rec.Target, rec.Started = t.ID, t.Action, target, time.Now().UTC()
	if err := writeJSON(file, rec); err != nil {
		return err
	}
	boundary := func() error {
		if time.Now().Unix() >= t.Expires {
			return errors.New("TASK_EXPIRED")
		}
		var result protocol.TaskRenewal
		_, err := a.call(ctx, "POST", "/api/v1/tasks/"+t.ID+"/renew", token, map[string]int{"lease_generation": t.Generation}, &result)
		if err != nil {
			var response apiError
			if errors.As(err, &response) && response.Code == "LEASE_LOST" {
				return leaseLost
			}
			return err
		}
		if result.Cancel {
			return canceled
		}
		until, expiryErr := time.Parse(time.RFC3339, result.Expiry)
		if expiryErr != nil || !until.After(time.Now()) || result.Generation != t.Generation {
			return leaseLost
		}
		return nil
	}
	// Renew while long downloads and sample runs execute; mutations still check
	// again at their own commit boundary.
	keeperCtx, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		timer := time.NewTicker(30 * time.Second)
		defer timer.Stop()
		for {
			select {
			case <-keeperCtx.Done():
				return
			case <-timer.C:
				_, _ = a.call(keeperCtx, "POST", "/api/v1/tasks/"+t.ID+"/renew", token, map[string]int{"lease_generation": t.Generation}, nil)
			}
		}
	}()
	actionName := map[string]string{
		"install_client":         "下载并安装经过摘要核验的 Codex 完整运行包，再写入企业专用配置",
		"apply_config":           "更新企业专用 Codex 配置",
		"apply_release":          "按企业签名的发布清单安装 Codex、配置和技能",
		"install_skill":          "在企业工作区安装已签名技能",
		"rollback_managed_state": "切换到指定的已批准技能版本",
		"remove_managed_skill":   "停用此设备上的指定受管技能版本",
		"launch_client":          "在当前终端打开企业 Codex",
		"collect_diagnostics":    "显示本地部署摘要",
		"validate_sample":        "读取合成速记并发送到本次获准使用的模型，允许在新验收目录生成一个纪要文件",
	}
	if t.Action == "rollback_managed_state" && t.Release != "" {
		actionName[t.Action] = "按企业签名的发布清单回退选定的受管配置或技能"
	}
	if t.ClientArtifact != "" {
		actionName["install_client"] = "安装发布中批准的 Codex 运行包"
	}
	if t.Action == "collect_diagnostics" && t.SupportCase != "" {
		actionName[t.Action] = "生成工单的部署诊断摘要"
	}
	if t.ConfirmedProbe {
		actionName["probe"] = "验证经过批准的合成业务样例并记录模型用量"
	}
	rec.Stage = "prechecking"
	var plan *preparedRelease
	var err error
	if t.Release != "" || t.Configuration != "" || t.ConfirmedProbe {
		var prepared preparedRelease
		prepared, err = a.prepareRelease(ctx, t, p, token)
		if err == nil {
			plan = &prepared
			err = plan.describe(a.Output)
		}
		if err == nil && plan.config != nil {
			err = plan.config.checkExpected(plan.policy)
		}
	}
	if err == nil && (t.Action != "probe" || t.ConfirmedProbe) {
		label, ok := actionName[t.Action]
		if !ok {
			return event("failed", "prechecking", "TASK_ACTION_UNSUPPORTED")
		}
		if err := event("waiting_user", "waiting_user", ""); err != nil {
			return err
		}
		if a.Prompt == nil || !a.Prompt(label+"。确认执行") {
			rec.Final, rec.Stage, rec.Code = "canceled", "waiting_user", "LOCAL_CONFIRMATION_DECLINED"
			rec.Finished = time.Now().UTC()
			if err := writeJSON(file, rec); err != nil {
				return err
			}
			return event(rec.Final, rec.Stage, rec.Code)
		}
	}
	if err == nil {
		err = boundary()
	}
	var phaseErr error
	if err == nil {
		rec.Stage = "running"
		if err = event("running", rec.Stage, ""); err != nil {
			return err
		}
		if err = writeJSON(file, rec); err != nil {
			return err
		}
		err = a.apply(ctx, t, p, plan, token, boundary, func(stage string) error {
			rec.Stage = stage
			phaseErr = event("running", stage, "")
			return phaseErr
		})
	}
	if phaseErr != nil {
		return phaseErr
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, leaseLost) || (err != nil && retrySync(err)) {
		return err
	}
	if err == nil {
		rec.Outcome, err = a.collectTaskOutcome(t)
		if err != nil {
			rec.Stage = "needs_support"
			err = errTaskOutcomeChanged
		}
	}
	switch {
	case errors.Is(err, errSkillWaiting):
		stop()
		fmt.Fprintln(a.Output, protocol.EventError(protocol.SkillWaitingRestart, t.ID).Message)
		if err = a.save(); err != nil {
			return err
		}
		if err = event("waiting_user", protocol.SkillWaitingRestartStage, protocol.SkillWaitingRestart); err != nil {
			return err
		}
		return errSkillWaiting
	case err == nil:
		rec.Final, rec.Stage = "succeeded", "completed"
	case errors.Is(err, canceled):
		rec.Final, rec.Stage, rec.Code = "canceled", "canceled", "TASK_CANCELED"
	default:
		fmt.Fprintln(a.Output, err)
		rec.Final, rec.Code = "failed", "LOCAL_ACTION_FAILED"
		if rec.Stage == "prechecking" || rec.Stage == "waiting_user" || rec.Stage == "running" {
			rec.Stage = "failed"
		}
		if code := errorCode.FindString(err.Error()); code != "" {
			rec.Code = code
		}
	}
	rec.Finished = time.Now().UTC()
	if rec.Final == "succeeded" && t.SupportCase != "" && t.Action == "validate_sample" {
		rec.FinalResult = &protocol.TaskEventResult{Validation: a.State.Verification.WithStatuses(a.State.Result)}
	}
	if err := a.save(); err != nil {
		return err
	}
	if err := writeJSON(file, rec); err != nil {
		return err
	}
	return event(rec.Final, rec.Stage, rec.Code)
}
func (a *Agent) apply(ctx context.Context, t protocol.Task, p Policy, plan *preparedRelease, token string, boundary func() error, phase func(string) error) error {
	if plan != nil {
		return a.applyRelease(ctx, t, *plan, token, boundary, phase)
	}
	if t.Action == "collect_diagnostics" && t.SupportCase != "" {
		return a.collectSupport(ctx, t, p, token, boundary)
	}
	switch t.Action {
	case "probe", "collect_diagnostics":
		v := a.Precheck(ctx)
		fmt.Fprint(a.Output, v.Summary())
		return nil
	case "install_client":
		if !p.Demo && !p.SelfHosted {
			return errors.New("APPROVED_RELEASE_REQUIRED")
		}
		v := a.Precheck(ctx)
		if v.Result != "candidate" {
			return fmt.Errorf("PRECHECK_BLOCKED: %s", v.Reason)
		}
		if err := a.install(ctx, boundary, phase); err != nil {
			return err
		}
		a.State.Result.Installed = "passed"
		a.State.Verification.Installation = observedLayer("passed", "")
		if err := phase("configuring"); err != nil {
			return err
		}
		if len(p.Connectors) == 0 {
			if conns, connErr := a.RefreshConnectors(ctx); connErr == nil {
				p.Connectors = conns
			} else {
				p.Connectors = a.State.CachedConnectors
			}
		}
		return a.configure(p, boundary)
	case "apply_config":
		if err := phase("configuring"); err != nil {
			return err
		}
		if len(p.Connectors) == 0 {
			if conns, connErr := a.RefreshConnectors(ctx); connErr == nil {
				p.Connectors = conns
			} else {
				p.Connectors = a.State.CachedConnectors
			}
		}
		return a.configure(p, boundary)
	case "install_skill", "rollback_managed_state":
		return a.activate(ctx, t, p, token, boundary)
	case "remove_managed_skill":
		if t.CompareSkill {
			return a.removeSkillByRecord(t.ID, func(record *installRecord) (bool, error) {
				if record.Manifest.Skill != t.SkillCatalogID {
					return false, nil
				}
				if t.ExpectedDigest == nil || record.Manifest.Digest != *t.ExpectedDigest {
					return false, errors.New("SKILL_LOCAL_CONFLICT")
				}
				return true, nil
			}, boundary)
		}
		return a.removeSkill(t.Skill, t.ID, boundary)
	case "launch_client":
		return a.launch(ctx, "")
	case "validate_sample":
		if err := phase("validating"); err != nil {
			return err
		}
		if t.SupportCase != "" {
			if a.version(ctx) != protocol.Codex {
				return errors.New("CLIENT_MISSING")
			}
			a.State.Result.Installed = "passed"
			a.State.Verification.Installation = observedLayer("passed", "")
		}
		return a.validateSample(ctx, t.ID, "", false)
	}
	return errors.New("TASK_ACTION_UNSUPPORTED")
}
func (a *Agent) Launch(ctx context.Context) error {
	if a.State.Device == "" {
		return errors.New("DEVICE_NOT_BOUND")
	}
	return a.launch(ctx, "")
}
func (a *Agent) Portal() error {
	if a.State.Portal == "" {
		return errors.New("DEVICE_NOT_BOUND")
	}
	_, err := url.ParseRequestURI(a.State.Portal)
	if err != nil {
		return err
	}
	return openBrowser(a.State.Portal)
}
