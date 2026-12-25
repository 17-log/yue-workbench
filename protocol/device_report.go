package protocol

import (
	"encoding/json"
	"errors"
	"regexp"
	"time"
)

const TaskEventSequenceHeader = "X-YUE-Task-Event-Sequence"
const HeartbeatSequenceHeader = "X-YUE-Heartbeat-Sequence"

var wireDateTime = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d{1,6})?Z$`)

func WireTime(t time.Time) string { return t.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano) }

func ParseWireTime(value string) (time.Time, bool) {
	if !wireDateTime.MatchString(value) {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, value)
	return t, err == nil && t.Year() > 0
}

func OptionalString(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

type ValidationLayer struct {
	Status     string  `json:"status"`
	VerifiedAt *string `json:"verified_at"`
	Evidence   string  `json:"evidence_type"`
	Error      *string `json:"error_code"`
}

func (v *ValidationLayer) UnmarshalJSON(raw []byte) error {
	type layer ValidationLayer
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	if len(fields) != 4 {
		return errors.New("incomplete validation layer")
	}
	return decodeTaskJSON(raw, (*layer)(v))
}

type ValidationLayers struct {
	Installation ValidationLayer `json:"installation"`
	Launch       ValidationLayer `json:"launch"`
	ToolChain    ValidationLayer `json:"tool_chain"`
	Business     ValidationLayer `json:"business_sample"`
}

func (v ValidationLayers) Basic() Validation {
	return Validation{v.Installation.Status, v.Launch.Status, v.ToolChain.Status, v.Business.Status}
}

func (v ValidationLayers) WithStatuses(flat Validation) ValidationLayers {
	layer := func(current ValidationLayer, status string) ValidationLayer {
		if status == "" {
			status = "unknown"
		}
		if current.Status == status && current.Evidence != "" {
			return current
		}
		return ValidationLayer{Status: status, Evidence: "none"}
	}
	return ValidationLayers{
		layer(v.Installation, flat.Installed), layer(v.Launch, flat.Launch),
		layer(v.ToolChain, flat.Tools), layer(v.Business, flat.Business),
	}
}

func (v ValidationLayers) Valid(observed time.Time) bool {
	for _, layer := range []ValidationLayer{v.Installation, v.Launch, v.ToolChain, v.Business} {
		switch layer.Status {
		case "passed", "failed", "blocked", "unknown":
		default:
			return false
		}
		switch layer.Evidence {
		case "none", "automatic", "manual_evidence":
		default:
			return false
		}
		if layer.Error != nil && len(*layer.Error) > 100 {
			return false
		}
		if layer.VerifiedAt != nil {
			stamp, ok := ParseWireTime(*layer.VerifiedAt)
			if !ok || stamp.After(observed) {
				return false
			}
		}
	}
	return true
}

type HeartbeatInput struct {
	Sequence   int64            `json:"sequence"`
	Observed   string           `json:"observed_at"`
	Agent      string           `json:"agent_version"`
	Client     *string          `json:"client_version"`
	Build      string           `json:"os_build"`
	Validation ValidationLayers `json:"validation"`
	Release    *string          `json:"release_id"`
	Config     *string          `json:"config_digest"`
}

type HeartbeatResult struct {
	ServerTime   string `json:"server_time"`
	AfterSeconds int    `json:"heartbeat_after_seconds"`
	Policy       int64  `json:"policy_revision"`
	Pending      int    `json:"pending_tasks"`
}

type TaskEventError struct {
	Code      string         `json:"code"`
	Message   string         `json:"message"`
	Retryable bool           `json:"retryable"`
	Trace     string         `json:"trace_id"`
	Details   map[string]any `json:"details"`
}

func (v *TaskEventError) UnmarshalJSON(raw []byte) error {
	type fields TaskEventError
	return decodeReportObject(raw, (*fields)(v), 5)
}

const SkillWaitingRestart = "SKILL_WAITING_RESTART"
const SkillWaitingRestartStage = "waiting_restart"
const TaskOutcomeChanged = "TASK_RESULT_CHANGED"
const ReleaseEnrollmentInstallerMismatch = "RELEASE_ENROLLMENT_INSTALLER_MISMATCH"
const genericTaskErrorMessage = "部署器未完成此动作，请检查本地诊断"

func EventError(code, trace string) *TaskEventError {
	if code == "" {
		return nil
	}
	problem := &TaskEventError{Code: code, Message: genericTaskErrorMessage, Trace: trace, Details: map[string]any{}}
	if message := NetworkIssue(code); message != "" {
		problem.Message, problem.Retryable = message, NetworkRetryable(code)
		return problem
	}
	switch code {
	case SkillWaitingRestart:
		problem.Message = "旧技能仍在使用。关闭占用技能的程序，再次同步设备以继续。"
		problem.Retryable = true
	case TaskOutcomeChanged:
		problem.Message = "本机受管状态与上次执行结果不一致。已保留现有内容，请核对本机状态后再发起修复。"
	case "SKILL_LOCAL_CONFLICT":
		problem.Message = "本地技能与已安装版本不一致。已保留本地内容，请联系企业 IT 核对。"
	case "SKILL_RECOVERY_REQUIRED":
		problem.Message = "技能切换需要人工恢复。请联系企业 IT 核对受管目录。"
	case "ARTIFACT_DOWNLOAD_UNAVAILABLE":
		problem.Message = "运行包传输仍未完成。检查网络后重新发起部署任务。"
		problem.Retryable = true
	case "ARTIFACT_DOWNLOAD_DENIED":
		problem.Message = "运行包下载未获授权。请联系企业发布管理员核对当前发布。"
	case "ARTIFACT_DIGEST_INVALID":
		problem.Message = "运行包与批准摘要不符。请联系企业发布管理员核对制品。"
	case ReleaseEnrollmentInstallerMismatch:
		problem.Message = "设备绑定时记录的门户安装包与目标发布不一致。请联系企业发布管理员核对摘要和设备范围。"
	case "CFG_CONFLICT":
		problem.Message = "当前配置与已核对的版本不一致。请先核对本机受管字段，再发起配置任务。"
	case "CFG_INVALID", "CFG_OWNERSHIP_INVALID", "CFG_MODEL_INVALID":
		problem.Message = "请让企业 IT 核对 Codex 的受管配置及备份，再发起受管配置修复。"
	case "CFG_REPAIR_SNAPSHOT_REQUIRED":
		problem.Message = "已保留当前配置。请让企业 IT 核验原企业的配置备份后再发起修复。"
	case "CFG_REPAIR_ARCHIVE_CONFLICT":
		problem.Message = "请让企业 IT 核对本机已保存的损坏原件，再发起修复。"
	case "MODEL_GATEWAY_UNCONFIGURED":
		problem.Message = "请先安装并应用批准的企业配置，再运行样例验证模型网关。"
	case "RELEASE_RUNTIME_CHANGED":
		problem.Message = "已核对的运行包发生变化。请重新核对下载量并提交部署任务。"
	case "RELEASE_TARGET_MODEL_DENIED":
		problem.Message = "设备所属成员的发布模型权限已变化。请由企业管理员核对授权，再由发布运营员重试。"
	case "MODEL_CHOICE_REQUIRED":
		problem.Message = "配置模型当前不可用。请在部署器的启动或样例菜单中选择获准的模型。"
	case "MODEL_NOT_ALLOWED":
		problem.Message = "当前设备无法使用所需模型。请在工作台核对模型权限与服务状态。"
	case "MODEL_GATEWAY_UNAVAILABLE":
		problem.Message = "模型网关暂不可用。请检查企业网络或联系企业 IT。"
	case "SAMPLE_TIMEOUT":
		problem.Message = "样例未在限时内完成。请先查看已有请求及用量。"
	case "SAMPLE_PROTOCOL_INVALID":
		problem.Message = "样例的流式响应或工具回执不完整。请联系企业 IT 核对模型路由。"
	case "SAMPLE_MODEL_FAILED":
		problem.Message = "模型未完成样例。请检查网关记录和已有请求用量。"
	case "SAMPLE_TOOL_FAILED", "SAMPLE_TOOL_UNVERIFIED":
		problem.Message = "会议样例的读取和写入工具尚未通过验证。请检查已批准的技能与模型。"
	case "SAMPLE_SKILL_UNDISCOVERED":
		problem.Message = "Codex 尚未发现此版本的会议纪要助手。请核对工作区中的技能配置。"
	case "SAMPLE_SKILL_MISSING":
		problem.Message = "请在技能中心确认已安装并核对批准的技能版本，再运行样例。"
	case "SAMPLE_OUTPUT_INVALID":
		problem.Message = "请核对样例输出和工具回执，再重新验证。"
	case SampleUsagePending:
		problem.Message = "已保留样例产物，模型用量待核对。再次同步设备可查看结算进度。"
	}
	return problem
}

type TaskEventResult struct {
	Applied    *string          `json:"applied_version_id"`
	Observed   *string          `json:"observed_version_id"`
	Digest     *string          `json:"observed_digest"`
	Validation ValidationLayers `json:"validation"`
}

func (v *TaskEventResult) UnmarshalJSON(raw []byte) error {
	type fields TaskEventResult
	return decodeReportObject(raw, (*fields)(v), 4)
}

func decodeReportObject(raw []byte, target any, size int) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	if len(fields) != size {
		return errors.New("incomplete device report")
	}
	return decodeTaskJSON(raw, target)
}

type TaskEventInput struct {
	ID         string           `json:"event_id"`
	Sequence   int64            `json:"sequence"`
	Generation int              `json:"lease_generation"`
	State      string           `json:"state"`
	Stage      string           `json:"stage"`
	Occurred   string           `json:"occurred_at"`
	Error      *TaskEventError  `json:"error"`
	Result     *TaskEventResult `json:"result"`
}

type TaskEventReceipt struct {
	Accepted  bool   `json:"accepted"`
	Duplicate bool   `json:"duplicate"`
	State     string `json:"task_state"`
	Sequence  int64  `json:"last_sequence"`
}
