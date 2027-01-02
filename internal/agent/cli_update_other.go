//go:build !windows

package agent

import "os/exec"

func hideUpdateWindow(*exec.Cmd) {}
