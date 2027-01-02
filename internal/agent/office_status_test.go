package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func mockOfficeResponse(t *testing.T, name string, args []string, logged bool) ([]byte, error) {
	t.Helper()
	switch name + " " + strings.Join(args, " ") {
	case "dws auth status --readonly --format json":
		if logged {
			return []byte(`{"success":true,"authenticated":true,"token_valid":true,"user_id":"private-user","corp_name":"private-company"}`), nil
		}
		return []byte(`{"success":true,"authenticated":false}`), nil
	case "lark-cli auth status --json":
		if logged {
			return []byte(`{"identity":"user","identities":{"user":{"status":"ready","available":true,"openId":"private-user"}}}`), nil
		}
		return []byte(`{"identity":"bot","identities":{"user":{"status":"missing","available":false}}}`), nil
	case "wecom-cli --version":
		return []byte("1.3.6"), nil
	case "wecom-cli auth show --status":
		if logged {
			return []byte("authorized\n"), nil
		}
		return []byte("unauthorized\n"), nil
	}
	t.Errorf("unexpected external command %s %q", name, args)
	return nil, errors.New("unknown")
}

func TestOfficeStatusConservative(t *testing.T) {
	for _, tc := range []struct{ preset, body, want string }{
		{"dingtalk_cli", `{"success":true,"authenticated":false,"reason":"local_state_requires_repair"}`, "unknown"},
		{"dingtalk_cli", `{"success":true,"authenticated":true,"refresh_token_valid":true}`, "needs_refresh"},
		{"dingtalk_cli", `{"success":false,"authenticated":true,"token_valid":true}`, "unknown"},
		{"dingtalk_cli", `{"success":true,"authenticated":true,"token_valid":true,"reason":"incomplete"}`, "unknown"},
		{"dingtalk_cli", `{"success":true,"authenticated":false}`, "signed_out"},
		{"dingtalk_cli", `{"success":true,"authenticated":true}`, "unknown"},
		{"dingtalk_cli", `{"theme":"dark"}`, "unknown"},
		{"feishu_cli", `{"identity":"bot","identities":{"bot":{"available":true},"user":{"status":"missing"}}}`, "signed_out"},
		{"feishu_cli", `{"identity":"user","verified":false,"identities":{"user":{"status":"ready","available":true}}}`, "unknown"},
		{"feishu_cli", `{"identity":"user","identities":{"user":{"status":"needs_refresh","available":true}}}`, "needs_refresh"},
		{"feishu_cli", `{"identity":"none","identities":{"user":{"status":"not_configured"}}}`, "needs_setup"},
		{"wecom_cli", "unauthorized", "signed_out"},
		{"wecom_cli", "not authorized", "unknown"},
		{"wecom_cli", "authorized\nprivate-user", "unknown"},
		{"wecom_cli", "authorized\n", "authorized"},
	} {
		got := checkOfficeStatus(t.Context(), tc.preset, func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if _, ok := ctx.Deadline(); !ok {
				t.Error("unbounded probe")
			}
			if args[0] == "--version" {
				return []byte("wecom-cli v1.2.1"), nil
			}
			return []byte(tc.body), nil
		})
		if got.AuthState != tc.want || got.AuthReady != (tc.want == "authorized") || got.CheckedAt == "" || got.Permissions != "not_checked" {
			t.Errorf("%s %q: %+v", tc.preset, tc.body, got)
		}
	}
	got := checkOfficeStatus(t.Context(), "wecom_cli", func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if args[0] != "--version" {
			t.Fatal("ran unsupported status command")
		}
		return []byte("1.2.0"), nil
	})
	if got.AuthState != "unsupported_version" {
		t.Fatal(got)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
	defer cancel()
	got = checkOfficeStatus(ctx, "dingtalk_cli", func(ctx context.Context, _ string, args ...string) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	if got.AuthState != "timeout" || got.AuthReady {
		t.Fatal(got)
	}
	var out limitedOfficeOutput
	if _, err := out.Write(make([]byte, maxOfficeStatus+1)); !errors.Is(err, io.ErrShortBuffer) || out.Len() != 0 {
		t.Fatal("status was not bounded")
	}
}

func writeOfficeFixture(t *testing.T, bin, command string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		command += ".cmd"
	}
	path := filepath.Join(bin, command)
	writeTestFile(t, path, []byte("placeholder"))
	if err := os.Chmod(path, 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestOfficeStatusOptInOnly(t *testing.T) {
	f := newCLIFixture(t)
	bin := filepath.Join(f.home, ".local", "bin")
	t.Setenv("PATH", bin)
	for _, cmd := range []string{"dws", "lark-cli", "wecom-cli", "yue-test-extra"} {
		writeOfficeFixture(t, bin, cmd)
	}
	calls := 0
	f.a.office.read = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		calls++
		return mockOfficeResponse(t, name, args, true)
	}
	for _, verify := range []bool{false, true} {
		runner := cliRunner{human: io.Discard, compact: true}
		if err := runner.command(t.Context(), f.a, "connectors", nil, commandFlags{verify: verify}); err != nil {
			t.Fatal(err)
		}
		report := runner.result.(DirectConnectorReport)
		if len(report.CLITools) != 4 || calls != map[bool]int{false: 0, true: 4}[verify] {
			t.Fatal(report, calls)
		}
		raw, _ := json.Marshal(report)
		if strings.Contains(string(raw), "private-") {
			t.Fatal("leaked identity")
		}
		for _, c := range report.CLITools {
			custom := c.Command == "yue-test-extra"
			if c.AuthReady != (verify && !custom) || c.EnabledByOrg != (custom || c.Command == "dws") || c.Permissions != "not_checked" {
				t.Fatal(c)
			}
		}
	}
}

func TestOfficeVerificationRequiresMatchingCommandAndPath(t *testing.T) {
	f := newCLIFixture(t)
	f.fallback = true // Use cached connector data as returned by the portal.
	session, err := f.a.LoadDirectSession()
	if err != nil {
		t.Fatal(err)
	}
	f.a.office.read = func(context.Context, string, ...string) ([]byte, error) {
		t.Error("queried a different tool than the displayed command")
		return nil, nil
	}
	for _, tc := range []struct {
		name, command, detected string
		official                bool
	}{
		{"alias and official installed", "lark", "lark", true},
		{"only alias installed", "lark-cli", "lark", false},
		{"alias falls back to official", "lark", "lark-cli", true},
		{"portal command", "custom", "custom", true},
		{"official outside PATH", "lark-cli", "lark-cli", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			t.Setenv("PATH", bin)
			if tc.official && tc.detected != "lark-cli" {
				writeOfficeFixture(t, bin, "lark-cli")
			}
			var detected string
			if tc.detected == "lark-cli" && !tc.official {
				// Discovery also checks ~/.local/bin, even outside PATH.
				detected = filepath.Join(f.home, ".local", "bin", tc.detected)
				writeTestFile(t, detected, []byte("placeholder"))
			} else {
				detected = writeOfficeFixture(t, bin, tc.detected)
			}
			session.CLITools = []DirectMCPConnector{{Preset: "feishu_cli", Command: tc.command}}
			if err := f.a.SaveDirectSession(session); err != nil {
				t.Fatal(err)
			}
			runner := cliRunner{human: io.Discard}
			if err := runner.command(t.Context(), f.a, "connectors", nil, commandFlags{verify: true}); err != nil {
				t.Fatal(err)
			}
			row := runner.result.(DirectConnectorReport).CLITools[0]
			if !row.EnabledByOrg || !row.Installed || row.Command != tc.command || !strings.EqualFold(row.BinaryPath, detected) || row.Status != "unknown" ||
				row.AuthReady || row.Verification != "not_checked" || row.AuthState != "command_mismatch" ||
				row.CheckedAt != "" || !strings.Contains(row.Detail, "lark-cli") || !strings.Contains(row.Detail, "PATH") {
				t.Fatalf("expected actionable unverified status: %+v", row)
			}
		})
	}
	// A different PATH entry with the same filename must not replace the
	// displayed binary between discovery and verification.
	t.Setenv("PATH", t.TempDir())
	writeOfficeFixture(t, os.Getenv("PATH"), "lark-cli")
	stale := writeOfficeFixture(t, t.TempDir(), "lark-cli")
	if got := checkDetectedOfficeStatus(t.Context(), "feishu_cli", "lark-cli", stale, f.a.office.read); got.AuthState != "command_mismatch" {
		t.Fatal(got)
	}
}

func TestOfficeProbeExecutable(t *testing.T) {
	// Tiny executable fixtures exercise real command invocation and isolation.
	home := filepath.Join(t.TempDir(), "office test")
	if err := os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PATH", home)
	bin := filepath.Join(home, "dws")
	body := "#!/bin/sh\nif [ \"$*\" != 'auth status --readonly --format json' ]; then exit 4; fi\necho invalid >&2\necho '{\"success\":true,\"authenticated\":true,\"token_valid\":true}'\n"
	if runtime.GOOS == "windows" {
		bin += ".cmd"
		body = "@echo off\r\nif not \"%*\"==\"auth status --readonly --format json\" exit /b 4\r\necho invalid 1>&2\r\necho {\"success\":true,\"authenticated\":true,\"token_valid\":true}\r\n"
	}
	if err := os.WriteFile(bin, []byte(body), 0700); err != nil {
		t.Fatal(err)
	}
	if got := checkOfficeStatus(t.Context(), "dingtalk_cli", nil); !got.AuthReady {
		t.Fatal(got)
	}
	detected := findLocalCommand(home, "dws")
	if got := checkDetectedOfficeStatus(t.Context(), "dingtalk_cli", "dws", detected, nil); !got.AuthReady {
		t.Fatal(got)
	}
	if _, err := officeCommand(t.Context(), "untrusted"); err == nil {
		t.Fatal("unexpected command allowed")
	}
}
