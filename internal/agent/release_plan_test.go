package agent

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/17-log/yue-workbench/protocol"
)

func TestDeploymentPlanKeepsTheConfigurationSnapshot(t *testing.T) {
	a := Agent{Dir: t.TempDir()}
	dir := a.codexHome()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "config.toml")
	initial := []byte("# operator header\nmodel = 'old-model'\nprivate_note = 'employee-only'\n")
	if err := os.WriteFile(file, initial, 0600); err != nil {
		t.Fatal(err)
	}
	p := Policy{RuntimePolicy: protocol.RuntimePolicy{Model: "approved-model", Gateway: "https://gateway.example.test/gateway/v1"},
		Configuration: &protocol.ManagedConfiguration{Model: "approved-model", Sandbox: "workspace-write"}}
	edit, err := a.prepareConfiguration(p)
	if err != nil {
		t.Fatal(err)
	}
	plan := preparedRelease{policy: p, config: &edit, skills: true,
		manifest: protocol.ReleaseManifest{Model: p.Model, Price: "approved-price", Spec: protocol.ReleaseSpec{Version: "2.0.0"},
			Skills: []protocol.ReleaseSkill{{Name: "会议纪要助手", Version: "1.2.0", Bytes: 8 << 10}}},
		runtime: protocol.Artifact{ID: "runtime", Size: 128 << 20}}
	var output bytes.Buffer
	if err = plan.describe(&output); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"2.0.0", "approved-model", "approved-price", "会议纪要助手", "128.0 MiB", "更新 model", "workspace-write"} {
		if !strings.Contains(output.String(), expected) {
			t.Fatalf("plan lacks %q: %s", expected, output.String())
		}
	}
	if strings.Contains(output.String(), "employee-only") {
		t.Fatalf("plan contains a local private field: %s", output.String())
	}
	if recorded, err := os.ReadFile(file); err != nil || !bytes.Equal(recorded, initial) {
		t.Fatalf("preparing the plan modified configuration: %s %v", recorded, err)
	}

	edited := append(bytes.Clone(initial), []byte("external_edit = true\n")...)
	if err = os.WriteFile(file, edited, 0600); err != nil {
		t.Fatal(err)
	}
	ok := func() error { return nil }
	err = a.applyConfiguration(p.Gateway, edit, ok)
	if err == nil || !strings.HasPrefix(err.Error(), "CFG_CONFLICT:") {
		t.Fatalf("unreviewed edit was not blocked: %v", err)
	}
	if recorded, err := os.ReadFile(file); err != nil || !bytes.Equal(recorded, edited) {
		t.Fatalf("concurrent operation was overwritten: %s %v", recorded, err)
	}
	if _, err := os.Stat(a.configOwnershipFile()); !os.IsNotExist(err) {
		t.Fatalf("a conflict wrote ownership metadata: %v", err)
	}

	edit, err = a.prepareConfiguration(p)
	if err != nil || a.applyConfiguration(p.Gateway, edit, ok) != nil {
		t.Fatal("refreshed plan could not be applied", err)
	}
	canonical, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	withComment := append(bytes.Clone(canonical), []byte("\n# employee comment\n")...)
	if err = os.WriteFile(file, withComment, 0600); err != nil {
		t.Fatal(err)
	}
	if err = a.configure(p, ok); err != nil {
		t.Fatal(err)
	}
	if recorded, err := os.ReadFile(file); err != nil || !bytes.Equal(recorded, withComment) {
		t.Fatalf("matching managed fields caused a rewrite: %s %v", recorded, err)
	}
}
