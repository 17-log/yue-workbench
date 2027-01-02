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

// Resolve only fixed, built-in names. Keep the selected executable for all
// steps of a verification, including WeCom's version and login status.
type officeExecutable struct {
	name, path string
}

func lookupOfficeExecutable(name string) (officeExecutable, error) {
	switch name {
	case "npm", "dws", "lark-cli", "wecom-cli":
	default:
		return officeExecutable{}, errors.New("unsupported office command")
	}
	path, err := exec.LookPath(name)
	if err != nil || !filepath.IsAbs(path) {
		return officeExecutable{}, exec.ErrNotFound
	}
	return officeExecutable{name, path}, nil
}

func officeCommand(ctx context.Context, name string, args ...string) (*exec.Cmd, error) {
	exe, err := lookupOfficeExecutable(name)
	if err != nil {
		return nil, err
	}
	return exe.command(ctx, args...)
}

func (exe officeExecutable) command(ctx context.Context, args ...string) (*exec.Cmd, error) {
	path := exe.path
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
