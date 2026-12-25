package agent

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/17-log/yue-workbench/protocol"
)

func TestSignedConfigRepairRestoresVerifiedFallback(t *testing.T) {
	a := Agent{Dir: t.TempDir(), State: State{Tenant: "test-enterprise"}}
	if err := os.MkdirAll(a.codexHome(), 0700); err != nil {
		t.Fatal(err)
	}
	profile := filepath.Join(a.codexHome(), "config.toml")
	previous := filepath.Join(a.codexHome(), "config.previous.toml")
	write := func(path string, value []byte) {
		t.Helper()
		if err := os.WriteFile(path, value, 0600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(path string) []byte {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	approved := func(model string) Policy {
		return Policy{RuntimePolicy: protocol.RuntimePolicy{Model: model, Gateway: "https://example.test/gateway/v1"},
			Configuration: &protocol.ManagedConfiguration{Model: model, Sandbox: "workspace-write"}}
	}
	ok := func() error { return nil }
	personal := []byte("model = 'personal'\n[features]\npersonally_configured = true\n")
	write(profile, personal)
	for _, model := range []string{"older", "previous", "current"} {
		if err := a.configure(approved(model), ok); err != nil {
			t.Fatal(err)
		}
	}
	latest := read(profile)
	oldBackup := read(previous)
	ownership, err := a.loadConfigOwnership(latest)
	if err != nil || len(ownership.Recovery) != 2 {
		t.Fatalf("expected two recovery snapshots: %+v %v", ownership.Recovery, err)
	}
	matches, err := filepath.Glob(filepath.Join(a.codexHome(), "config.recovery-*.toml"))
	if err != nil || len(matches) != 2 {
		t.Fatalf("verified history was not pruned: %v %v", matches, err)
	}
	modifiedSnapshot := []byte("external_snapshot_edit = true\n")
	write(a.configRecoveryFile(ownership.Recovery[0].ID), modifiedSnapshot)
	damaged := []byte("model = [\nprivate fixture")
	write(profile, damaged)
	if err = a.configure(approved("current"), ok); !errors.Is(err, errConfigInvalid) {
		t.Fatalf("ordinary release replaced a malformed configuration: %v", err)
	}
	p := approved("current")
	digest := protocol.SHA(damaged)
	p.ConfigPrecondition, p.ExpectedConfig = true, &digest
	edit, err := a.prepareConfiguration(p)
	if err != nil || edit.recovery == nil || edit.recovery.Digest != configDigest(oldBackup) || !bytes.Equal(edit.next, latest) {
		t.Fatalf("did not choose the verified older snapshot: %+v %v", edit.recovery, err)
	}
	damagedArchive := filepath.Join(a.codexHome(), damagedConfigName(damaged))
	other := []byte("model = [\nexternal edit after preview")
	err = a.applyConfiguration(p.Gateway, edit, func() error { write(profile, other); return nil })
	if err == nil || !bytes.Equal(read(profile), other) {
		t.Fatalf("repair overwrote a change made after preview: %v", err)
	}
	if _, err = os.Stat(damagedArchive); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the stale plan archived data: %v", err)
	}
	write(profile, damaged)
	if err = a.applyConfiguration(p.Gateway, edit, ok); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(read(profile), latest) || !bytes.Equal(read(damagedArchive), damaged) || !bytes.Equal(read(previous), oldBackup) ||
		!bytes.Equal(read(a.configRecoveryFile(ownership.Recovery[0].ID)), modifiedSnapshot) {
		t.Fatal("repair did not preserve the recovered configuration, archive, or local edits")
	}
	if _, _, err = a.cleanManagedConfig(); err != nil {
		t.Fatal(err)
	}
	restored, err := decodeConfig(read(profile))
	if err != nil || restored["model"] != "personal" {
		t.Fatalf("cleanup lost the recovered snapshot's original ownership: %s, %v", read(profile), err)
	}
}

func TestConfigRepairPreservesAnUnverifiedLegacyBackup(t *testing.T) {
	a := Agent{Dir: t.TempDir(), State: State{Tenant: "test-enterprise"}}
	if err := os.MkdirAll(a.codexHome(), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(a.codexHome(), "config.toml")
	old := []byte("model = [")
	backup := []byte("model = 'previous'\n")
	if err := os.WriteFile(path, old, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.codexHome(), "config.previous.toml"), backup, 0600); err != nil {
		t.Fatal(err)
	}
	digest := protocol.SHA(old)
	p := Policy{RuntimePolicy: protocol.RuntimePolicy{Model: "approved", Gateway: "https://example.test/gateway/v1"},
		Configuration:      &protocol.ManagedConfiguration{Model: "approved", Sandbox: "workspace-write"},
		ConfigPrecondition: true, ExpectedConfig: &digest}
	if _, err := a.prepareConfiguration(p); !errors.Is(err, errConfigRecoveryMissing) {
		t.Fatalf("unverified backup was offered for repair: %v", err)
	}
	a.State.ReleaseConfigSHA = protocol.SHA(backup)
	if edit, err := a.prepareConfiguration(p); err != nil || edit.recovery == nil || edit.recovery.Digest != a.State.ReleaseConfigSHA {
		t.Fatalf("legacy backup with an exact recorded release digest could not be recovered: %v", err)
	}
}

func TestRecoveryJournalUsesOnlyAnObservedCommit(t *testing.T) {
	a := Agent{Dir: t.TempDir(), State: State{Tenant: "test-enterprise"}}
	if err := os.MkdirAll(a.codexHome(), 0700); err != nil {
		t.Fatal(err)
	}
	before := []byte("model = 'previous'\n")
	after := []byte("model = 'new'\n")
	journal := configOwnership{Schema: 1, Recovery: []configRecovery{{Digest: configDigest(before)}},
		Pending: &configPending{After: configDigest(after), Recovery: []configRecovery{{Digest: configDigest(after)}}}}
	path := a.configOwnershipFile()
	if err := writeJSON(path, journal); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, observed := range [][]byte{before, after, []byte("malformed:")} {
		want := configDigest(before)
		if bytes.Equal(observed, after) {
			want = configDigest(after)
		}
		state, err := a.loadConfigOwnership(observed)
		if err != nil || len(state.Recovery) != 1 || state.Recovery[0].Digest != want {
			t.Fatalf("selected unproven recovery after journal interruption: %+v, %v", state, err)
		}
	}
	current, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(current, original) {
		t.Fatalf("reading the recovery journal changed the preview state: %v", err)
	}
}
