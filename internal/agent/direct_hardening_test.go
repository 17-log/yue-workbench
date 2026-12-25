package agent

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
	"github.com/gowebpki/jcs"
)

func TestDirectSignedSkillContract(t *testing.T) {
	ctx := context.Background()
	a, home := newDirectTestAgent(t)
	pk, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	tenant := uuid.NewString()
	manifest, archive, err := skillpack.Build(tenant, uuid.NewString(), "verified", "Verified", "An example", "1.0.0", "---\nname: verified\ndescription: test fixture\n---\n\n# example\n")
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := skillpack.Sign(ctx, manifest, protocol.LocalSigner(priv))
	if err != nil {
		t.Fatal(err)
	}
	canon, err := jcs.Transform(manifest)
	if err != nil {
		t.Fatal(err)
	}
	sign := func(raw []byte) string { return base64.StdEncoding.EncodeToString(ed25519.Sign(priv, raw)) }
	key := base64.StdEncoding.EncodeToString(pk)
	id := protocol.SigningKeyID(pk)
	digest := protocol.SHA(archive)
	binarySHA := sha256.Sum256(archive)
	skill := DirectRemoteSkill{ID: "v1", Slug: "verified", Version: "1.0.0", SHA256: digest, Name: "Verified", Manifest: manifest, SignatureEnvelope: envelope, IsDefault: true}
	payload := archive
	header := ""
	boot := DirectBootstrapData{Tenant: DirectTenant{ID: tenant}, SigningPublicKeyB64: key, SigningPublicKeysB64: []string{key}, SigningKeyID: id}
	catalog := map[string]any{}
	a.Client.Transport = handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/client/bootstrap":
			_ = json.NewEncoder(w).Encode(boot)
		case "/api/v1/client/skills":
			catalog["skills"] = []DirectRemoteSkill{skill}
			_ = json.NewEncoder(w).Encode(catalog)
		case "/api/v1/client/skills/v1/bundle.zip":
			w.Header().Set("X-YUE-Skill-Signature", header)
			w.Header().Set("X-YUE-Skill-SHA256", digest)
			_, _ = w.Write(payload)
		case "/api/v1/client/skills/activity":
			w.WriteHeader(204)
		default:
			t.Errorf("unexpected request: %v", r.URL)
		}
	})}
	if _, err := a.DirectConnectWithKey(ctx, "https://ai.example.org", false, "yue_sk_signature_test"); err != nil {
		t.Fatal(err)
	}
	session, err := a.LoadDirectSession()
	if err != nil || session.SigningKeyID != id || session.SigningPublicKeyB64 != key || !slices.Equal(session.SigningPublicKeysB64, []string{key}) {
		t.Fatalf("bootstrap: %v %+v", err, session)
	}
	install := func(valid bool) {
		t.Helper()
		target := "codex"
		if !valid {
			target = "claude_code"
		}
		_, err := a.DirectInstallSkill(ctx, "verified", []string{target})
		if valid {
			if err != nil {
				t.Fatal(err)
			}
		} else {
			if err == nil || !strings.Contains(err.Error(), "SKILL_SIGNATURE_INVALID") {
				t.Fatalf("expected signature failure, got %v", err)
			}
			if _, err := os.Stat(filepath.Join(home, ".claude", "skills", "verified")); !os.IsNotExist(err) {
				t.Fatal("installed untrusted archive")
			}
		}
	}
	install(true)
	payload = append(slices.Clone(archive), 0x01)
	install(false)
	payload = archive
	skill.SignatureEnvelope = []byte(`{"signature_base64":"bad"}`)
	install(false)
	skill.SignatureEnvelope = nil
	header = string(envelope)
	install(true)
	header = ""
	skill.Ed25519Sig = sign(canon)
	install(true)
	skill.Ed25519Sig = sign([]byte("wrong"))
	install(false)
	skill.Ed25519Sig = sign(canon)
	payload = append(slices.Clone(archive), 0x02)
	install(false)
	payload = archive
	skill.Manifest = nil
	for _, msg := range [][]byte{[]byte(digest), binarySHA[:], []byte(fmt.Sprintf("yue-skill-v1:verified:1.0.0:%s", digest)), archive} {
		skill.Ed25519Sig = sign(msg)
		install(true)
	}
	skill.Ed25519Sig = sign([]byte("bad digest"))
	install(false)
	skill.Ed25519Sig = ""
	header = sign([]byte(digest))
	install(true)
	payload = append(slices.Clone(archive), 0x03)
	install(false)
	payload = archive
	// Catalog-only rotated keys must reach installs even without cached keys.
	session.SigningPublicKeyB64 = ""
	session.SigningPublicKeysB64 = nil
	session.Tenant.ID = ""
	if err := a.SaveDirectSession(session); err != nil {
		t.Fatal(err)
	}
	catalog["signing_public_keys_b64"] = []string{key}
	catalog["signing_key_id"] = id
	header = "invalid"
	install(false)
	header = string(envelope)
	skill.Manifest = manifest
	install(true)
	catalog["signing_public_keys_b64"] = nil
	catalog["signing_public_key_b64"] = "not-a-key"
	install(false)
	catalog["signing_public_key_b64"] = key
	install(true)
	catalog["signing_public_key_b64"] = ""
	skill.SigningPublicKeyB64 = key
	install(true)
	skill.SigningPublicKeyB64 = "bad"
	install(false)
}

func TestSkillTargetsSyncPolicyAndCursorRules(t *testing.T) {
	ctx := context.Background()
	a, home := newDirectTestAgent(t)
	rawYAML := skillpack.BuildOpenAIYAML("Custom display", "Test", "", nil)
	archive := makeTestZip(t, []zipTestEntry{
		{Name: "SKILL.md", Body: []byte("---\nname: sample\ndescription: example\n---\n\n# Shared instructions\n")},
		{Name: "agents/openai.yaml", Body: rawYAML},
	})
	skills := []DirectRemoteSkill{
		{ID: "default", Slug: "default", Version: "1.0.0", IsDefault: true},
		{ID: "optional", Slug: "optional", Version: "1.0.0"},
		{ID: "untouched", Slug: "untouched", Version: "1.0.0"},
	}
	a.Client.Transport = handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/client/bootstrap":
			_, _ = w.Write([]byte("{}"))
		case "/api/v1/client/skills":
			_ = json.NewEncoder(w).Encode(map[string]any{"skills": skills})
		case "/api/v1/client/skills/activity":
			w.WriteHeader(204)
		default:
			_, _ = w.Write(archive)
		}
	})}
	if _, err := a.DirectConnectWithKey(ctx, "https://ai.example.org", false, "yue_sk_sync_test"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.DirectInstallSkill(ctx, "optional", []string{"cursor"}); err != nil {
		t.Fatal(err)
	}
	skills[1].Version = "2.0.0"
	summary, err := a.DirectSyncAllSkills(ctx, []string{"all"})
	if err != nil || summary.Updated != 1 || summary.Installed != 1 || summary.Pruned != 0 {
		t.Fatalf("sync: %+v err=%v", summary, err)
	}
	for _, id := range allDirectSkillTargetIDs {
		_, _, root, _ := a.resolveSkillTargetDir(home, id)
		yaml, err := os.ReadFile(filepath.Join(root, "default", "agents", "openai.yaml"))
		if id == "codex" {
			if err != nil || !bytes.Equal(rawYAML, yaml) {
				t.Fatal("Codex lost supplied interface", err)
			}
		} else if !os.IsNotExist(err) {
			t.Errorf("%s received openai.yaml", id)
		}
		if _, err := os.Stat(filepath.Join(root, "untouched")); !os.IsNotExist(err) {
			t.Error("installed an unpinned skill")
		}
		meta, _ := readLocalSkillMeta(filepath.Join(root, "optional"))
		if (id == "cursor" && (meta == nil || meta.Version != "2.0.0")) || (id != "cursor" && meta != nil) {
			t.Errorf("%s optional: %+v", id, meta)
		}
	}
	rule := filepath.Join(home, ".cursor", "rules", "optional.mdc")
	checkCursorRule(t, rule, "optional")
	if _, err := a.DirectRemoveSkill("optional", []string{"cursor"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(rule); !os.IsNotExist(err) {
		t.Fatal("managed rule survived removal")
	}
	personal := []byte("# Personal rule\n")
	writeTestFile(t, rule, personal)
	g := LocalGUI{agent: a, token: "local"}
	for _, body := range []string{`{"targets":["cursor","gemini_cli"]}`, `{"targets":["cursor","gemini_cli"],"include_all":true}`} {
		r := httptest.NewRequest("POST", "/api/direct/skills/sync-all", strings.NewReader(body))
		r.Header.Set("X-YUE-GUI-Token", g.token)
		rec := httptest.NewRecorder()
		g.Handler().ServeHTTP(rec, r)
		if rec.Code != 200 {
			t.Fatal(rec.Body)
		}
		for _, dir := range []string{".cursor", ".gemini"} {
			meta, _ := readLocalSkillMeta(filepath.Join(home, dir, "skills", "untouched"))
			if (meta != nil) != strings.Contains(body, "include_all") {
				t.Errorf("unexpected include_all: %s %s", dir, body)
			}
		}
	}
	skills = skills[:1]
	if sum, err := a.DirectSyncAllSkills(ctx, []string{"cursor"}); err != nil || sum.Pruned != 2 {
		t.Fatalf("prune: %+v %v", sum, err)
	}
	if got, err := os.ReadFile(rule); err != nil || !bytes.Equal(got, personal) {
		t.Fatal("overwrote a personal rule")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(rule), "untouched.mdc")); !os.IsNotExist(err) {
		t.Fatal("revoked rule survived")
	}
	defaultRule := filepath.Join(filepath.Dir(rule), "default.mdc")
	checkCursorRule(t, defaultRule, "default")
	if changed, _, err := a.RestoreClientSync(ctx, "cursor"); err != nil || !changed {
		t.Fatal("failed to restore direct Cursor rules", err)
	}
	if _, err := os.Stat(defaultRule); !os.IsNotExist(err) {
		t.Fatal("managed rule survived restore")
	}
	if got, err := os.ReadFile(rule); err != nil || !bytes.Equal(got, personal) {
		t.Fatal("restore removed a personal rule")
	}
}

func checkCursorRule(t *testing.T, path, slug string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"---\ndescription: ", "alwaysApply: false\n---", "<!-- yue-managed-rule: " + slug + " -->", "# Shared instructions"} {
		if !bytes.Contains(raw, []byte(part)) {
			t.Errorf("missing %q in %s", part, raw)
		}
	}
}
