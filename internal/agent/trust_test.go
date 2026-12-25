package agent

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

func TestTrustRotatesWithoutReplacingDeviceState(t *testing.T) {
	root, private, _ := ed25519.GenerateKey(nil)
	old, _, _ := ed25519.GenerateKey(nil)
	next, _, _ := ed25519.GenerateKey(nil)
	other, otherPrivate, _ := ed25519.GenerateKey(nil)
	encode := base64.StdEncoding.EncodeToString
	now := time.Now()
	a := &Agent{Dir: t.TempDir(), State: State{
		Portal: "https://portal.example.test", Device: "existing", Tenant: "existing-tenant",
		PublicKey: encode(old), LastSample: "local-data",
	}}
	manifest := protocol.TrustManifest{
		Schema: 1, Origin: a.State.Portal, Sequence: 1, NotBefore: now.Unix() - 10, Expires: now.Unix() + 600, Active: encode(old),
	}
	policy := func(m protocol.TrustManifest, key ed25519.PrivateKey) Policy {
		t.Helper()
		b, err := protocol.SignTrust(m, key)
		if err != nil {
			t.Fatal(err)
		}
		return Policy{RuntimePolicy: protocol.RuntimePolicy{PublicKey: m.Active, TrustBundle: &b}}
	}
	first := policy(manifest, private)
	if err := a.acceptTrust(&first, old, encode(root), now); err != nil {
		t.Fatal(err)
	}
	manifest.Sequence, manifest.Active, manifest.Previous = 2, encode(next), []string{encode(old)}
	rotated := policy(manifest, private)
	forged := policy(manifest, otherPrivate)
	if err := a.acceptTrust(&forged, next, encode(root), now); !errors.Is(err, protocol.ErrTrust) {
		t.Fatalf("forged root accepted: %v", err)
	}
	if err := a.acceptTrust(&rotated, other, encode(root), now); !errors.Is(err, protocol.ErrTrust) {
		t.Fatalf("replaced active key accepted: %v", err)
	}
	if err := a.acceptTrust(&rotated, next, encode(root), now); err != nil {
		t.Fatal(err)
	}
	if len(rotated.archiveKeys()) != 2 || !rotated.trust.ActiveKey.Equal(next) {
		t.Fatal("rotation did not retain verification access to archives")
	}
	if err := readJSON(a.stateFile(), &a.State); err != nil || a.State.Device != "existing" ||
		a.State.Tenant != "existing-tenant" || a.State.TrustSequence != 2 || a.State.LastSample != "local-data" {
		t.Fatalf("unexpected persisted state or read error: %+v %v", a.State, err)
	}
	if err := a.acceptTrust(&first, old, encode(root), now); !errors.Is(err, protocol.ErrTrust) {
		t.Fatalf("older trust accepted: %v", err)
	}
	manifest.Previous = nil
	equivocation := policy(manifest, private)
	if err := a.acceptTrust(&equivocation, next, encode(root), now); !errors.Is(err, protocol.ErrTrust) {
		t.Fatalf("changed trust at the same sequence accepted: %v", err)
	}
	if err := a.acceptTrust(&rotated, next, encode(root), now.Add(time.Hour)); !errors.Is(err, protocol.ErrTrust) {
		t.Fatalf("expired trust accepted: %v", err)
	}
	if err := a.acceptTrust(&Policy{RuntimePolicy: protocol.RuntimePolicy{Demo: true, PublicKey: encode(next)}}, next, "", now); !errors.Is(err, protocol.ErrTrust) {
		t.Fatalf("legacy mode allowed after migration: %v", err)
	}
	manifest.Sequence++
	retired := policy(manifest, private)
	if err := a.acceptTrust(&retired, next, encode(root), now); err != nil || len(retired.archiveKeys()) != 1 {
		t.Fatalf("revocation was not applied: %v", err)
	}
	manifest.Sequence++
	firstRoot, secondRoot := policy(manifest, private), policy(manifest, otherPrivate)
	transition, err := firstRoot.TrustBundle.WithCoSignature(*secondRoot.TrustBundle)
	if err != nil {
		t.Fatal(err)
	}
	firstRoot.TrustBundle, secondRoot.TrustBundle = &transition, &transition
	if err = a.acceptTrust(&firstRoot, next, encode(root), now); err != nil {
		t.Fatalf("old installer refused root transition: %v", err)
	}
	if err = a.acceptTrust(&secondRoot, next, encode(other), now); err != nil {
		t.Fatalf("upgraded installer lost trust after root transition: %v", err)
	}
	if firstRoot.trust.Digest != secondRoot.trust.Digest || a.State.Device != "existing" {
		t.Fatal("the two roots disagree on the trust epoch or reset the binding")
	}
}
