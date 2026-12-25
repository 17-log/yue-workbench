package protocol

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"
)

// EmbeddedTrustRoot is supplied by the installer build. Only public material belongs here.
var EmbeddedTrustRoot string

const trustDomain = "YUE/signing-trust/v1\x00"
const MaxTrustBundle = 16 << 10

var ErrTrust = errors.New("SIGNING_TRUST_INVALID")

type TrustManifest struct {
	Schema    int      `json:"schema_version"`
	Origin    string   `json:"portal_origin"`
	Sequence  int64    `json:"sequence"`
	NotBefore int64    `json:"not_before_unix"`
	Expires   int64    `json:"expires_unix"`
	Active    string   `json:"active_public_key"`
	Previous  []string `json:"verify_only_public_keys"`
}

type TrustBundle struct {
	Manifest    []byte `json:"manifest"`
	Signature   []byte `json:"signature"`
	CoSignature []byte `json:"co_signature,omitempty"`
}

// WithCoSignature allows both installer generations to verify the same policy
// while an offline root is being replaced.
func (b TrustBundle) WithCoSignature(other TrustBundle) (TrustBundle, error) {
	if !bytes.Equal(b.Manifest, other.Manifest) || len(b.Signature) != ed25519.SignatureSize ||
		len(other.Signature) != ed25519.SignatureSize || len(b.CoSignature) != 0 ||
		len(other.CoSignature) != 0 || bytes.Equal(b.Signature, other.Signature) {
		return TrustBundle{}, ErrTrust
	}
	b.CoSignature = other.Signature
	return b, nil
}

type Trust struct {
	TrustManifest
	Digest      string
	ActiveKey   ed25519.PublicKey
	ArchiveKeys []ed25519.PublicKey
}

func DecodePublicKey(encoded string) (ed25519.PublicKey, error) {
	key, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(key) != ed25519.PublicKeySize || base64.StdEncoding.EncodeToString(key) != encoded {
		return nil, ErrTrust
	}
	return ed25519.PublicKey(key), nil
}

func SigningKeyID(key ed25519.PublicKey) string { return SHA(key)[:20] }

func (m TrustManifest) parse() (Trust, error) {
	result := Trust{TrustManifest: m}
	origin, err := url.Parse(m.Origin)
	if err != nil || origin.Hostname() == "" || origin.User != nil || origin.Path != "" ||
		origin.RawQuery != "" || origin.ForceQuery || origin.Fragment != "" || strings.Contains(m.Origin, "#") ||
		(origin.Scheme != "https" && !(origin.Scheme == "http" && (origin.Hostname() == "127.0.0.1" || origin.Hostname() == "::1" || origin.Hostname() == "localhost"))) ||
		m.Schema != 1 || m.Sequence < 1 || m.NotBefore < 1 || m.Expires <= m.NotBefore || len(m.Previous) > 16 {
		return Trust{}, ErrTrust
	}
	active, err := DecodePublicKey(m.Active)
	if err != nil {
		return Trust{}, err
	}
	result.ActiveKey = active
	result.ArchiveKeys = []ed25519.PublicKey{active}
	seen := map[string]bool{SigningKeyID(active): true}
	for _, encoded := range m.Previous {
		key, err := DecodePublicKey(encoded)
		if err != nil || seen[SigningKeyID(key)] {
			return Trust{}, ErrTrust
		}
		seen[SigningKeyID(key)] = true
		result.ArchiveKeys = append(result.ArchiveKeys, key)
	}
	return result, nil
}

func SignTrust(m TrustManifest, root ed25519.PrivateKey) (TrustBundle, error) {
	t, err := m.parse()
	if err != nil || len(root) != ed25519.PrivateKeySize {
		return TrustBundle{}, ErrTrust
	}
	for _, key := range t.ArchiveKeys {
		if key.Equal(root.Public()) {
			return TrustBundle{}, ErrTrust
		}
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return TrustBundle{}, err
	}
	return TrustBundle{Manifest: raw, Signature: ed25519.Sign(root, append([]byte(trustDomain), raw...))}, nil
}

func (b TrustBundle) Verify(root ed25519.PublicKey, origin string, now time.Time) (Trust, error) {
	if len(b.Manifest) == 0 || len(b.Manifest) > MaxTrustBundle/2 || len(root) != ed25519.PublicKeySize ||
		len(b.Signature) != ed25519.SignatureSize || (len(b.CoSignature) != 0 && len(b.CoSignature) != ed25519.SignatureSize) {
		return Trust{}, ErrTrust
	}
	message := append([]byte(trustDomain), b.Manifest...)
	if !ed25519.Verify(root, message, b.Signature) && !ed25519.Verify(root, message, b.CoSignature) {
		return Trust{}, ErrTrust
	}
	var manifest TrustManifest
	if err := json.Unmarshal(b.Manifest, &manifest); err != nil {
		return Trust{}, ErrTrust
	}
	t, err := manifest.parse()
	if err != nil || t.Origin != origin || !t.Current(now) {
		return Trust{}, ErrTrust
	}
	for _, key := range t.ArchiveKeys {
		if key.Equal(root) {
			return Trust{}, ErrTrust
		}
	}
	t.Digest = SHA(b.Manifest)
	return t, nil
}

func (t Trust) Current(now time.Time) bool {
	return t.NotBefore <= now.Unix() && now.Unix() < t.Expires
}

// MessageSigner signs raw Ed25519 messages. Management can delegate to a service.
type MessageSigner interface {
	PublicKey() ed25519.PublicKey
	Sign(context.Context, []byte) ([]byte, error)
}

type LocalSigner ed25519.PrivateKey

func (k LocalSigner) PublicKey() ed25519.PublicKey {
	return ed25519.PrivateKey(k).Public().(ed25519.PublicKey)
}

func (k LocalSigner) Sign(_ context.Context, message []byte) ([]byte, error) {
	return ed25519.Sign(ed25519.PrivateKey(k), message), nil
}
