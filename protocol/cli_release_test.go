package protocol

import (
	"crypto/ed25519"
	"encoding/base64"
	"strings"
	"testing"
)

func TestB11CLIReleaseMessageVector(t *testing.T) {
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = byte(i)
	}
	key := ed25519.NewKeyFromSeed(seed)
	hash := strings.Repeat("ABCDEF01", 8)
	msg := CLIReleaseMessage("linux", "x64", "1.0.4", hash)
	if string(msg) != "YUE/cli-release/v1\x00linux\x00x64\x001.0.4\x00"+strings.Repeat("abcdef01", 8) {
		t.Fatalf("unexpected bytes %q", msg)
	}
	const signature = "Zpg/W2GUjCAghF0vWLQ3ve3JwamyNrScs24K6Mq0FOyM9IkPKgXtfrctRmTrHdZVpD16yOPzJ97jPazSP/eDDA=="
	if got := base64.StdEncoding.EncodeToString(ed25519.Sign(key, msg)); got != signature {
		t.Fatal(got)
	}
	pub := key.Public().(ed25519.PublicKey)
	if err := VerifyCLIReleaseSignature(pub, "linux", "x64", "1.0.4", hash, signature); err != nil {
		t.Fatal(err)
	}
	if VerifyCLIReleaseSignature(pub, "linux", "arm64", "1.0.4", hash, signature) == nil {
		t.Fatal("signature accepted for the wrong architecture")
	}
}
