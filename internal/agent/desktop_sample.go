package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
	"github.com/pelletier/go-toml/v2"
)

type desktopSampleRecord struct {
	Run, Device, Target, Config, SkillVersion, SkillDigest string
	ProjectConfig                                          string
}

type DesktopSampleResult struct {
	Run             string               `json:"sample_run_id"`
	Digest          string               `json:"output_sha256"`
	Usage           protocol.SampleUsage `json:"usage"`
	DesktopEvidence string               `json:"desktop_evidence"`
	evidence        protocol.DesktopEvidenceInput
}

var errDesktopSample = errors.New("DESKTOP_SAMPLE_UNVERIFIED: 请重新准备样例并核对当前设备、配置及技能")

func (a *Agent) desktopSampleRecord() string {
	return filepath.Join(a.Dir, "desktop-sample.json")
}

func (a *Agent) desktopSampleDir(run string) string {
	return filepath.Join(a.workspace(), "validation", "sample-desktop-"+run)
}

func (a *Agent) desktopSampleInputs(target string) (desktopPlan, []byte, *installRecord, error) {
	plan, err := planDesktop(a.Dir, target)
	if err != nil {
		return plan, nil, nil, err
	}
	raw, err := desktopConfigFile(plan.target)
	if err != nil {
		return plan, nil, nil, err
	}
	if err = plan.checkRaw(raw); err != nil {
		return plan, nil, nil, err
	}
	record, err := a.foundRecord(protocol.MeetingSkillSlug)
	if err != nil {
		return plan, nil, nil, err
	}
	if record == nil || record.Manifest.Tenant != a.State.Tenant ||
		record.Manifest.Slug != protocol.MeetingSkillSlug || checkDir(a.installedDir(protocol.MeetingSkillSlug), record) != nil {
		return plan, nil, nil, errors.New("SAMPLE_SKILL_MISSING: 请先安装并核对企业会议纪要助手")
	}
	return plan, raw, record, nil
}

func (a *Agent) PrepareDesktopSample(ctx context.Context, target string) error {
	plan, raw, record, err := a.desktopSampleInputs(target)
	if err != nil {
		return err
	}
	if !plan.credentialsCurrent() {
		return errDesktopExpired
	}
	if a.State.ManagedSandbox == "read-only" {
		return errors.New("SAMPLE_WRITE_UNAVAILABLE: 当前已批准配置只允许读取")
	}
	if a.Prompt == nil || !a.Prompt("准备桌面合成会议样例。之后发送样例提示时按企业规则计量") {
		return canceled
	}
	token, err := a.deviceToken()
	if err != nil {
		return err
	}
	run := uuid.NewString()
	dir := a.desktopSampleDir(run)
	if err = ensureSkillDirectory(a.workspace(), false); err != nil {
		return err
	}
	if err = ensureSkillDirectory(filepath.Dir(dir), true); err != nil {
		return err
	}
	if err = os.Mkdir(dir, 0700); err != nil {
		return err
	}
	skill, err := atomRead(filepath.Join(a.installedDir(protocol.MeetingSkillSlug), "SKILL.md"))
	if err != nil || skill == nil {
		return errDesktopSample
	}
	if err = meetingFixture.writeWorkspace(dir, skill); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	nonce := protocol.Token()
	config := map[string]any{"mcp_servers": map[string]any{"yue_fixture": map[string]any{
		"command": exe, "args": []string{"-fixture-workspace", dir, "-fixture-nonce", nonce, "-fixture-record-output"},
		"startup_timeout_sec": 20, "required": true,
		"tools": map[string]any{"write_notes": map[string]string{"approval_mode": "approve"}},
	}}}
	files, err := toml.Marshal(config)
	if err != nil {
		return err
	}
	project := filepath.Join(dir, ".codex")
	if err = os.Mkdir(project, 0700); err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(project, "config.toml"), files, 0600); err != nil {
		return err
	}
	prompt := protocol.DesktopSamplePrefix + run + "\n" +
		"YUE_SAMPLE_TOOL 这是合成验收样例。使用 $yue-meeting-notes 技能。先调用 yue_fixture 的 read_notes 读取会议速记，" +
		"再调用 write_notes 保存纪要。纪要包含会议结论、行动项、陈晨和11月30日。只使用这两个工具。\n"
	if err = os.WriteFile(filepath.Join(dir, "验收提示.txt"), []byte(prompt), 0600); err != nil {
		return err
	}
	if err = a.registerDesktopSample(ctx, token, run, a.State.ApprovedGateway); err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(dir, ".yue-fixture"), []byte(protocol.SHA([]byte(nonce))), 0600); err != nil {
		return err
	}
	if err = writeJSON(a.desktopSampleRecord(), desktopSampleRecord{
		Run: run, Device: a.State.Device, Target: plan.target, Config: protocol.SHA(raw),
		SkillVersion: record.ID, SkillDigest: record.Manifest.Digest, ProjectConfig: protocol.SHA(files),
	}); err != nil {
		return err
	}
	fmt.Fprintf(a.Output, "桌面样例目录 %s\n可在部署器选择「在 Codex 桌面打开会议样例」。信任验收目录后，在新会话提交「验收提示.txt」全文。呼叫工具及回复完成后，运行桌面样例核对。样例提交期为 20 分钟。\n", dir)
	return nil
}

func (a *Agent) registerDesktopSample(ctx context.Context, token, run, gateway string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, gateway+"/desktop-samples/"+run, nil)
	if err != nil {
		return errDesktopSample
	}
	req.Header.Set("Authorization", "Bearer "+token)
	response, err := a.Client.Do(req)
	if err != nil {
		return errDesktopSample
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		return errors.New("DESKTOP_SAMPLE_REGISTER_FAILED: 网关未确认桌面样例，请核对设备状态与服务版本")
	}
	return nil
}

func (a *Agent) loadDesktopSample(target string) (desktopSampleRecord, error) {
	var sample desktopSampleRecord
	if err := readJSON(a.desktopSampleRecord(), &sample); err != nil {
		return sample, errDesktopSample
	}
	id, err := uuid.Parse(sample.Run)
	if err != nil || id == uuid.Nil || id.String() != sample.Run || sample.Device != a.State.Device ||
		(target != "" && filepath.Clean(target) != sample.Target) {
		return sample, errDesktopSample
	}
	return sample, nil
}

func (a *Agent) verifyDesktopSampleInputs(sample desktopSampleRecord) (desktopPlan, error) {
	plan, raw, record, err := a.desktopSampleInputs(sample.Target)
	if err != nil {
		return plan, err
	}
	if protocol.SHA(raw) != sample.Config || record.ID != sample.SkillVersion ||
		record.Manifest.Digest != sample.SkillDigest {
		return plan, errDesktopSample
	}
	return plan, nil
}

func (a *Agent) OpenDesktopSample(ctx context.Context) error {
	if accountKind() != "user" {
		return errors.New("DESKTOP_WORKSPACE_USER_REQUIRED: 请在员工登录账户中打开会议样例")
	}
	target, err := defaultDesktopConfig()
	if err != nil {
		return err
	}
	sample, err := a.loadDesktopSample(target)
	if err != nil {
		return err
	}
	plan, err := a.verifyDesktopSampleInputs(sample)
	if err != nil {
		return err
	}
	if !plan.credentialsCurrent() {
		return errDesktopExpired
	}
	dir := a.desktopSampleDir(sample.Run)
	project := filepath.Join(dir, ".codex")
	for _, path := range []string{a.workspace(), filepath.Dir(dir), dir, project} {
		if err := ensureSkillDirectory(path, false); err != nil {
			return errDesktopSample
		}
	}
	raw, err := desktopConfigFile(filepath.Join(project, "config.toml"))
	if err != nil || protocol.SHA(raw) != sample.ProjectConfig {
		return errDesktopSample
	}
	marker, err := os.Lstat(filepath.Join(dir, ".yue-fixture"))
	if err != nil || !marker.Mode().IsRegular() || !marker.ModTime().Add(protocol.DesktopSampleLifetime).After(time.Now()) {
		return errors.New("DESKTOP_SAMPLE_EXPIRED: 请重新准备桌面会议样例")
	}
	if err = openDesktopWorkspace(ctx, dir); err != nil {
		return err
	}
	fmt.Fprintln(a.Output, "已向官方 Codex 桌面发送样例目录。请在应用中核对目录，提交「验收提示.txt」全文。桌面业务待见证。")
	return nil
}

func (a *Agent) CheckDesktopSample(ctx context.Context, target string) (DesktopSampleResult, error) {
	var output DesktopSampleResult
	sample, err := a.loadDesktopSample(target)
	if err != nil {
		return output, err
	}
	if _, err = a.verifyDesktopSampleInputs(sample); err != nil {
		return output, err
	}
	dir := a.desktopSampleDir(sample.Run)
	digest, err := desktopOutputDigest(dir)
	if err != nil || meetingFixture.checkOutput(dir, digest) != nil {
		return output, errSampleOutput
	}
	token, err := a.deviceToken()
	if err != nil {
		return output, err
	}
	usage, err := a.readGatewaySampleUsage(ctx, token, sample.Run, "/desktop-samples/")
	if err != nil || !usage.Ready() || usage.Count < 3 {
		return output, errSampleUsage
	}
	return DesktopSampleResult{Run: sample.Run, Digest: digest, Usage: usage, DesktopEvidence: "awaiting_witness",
		evidence: protocol.DesktopEvidenceInput{Output: digest, Config: sample.Config, SkillVersion: sample.SkillVersion,
			SkillDigest: sample.SkillDigest, Agent: protocol.Version}}, nil
}

func (a *Agent) SubmitDesktopSample(ctx context.Context, target string) error {
	sample, err := a.CheckDesktopSample(ctx, target)
	if err != nil {
		return err
	}
	fmt.Fprintf(a.Output, "会议样例 %s · 已结算 %d 笔\n纪要 SHA-256 %s\n", sample.Run, sample.Usage.Settled, sample.Digest)
	if a.Prompt == nil || !a.Prompt("向企业工作台提交样例摘要和结算记录，由其他管理员见证复核") {
		return canceled
	}
	current, err := a.CheckDesktopSample(ctx, target)
	if err != nil {
		return err
	}
	if current != sample {
		return errDesktopSample
	}
	token, err := a.deviceToken()
	if err != nil {
		return err
	}
	var receipt protocol.DesktopEvidenceSubmission
	_, err = a.call(ctx, http.MethodPut, a.devicePath()+"/desktop-evidence/"+sample.Run, token, sample.evidence, &receipt)
	if err != nil {
		return err
	}
	if id, err := uuid.Parse(receipt.ID); err != nil || id.String() != receipt.ID {
		return errDesktopSample
	}
	fmt.Fprintf(a.Output, "桌面验收回执 %s\n在企业工作台查看复核状态。\n", receipt.ID)
	return nil
}

func desktopOutputDigest(dir string) (string, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	info, err := root.Lstat(fixtureReceipt)
	if err != nil || !info.Mode().IsRegular() || info.Size() != 64 {
		return "", errSampleOutput
	}
	file, err := root.Open(fixtureReceipt)
	if err != nil {
		return "", err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return "", errSampleOutput
	}
	raw, err := io.ReadAll(io.LimitReader(file, 65))
	if err != nil || !protocol.IsSHA256(string(raw)) {
		return "", errSampleOutput
	}
	return string(raw), nil
}
