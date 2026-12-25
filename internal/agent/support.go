package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"

	"github.com/17-log/yue-workbench/protocol"
)

func (a *Agent) collectSupport(ctx context.Context, t protocol.Task, p Policy, token string, boundary func() error) error {
	path := "/api/v1/tasks/" + t.ID + "/diagnostics"
	var failure protocol.DiagnosticFailure
	_, err := a.call(ctx, "GET", fmt.Sprintf("%s?lease_generation=%d", path, t.Generation), token, nil, &failure)
	if err != nil {
		return err
	}
	probe := a.Precheck(ctx)
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x64"
	}
	report := protocol.DiagnosticReport{
		Schema: protocol.DiagnosticSchema, Profile: t.Profile, OS: probe.OS, Build: probe.Build, Arch: arch, Deployer: protocol.Version,
		ClientPresent: probe.Client != "", DiagnosticFailure: &failure,
	}
	switch t.Profile {
	case "environment":
		report.Precheck = probe.Result
	case "network":
		report.Gateway = "unreachable"
		if a.probeEndpoint(ctx, p.Gateway+"/health", protocol.GatewayService).Status == "ready" {
			report.Gateway = "reachable"
		}
	case "managed_state":
		result := a.State.Result
		report.Validation = &result
		if found, err := a.scanManagedSkills(); err == nil {
			report.Release = a.observedRelease(probe.Client, found)
		}
	default:
		return errors.New("DIAGNOSTIC_PROFILE_INVALID")
	}
	if !report.Valid() {
		return errors.New("DIAGNOSTIC_REPORT_INVALID")
	}
	display, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	fmt.Fprintf(a.Output, "工单 %s\n待上传字段\n%s\n", t.SupportCase, string(display))
	if a.Prompt == nil || !a.Prompt("确认将此摘要上传至该工单，保留 7 天") {
		return canceled
	}
	if err = boundary(); err != nil {
		return err
	}
	_, err = a.call(ctx, "POST", path, token,
		map[string]any{"lease_generation": t.Generation, "report": report}, nil)
	return err
}
