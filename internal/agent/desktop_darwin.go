package agent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

func desktopInstallation(ctx context.Context) (string, string) {
	status, version, _ := findDesktopApplication(ctx)
	return status, version
}

func findDesktopApplication(ctx context.Context) (string, string, string) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	dirs := []string{"/Applications"}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, "Applications"))
	}
	status := "not_found"
	for _, dir := range dirs {
		for _, name := range []string{"Codex.app", "ChatGPT.app"} {
			app := filepath.Join(dir, name)
			plist := filepath.Join(app, "Contents", "Info.plist")
			if _, err := os.Stat(plist); errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				status = "unknown"
				continue
			}
			id, err := exec.CommandContext(ctx, "/usr/libexec/PlistBuddy", "-c", "Print :CFBundleIdentifier", plist).Output()
			if err != nil {
				status = "unknown"
				continue
			}
			if strings.TrimSpace(string(id)) != "com.openai.codex" {
				continue
			}
			// Keep the bundle requirement aligned with the pinned Codex CLI.
			const requirement = `identifier "com.openai.codex" and anchor apple generic and certificate leaf[subject.OU] = "2DC432GLL2"`
			if err = exec.CommandContext(ctx, "/usr/bin/codesign", "--verify", "--deep", "--strict", "-R="+requirement, app).Run(); err != nil {
				status = "unknown"
				continue
			}
			raw, err := exec.CommandContext(ctx, "/usr/libexec/PlistBuddy", "-c", "Print :CFBundleShortVersionString", plist).Output()
			version := strings.TrimSpace(string(raw))
			if err != nil || !regexp.MustCompile(`^[0-9]{1,8}(\.[0-9]{1,8}){1,3}$`).MatchString(version) {
				version = ""
			}
			return "observed", version, app
		}
	}
	return status, "", ""
}

func desktopWorkspaceSupport(context.Context) string { return "available" }

func openDesktopWorkspace(ctx context.Context, dir string) error {
	_, _, app := findDesktopApplication(ctx)
	if app == "" {
		return errors.New("DESKTOP_WORKSPACE_UNAVAILABLE: 请联系 IT 检查官方 Codex 桌面安装，或手动打开样例目录")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, "/usr/bin/open", "-a", app, desktopWorkspaceURL(dir)).Run(); err != nil {
		return errors.New("DESKTOP_WORKSPACE_OPEN_FAILED: 请在员工交互会话中打开样例目录")
	}
	return nil
}
