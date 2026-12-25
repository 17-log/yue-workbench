package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestDesktopWorkspaceURL(t *testing.T) {
	for _, path := range []string{`C:\验收 路径\桌面 #1 &回执`, `/Users/员工/试点 & 样例#1`} {
		link, err := url.Parse(desktopWorkspaceURL(path))
		if err != nil || link.Scheme != "codex" || link.Host != "threads" || link.Path != "/new" ||
			link.Fragment != "" || len(link.Query()) != 1 || link.Query().Get("path") != path {
			t.Fatalf("workspace %q did not round-trip: %v, %v", path, link, err)
		}
	}
}

func desktopConfigFixture(t *testing.T) (*Agent, string, func(string)) {
	t.Setenv("YUE_CODEX_SKILLS_DIR", "")
	t.Helper()
	base := t.TempDir()
	a := &Agent{HomeDir: t.TempDir(), Dir: filepath.Join(base, "agent"), Output: io.Discard, Prompt: func(string) bool { return true }}
	a.State = State{
		Device: uuid.NewString(), Tenant: uuid.NewString(), Member: uuid.NewString(),
		DeviceExpiry: time.Now().Add(time.Hour), ModelExpiry: time.Now().Add(time.Hour),
		ApprovedGateway: "https://enterprise.example/gateway/v1",
	}
	if err := os.MkdirAll(a.codexHome(), 0700); err != nil {
		t.Fatal(err)
	}
	if err := a.save(); err != nil {
		t.Fatal(err)
	}
	setModel := func(model string) {
		t.Helper()
		raw := fmt.Sprintf("model = '%s'\nmodel_provider = 'yue_enterprise'\n[model_providers.yue_enterprise]\nbase_url = '%s'\nenv_key = '%s'\n",
			model, a.State.ApprovedGateway, modelEnv)
		if err := os.WriteFile(filepath.Join(a.codexHome(), "config.toml"), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	setModel("enterprise-A")
	return a, filepath.Join(base, "桌面 配置", "config.toml"), setModel
}

func TestDesktopConfigMergeUpdateAndRestore(t *testing.T) {
	ctx := context.Background()
	a, target, setModel := desktopConfigFixture(t)
	if err := os.Mkdir(filepath.Dir(target), 0700); err != nil {
		t.Fatal(err)
	}
	original := []byte("# 员工已有设置\r\n[model_providers.personal]\r\nname = 'Personal'\r\nbase_url = 'https://personal.example/v1'\r\n\r\n[mcp_servers.local]\r\ncommand = 'local-tool'")
	if err := os.WriteFile(target, original, 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.ConfigureDesktop(ctx, target); err != nil {
		t.Fatal(err)
	}
	configured, err := os.ReadFile(target)
	if err != nil || !bytes.Contains(configured, original) {
		t.Fatalf("applied configuration did not retain original bytes: %v", err)
	}
	plan, err := planDesktop(a.Dir, target)
	if err != nil || plan.check() != nil {
		t.Fatalf("applied configuration check: %v", err)
	}
	a.Prompt = func(string) bool { t.Fatal("idempotent apply prompted"); return false }
	if err = a.ConfigureDesktop(ctx, target); err != nil {
		t.Fatal(err)
	}
	updatedPersonal := bytes.ReplaceAll(original, []byte("local-tool"), []byte("my-local-tool"))
	updatedOutside := []byte("\n[mcp_servers.extra]\ncommand = 'extra-tool'\n")
	withEdit := append(bytes.Replace(configured, original, updatedPersonal, 1), updatedOutside...)
	if err = os.WriteFile(target, withEdit, 0600); err != nil {
		t.Fatal(err)
	}
	setModel("enterprise-B")
	a.Prompt = func(string) bool { return true }
	if err = a.ConfigureDesktop(ctx, target); err != nil {
		t.Fatal(err)
	}
	plan, err = planDesktop(a.Dir, target)
	if err != nil || plan.check() != nil {
		t.Fatalf("updated configuration check: %v", err)
	}
	changed, err := a.RestoreDesktop(ctx, target, false)
	if !changed || err != nil {
		t.Fatalf("restore = %v, %v", changed, err)
	}
	restored, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(restored, append(updatedPersonal, updatedOutside...)) {
		t.Fatalf("restore did not keep personal edits: %v", err)
	}
}

func TestDesktopConfigRejectsConcurrentAndOwnedEdits(t *testing.T) {
	ctx := context.Background()
	a, target, _ := desktopConfigFixture(t)
	a.Prompt = func(string) bool { return false }
	if err := a.ConfigureDesktop(ctx, target); !errors.Is(err, errDesktopCanceled) {
		t.Fatalf("decline = %v", err)
	}
	if _, err := os.Stat(filepath.Dir(target)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("decline changed target directory: %v", err)
	}
	if err := os.Mkdir(filepath.Dir(target), 0700); err != nil {
		t.Fatal(err)
	}
	external := []byte("check_for_update_on_startup = false\n")
	a.Prompt = func(string) bool {
		if err := os.WriteFile(target, external, 0600); err != nil {
			t.Fatal(err)
		}
		return true
	}
	if err := a.ConfigureDesktop(ctx, target); err == nil {
		t.Fatal("configuration changed at the confirmation prompt")
	}
	retained, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(retained, external) {
		t.Fatalf("concurrent edit was not retained: %v", err)
	}
	a.Prompt = func(string) bool { return true }
	if err = a.ConfigureDesktop(ctx, target); err != nil {
		t.Fatal(err)
	}
	applied, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	broken := bytes.ReplaceAll(applied, []byte("enterprise-A"), []byte("employee-model"))
	if err = os.WriteFile(target, broken, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = a.RestoreDesktop(ctx, target, true); !errors.Is(err, errDesktopConflict) {
		t.Fatalf("restore over a changed owned field: %v", err)
	}
	if retained, err = os.ReadFile(target); err != nil || !bytes.Equal(retained, broken) {
		t.Fatalf("restore overwrote a changed owned field: %v", err)
	}
}

func TestDesktopConfigRecoversInterruptedCommitAndCleanup(t *testing.T) {
	ctx := context.Background()
	a, target, _ := desktopConfigFixture(t)
	if err := os.Mkdir(filepath.Dir(target), 0700); err != nil {
		t.Fatal(err)
	}
	plan, err := planDesktop(a.Dir, target)
	if err != nil {
		t.Fatal(err)
	}
	update, err := plan.prepare()
	if err != nil {
		t.Fatal(err)
	}
	interrupted := desktopConfigJournal{Schema: 1, Target: target, Pending: &desktopConfigChange{
		Before: configDigest(update.old), After: configDigest(update.next), Patch: update.patch,
	}}
	if err = writeJSON(desktopJournalPath(a.Dir), interrupted); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(target, update.next, 0600); err != nil {
		t.Fatal(err)
	}
	a.Prompt = func(string) bool { t.Fatal("recovery prompted to reapply"); return false }
	if err = a.ConfigureDesktop(ctx, target); err != nil {
		t.Fatal(err)
	}
	journal, err := readDesktopJournal(a.Dir)
	if err != nil || journal.Pending != nil || journal.Active == nil {
		t.Fatalf("recovered journal: %#v, %v", journal, err)
	}
	// A fixture without a live binding exercises managed cleanup without a keyring.
	a.State = State{}
	result, err := a.CleanManaged(ctx)
	if err != nil || result.Config != 1 || result.Retained != 0 {
		t.Fatalf("managed cleanup result: %+v, %v", result, err)
	}
	raw, err := os.ReadFile(target)
	if err != nil || len(raw) != 0 {
		t.Fatalf("cleanup left managed configuration: %v", err)
	}
}
