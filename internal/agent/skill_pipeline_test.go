package agent

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/17-log/yue-workbench/protocol"
)

func TestCodexSingleRootEnvOverrideAndExternalBackups(t *testing.T) {
	ctx := context.Background()
	const apiKey = "yue_sk_pipeline_test_1111"

	customCodexDir := filepath.Join(t.TempDir(), "custom-codex-skills")
	t.Setenv("YUE_CODEX_SKILLS_DIR", customCodexDir)

	morningZip := makeTestZip(t, []zipTestEntry{
		{Name: "SKILL.md", Body: []byte("---\nname: ke-hu-chen-hui\ndescription: 客户晨会：整理今日优先联系客户\n---\n\n# 客户晨会\n\n步骤一\n")},
	})
	morningSHA := protocol.SHA(morningZip)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/client/bootstrap":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tenant":        map[string]any{"id": "t1", "name": "Test Team"},
				"user":          map[string]any{"id": "u1", "username": "u1", "display_name": "小周", "role": "member"},
				"key":           map[string]any{"id": "k1", "prefix": "yue_sk_...1111"},
				"portal_url":    "http://" + r.Host,
				"gateway_url":   "http://" + r.Host + "/gateway/v1",
				"default_model": "gpt-5",
				"models":        []map[string]any{{"id": "gpt-5", "healthy": true}},
			})
		case "/api/v1/client/skills":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"skills": []map[string]any{
					{
						"id":                  "ver-morning",
						"skill_id":            "sk-morning",
						"slug":                "ke-hu-chen-hui",
						"name":                "客户晨会",
						"display_name":        "客户晨会",
						"summary":             "整理今日优先联系客户并输出晨会简报",
						"version":             "1.0.0",
						"sha256":              morningSHA,
						"files":               []string{"SKILL.md"},
						"is_default":          true,
						"required_connectors": []string{"feishu-crm"},
						"download_url":        "/api/v1/client/skills/ver-morning/bundle.zip",
					},
				},
			})
		case "/api/v1/client/skills/ver-morning/bundle.zip":
			w.Header().Set("X-YUE-Skill-SHA256", morningSHA)
			_, _ = w.Write(morningZip)
		case "/api/v1/client/skills/activity":
			_ = json.NewEncoder(w).Encode(map[string]any{"accepted": true})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	a, home := newDirectTestAgent(t)
	if _, err := a.DirectConnectWithKey(ctx, srv.URL, false, apiKey); err != nil {
		t.Fatal(err)
	}

	// Pre-create a colliding personal skill in customCodexDir.
	personalDir := filepath.Join(customCodexDir, "ke-hu-chen-hui")
	if err := os.MkdirAll(personalDir, 0o700); err != nil {
		t.Fatal(err)
	}
	personalContent := []byte("# My Personal Morning Brief\n")
	if err := os.WriteFile(filepath.Join(personalDir, "SKILL.md"), personalContent, 0o600); err != nil {
		t.Fatal(err)
	}

	// Install into all 6 targets: codex (env override), claude_code, opencode, qwen_code, cursor, gemini_cli.
	res, err := a.DirectInstallSkill(ctx, "ke-hu-chen-hui", []string{"all"})
	if err != nil {
		t.Fatalf("DirectInstallSkill(all) failed: %v", err)
	}
	if len(res.Paths) != 6 {
		t.Fatalf("expected 6 target paths, got %+v", res.Paths)
	}

	// Verify NO .yue.bak directory exists inside customCodexDir!
	entries, err := os.ReadDir(customCodexDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".yue.bak") {
			t.Fatalf("found forbidden .yue.bak inside live skills root: %s", e.Name())
		}
	}

	// Verify ~/.agents/skills was NOT written as a duplicate.
	if _, err := os.Lstat(filepath.Join(home, ".agents", "skills", "ke-hu-chen-hui")); !os.IsNotExist(err) {
		t.Fatal("unexpected duplicate write to ~/.agents/skills")
	}

	// Verify agents/openai.yaml materialized with Chinese display_name & connector dep only for Codex.
	expectedDirs := []string{
		filepath.Join(customCodexDir, "ke-hu-chen-hui"),
		filepath.Join(home, ".claude", "skills", "ke-hu-chen-hui"),
		filepath.Join(home, ".config", "opencode", "skills", "ke-hu-chen-hui"),
		filepath.Join(home, ".qwen", "skills", "ke-hu-chen-hui"),
		filepath.Join(home, ".cursor", "skills", "ke-hu-chen-hui"),
		filepath.Join(home, ".gemini", "skills", "ke-hu-chen-hui"),
	}
	for i, dir := range expectedDirs {
		rawYAML, err := os.ReadFile(filepath.Join(dir, "agents", "openai.yaml"))
		if i != 0 {
			if !os.IsNotExist(err) {
				t.Fatalf("unexpected Codex file in %s", dir)
			}
			continue
		}
		if err != nil {
			t.Fatalf("missing materialized agents/openai.yaml in %s: %v", dir, err)
		}
		doc, err := skillpack.ParseOpenAIYAML(rawYAML)
		if err != nil || doc.Interface.DisplayName != "客户晨会" || doc.Dependencies == nil || len(doc.Dependencies.Tools) != 1 {
			t.Fatalf("unexpected agents/openai.yaml in %s: doc=%+v err=%v", dir, doc, err)
		}
	}

	// Removing managed skill restores the personal backup cleanly from <stateDir>/skill-backups/.
	rmRes, err := a.DirectRemoveSkill("ke-hu-chen-hui", []string{"codex"})
	if err != nil || len(rmRes.RemovedTargets) != 1 {
		t.Fatalf("DirectRemoveSkill failed: %+v err=%v", rmRes, err)
	}
	restoredBytes, err := os.ReadFile(filepath.Join(personalDir, "SKILL.md"))
	if err != nil || !bytes.Equal(restoredBytes, personalContent) {
		t.Fatalf("personal skill not restored from external backup: got=%q err=%v", restoredBytes, err)
	}

	// Verify DirectRemoveSkill ALSO cleans legacy .yue-managed.json directories.
	legacyDir := filepath.Join(home, ".claude", "skills", "legacy-skill")
	if err := os.MkdirAll(legacyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(legacyDir, ".yue-managed.json"), []byte(`{"managed_by":"yue-workbench"}`), 0o600)
	_ = os.WriteFile(filepath.Join(legacyDir, "SKILL.md"), []byte("# Legacy\n"), 0o600)
	rmLegacy, err := a.DirectRemoveSkill("legacy-skill", []string{"claude_code"})
	if err != nil || len(rmLegacy.RemovedTargets) != 1 {
		t.Fatalf("expected legacy .yue-managed.json skill to be removed, got %+v err=%v", rmLegacy, err)
	}
}

func TestDirectSyncAllSkillsRevokePruningAndActivity(t *testing.T) {
	ctx := context.Background()
	const apiKey = "yue_sk_prune_test_2222"

	zipA := makeTestZip(t, []zipTestEntry{{Name: "SKILL.md", Body: []byte("# Skill A\n")}})
	zipB := makeTestZip(t, []zipTestEntry{{Name: "SKILL.md", Body: []byte("# Skill B\n")}})
	shaA, shaB := protocol.SHA(zipA), protocol.SHA(zipB)

	var mu sync.Mutex
	includeB := true
	var activities []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		incB := includeB
		mu.Unlock()
		switch r.URL.Path {
		case "/api/v1/client/bootstrap":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tenant":        map[string]any{"id": "t1", "name": ""},
				"user":          map[string]any{"id": "u1", "username": "u1", "display_name": "小周", "role": "member"},
				"key":           map[string]any{"id": "k1", "prefix": "yue_sk_...2222"},
				"portal_url":    "http://" + r.Host,
				"gateway_url":   "http://" + r.Host + "/gateway/v1",
				"default_model": "gpt-5",
				"models":        []map[string]any{{"id": "gpt-5", "healthy": true}},
			})
		case "/api/v1/client/skills":
			skills := []map[string]any{
				{"id": "va", "skill_id": "sa", "slug": "skill-a", "name": "技能 A", "summary": "A", "version": "1.0.0", "sha256": shaA, "is_default": true, "download_url": "/api/v1/client/skills/va/bundle.zip"},
			}
			if incB {
				skills = append(skills, map[string]any{
					"id": "vb", "skill_id": "sb", "slug": "skill-b", "name": "技能 B", "summary": "B", "version": "1.0.0", "sha256": shaB, "download_url": "/api/v1/client/skills/vb/bundle.zip",
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"skills": skills})
		case "/api/v1/client/skills/va/bundle.zip":
			w.Header().Set("X-YUE-Skill-SHA256", shaA)
			_, _ = w.Write(zipA)
		case "/api/v1/client/skills/vb/bundle.zip":
			w.Header().Set("X-YUE-Skill-SHA256", shaB)
			_, _ = w.Write(zipB)
		case "/api/v1/client/skills/activity":
			var body struct {
				Slug   string `json:"slug"`
				Action string `json:"action"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			activities = append(activities, body.Action+":"+body.Slug)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"accepted": true})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	a, home := newDirectTestAgent(t)
	if _, err := a.DirectConnectWithKey(ctx, srv.URL, false, apiKey); err != nil {
		t.Fatal(err)
	}

	// 1. DirectSyncClients auto-syncs default skill-a AND uses clean default provider name "YUE AI Gateway".
	if _, err := a.DirectSyncClients(ctx, []string{"codex"}, "gpt-5", true); err != nil {
		t.Fatal(err)
	}
	codexTOML, err := os.ReadFile(filepath.Join(home, ".codex", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(codexTOML), "YUE 企业网关") || !strings.Contains(string(codexTOML), "YUE AI Gateway") {
		t.Fatalf("expected clean provider display name 'YUE AI Gateway', got:\n%s", codexTOML)
	}
	if _, err := os.Stat(filepath.Join(home, ".codex", "skills", "skill-a", "agents", "openai.yaml")); err != nil {
		t.Fatalf("expected DirectSyncClients to auto-sync default skill-a: %v", err)
	}

	// 2. Only an explicit full sync installs the optional skill.
	defaults, err := a.DirectSyncAllSkills(ctx, []string{"codex"})
	if err != nil || defaults.Installed != 0 || defaults.UpToDate != 1 {
		t.Fatalf("default sync: %+v %v", defaults, err)
	}
	sum1, err := a.DirectSyncSkills(ctx, []string{"codex", "cursor"}, DirectSkillSyncOptions{IncludeAll: true})
	if err != nil || sum1.Installed != 1 || sum1.Updated != 1 {
		t.Fatalf("unexpected sync summary 1: %+v err=%v", sum1, err)
	}

	// Place an unmanaged personal skill to confirm pruning never touches personal skills.
	unmanagedDir := filepath.Join(home, ".codex", "skills", "my-private-tool")
	_ = os.MkdirAll(unmanagedDir, 0o700)
	_ = os.WriteFile(filepath.Join(unmanagedDir, "SKILL.md"), []byte("# Private\n"), 0o600)

	// 3. Server revokes skill-b -> DirectSyncAllSkills prunes managed skill-b & reports uninstall activity.
	mu.Lock()
	includeB = false
	mu.Unlock()
	sum2, err := a.DirectSyncAllSkills(ctx, []string{"codex", "cursor"})
	if err != nil || sum2.Pruned != 1 || sum2.UpToDate != 1 {
		t.Fatalf("expected skill-b to be pruned, got %+v err=%v", sum2, err)
	}
	if _, err := os.Lstat(filepath.Join(home, ".codex", "skills", "skill-b")); !os.IsNotExist(err) {
		t.Fatal("revoked managed skill-b was not pruned")
	}
	if _, err := os.Lstat(filepath.Join(home, ".cursor", "rules", "skill-b.mdc")); !os.IsNotExist(err) {
		t.Fatal("revoked rule was not pruned")
	}
	if _, err := os.Stat(filepath.Join(unmanagedDir, "SKILL.md")); err != nil {
		t.Fatal("unmanaged personal skill was accidentally pruned!")
	}

	mu.Lock()
	joined := strings.Join(activities, ",")
	mu.Unlock()
	if !strings.Contains(joined, "install:skill-a") || !strings.Contains(joined, "install:skill-b") || !strings.Contains(joined, "uninstall:skill-b") {
		t.Fatalf("expected install & uninstall telemetry, got %q", joined)
	}
}

func TestScanLocalSkillsAndDirectPushChineseFolder(t *testing.T) {
	ctx := context.Background()
	const apiKey = "yue_sk_push_test_3333"

	var receivedName, receivedSummary string
	var receivedZipFiles []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/client/bootstrap":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tenant":      map[string]any{"id": "t1", "name": "Push Team"},
				"user":        map[string]any{"id": "u1", "username": "xiaozhou", "display_name": "小周", "role": "member"},
				"key":         map[string]any{"id": "k1", "prefix": "yue_sk_...3333"},
				"portal_url":  "http://" + r.Host,
				"gateway_url": "http://" + r.Host + "/gateway/v1",
			})
		case "/api/v1/client/skills/push":
			if r.Header.Get("Authorization") != "Bearer "+apiKey {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if err := r.ParseMultipartForm(4 << 20); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			receivedName = r.FormValue("display_name")
			receivedSummary = r.FormValue("summary")
			fh, _, err := r.FormFile("file")
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			rawZip, _ := io.ReadAll(fh)
			fh.Close()
			zr, err := zip.NewReader(bytes.NewReader(rawZip), int64(len(rawZip)))
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			for _, f := range zr.File {
				receivedZipFiles = append(receivedZipFiles, f.Name)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"skill_id":        "sk-new",
				"version_id":      "ver-new",
				"slug":            "ke-hu-chen-hui",
				"name":            receivedName,
				"version":         "1.0.0",
				"state":           "published",
				"has_openai_yaml": true,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	a, home := newDirectTestAgent(t)
	if _, err := a.DirectConnectWithKey(ctx, srv.URL, false, apiKey); err != nil {
		t.Fatal(err)
	}

	// Create local skills across ~/.codex/skills (Chinese folder!), ~/.agents/skills, and ~/.claude/skills.
	zhDir := filepath.Join(home, ".codex", "skills", "客户晨会")
	if err := os.MkdirAll(filepath.Join(zhDir, "references"), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(zhDir, "SKILL.md"), []byte("---\nname: 客户晨会\ndescription: 每日早会客户优先级梳理\n---\n\n# 客户晨会\n\n步骤1\n"), 0o600)
	_ = os.WriteFile(filepath.Join(zhDir, "references", "template.md"), []byte("晨会模板\n"), 0o600)

	agentDir := filepath.Join(home, ".agents", "skills", "team-helper")
	_ = os.MkdirAll(agentDir, 0o700)
	_ = os.WriteFile(filepath.Join(agentDir, "SKILL.md"), []byte("# Team Helper\n\nBody.\n"), 0o600)

	claudeDir := filepath.Join(home, ".claude", "skills", "claude-helper")
	_ = os.MkdirAll(claudeDir, 0o700)
	_ = os.WriteFile(filepath.Join(claudeDir, "SKILL.md"), []byte("# Claude Helper\n\nBody.\n"), 0o600)

	found, err := a.ScanLocalSkills()
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 3 {
		t.Fatalf("expected 3 local skills across codex/agents/claude, got %+v", found)
	}
	var zhFound *LocalDiscoveredSkill
	for i := range found {
		if found[i].FolderName == "客户晨会" {
			zhFound = &found[i]
		}
	}
	if zhFound == nil || zhFound.Slug != "ke-hu-chen-hui" || zhFound.DisplayName != "客户晨会" || zhFound.FilesCount != 2 {
		t.Fatalf("unexpected Chinese local skill scan: %+v", zhFound)
	}

	// Push by Chinese folder name!
	pushRes, err := a.DirectPushLocalSkill(ctx, "客户晨会", DirectPushSkillOptions{})
	if err != nil {
		t.Fatalf("DirectPushLocalSkill failed: %v", err)
	}
	if pushRes.Slug != "ke-hu-chen-hui" || pushRes.State != "published" || receivedName != "客户晨会" || receivedSummary != "每日早会客户优先级梳理" {
		t.Fatalf("unexpected push result: res=%+v receivedName=%q receivedSummary=%q", pushRes, receivedName, receivedSummary)
	}
	if len(receivedZipFiles) != 2 {
		t.Fatalf("expected 2 packed files (SKILL.md + references/template.md), got %+v", receivedZipFiles)
	}
}
