package agent

import (
	"fmt"
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	cfgDir, err := os.MkdirTemp("", "yue-agent-test-cfg-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	old := defaultConfigDir
	defaultConfigDir = func() (string, error) { return cfgDir, nil }
	code := m.Run()
	defaultConfigDir = old
	_ = os.RemoveAll(cfgDir)
	os.Exit(code)
}
