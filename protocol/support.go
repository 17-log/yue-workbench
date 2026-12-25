package protocol

import (
	"regexp"
	"slices"
)

var diagnosticBuild = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.\-+_]{0,99}$`)
var diagnosticVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

const DiagnosticSchema = 2

type DiagnosticFailure struct {
	Code      string `json:"error_code"`
	Stage     string `json:"stage"`
	Retryable bool   `json:"retryable"`
	Action    string `json:"user_action"`
	Trace     string `json:"trace_id"`
}

func DescribeDiagnosticFailure(code, stage, trace string) DiagnosticFailure {
	switch stage {
	case "prechecking", "waiting_user", "running", "downloading", "download_retry_wait", "verifying", "staging", "installing",
		"configuring", "reusing_runtime", "validating", SkillWaitingRestartStage, "needs_support", "failed":
	default:
		stage = "failed"
	}
	result := DiagnosticFailure{Code: "LOCAL_ACTION_FAILED", Stage: stage, Trace: trace,
		Action: "请向企业 IT 提供追踪号，并由管理员核对受管状态后发起修复。"}
	if problem := EventError(code, trace); problem != nil && problem.Message != genericTaskErrorMessage {
		result.Code, result.Retryable, result.Action = code, problem.Retryable, problem.Message
	}
	return result
}

func (f DiagnosticFailure) Valid() bool {
	return taskUUID(f.Trace) && f == DescribeDiagnosticFailure(f.Code, f.Stage, f.Trace)
}

type DiagnosticReport struct {
	Schema        int         `json:"schema_version"`
	Profile       string      `json:"profile"`
	OS            string      `json:"os"`
	Arch          string      `json:"arch"`
	Build         string      `json:"os_build"`
	Deployer      string      `json:"deployer_version"`
	ClientPresent bool        `json:"client_present"`
	Precheck      string      `json:"precheck,omitempty"`
	Gateway       string      `json:"gateway,omitempty"`
	Release       string      `json:"managed_release,omitempty"`
	Validation    *Validation `json:"validation,omitempty"`
	*DiagnosticFailure
}

func ValidDiagnosticProfile(profile string) bool {
	return profile == "environment" || profile == "network" || profile == "managed_state"
}

func (v Validation) Valid() bool {
	for _, entry := range []string{v.Installed, v.Launch, v.Tools, v.Business} {
		switch entry {
		case "", "unknown", "passed", "failed", "blocked":
		default:
			return false
		}
	}
	return true
}

func (v Validation) Passed() bool {
	return v.Installed == "passed" && v.Launch == "passed" && v.Tools == "passed" && v.Business == "passed"
}

func (d DiagnosticReport) Valid() bool {
	if !diagnosticVersion.MatchString(d.Deployer) || !diagnosticBuild.MatchString(d.Build) {
		return false
	}
	switch d.Schema {
	case 1:
		if d.DiagnosticFailure != nil {
			return false
		}
	case DiagnosticSchema:
		if d.DiagnosticFailure == nil || !d.DiagnosticFailure.Valid() {
			return false
		}
	default:
		return false
	}
	if !slices.Contains([]string{"windows", "macos", "linux"}, d.OS) || !slices.Contains([]string{"x64", "arm64"}, d.Arch) {
		return false
	}
	switch d.Profile {
	case "environment":
		return slices.Contains([]string{"candidate", "unsupported", "unknown", "blocked"}, d.Precheck) &&
			d.Gateway == "" && d.Release == "" && d.Validation == nil
	case "network":
		return (d.Gateway == "reachable" || d.Gateway == "unreachable") &&
			d.Precheck == "" && d.Release == "" && d.Validation == nil
	case "managed_state":
		return d.Precheck == "" && d.Gateway == "" && d.Validation != nil && d.Validation.Valid()
	default:
		return false
	}
}
