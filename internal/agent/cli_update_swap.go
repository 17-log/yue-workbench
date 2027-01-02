package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/blang/semver/v4"
	"github.com/gofrs/flock"
)

func (c *cliRunner) updatableBinary(exe string) error {
	if c.DefaultGUI || strings.Contains(filepath.ToSlash(exe), ".app/Contents/") || strings.HasSuffix(exe, ".bak") {
		return cliCodeError{ExitCode: 1, Code: "UPDATE_MANAGED_BY_INSTALLER", Message: "请用独立的 yue 命令升级，桌面助手由安装程序管理。", Hint: "请从工作台下载新版安装包。"}
	}
	return nil
}

// Separate --state-dir values can refer to one executable. In addition to the
// agent state lock, serialize file replacement in the installation directory.
func lockCLIExecutable(exe string) (*flock.Flock, error) {
	lock := flock.New(exe + ".update.lock")
	ok, err := lock.TryLock()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrAgentBusy
	}
	return lock, nil
}

func hashCLIFile(path string, out io.Writer) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > 128<<20 {
		return "", os.ErrInvalid
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	actual, err := file.Stat()
	if err != nil || !os.SameFile(info, actual) {
		return "", os.ErrInvalid
	}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(hash, out), io.LimitReader(file, info.Size()+1))
	if err != nil {
		return "", err
	}
	if n != info.Size() {
		return "", io.ErrUnexpectedEOF
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// A rollback accepts only the precise backup created during this installation.
// In particular, a legacy or copied .bak is never probed by executing it.
func (st cliUpdateState) verifyPair(exe string) error {
	current, e1 := semver.ParseTolerant(st.InstalledVersion)
	previous, e2 := semver.ParseTolerant(st.BackupVersion)
	if e1 != nil || e2 != nil || !current.GT(previous) || st.InstalledVersion != clientVersion() ||
		st.BinaryID != protocol.SHA([]byte(exe)) || st.InstalledSHA == "" || st.BackupSHA == "" {
		return updateFailure("ROLLBACK_UNAVAILABLE", "没有可核验的上一个命令行版本")
	}
	installed, err := hashCLIFile(exe, io.Discard)
	backup, bakErr := hashCLIFile(exe+".bak", io.Discard)
	if err != nil || bakErr != nil || installed != st.InstalledSHA || backup != st.BackupSHA {
		return updateFailure("ROLLBACK_MISMATCH", "当前程序或备份与升级记录不一致，已停止回退")
	}
	return nil
}

// Keep the previous backup until both renames have completed. A failed
// replacement restores the original program and its pre-existing backup.
func swapCLI(exe, candidate string) error {
	backup := exe + ".bak"
	var previous string
	if info, err := os.Lstat(backup); err == nil {
		if !info.Mode().IsRegular() {
			return errors.New("命令行备份路径不是普通文件")
		}
		previous = backup + "." + protocol.Token()
		if err = replace(backup, previous); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	restore := func(err error) error {
		if previous != "" {
			err = errors.Join(err, replace(previous, backup))
		}
		return err
	}
	if err := cliUpdateRename(exe, backup); err != nil {
		return restore(err)
	}
	if err := cliUpdateRename(candidate, exe); err != nil {
		if undo := cliUpdateRename(backup, exe); undo != nil {
			// Leave the original at .bak, never clobber it with an older copy.
			return errors.Join(err, fmt.Errorf("请手动恢复 %s: %w", backup, undo))
		}
		return restore(err)
	}
	if previous != "" {
		_ = os.Remove(previous)
	}
	syncDirectory(filepath.Dir(exe))
	return nil
}

func (c *cliRunner) rollbackCLI(ctx context.Context, a *Agent, st cliUpdateState, exe string, yes bool) error {
	if err := c.updatableBinary(exe); err != nil {
		return err
	}
	if yes {
		lock, err := lockCLIExecutable(exe)
		if err != nil {
			return err
		}
		defer lock.Close()
	}
	if err := st.verifyPair(exe); err != nil {
		return err
	}
	out := cliObject{"ok": true, "code": "ROLLBACK_AVAILABLE", "applied": false, "current": clientVersion(), "version": st.BackupVersion}
	c.result = out
	if !yes {
		out["hint"] = "运行 yue update --rollback --yes 执行回退并关闭自动更新"
		fmt.Fprintf(c.human, "可回退到 %s。%s。\n", st.BackupVersion, out["hint"])
		return nil
	}
	// Copy to a same-directory executable: .bak is not launchable on Windows.
	tmp, err := os.CreateTemp(filepath.Dir(exe), ".yue-update-*.exe")
	if err != nil {
		return err
	}
	path := tmp.Name()
	defer os.Remove(path)
	sha, err := hashCLIFile(exe+".bak", tmp)
	if err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	if sha != st.BackupSHA {
		return updateFailure("ROLLBACK_MISMATCH", "备份内容发生变化")
	}
	if err = os.Chmod(path, 0755); err != nil {
		return err
	}
	if err = cliSelfTest(ctx, path, st.BackupVersion); err != nil {
		return updateFailure("ROLLBACK_SELFTEST_FAILED", "备份程序未通过版本检查")
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	// Disable automatic retries before exposing the previous version.
	st.AutoFor = ""
	if err = writeJSON(a.updateStateFile(), st); err != nil {
		return err
	}
	if err = swapCLI(exe, path); err != nil {
		return err
	}
	out["applied"], out["code"], out["auto_enabled"] = true, "ROLLED_BACK", false
	fmt.Fprintf(c.human, "已回退到 %s，自动更新已关闭。\n", st.BackupVersion)
	return writeJSON(a.updateStateFile(), cliUpdateState{LastCode: "ROLLED_BACK", LastCheckedAt: protocol.Now(), LastVersion: st.BackupVersion})
}
