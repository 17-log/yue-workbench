package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/17-log/yue-workbench/protocol"
)

func TestPrecheckRejectsUnapprovedWindowsEnvironment(t *testing.T) {
	for _, tc := range []struct {
		account, build, native, result, code string
	}{
		{"user", "26100.4349", "amd64", "candidate", ""},
		{"user", "19045.5608", "amd64", "candidate", ""},
		{"user", "18362.1", "amd64", "candidate", ""},
		{"user", "17763.6054", "amd64", "unsupported", "OS_BUILD_UNSUPPORTED"},
		{"user", "26100", "amd64", "unknown", "OS_BUILD_UNKNOWN"},
		{"system", "26100.4349", "amd64", "unsupported", "OS_USER_UNSUPPORTED"},
		{"service", "26100.4349", "amd64", "unsupported", "OS_USER_UNSUPPORTED"},
		{"unknown", "26100.4349", "amd64", "unknown", "OS_USER_UNKNOWN"},
		{"user", "26100.4349", "arm64", "unsupported", "OS_ARCH_UNSUPPORTED"},
	} {
		t.Run(tc.account+"/"+tc.build+"/"+tc.native, func(t *testing.T) {
			report := Report{OS: "windows", Build: tc.build, Account: tc.account, Arch: "amd64"}
			report.checkEnvironment()
			if report.Result == "candidate" {
				report.checkArchitecture(tc.native)
			}
			if report.Result != tc.result || report.Code != tc.code {
				t.Fatalf("unexpected precheck: %+v", report)
			}
		})
	}
}

func TestProbeReportsWithoutWritingToStateDirectory(t *testing.T) {
	if report := localEnvironment(); report.Result != "candidate" {
		t.Skipf("requires a preflight-compatible user environment: %s", report.Code)
	}
	dir := filepath.Join(t.TempDir(), "员工 文档", "new profile")
	ctx := context.Background()
	report := Probe(ctx, dir)
	if report.Result != "candidate" || report.RuntimeState != "missing" || report.StateLocation != "custom" {
		t.Fatalf("fresh profile precheck: %+v", report)
	}
	if _, err := os.Lstat(filepath.Dir(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("probe created a directory: %v", err)
	}
	if strings.Contains(report.Summary(), dir) {
		t.Fatal("precheck displays the full local path")
	}
	parent := filepath.Join(dir, "runtime")
	if err := os.MkdirAll(parent, 0700); err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(parent, runtimeJournal)
	const sentinel = "test deferred recovery"
	if err := os.WriteFile(journal, []byte(sentinel), 0600); err != nil {
		t.Fatal(err)
	}
	report = Probe(ctx, dir)
	if report.Result != "blocked" || report.Code != "RUNTIME_RECOVERY_REQUIRED" || report.Client != "" {
		t.Fatalf("recovery precheck: %+v", report)
	}
	if found, err := os.ReadFile(journal); err != nil || string(found) != sentinel {
		t.Fatalf("probe changed the recovery journal: %q, %v", found, err)
	}
}

func TestPrecheckSupportsLinuxARM64(t *testing.T) {
	pin, ok := protocol.RuntimeFor("linux", "arm64")
	if !ok || pin.Platform != "linux-arm64" || pin.Target != "aarch64-unknown-linux-musl" || pin.Size <= 0 || pin.TreeSHA256 == "" {
		t.Fatalf("missing or incomplete linux/arm64 runtime pin: ok=%v pin=%+v", ok, pin)
	}
	report := Report{OS: "linux", Build: "6.8.0", Account: "user", Arch: "arm64"}
	report.checkEnvironment()
	if report.Result == "candidate" {
		report.checkArchitecture("arm64")
	}
	if report.Result != "candidate" || report.Code != "" {
		t.Fatalf("expected linux/arm64 precheck candidate, got %+v", report)
	}
	mismatch := Report{OS: "linux", Build: "6.8.0", Account: "user", Arch: "arm64"}
	mismatch.checkEnvironment()
	mismatch.checkArchitecture("amd64")
	if mismatch.Result != "unsupported" || mismatch.Code != "OS_ARCH_UNSUPPORTED" {
		t.Fatalf("expected native arch mismatch rejection, got %+v", mismatch)
	}
}
