package agent

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

func (f commandFlags) validateUpdate(pos []string) error {
	modes := 0
	for _, v := range []bool{f.updateStatus, f.rollback, f.autoMode != "", f.check} {
		if v {
			modes++
		}
	}
	if len(pos) != 0 || modes > 1 || (f.yes && (f.updateStatus || f.autoMode != "")) ||
		(f.all && (f.updateStatus || f.autoMode != "" || f.rollback)) || (f.targets != "" && !f.all) {
		return errors.New("更新参数不兼容。请使用 update --check、--status、--auto on|off|run、--rollback [--yes] 或 --all [--targets ...] [--yes]")
	}
	if f.autoMode != "" && f.autoMode != "on" && f.autoMode != "off" && f.autoMode != "run" {
		return errors.New("--auto 仅支持 on、off 或 run")
	}
	return nil
}

// Keep only the most recent outcome and the exact pair that can be rolled
// back. Do not persist URLs, credentials, server notes, or command output.
type cliUpdateState struct {
	AutoFor          string `json:"auto_for,omitempty"`
	LastAuto         int64  `json:"last_auto,omitempty"`
	LastCode         string `json:"last_code,omitempty"`
	LastCheckedAt    string `json:"last_checked_at,omitempty"`
	LastVersion      string `json:"last_version,omitempty"`
	InstalledVersion string `json:"installed_version,omitempty"`
	InstalledSHA     string `json:"installed_sha256,omitempty"`
	BackupVersion    string `json:"backup_version,omitempty"`
	BackupSHA        string `json:"backup_sha256,omitempty"`
	BinaryID         string `json:"binary_id,omitempty"`
}

func (a *Agent) updateStateFile() string { return filepath.Join(a.Dir, "cli-update.json") }

func (a *Agent) readUpdateState() (cliUpdateState, error) {
	var state cliUpdateState
	err := readJSON(a.updateStateFile(), &state)
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return state, err
}

func (a *Agent) updateRoot() string {
	if root := strings.TrimSpace(protocol.EmbeddedTrustRoot); root != "" {
		return root
	}
	return strings.TrimSpace(a.State.TrustRoot)
}

func autoUpdateTrigger(command string) bool {
	switch command {
	case "whoami", "budget", "usage", "skills list", "skills search", "skills show", "connectors", "doctor", "status", "auth status":
		return true
	}
	return false
}

// Automatic updates must be explicitly enabled for this account and executable.
// Never trust unsigned downloads over a non-loopback HTTP connection.
func (a *Agent) autoBinding(exe string) (string, error) {
	session, err := a.LoadDirectSession()
	if err != nil {
		return "", errDirectNotLoggedIn
	}
	u, err := url.Parse(session.PortalURL)
	if err != nil || (u.Scheme != "https" && !(u.Scheme == "http" && (isLoopbackHost(u.Hostname()) || a.updateRoot() != ""))) {
		return "", updateFailure("AUTO_UPDATE_INSECURE_PORTAL", "自动更新需要 HTTPS、本机回环地址或已固定的签名根")
	}
	return protocol.SHA([]byte(strings.Join([]string{exe, session.PortalURL, session.Tenant.ID, session.User.ID, a.updateRoot()}, "\x00"))), nil
}

const cliAutoInterval = 6 * time.Hour

func (st cliUpdateState) autoDue(a *Agent, exe string) bool {
	if st.AutoFor == "" || os.Getenv("YUE_NO_AUTO_UPDATE") == "1" {
		return false
	}
	if elapsed := time.Since(time.Unix(st.LastAuto, 0)); elapsed >= 0 && elapsed < cliAutoInterval {
		return false
	}
	binding, err := a.autoBinding(exe)
	return err == nil && binding == st.AutoFor
}

func (c *cliRunner) scheduleCLIUpdate(a *Agent) {
	if c.DefaultGUI || c.ProgName != "yue" {
		return
	}
	st, err := a.readUpdateState()
	if err != nil || st.AutoFor == "" {
		return
	}
	exe, err := cliExecutablePath()
	if err != nil || !st.autoDue(a, exe) {
		return
	}
	args := []string{"update", "--auto", "run", "--json"}
	if c.StateDir != "" {
		args = append([]string{"--state-dir", a.Dir}, args...)
	}
	// A separate short-lived process owns the writer lock, checks eligibility
	// again and has no access to this command's stdin, stdout or stderr.
	cmd := exec.Command(exe, args...)
	hideUpdateWindow(cmd)
	if cmd.Start() == nil {
		_ = cmd.Process.Release()
	}
}

func (c *cliRunner) reportUpdateState(a *Agent, st cliUpdateState, exe, code string) {
	binding, err := a.autoBinding(exe)
	enabled := err == nil && st.AutoFor != "" && st.AutoFor == binding
	rollback := st.verifyPair(exe) == nil
	c.result = cliObject{"ok": true, "code": code, "current": clientVersion(), "auto_enabled": enabled,
		"auto_suppressed": os.Getenv("YUE_NO_AUTO_UPDATE") == "1",
		"last_checked_at": st.LastCheckedAt, "last_code": st.LastCode, "last_version": st.LastVersion,
		"rollback_available": rollback, "backup_version": st.BackupVersion, "interval_hours": int(cliAutoInterval.Hours())}
	fmt.Fprintf(c.human, "当前版本 %s，自动更新 %t，可回退 %t，最近检查 %s %s。\n", clientVersion(), enabled, rollback, st.LastCheckedAt, st.LastCode)
}

func (c *cliRunner) setAuto(a *Agent, st cliUpdateState, exe string, enable bool) error {
	st.AutoFor = ""
	st.LastAuto = 0
	code := "AUTO_UPDATE_DISABLED"
	if enable {
		if err := c.updatableBinary(exe); err != nil {
			return err
		}
		binding, err := a.autoBinding(exe)
		if err != nil {
			return err
		}
		if !a.HasDirectSession() {
			return errDirectNotLoggedIn
		}
		st.AutoFor = binding
		code = "AUTO_UPDATE_ENABLED"
	}
	if err := writeJSON(a.updateStateFile(), st); err != nil {
		return err
	}
	c.reportUpdateState(a, st, exe, code)
	return nil
}

// --all follows the same defaults-and-installed policy as skills sync. Without
// explicit targets, restrict it to clients with managed skills, not every known client.
func (a *Agent) updateSkillTargets(raw string) ([]string, error) {
	if raw != "" {
		ids := splitCSV(raw)
		if len(ids) == 0 {
			return nil, errors.New("请指定有效的目标客户端")
		}
		return a.normalizeSkillTargets(ids, false)
	}
	ids := []string{}
	for _, sk := range a.DirectListLocalInstalledSkills() {
		for _, id := range sk.Targets {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	return ids, nil
}

func (c *cliRunner) updateSkills(ctx context.Context, a *Agent, targets []string, result cliObject) error {
	result["cli_code"] = result["code"]
	if len(targets) == 0 {
		result["skills"] = cliObject{"status": "no_managed_targets", "targets": targets}
		fmt.Fprintln(c.human, "未找到受管技能目录，可用 --targets 指定客户端。")
		return nil
	}
	summary, err := a.DirectSyncAllSkills(ctx, targets)
	result["skills"] = summary
	fmt.Fprintf(c.human, "技能同步：安装 %d，更新 %d，冲突 %d，失败 %d。\n", summary.Installed, summary.Updated, len(summary.Conflicts), summary.Failed)
	if err != nil || summary.Failed > 0 || len(summary.Conflicts) > 0 {
		if err == nil {
			err = errCLIPartial
		}
		return cliCodeError{ExitCode: 3, Code: "UPDATE_SKILLS_PARTIAL", Message: "团队技能同步未全部完成：" + err.Error(), Hint: "请核对登录、技能权限和本地冲突，再运行 yue update --all --yes。"}
	}
	return nil
}
