package agent

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

const desktopPackageFamily = "OpenAI.Codex_2p2nqsd0c76g0"

func copyConfigPermissions(original, staged string) error {
	descriptor, err := windows.GetNamedSecurityInfo(original, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	list, _, err := descriptor.DACL()
	if err != nil {
		return err
	}
	flags, _, err := descriptor.Control()
	if err != nil {
		return err
	}
	info := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION)
	if flags&windows.SE_DACL_PROTECTED != 0 {
		info |= windows.PROTECTED_DACL_SECURITY_INFORMATION
	}
	return windows.SetNamedSecurityInfo(staged, windows.SE_FILE_OBJECT, info, nil, nil, list, nil)
}

func desktopPowerShell(ctx context.Context, script string) (*exec.Cmd, error) {
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return nil, err
	}
	powershell := filepath.Join(system, "WindowsPowerShell", "v1.0", "powershell.exe")
	cmd := exec.CommandContext(ctx, powershell, "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return cmd, nil
}

func desktopInstallation(ctx context.Context) (string, string) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd, err := desktopPowerShell(ctx, "$ErrorActionPreference = 'Stop'; Get-AppxPackage -Name OpenAI.Codex | Where-Object PackageFamilyName -eq '"+desktopPackageFamily+"' | Select-Object -First 1 -ExpandProperty Version")
	if err != nil {
		return "unknown", ""
	}
	raw, err := cmd.Output()
	if err != nil {
		return "unknown", ""
	}
	version := strings.TrimSpace(string(raw))
	if version == "" {
		return "not_found", ""
	}
	if !regexp.MustCompile(`^[0-9]{1,5}(\.[0-9]{1,5}){3}$`).MatchString(version) {
		return "unknown", ""
	}
	return "observed", version
}

func windowsDesktopWorkspace(ctx context.Context, uri string, launch bool) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// The WinRT Launcher targets the verified Store package instead of the
	// user's default handler for the codex URI scheme.
	const script = `
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
Add-Type -AssemblyName System.Runtime.WindowsRuntime
$launcher = [Windows.System.Launcher, Windows.System, ContentType=WindowsRuntime]
$query = [Windows.System.LaunchQuerySupportType, Windows.System, ContentType=WindowsRuntime]
$status = [Windows.System.LaunchQuerySupportStatus, Windows.System, ContentType=WindowsRuntime]
$asTask = [System.WindowsRuntimeSystemExtensions].GetMethods() | Where-Object {
  $_.Name -eq 'AsTask' -and $_.IsGenericMethodDefinition -and $_.GetParameters().Count -eq 1 -and
    $_.GetParameters()[0].ParameterType.Name -eq ('IAsyncOperation' + [char]96 + '1')
} | Select-Object -First 1
$family = '` + desktopPackageFamily + `'
$uri = [Uri]$env:YUE_CODEX_WORKSPACE_URI
$pending = $launcher::QueryUriSupportAsync($uri, $query::Uri, $family)
$support = $asTask.MakeGenericMethod($status).Invoke($null, @($pending)).GetAwaiter().GetResult()
if ($support -ne $status::Available) { 'unavailable'; exit }
if ($env:YUE_CODEX_WORKSPACE_OPEN -ne '1') { 'available'; exit }
$options = [Windows.System.LauncherOptions, Windows.System, ContentType=WindowsRuntime]::new()
$options.TargetApplicationPackageFamilyName = $family
$pending = $launcher::LaunchUriAsync($uri, $options)
if ($asTask.MakeGenericMethod([bool]).Invoke($null, @($pending)).GetAwaiter().GetResult()) { 'opened' }
`
	cmd, err := desktopPowerShell(ctx, script)
	if err != nil {
		return "", err
	}
	mode := "0"
	if launch {
		mode = "1"
	}
	cmd.Env = append(cmd.Environ(), "YUE_CODEX_WORKSPACE_URI="+uri, "YUE_CODEX_WORKSPACE_OPEN="+mode)
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), err
}

func desktopWorkspaceSupport(ctx context.Context) string {
	status, err := windowsDesktopWorkspace(ctx, "codex://threads/new", false)
	if err != nil || (status != "available" && status != "unavailable") {
		return "unknown"
	}
	return status
}

func openDesktopWorkspace(ctx context.Context, dir string) error {
	status, err := windowsDesktopWorkspace(ctx, desktopWorkspaceURL(dir), true)
	if status == "unavailable" {
		return errors.New("DESKTOP_WORKSPACE_UNAVAILABLE: 请联系 IT 检查官方 Codex 桌面安装，或手动打开样例目录")
	}
	if err != nil || status != "opened" {
		return errors.New("DESKTOP_WORKSPACE_OPEN_FAILED: 请在员工交互会话中打开样例目录")
	}
	return nil
}
