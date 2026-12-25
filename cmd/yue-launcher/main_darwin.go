package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// This CGO_ENABLED=0 cross-build has no native Xcode/AppKit cgo event
// loop to register AEInstallEventHandler(kInternetEventClass, kAEGetURL, ...).
// LaunchServices sends URLs via Apple Events. One-click installs
// use the Web/Desktop loopback bridge (127.0.0.1:18789), or employees can
// invoke yue open-uri <yue://...> explicitly. Forward explicit URI args as-is.
func main() {
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	agent := filepath.Join(filepath.Dir(exe), "YUE-Workbench")
	args := normalizeLauncherArgs(os.Args[1:])
	if len(args) == 1 && args[0] == "--check" {
		check := exec.Command(agent, "-version")
		check.Stdout, check.Stderr = os.Stdout, os.Stderr
		if err := check.Run(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	// Launch the embedded loopback Web GUI wizard directly (no Terminal.app popup).
	cmd := exec.Command(agent, args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "YUE_LAUNCH_GUI:", err)
		fallback := `on run argv
  display dialog "本机图形助手未能启动，请手动打开「终端」运行下方命令，或联系企业 IT 并提供 YUE_LAUNCH_GUI。" with title "YUE Workbench 启动失败" default answer (quoted form of (item 1 of argv)) buttons {"关闭"} default button "关闭"
  return
end run`
		_ = exec.Command("/usr/bin/osascript", "-e", fallback, agent).Run()
		os.Exit(1)
	}
}

func normalizeLauncherArgs(args []string) []string {
	var out []string
	for _, arg := range args {
		if !strings.HasPrefix(arg, "-psn_") {
			out = append(out, arg)
		}
	}
	if len(out) == 0 {
		return []string{"gui"}
	}
	return out
}
