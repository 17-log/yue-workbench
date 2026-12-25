package agent

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/google/uuid"
)

func TestSkillSwapRecoveryWorker(t *testing.T) {
	dir := os.Getenv("YUE_TEST_SKILL_STATE")
	if dir == "" {
		return
	}
	a, err := Open(dir, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	var plan skillSwitch
	if err = readJSON(filepath.Join(dir, "fixture.json"), &plan); err != nil {
		t.Fatal(err)
	}
	if err = writeJSON(a.skillJournal(), plan); err != nil {
		t.Fatal(err)
	}
	root, err := a.openSkillWorkspace(false)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	dest := filepath.Join(".agents", "skills", plan.Slug)
	switch os.Getenv("YUE_TEST_SKILL_BOUNDARY") {
	case "old_moved", "new_activated", "removed":
		if err = root.Rename(dest, filepath.Base(plan.Backup)); err != nil {
			t.Fatal(err)
		}
		a.syncSkillDirs()
	}
	if os.Getenv("YUE_TEST_SKILL_BOUNDARY") == "new_activated" {
		if err = root.Rename(filepath.Base(plan.Stage), dest); err != nil {
			t.Fatal(err)
		}
		a.syncSkillDirs()
	}
	fmt.Println("ready")
	_, _ = io.Copy(io.Discard, os.Stdin)
}

func TestSkillSwapRecovery(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"first_install", "journal_only", "same_bytes", "old_moved", "new_activated", "removed"} {
		t.Run(phase, func(t *testing.T) {
			a, plan := skillRecoveryFixture(t)
			if phase == "first_install" {
				if err := os.RemoveAll(a.installedDir(plan.Slug)); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(a.skillFile(plan.Slug)); err != nil {
					t.Fatal(err)
				}
				plan.Old = nil
			}
			if phase == "same_bytes" {
				plan.Next.Manifest = plan.Old.Manifest
				doc, err := os.ReadFile(filepath.Join(a.installedDir(plan.Slug), "SKILL.md"))
				if err != nil {
					t.Fatal(err)
				}
				if err = os.WriteFile(filepath.Join(plan.Stage, "SKILL.md"), doc, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if phase == "removed" {
				plan.Next, plan.Stage = nil, ""
				plan.Backup = filepath.Join(a.workspace(), skillDisabledPrefix+uuid.NewString())
			}
			userFile := filepath.Join(a.workspace(), "employee-notes.txt")
			if err = os.WriteFile(userFile, []byte("employee data"), 0600); err != nil {
				t.Fatal(err)
			}
			if err = writeJSON(filepath.Join(a.Dir, "fixture.json"), plan); err != nil {
				t.Fatal(err)
			}
			ctx, stop := context.WithTimeout(context.Background(), 15*time.Second)
			defer stop()
			child := exec.CommandContext(ctx, exe, "-test.run=^TestSkillSwapRecoveryWorker$")
			child.Env = append(os.Environ(), "YUE_TEST_SKILL_STATE="+a.Dir, "YUE_TEST_SKILL_BOUNDARY="+phase)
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
				t.Fatalf("could not stop at %s: %q %v %v %v", phase, line, readErr, killErr, exitErr)
			}
			reopened, err := Open(a.Dir, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			want := plan.Old
			switch phase {
			case "new_activated":
				want = plan.Next
			case "removed":
				want = nil
			}
			got, err := reopened.foundRecord(plan.Slug)
			if err != nil {
				t.Fatal(err)
			}
			if want == nil {
				if got != nil {
					t.Fatalf("unexpected inventory record: %s", got.ID)
				}
				if _, err = os.Lstat(reopened.installedDir(plan.Slug)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unexpected active path: %v", err)
				}
			} else {
				if got == nil || got.ID != want.ID {
					t.Fatalf("wrong recovered record: %+v", got)
				}
				if err = checkDir(reopened.installedDir(plan.Slug), want); err != nil {
					t.Fatal(err)
				}
			}
			if _, err = os.Stat(reopened.skillJournal()); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("journal should be cleared: %v", err)
			}
			if phase == "removed" || phase == "new_activated" {
				if err = checkDir(plan.Backup, plan.Old); err != nil {
					t.Fatalf("backup was lost: %v", err)
				}
			}
			b, err := os.ReadFile(userFile)
			if err != nil || string(b) != "employee data" {
				t.Fatalf("workspace data was lost: %q %v", b, err)
			}
		})
	}
}

func TestSkillRecoveryPreservesUnmanagedPaths(t *testing.T) {
	for _, change := range []string{"outside_stage", "local_edit", "extra_stage_directory", "missing_removal_backup"} {
		t.Run(change, func(t *testing.T) {
			a, plan := skillRecoveryFixture(t)
			sentinel := filepath.Join(t.TempDir(), "employee.txt")
			wantErr := errSkillRecovery
			switch change {
			case "outside_stage":
				plan.Stage = filepath.Dir(sentinel)
			case "local_edit":
				sentinel = filepath.Join(a.installedDir(plan.Slug), "SKILL.md")
			case "extra_stage_directory":
				sentinel = filepath.Join(plan.Stage, "employee-directory")
				if err := os.Mkdir(sentinel, 0700); err != nil {
					t.Fatal(err)
				}
				wantErr = nil
			case "missing_removal_backup":
				plan.Next, plan.Stage = nil, ""
				plan.Backup = filepath.Join(a.workspace(), skillDisabledPrefix+uuid.NewString())
				if err := os.RemoveAll(a.installedDir(plan.Slug)); err != nil {
					t.Fatal(err)
				}
			}
			if change != "extra_stage_directory" {
				if err := os.WriteFile(sentinel, []byte("employee data"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := writeJSON(a.skillJournal(), plan); err != nil {
				t.Fatal(err)
			}
			if err := a.recoverSkill(); !errors.Is(err, wantErr) {
				t.Fatalf("wrong recovery result: %v", err)
			}
			if change == "extra_stage_directory" {
				if _, err := os.Stat(sentinel); err != nil {
					t.Fatal(err)
				}
			} else if b, err := os.ReadFile(sentinel); err != nil || string(b) != "employee data" {
				t.Fatalf("unmanaged data was lost: %q %v", b, err)
			}
			rec, err := a.foundRecord(plan.Slug)
			if err != nil || rec == nil || rec.ID != plan.Old.ID {
				t.Fatalf("changed old inventory record: %+v %v", rec, err)
			}
		})
	}
}

func skillRecoveryFixture(t *testing.T) (*Agent, skillSwitch) {
	t.Helper()
	const slug = "yue-recovery"
	a := &Agent{Dir: t.TempDir(), State: State{Tenant: uuid.NewString()}}
	dest := a.installedDir(slug)
	for _, path := range []string{dest, filepath.Dir(a.skillFile(slug))} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	stage, err := os.MkdirTemp(a.workspace(), skillStagePrefix)
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	old := stageTestSkill(t, a.State.Tenant, id, slug, "1.0.0", dest)
	next := stageTestSkill(t, a.State.Tenant, id, slug, "2.0.0", stage)
	if err = writeJSON(a.skillFile(slug), old); err != nil {
		t.Fatal(err)
	}
	if err = a.save(); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(a.workspace(), skillBackupPrefix+uuid.NewString()+"-"+next.ID)
	return a, skillSwitch{Old: old, Next: next, Slug: slug, Stage: stage, Backup: backup}
}

func stageTestSkill(t *testing.T, tenant, id, slug, version, dir string) *installRecord {
	t.Helper()
	raw, zip, err := skillpack.Build(tenant, id, slug, "恢复用技能", "技术验证", version,
		"---\nname: "+slug+"\ndescription: recovery fixture\n---\n\n# "+version+"\n")
	if err != nil {
		t.Fatal(err)
	}
	m, err := skillpack.Inspect(raw, zip)
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err = skillpack.Extract(m, zip, root); err != nil {
		t.Fatal(err)
	}
	return &installRecord{uuid.NewString(), m}
}
func TestAtomicChangePreservesExternallyModifiedData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("initial"), 0600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := atomRead(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte("new user setting"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = atomic(path, snapshot, []byte("managed update")); err == nil {
		t.Fatal("stale operation was accepted")
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != "new user setting" {
		t.Fatal("external settings were lost")
	}
}
