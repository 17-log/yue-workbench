package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

type preparedRelease struct {
	manifest      protocol.ReleaseManifest
	policy        Policy
	config        *configurationEdit
	skills        bool
	removedSkills []string
	runtime       protocol.Artifact
	runtimePin    protocol.RuntimePin
	reuseRuntime  bool
	dependencies  []protocol.Artifact
	probeOnly     bool
}

func (a *Agent) prepareRelease(ctx context.Context, t protocol.Task, p Policy, token string) (preparedRelease, error) {
	plan := preparedRelease{policy: p}
	config, install := false, false
	switch {
	case t.Action == "probe" && t.ConfirmedProbe:
		plan.probeOnly = true
	case t.Action == "apply_release" && t.Scope == "":
		config, plan.skills, install = true, true, true
	case t.Action == "install_client" && t.ClientArtifact != "":
		install = true
	case t.Action == "apply_config" && t.Configuration != "":
		config = true
	case t.Action == "rollback_managed_state" && t.Scope == "configuration":
		config = true
	case t.Action == "rollback_managed_state" && t.Scope == "skills":
		plan.skills = true
	case t.Action == "rollback_managed_state" && t.Scope == "configuration_and_skills":
		config, plan.skills = true, true
	default:
		return plan, errors.New("RELEASE_CONTEXT_INVALID")
	}
	m, err := a.verifiedReleasePlan(ctx, t, p, token)
	if err != nil {
		return plan, err
	}
	plan.manifest = m
	if m.Model == "" {
		return plan, errors.New("RELEASE_MANIFEST_INVALID")
	}
	if plan.probeOnly {
		return plan, nil
	}
	pre := a.Precheck(ctx)
	if pre.Result != "candidate" {
		return plan, fmt.Errorf("%s: %s", pre.Code, pre.Reason)
	}
	osName, build := pre.OS, pre.Build
	arch := pre.NativeArch
	if arch == "amd64" {
		arch = "x64"
	}
	if !slices.ContainsFunc(m.Spec.Support, func(v protocol.OSSupport) bool { return v.Matches(osName, arch, build) }) {
		return plan, errors.New("RELEASE_ENVIRONMENT_UNAPPROVED")
	}
	if t.Action == "rollback_managed_state" && m.Spec.Recovery != "managed_state_rollback" {
		return plan, errors.New("RELEASE_CONTEXT_INVALID")
	}
	items := make(map[string]protocol.Artifact, len(m.Components))
	for _, artifact := range m.Components {
		id, parseErr := uuid.Parse(artifact.ID)
		if parseErr != nil || id.String() != artifact.ID || !protocol.IsSHA256(artifact.SHA256) || items[artifact.ID].ID != "" {
			return plan, errors.New("RELEASE_MANIFEST_INVALID")
		}
		items[artifact.ID] = artifact
	}
	deployer := items[m.Spec.DeployerFor(osName, arch)]
	if deployer.Version != protocol.Version || deployer.Kind != "deployer" || deployer.Status != "approved" {
		return plan, errors.New("RELEASE_ENVIRONMENT_UNAPPROVED")
	}
	routes := a.probeRoutes(ctx, a.State.Portal, p.Gateway)
	if err = routes.Portal.deploymentError(); err != nil {
		fmt.Fprint(a.Output, routes.Summary())
		return plan, err
	}
	if install {
		idx := slices.IndexFunc(m.Runtimes, func(v protocol.ReleaseRuntime) bool { return v.OS == osName && v.Arch == arch })
		pin, ok := protocol.RuntimeFor(osName, arch)
		if idx < 0 || !ok {
			return plan, errors.New("RELEASE_RUNTIME_INVALID")
		}
		item := m.Runtimes[idx].Artifact
		if (t.ClientArtifact != "" && t.ClientArtifact != item.ID) || item != items[item.ID] || item.Kind != "client" ||
			item.Status != "approved" || item.Version != protocol.Codex || item.SHA256 != pin.SHA256 || item.Size != pin.Size {
			return plan, errors.New("RELEASE_RUNTIME_INVALID")
		}
		plan.runtime, plan.runtimePin, plan.reuseRuntime = item, pin, pre.Client == protocol.Codex
		for _, id := range m.Spec.Dependencies {
			item := items[id]
			if item.Kind != "runtime" || item.Status != "approved" || item.Size < 1 || item.Size > 512<<20 {
				return plan, errors.New("RELEASE_MANIFEST_INVALID")
			}
			plan.dependencies = append(plan.dependencies, item)
		}
	} else if pre.Client != protocol.Codex {
		return plan, errors.New("CLIENT_MISSING")
	}
	if config {
		item := items[m.Spec.ConfigArtifact]
		if (t.Configuration != "" && t.Configuration != item.ID) ||
			item.Kind != "configuration" || item.Status != "approved" || item.Size < 1 || item.Size > 128<<10 {
			return plan, errors.New("RELEASE_MANIFEST_INVALID")
		}
		var raw bytes.Buffer
		if err = a.verifyReleaseArtifact(ctx, t, item, token, &raw); err != nil {
			return plan, err
		}
		var settings protocol.ManagedConfiguration
		dec := json.NewDecoder(&raw)
		dec.DisallowUnknownFields()
		if err = dec.Decode(&settings); err != nil || !settings.Valid() || settings.Model != m.Model || dec.Decode(new(any)) != io.EOF {
			return plan, errors.New("RELEASE_CONFIGURATION_INVALID")
		}
		plan.policy.Model, plan.policy.Configuration = settings.Model, &settings
		if t.Configuration != "" {
			plan.policy.ConfigPrecondition, plan.policy.ExpectedConfig = true, t.ExpectedDigest
		}
		edit, err := a.prepareConfiguration(plan.policy)
		if err != nil {
			return plan, err
		}
		plan.config = &edit
	}
	if plan.skills {
		for _, skill := range m.Skills {
			id, err := uuid.Parse(skill.ID)
			if err != nil || id.String() != skill.ID || !protocol.IsSHA256(skill.Digest) || skill.Bytes < 0 || skill.Bytes > 512<<20 {
				return plan, errors.New("RELEASE_MANIFEST_INVALID")
			}
		}
		for _, id := range a.State.ReleaseSkills {
			if !slices.ContainsFunc(m.Skills, func(skill protocol.ReleaseSkill) bool { return skill.ID == id }) {
				plan.removedSkills = append(plan.removedSkills, id)
			}
		}
	}
	pre.issue("supported", "", "通过当前签名发布的系统构建检查")
	fmt.Fprint(a.Output, pre.Summary(), routes.Summary())
	return plan, nil
}

func (plan preparedRelease) describe(out io.Writer) error {
	m := plan.manifest
	mode := "正式"
	if m.Mode == protocol.ReleaseModeDemo {
		mode = "演练"
	} else if m.Mode == "" {
		mode = "历史清单"
	}
	fmt.Fprintf(out, "已验签的部署计划 · 发布 %q · %s\n企业模型 %q · 价格版本 %q\n", m.Spec.Version, mode, m.Model, m.Price)
	if plan.probeOnly {
		fmt.Fprintln(out, "将运行合成会议样例并生成纪要，模型请求按企业规则计量。")
		return nil
	}
	var download int64
	if plan.runtime.ID != "" {
		if plan.reuseRuntime {
			fmt.Fprintf(out, "运行包：复用已校验的 Codex %s\n", protocol.Codex)
		} else {
			fmt.Fprintf(out, "运行包：下载并安装 Codex %s · %s\n", protocol.Codex, deploymentTransferSize(plan.runtime.Size))
			download += plan.runtime.Size
		}
	}
	for _, item := range plan.dependencies {
		download += item.Size
		fmt.Fprintf(out, "依赖包：版本 %q · %s\n", item.Version, deploymentTransferSize(item.Size))
	}
	if plan.config != nil {
		settings := plan.policy.Configuration
		fmt.Fprintf(out, "企业配置：模型 %q · 网关 %q · 沙箱 %q\n", settings.Model, plan.policy.Gateway, settings.Sandbox)
		if plan.config.recovery != nil {
			fmt.Fprintf(out, "企业配置语法损坏。将使用已核验快照中的本地设置，并应用本次批准的受管字段。\n恢复来源 SHA-256 %s\n损坏原件将另存为 %s。\n", plan.config.recovery.Digest, damagedConfigName(plan.config.old))
		}
		changes, err := plan.config.changes()
		if err != nil {
			return err
		}
		if len(changes) == 0 && plan.config.recovery == nil {
			fmt.Fprintln(out, "受管字段已匹配。")
		} else if len(changes) > 0 {
			fmt.Fprintln(out, "将修改以下受管字段")
			for _, change := range changes {
				fmt.Fprintf(out, "  %s\n", change)
			}
		}
	}
	var unknownSize bool
	if plan.skills {
		fmt.Fprintln(out, "技能：核验并同步发布锁定的版本")
		for _, skill := range m.Skills {
			name := skill.Name
			if name == "" {
				name = skill.ID
			}
			fmt.Fprintf(out, "  %q %q\n", name, skill.Version)
			download += skill.Bytes
			unknownSize = unknownSize || skill.Bytes == 0
		}
		if len(plan.removedSkills) > 0 {
			fmt.Fprintf(out, "  移除 %d 个上一发布管理的旧技能。\n", len(plan.removedSkills))
		}
	}
	if unknownSize {
		fmt.Fprintf(out, "本次已知下载量约 %s，部分历史技能包大小待下载时确认。\n", deploymentTransferSize(download))
	} else if download > 0 {
		fmt.Fprintf(out, "本次预计下载约 %s。\n", deploymentTransferSize(download))
	} else {
		fmt.Fprintln(out, "核对完成，执行时无需下载运行包或技能。")
	}
	return nil
}

func deploymentTransferSize(size int64) string {
	switch {
	case size >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(size)/(1<<20))
	case size >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(size)/(1<<10))
	default:
		return fmt.Sprintf("%d 字节", size)
	}
}
