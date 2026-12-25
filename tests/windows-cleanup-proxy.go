//go:build ignore

// A disposable native test runner that routes the NSIS callback to the
// fixture's state directory. Product installers use the employee's own state.
package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
)

func main() {
	exe, err := os.Executable()
	if err != nil || !slices.Equal(os.Args[1:], []string{"-confirm-clean-managed", "cleanup"}) {
		os.Exit(1)
	}
	dir := filepath.Dir(exe)
	state, err := os.ReadFile(filepath.Join(dir, "cleanup-fixture-state.txt"))
	if err != nil || len(bytes.TrimSpace(state)) == 0 {
		os.Exit(1)
	}
	cmd := exec.Command(filepath.Join(dir, "YUE-Workbench-fixture-agent.exe"), "-state-dir", string(state), "-confirm-clean-managed", "cleanup")
	out, err := cmd.CombinedOutput()
	if writeErr := os.WriteFile(filepath.Join(dir, "cleanup-fixture-result.txt"), out, 0600); writeErr != nil {
		fmt.Fprintln(os.Stderr, writeErr)
		os.Exit(1)
	}
	if err != nil {
		var child *exec.ExitError
		if errors.As(err, &child) {
			os.Exit(child.ExitCode())
		}
		os.Exit(1)
	}
}
