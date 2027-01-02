package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/blang/semver/v4"
)

var cliExecutablePath = defaultExecutablePath
var cliSelfTest = runUpdateSelfTest
var cliUpdateRename = replace

func defaultExecutablePath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(exe)
}

func runUpdateSelfTest(ctx context.Context, path, version string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "version", "--json")
	hideUpdateWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return err
	}
	var result struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(out, &result) != nil || result.Version != version {
		return errors.New("下载程序的版本与发布清单不符")
	}
	return nil
}

type cliRelease struct {
	protocol.CLIReleaseAsset
	Code         string `json:"code,omitempty"`
	OK           bool   `json:"ok"`
	Configured   bool   `json:"configured"`
	Available    bool   `json:"available"`
	Version      string `json:"version"`
	PublishedAt  string `json:"published_at"`
	Notes        string `json:"notes"`
	DownloadPath string `json:"download_path"`
}

type cliUpdateSummary struct {
	Configured bool   `json:"configured"`
	Current    string `json:"current"`
	Latest     string `json:"latest"`
	Available  bool   `json:"available"`
	Code       string `json:"code"`
}

func (a *Agent) checkCLIUpdate(ctx context.Context) (cliUpdateSummary, cliRelease, error) {
	var rel cliRelease
	s := cliUpdateSummary{Current: clientVersion(), Code: "UPDATE_CHECK_FAILED"}
	if err := a.directPlatformQuery(ctx, "cli-release", &rel); err != nil {
		return s, rel, err
	}
	if !rel.OK {
		return s, rel, errors.New("工作台未返回有效的发布信息")
	}
	s.Configured, s.Latest = rel.Configured, rel.Version
	switch {
	case !rel.Configured:
		s.Code = "UPDATE_NOT_CONFIGURED"
	case rel.Code == "UPDATE_PAUSED" || rel.Code == "UPDATE_DEFERRED":
		s.Code = rel.Code
	case !rel.Available:
		s.Code = "UPDATE_UNSUPPORTED_PLATFORM"
	default:
		current, err := semver.ParseTolerant(s.Current)
		if err != nil {
			return s, rel, err
		}
		latest, err := semver.ParseTolerant(rel.Version)
		if err != nil {
			return s, rel, err
		}
		s.Code = "UP_TO_DATE"
		if latest.GT(current) {
			s.Code, s.Available = "UPDATE_AVAILABLE", true
		}
	}
	return s, rel, nil
}

func (a *Agent) checkCLIUpdateSummary(ctx context.Context) cliUpdateSummary {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	s, _, _ := a.checkCLIUpdate(ctx)
	return s
}

func updateFailure(code, message string) error {
	return cliCodeError{ExitCode: 1, Code: code, Message: message, Hint: "请检查工作台发布文件，或从企业工作台下载安装包。"}
}

func (c *cliRunner) update(ctx context.Context, a *Agent, f commandFlags) (runErr error) {
	exe, err := cliExecutablePath()
	if err != nil {
		return err
	}
	st, err := a.readUpdateState()
	if err != nil && !f.check {
		return err
	}
	switch {
	case f.updateStatus:
		c.reportUpdateState(a, st, exe, "UPDATE_STATUS")
		return nil
	case f.rollback:
		return c.rollbackCLI(ctx, a, st, exe, f.yes)
	case f.autoMode == "on" || f.autoMode == "off":
		return c.setAuto(a, st, exe, f.autoMode == "on")
	case f.autoMode == "run":
		if !st.autoDue(a, exe) {
			c.reportUpdateState(a, st, exe, "AUTO_UPDATE_SKIPPED")
			return nil
		}
		st.LastAuto = time.Now().Unix()
		f.yes = true
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
	}
	var targets []string
	if f.all {
		targets, err = a.updateSkillTargets(f.targets)
		if err != nil {
			return err
		}
	}
	initial, _ := os.Stat(exe)
	if !f.check && a.lock != nil {
		defer func() {
			st.LastCheckedAt = protocol.Now()
			if runErr != nil {
				st.LastCode = "UPDATE_FAILED"
				var local cliCodeError
				if errors.As(runErr, &local) {
					st.LastCode = local.Code
				}
			}
			if saveErr := writeJSON(a.updateStateFile(), st); saveErr != nil {
				runErr = errors.Join(runErr, fmt.Errorf("无法保存本机更新回执：%w", saveErr))
			}
		}()
	}
	s, rel, err := a.checkCLIUpdate(ctx)
	st.LastCode, st.LastVersion = s.Code, s.Latest
	if err != nil {
		if authFailure(err) || errors.As(err, new(directAPIError)) {
			return err
		}
		return updateFailure(s.Code, err.Error())
	}
	root := a.updateRoot()
	signature := "unpinned"
	if root != "" {
		signature = "required"
	}
	result := cliObject{"ok": true, "code": s.Code, "current": s.Current, "latest": s.Latest,
		"signature": signature, "configured": s.Configured, "available": s.Available}
	if rel.PublishedAt != "" {
		result["published_at"] = rel.PublishedAt
	}
	if rel.Notes != "" {
		result["notes"] = rel.Notes
	}
	if f.all {
		result["targets"] = targets
	}
	c.result = result
	message := map[string]string{
		"UP_TO_DATE": "已是最新版本", "UPDATE_AVAILABLE": "可升级到 " + s.Latest,
		"UPDATE_NOT_CONFIGURED": "工作台尚未发布命令行更新", "UPDATE_UNSUPPORTED_PLATFORM": "暂无适用于本机的安装包",
		"UPDATE_PAUSED": "管理员已暂停更新", "UPDATE_DEFERRED": "暂未轮到当前账号更新",
	}
	fmt.Fprintf(c.human, "当前版本 %s，%s。\n", s.Current, message[s.Code])
	if f.check {
		return nil
	}
	result["applied"] = false
	if f.all && !f.yes {
		result["hint"] = "运行 yue update --all --yes 更新程序并同步团队技能"
		fmt.Fprintln(c.human, result["hint"])
		return nil
	}
	if s.Available {
		if !f.yes && (c.machine() || !a.Prompt("确认安装新版本")) {
			return nil
		}
		if a.lock == nil {
			return ErrAgentBusy
		}
		if err := c.updatableBinary(exe); err != nil {
			return err
		}
		lock, err := lockCLIExecutable(exe)
		if err != nil {
			return err
		}
		defer lock.Close()
		info, err := os.Stat(exe)
		if err != nil || initial == nil || !os.SameFile(initial, info) {
			return ErrAgentBusy
		}
		oldDigest, err := hashCLIFile(exe, io.Discard)
		if err != nil {
			return err
		}
		if err := a.installCLIRelease(ctx, exe, rel, root); err != nil {
			return err
		}
		st.LastCode = "UPDATED"
		st.BinaryID, st.InstalledVersion, st.InstalledSHA = protocol.SHA([]byte(exe)), s.Latest, strings.ToLower(rel.SHA256)
		st.BackupVersion, st.BackupSHA = s.Current, oldDigest
		result["code"], result["version"], result["applied"] = "UPDATED", rel.Version, true
		result["path"], result["backup_path"] = exe, exe+".bak"
		const hint = "运行 yue sync 刷新 AI 客户端授权"
		result["hint"] = hint
		fmt.Fprintln(c.human, hint)
	}
	if f.all {
		return c.updateSkills(ctx, a, targets, result)
	}
	return nil
}

const cliDownloadEndpoint = "/api/v1/client/cli-release/download"

func (a *Agent) downloadCLIRelease(ctx context.Context, path string) (*http.Response, error) {
	u, err := url.ParseRequestURI(path)
	if err != nil || u.IsAbs() || u.Host != "" || u.EscapedPath() != cliDownloadEndpoint || strings.Contains(path, "#") {
		return nil, updateFailure("UPDATE_CHECK_FAILED", "无效的命令行下载路径")
	}
	s, err := a.LoadDirectSession()
	if err != nil {
		return nil, errDirectNotLoggedIn
	}
	key, err := a.directSessionKey(s)
	if err != nil {
		return nil, err
	}
	portal, err := allowedURLWithHTTP(s.PortalURL, false, s.AllowHTTP)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, portal+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("X-YUE-Client-Version", clientVersion())
	req.Header.Set("Accept", "application/octet-stream")
	resp, err := a.httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return nil, parseDirectHTTPError(resp.StatusCode, raw)
	}
	return resp, nil
}

func (a *Agent) installCLIRelease(ctx context.Context, exe string, rel cliRelease, root string) error {
	const mismatch = "CLI_UPDATE_CHECKSUM_MISMATCH"
	osName, arch := cliPlatform()
	if rel.OS != osName || rel.Arch != arch {
		return updateFailure("UPDATE_CHECK_FAILED", "发布文件与本机平台不符")
	}
	digest, err := hex.DecodeString(rel.SHA256)
	if rel.Size <= 0 || rel.Size > 128<<20 || err != nil || len(digest) != sha256.Size {
		return updateFailure(mismatch, "发布文件大小或摘要无效")
	}
	resp, err := a.downloadCLIRelease(ctx, rel.DownloadPath)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	pattern := ".yue-update-*.tmp"
	if runtime.GOOS == "windows" {
		pattern = ".yue-update-*.exe"
	}
	tmp, err := os.CreateTemp(filepath.Dir(exe), pattern)
	if err != nil {
		return err
	}
	path := tmp.Name()
	defer os.Remove(path)
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, hash), io.LimitReader(resp.Body, rel.Size+1))
	actual := hex.EncodeToString(hash.Sum(nil))
	if n != rel.Size || !strings.EqualFold(actual, rel.SHA256) {
		err = updateFailure(mismatch, "下载文件大小或摘要与发布清单不符")
	}
	if err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	if root != "" {
		if strings.TrimSpace(rel.SignatureB64) == "" {
			return updateFailure("CLI_UPDATE_SIGNATURE_REQUIRED", "发布文件缺少根签名")
		}
		pub, err := protocol.DecodePublicKey(root)
		if err != nil || protocol.VerifyCLIReleaseSignature(pub, rel.OS, rel.Arch, rel.Version, actual, rel.SignatureB64) != nil {
			return updateFailure("CLI_UPDATE_SIGNATURE_INVALID", "发布文件未通过根签名校验")
		}
	}
	if err := os.Chmod(path, 0o755); err != nil {
		return err
	}
	if err := cliSelfTest(ctx, path, rel.Version); err != nil {
		return updateFailure("CLI_UPDATE_SELFTEST_FAILED", "新版本自检失败："+err.Error())
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return swapCLI(exe, path)
}
