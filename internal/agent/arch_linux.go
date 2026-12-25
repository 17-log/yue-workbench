package agent

import "runtime"

func nativeArchitecture() (string, error) { return runtime.GOARCH, nil }
