package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/17-log/yue-workbench/protocol"
)

type Report struct {
	Agent, OS, Build, Arch, NativeArch string
	Account, StateLocation             string
	Client, RuntimeState               string
	Result, Code, Reason               string
	AvailableBytes                     uint64
	DeploymentID                       string `json:",omitempty"`
}

func (p Report) Summary() string {
	account := map[string]string{"user": "用户账户", "system": "系统账户", "service": "服务账户", "unknown": "未知"}
	location := map[string]string{"current_user": "当前用户目录", "custom": "指定的独立目录", "unavailable": "当前环境不可用"}
	return fmt.Sprintf("%s %s · 程序 %s · 系统架构 %s\n账户 %s · 状态目录 %s\n部署器 %s · Codex %s\n预检 %s · %s\n空闲磁盘 %.1f GiB\n",
		p.OS, p.Build, p.Arch, p.NativeArch, account[p.Account], location[p.StateLocation],
		p.Agent, p.Client, p.Result, p.Reason, float64(p.AvailableBytes)/(1<<30))
}

func (p *Report) issue(result, code, reason string) {
	p.Result, p.Code, p.Reason = result, code, reason
}

func localEnvironment() Report {
	osName, build := platform()
	p := Report{Agent: protocol.Version, OS: osName, Build: build, Arch: runtime.GOARCH,
		NativeArch: "unknown", Account: accountKind(), StateLocation: "unavailable", RuntimeState: "unchecked"}
	p.checkEnvironment()
	arch, err := nativeArchitecture()
	if err == nil {
		p.NativeArch = arch
		if p.Result == "candidate" {
			p.checkArchitecture(arch)
		}
	} else if p.Result == "candidate" {
		p.issue("unknown", "OS_ARCH_UNKNOWN", "无法读取系统原生架构")
	}
	return p
}

func (p *Report) checkEnvironment() {
	switch p.Account {
	case "system", "service":
		p.issue("unsupported", "OS_USER_UNSUPPORTED", "请在员工登录账户中运行部署器")
		return
	case "user":
	default:
		p.issue("unknown", "OS_USER_UNKNOWN", "无法确认当前运行账户")
		return
	}
	if p.Build == "" || p.Build == "unknown" {
		p.issue("unknown", "OS_BUILD_UNKNOWN", "无法读取系统构建号")
		return
	}
	if p.OS == "windows" {
		build, revision, hasRevision := strings.Cut(p.Build, ".")
		number, err := strconv.Atoi(build)
		_, revisionErr := strconv.ParseUint(revision, 10, 32)
		if err != nil || !hasRevision || revisionErr != nil {
			p.issue("unknown", "OS_BUILD_UNKNOWN", "无法读取 Windows 构建号")
			return
		}
		if number < 18362 {
			p.issue("unsupported", "OS_BUILD_UNSUPPORTED", "需要 Windows 10 1903+ 或 Windows 11 x64")
			return
		}
	}
	p.issue("candidate", "", "当前组合仍需环境认证")
}

func (p *Report) checkArchitecture(arch string) {
	p.NativeArch = arch
	_, available := protocol.RuntimeFor(p.OS, p.Arch)
	if !available || p.Arch != p.NativeArch {
		p.issue("unsupported", "OS_ARCH_UNSUPPORTED", "请选择与系统原生架构一致的批准安装包")
	}
}

// Probe inspects the target location without creating a profile or recovering
// an interrupted switch. Mutating commands use Open under the process lock.
func Probe(ctx context.Context, dir string) Report {
	p := localEnvironment()
	if p.Result != "candidate" {
		return p
	}
	absolute, scope, err := stateDirectory(dir)
	if err != nil {
		p.issue("unknown", "STATE_DIRECTORY_UNKNOWN", "无法定位工作台状态目录")
		return p
	}
	a := Agent{Dir: absolute, stateLocation: scope}
	return a.inspectLocal(ctx, p)
}

func (a *Agent) Precheck(ctx context.Context) Report {
	return a.inspectLocal(ctx, localEnvironment())
}

func (a *Agent) inspectLocal(ctx context.Context, p Report) Report {
	if p.Result != "candidate" {
		return p
	}
	p.StateLocation = a.stateLocation
	dir := a.Dir
	for {
		info, err := os.Stat(dir)
		if err == nil && info.IsDir() {
			break
		}
		parent := filepath.Dir(dir)
		if !errors.Is(err, os.ErrNotExist) || parent == dir {
			p.issue("blocked", "STATE_DIRECTORY_INACCESSIBLE", "无法访问状态目录，请检查目录及账户权限")
			return p
		}
		dir = parent
	}
	if err := writableDirectory(dir); err != nil {
		p.issue("blocked", "STATE_DIRECTORY_READ_ONLY", "当前账户无法写入状态目录，请检查权限")
		return p
	}
	var err error
	p.AvailableBytes, err = availableSpace(dir)
	if err != nil {
		p.issue("unknown", "DISK_SPACE_UNKNOWN", "无法读取可用磁盘空间")
		return p
	}
	if _, err = os.Lstat(filepath.Join(a.runtimeParent(), runtimeJournal)); err == nil {
		p.RuntimeState = "recovery_pending"
		p.issue("blocked", "RUNTIME_RECOVERY_REQUIRED", "运行包切换待恢复，请在员工会话重新启动部署器")
		return p
	}
	switch err = a.checkRuntime(ctx); {
	case err == nil:
		p.Client, p.RuntimeState = protocol.Codex, "verified"
	case errors.Is(err, os.ErrNotExist):
		p.RuntimeState = "missing"
	case errors.Is(err, os.ErrPermission):
		p.RuntimeState = "inaccessible"
		p.issue("blocked", "RUNTIME_ACCESS_DENIED", "当前账户无法读取运行包，请检查安装目录权限")
		return p
	default:
		p.RuntimeState = "invalid"
		p.Reason = "本机运行包校验未通过，请申请安装或修复批准版本"
	}
	if p.Client == "" && p.AvailableBytes < 2<<30 {
		p.issue("blocked", "DISK_SPACE_LOW", "请为候选运行包下载与解压预留至少 2 GiB 空间")
	}
	return p
}
