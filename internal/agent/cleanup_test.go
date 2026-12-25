package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
	"github.com/pelletier/go-toml/v2"
)

func TestCleanupRestoresOnlyProvenConfiguration(t *testing.T) {
	t.Setenv("YUE_CODEX_SKILLS_DIR", "")
	a := Agent{HomeDir: t.TempDir(), Dir: t.TempDir(), State: State{Tenant: uuid.NewString()}}
	profile := a.codexHome()
	if err := os.MkdirAll(profile, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(profile, "config.toml")
	original := `model = 'personal'
model_provider = 'private_model'
check_for_update_on_startup = true
model_reasoning_effort = 'low'
[model_providers.private_model]
name = 'Personal provider'
base_url = 'https://example.invalid'
[mcp_servers.personal]
enabled = false
`
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	p := Policy{RuntimePolicy: protocol.RuntimePolicy{Model: "enterprise", Gateway: "https://gateway.example.invalid/v1", Demo: true},
		Configuration: &protocol.ManagedConfiguration{Sandbox: "workspace-write"}}
	ok := func() error { return nil }
	if err := a.configure(p, ok); err != nil {
		t.Fatal(err)
	}
	// Reapplying the same configuration keeps the baseline for later cleanup.
	if err := a.configure(p, ok); err != nil {
		t.Fatal(err)
	}
	current, err := atomRead(path)
	if err != nil {
		t.Fatal(err)
	}
	current = append(current, []byte("\n[mcp_servers.local_edit]\nenabled = false\n")...)
	if err = os.WriteFile(path, current, 0600); err != nil {
		t.Fatal(err)
	}
	repaired := p
	repaired.Model = "another-enterprise-version"
	if err = a.configure(repaired, ok); err != nil {
		t.Fatal(err)
	}
	current, err = atomRead(path)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := decodeConfig(current)
	if err != nil {
		t.Fatal(err)
	}
	doc["web_search"] = "cached"
	writeTestTOML(t, path, doc)
	result, err := a.CleanManaged(context.Background())
	if err != nil || result.Config < 10 || result.Retained != 1 {
		t.Fatalf("cleanup: %+v %v", result, err)
	}
	restored, err := atomRead(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeConfig(restored)
	if err != nil {
		t.Fatal(err)
	}
	want, err := decodeConfig([]byte(original + "\n[mcp_servers.local_edit]\nenabled = false\n"))
	if err != nil {
		t.Fatal(err)
	}
	want["web_search"] = "cached"
	if testConfigTOML(t, got) != testConfigTOML(t, want) {
		t.Fatalf("unexpected configuration after cleanup\n%s", restored)
	}
}

func TestCleanupPreservesLegacyAndCompletesCommittedConfigReceipt(t *testing.T) {
	a := Agent{Dir: t.TempDir(), State: State{Tenant: uuid.NewString()}}
	if err := os.MkdirAll(a.codexHome(), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(a.codexHome(), "config.toml")
	raw := []byte("model = 'enterprise'\nmodel_provider = 'yue_enterprise'\n")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if changed, retained, err := a.cleanManagedConfig(); changed != 0 || retained != 1 || err != nil {
		t.Fatalf("legacy cleanup %d %d %v", changed, retained, err)
	}
	before, err := atomRead(path)
	if err != nil || string(before) != string(raw) {
		t.Fatal("legacy configuration was changed")
	}
	pending := configOwnership{Schema: 1, Pending: &configPending{After: protocol.SHA(raw), Next: configClaims{
		Fields: map[string]configClaim{"model": {Original: "value = 'personal'\n", Applied: "value = 'enterprise'\n"}},
	}}}
	if err = writeJSON(a.configOwnershipFile(), pending); err != nil {
		t.Fatal(err)
	}
	if changed, retained, err := a.cleanManagedConfig(); changed != 1 || retained != 0 || err != nil {
		t.Fatalf("pending receipt cleanup %d %d %v", changed, retained, err)
	}
	after, err := atomRead(path)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeConfig(after)
	if err != nil || got["model"] != "personal" || got["model_provider"] != "yue_enterprise" {
		t.Fatalf("unexpected recovered configuration %s %v", after, err)
	}
}

func TestCleanupSkillsAndRuntimeLeaveEmployeeData(t *testing.T) {
	a, plan := skillRecoveryFixture(t)
	tree := a.installedDir(plan.Slug)
	personal := a.installedDir("personal-skill")
	edited := a.installedDir("edited-skill")
	if err := os.Mkdir(personal, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(edited, 0700); err != nil {
		t.Fatal(err)
	}
	rec := stageTestSkill(t, a.State.Tenant, uuid.NewString(), "edited-skill", "1.0.0", edited)
	if err := writeJSON(a.skillFile("edited-skill"), rec); err != nil {
		t.Fatal(err)
	}
	legacyBackup := filepath.Join(a.workspace(), skillDisabledPrefix+uuid.NewString())
	if err := os.Mkdir(legacyBackup, 0700); err != nil {
		t.Fatal(err)
	}
	sentinels := []string{
		filepath.Join(personal, "SKILL.md"),
		filepath.Join(edited, "SKILL.md"),
		filepath.Join(legacyBackup, "SKILL.md"),
		filepath.Join(a.workspace(), "document.docx"),
		filepath.Join(a.codexHome(), "history.jsonl"),
	}
	for _, path := range sentinels {
		if err := os.WriteFile(path, []byte("employee data"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var result CleanupResult
	err := a.cleanManagedSkills(context.Background(), &result)
	if err != nil || result.Skills != 1 || result.SkillBackups != 1 || result.Retained != 3 {
		t.Fatalf("skill cleanup: %+v %v", result, err)
	}
	if _, err = os.Lstat(tree); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("managed skill still active: %v", err)
	}
	for _, path := range sentinels {
		if b, err := os.ReadFile(path); err != nil || string(b) != "employee data" {
			t.Fatalf("employee file changed: %s %v", path, err)
		}
	}
	runtimeRoot := filepath.Join(t.TempDir(), "runtime")
	trustedName, editedName := "verified", "edited"
	trusted := filepath.Join(runtimeRoot, trustedName)
	pin := runtimeFixture(t, trusted)
	changed := filepath.Join(runtimeRoot, editedName)
	runtimeFixture(t, changed)
	sentinel := filepath.Join(changed, "private.txt")
	if err = os.WriteFile(sentinel, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(runtimeRoot)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err = removeVerifiedRuntime(context.Background(), root, editedName, pin); !errors.Is(err, errRuntimeIntegrity) {
		t.Fatalf("edited runtime was accepted: %v", err)
	}
	if err = removeVerifiedRuntime(context.Background(), root, trustedName, pin); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Lstat(trusted); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("verified runtime still present: %v", err)
	}
	if b, err := os.ReadFile(sentinel); err != nil || string(b) != "private" {
		t.Fatalf("edited runtime file was changed: %v", err)
	}
}

func testConfigTOML(t *testing.T, doc map[string]any) string {
	t.Helper()
	out, err := toml.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func writeTestTOML(t *testing.T, path string, doc map[string]any) {
	t.Helper()
	if err := os.WriteFile(path, []byte(testConfigTOML(t, doc)), 0600); err != nil {
		t.Fatal(err)
	}
}
