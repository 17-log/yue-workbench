package agent

import (
	"errors"
	"runtime"

	"golang.org/x/sys/unix"
)

func nativeArchitecture() (string, error) {
	if runtime.GOARCH == "arm64" {
		return "arm64", nil
	}
	translated, err := unix.SysctlUint32("sysctl.proc_translated")
	if err != nil && !errors.Is(err, unix.ENOENT) {
		return "", err
	}
	if translated == 1 {
		return "arm64", nil
	}
	return runtime.GOARCH, nil
}
