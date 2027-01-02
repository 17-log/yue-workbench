package agent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Only call from fixed, built-in operations. All paths must come from PATH,
// never a manifest, server command string, or the caller's working directory.
func officeCommand(ctx context.Context, name string, args ...string) (*exec.Cmd, error) {
	switch name {
	case "npm", "dws", "lark-cli", "wecom-cli":
	default:
		return nil, errors.New("unsupported office command")
	}
	path, err := exec.LookPath(name)
	if err != nil || !filepath.IsAbs(path) {
		return nil, exec.ErrNotFound
	}
	cmd := exec.CommandContext(ctx, path, args...)
	if runtime.GOOS == "windows" && strings.EqualFold(filepath.Ext(path), ".cmd") {
		// npm uses .cmd shims. Use an explicitly selected Windows shell with
		// autorun and delayed expansion disabled. Do not interpolate user data.
		root := os.Getenv("SystemRoot")
		if !filepath.IsAbs(root) || strings.ContainsAny(path, "\"%&|^<>!\r\n") {
			return nil, exec.ErrNotFound
		}
		for _, arg := range args {
			if strings.ContainsAny(arg, " \t\"%&|^<>!()\r\n") {
				return nil, exec.ErrNotFound
			}
		}
		cmd = exec.CommandContext(ctx, filepath.Join(root, "System32", "cmd.exe"), append([]string{"/d", "/v:off", "/c", path}, args...)...)
	}
	// Avoid discovering configuration or programs in an arbitrary workspace.
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return nil, exec.ErrNotFound
	}
	cmd.Dir = home
	cmd.WaitDelay = 500 * time.Millisecond
	return cmd, nil
}
