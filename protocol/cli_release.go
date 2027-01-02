package protocol

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"strings"
)

type CLIReleaseManifest struct {
	Version        string            `json:"version"`
	PublishedAt    string            `json:"published_at"`
	Notes          string            `json:"notes,omitempty"`
	Paused         bool              `json:"paused,omitempty"`
	RolloutPercent *int              `json:"rollout_percent,omitempty"`
	Assets         []CLIReleaseAsset `json:"assets"`
}

type CLIReleaseAsset struct {
	OS           string `json:"os"`
	Arch         string `json:"arch"`
	File         string `json:"file"`
	SHA256       string `json:"sha256"`
	Size         int64  `json:"size"`
	SignatureB64 string `json:"signature_b64"`
}

// CLIReleaseMessage is the exact byte string the offline root signs for one CLI asset.
func CLIReleaseMessage(osName, arch, version, sha256Hex string) []byte {
	return []byte("YUE/cli-release/v1\x00" + osName + "\x00" + arch + "\x00" + version + "\x00" + strings.ToLower(sha256Hex))
}

func VerifyCLIReleaseSignature(root ed25519.PublicKey, osName, arch, version, sha256Hex, signatureB64 string) error {
	sig, err := base64.StdEncoding.DecodeString(signatureB64)
	if err != nil || len(sig) != ed25519.SignatureSize || len(root) != ed25519.PublicKeySize || !ed25519.Verify(root, CLIReleaseMessage(osName, arch, version, sha256Hex), sig) {
		return errors.New("CLI 发布签名无效")
	}
	return nil
}
