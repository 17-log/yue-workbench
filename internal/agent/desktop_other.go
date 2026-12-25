//go:build !windows && !darwin

package agent

import (
	"context"
	"errors"
)

func desktopInstallation(context.Context) (string, string) {
	return "unknown", ""
}

func desktopWorkspaceSupport(context.Context) string { return "unavailable" }

func openDesktopWorkspace(context.Context, string) error {
	return errors.New("DESKTOP_WORKSPACE_UNAVAILABLE: 桌面接入适用于 Windows 和 macOS")
}
