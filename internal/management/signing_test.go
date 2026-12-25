package management

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

func TestSigningEpochSurvivesRestartAndFencesOldReplicas(t *testing.T) {
	ctx := context.Background()
	files := t.TempDir()
	root, private, _ := ed25519.GenerateKey(nil)
	firstKey, firstSecret, _ := ed25519.GenerateKey(nil)
	secondKey, secondSecret, _ := ed25519.GenerateKey(nil)
	encode := base64.StdEncoding.EncodeToString
	origin := "https://workbench.example.test"
	now := time.Now()
	build := func(sequence int64, active ed25519.PrivateKey, previous []string, name string) SigningConfig {
		t.Helper()
		m := protocol.TrustManifest{Schema: 1, Origin: origin, Sequence: sequence,
			NotBefore: now.Unix() - 1, Expires: now.Unix() + 300, Active: encode(active.Public().(ed25519.PublicKey)), Previous: previous}
		bundle, err := protocol.SignTrust(m, private)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(bundle)
		if err != nil {
			t.Fatal(err)
		}
		bundleFile, seedFile := filepath.Join(files, name+".json"), filepath.Join(files, name+".seed")
		if err = os.WriteFile(bundleFile, raw, 0600); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(seedFile, active.Seed(), 0600); err != nil {
			t.Fatal(err)
		}
		return SigningConfig{Root: encode(root), BundleFile: bundleFile, DemoSeedFile: seedFile}
	}
	firstCfg := build(1, firstSecret, nil, "first")
	currentCfg := build(2, secondSecret, []string{encode(firstKey)}, "current")
	first := openTestServer(t, Config{Mode: "management", Demo: true, PublicURL: origin, DataDir: t.TempDir(), Signing: firstCfg})
	cfg := first.Config
	cfg.Signing = currentCfg
	current, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = current.Close() })
	if _, err = first.activeSigner(ctx, first.DB); !errors.Is(err, signingUnavailable) {
		t.Fatalf("old process continued signing: %v", err)
	}
	signer, err := current.activeSigner(ctx, current.DB)
	if err != nil || !signer.PublicKey().Equal(secondKey) {
		t.Fatalf("active signing key mismatch: %v", err)
	}
	link := []byte("an already issued upload receipt")
	if !current.verifyURL(link, first.signURL(link)) {
		t.Fatal("signing rotation invalidated the independent URL key")
	}
	for _, signing := range []SigningConfig{firstCfg, {}, build(2, firstSecret, nil, "conflicting")} {
		cfg.Signing = signing
		if accepted, err := Open(cfg); err == nil {
			_ = accepted.Close()
			t.Fatal("stale, missing or conflicting trust was accepted after restart")
		}
	}
	cfg.Signing = currentCfg
	restarted, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_ = restarted.Close()
}
