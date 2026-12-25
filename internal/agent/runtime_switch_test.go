package agent

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

const fixtureStage = runtimeStagePrefix + "fixture"
const fixtureBackup = runtimeBackupPrefix + "fixture"

func runtimeFixture(t *testing.T, dir string) protocol.RuntimePin {
	t.Helper()
	for name, contents := range map[string]string{
		"bin/" + binaryName():       "main binary",
		"codex-resources/voice.bin": "auxiliary binary",
		"codex-package.json":        "{}",
	} {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0700); err != nil {
			t.Fatal(err)
		}
	}
	pin, _ := protocol.RuntimeFor(runtime.GOOS, runtime.GOARCH)
	var err error
	pin.TreeSHA256, err = runtimeTreeDigest(context.Background(), dir, runtime.GOOS == "windows")
	if err != nil {
		t.Fatal(err)
	}
	return pin
}

func TestRuntimeTreeRejectsMissingEditedAndUnexpectedFiles(t *testing.T) {
	for _, change := range []string{"missing helper", "edited helper", "unexpected file", "symlink", "execute bit"} {
		t.Run(change, func(t *testing.T) {
			dir := t.TempDir()
			ctx := context.Background()
			pin := runtimeFixture(t, dir)
			if err := verifyRuntimeTree(ctx, dir, pin); err != nil {
				t.Fatalf("valid tree: %v", err)
			}
			helper := filepath.Join(dir, "codex-resources", "voice.bin")
			var err error
			switch change {
			case "missing helper":
				err = os.Remove(helper)
			case "edited helper":
				err = os.WriteFile(helper, []byte("different bytes!"), 0700)
			case "unexpected file":
				err = os.WriteFile(filepath.Join(dir, "extra"), nil, 0600)
			case "symlink":
				if err = os.Symlink(helper, filepath.Join(dir, "link")); err != nil {
					t.Skipf("unable to create a symlink: %v", err)
				}
			case "execute bit":
				if runtime.GOOS == "windows" {
					t.Skip("Windows does not use Unix execution bits")
				}
				err = os.Chmod(helper, 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err = verifyRuntimeTree(ctx, dir, pin); !errors.Is(err, errRuntimeIntegrity) {
				t.Fatalf("altered tree: %v", err)
			}
		})
	}
}

func TestRuntimeRecoveryWorker(t *testing.T) {
	phase := os.Getenv("YUE_TEST_RUNTIME_PHASE")
	if phase == "" {
		return
	}
	parent := os.Getenv("YUE_TEST_RUNTIME_PARENT")
	pin := runtimeFixture(t, filepath.Join(parent, fixtureStage))
	plan := runtimeSwitch{Version: protocol.Codex, ArchiveSHA: pin.SHA256, Stage: fixtureStage}
	if phase != "first-install" {
		active := filepath.Join(parent, protocol.Codex)
		runtimeFixture(t, active)
		plan.Backup = fixtureBackup
		if phase == "damaged-backup" {
			if err := os.Remove(filepath.Join(active, "codex-package.json")); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := writeJSON(filepath.Join(parent, runtimeJournal), plan); err != nil {
		t.Fatal(err)
	}
	if phase == "old-moved" || phase == "new-active" || phase == "damaged-backup" {
		if err := os.Rename(filepath.Join(parent, protocol.Codex), filepath.Join(parent, fixtureBackup)); err != nil {
			t.Fatal(err)
		}
		syncDirectory(parent)
	}
	if phase == "new-active" {
		if err := os.Rename(filepath.Join(parent, fixtureStage), filepath.Join(parent, protocol.Codex)); err != nil {
			t.Fatal(err)
		}
		syncDirectory(parent)
	}
	fmt.Println("ready")
	_, _ = io.Copy(io.Discard, os.Stdin)
}

func TestRuntimeRecoveryAfterProcessExit(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, trial := range []struct {
		phase          string
		active, backup bool
	}{
		{"first-install", false, false},
		{"prepared", true, false},
		{"old-moved", true, false},
		{"new-active", true, true},
		{"damaged-backup", false, true},
	} {
		t.Run(trial.phase, func(t *testing.T) {
			parent := t.TempDir()
			pin := runtimeFixture(t, t.TempDir())
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			child := exec.CommandContext(ctx, exe, "-test.run=^TestRuntimeRecoveryWorker$")
			child.Env = append(os.Environ(), "YUE_TEST_RUNTIME_PHASE="+trial.phase, "YUE_TEST_RUNTIME_PARENT="+parent)
			stdin, err := child.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			defer stdin.Close()
			stdout, err := child.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			child.Stderr = child.Stdout
			if err = child.Start(); err != nil {
				t.Fatal(err)
			}
			line, readErr := bufio.NewReader(stdout).ReadString('\n')
			killErr := child.Process.Kill()
			exitErr := child.Wait()
			if readErr != nil || line != "ready\n" || killErr != nil || exitErr == nil {
				t.Fatalf("could not stop at %s: %q %v %v %v", trial.phase, line, readErr, killErr, exitErr)
			}
			if err = recoverRuntimeSwitch(context.Background(), parent, pin); err != nil {
				t.Fatal(err)
			}
			for _, item := range []struct {
				name   string
				exists bool
			}{
				{protocol.Codex, trial.active}, {fixtureBackup, trial.backup}, {fixtureStage, false}, {runtimeJournal, false},
			} {
				_, statErr := os.Lstat(filepath.Join(parent, item.name))
				if (item.exists && statErr != nil) || (!item.exists && !errors.Is(statErr, os.ErrNotExist)) {
					t.Errorf("%s exists = %t: %v", item.name, item.exists, statErr)
				}
			}
			if trial.active {
				if err = verifyRuntimeTree(context.Background(), filepath.Join(parent, protocol.Codex), pin); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestOfficialRuntimeTrees(t *testing.T) {
	source := os.Getenv("YUE_REAL_RUNTIME_DIR")
	if source == "" {
		t.Skip("set YUE_REAL_RUNTIME_DIR to run against the five pinned npm archives")
	}
	for _, platform := range [][2]string{{"windows", "amd64"}, {"macos", "arm64"}, {"macos", "amd64"}, {"linux", "amd64"}, {"linux", "arm64"}} {
		pin, _ := protocol.RuntimeFor(platform[0], platform[1])
		t.Run(pin.Platform, func(t *testing.T) {
			f, err := os.Open(filepath.Join(source, pin.Platform+".tgz"))
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			h256, h512 := sha256.New(), sha512.New()
			n, err := io.Copy(io.MultiWriter(h256, h512), f)
			if err != nil || n != pin.Size || fmt.Sprintf("%x", h256.Sum(nil)) != pin.SHA256 ||
				base64.StdEncoding.EncodeToString(h512.Sum(nil)) != pin.Integrity {
				t.Fatalf("archive mismatch: %d bytes, %v", n, err)
			}
			if _, err = f.Seek(0, io.SeekStart); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			if err = unpackRuntime(f, dir, pin.Target); err != nil {
				t.Fatal(err)
			}
			if err = verifyRuntimeTree(context.Background(), dir, pin); err != nil {
				t.Fatal(err)
			}
		})
	}
}
