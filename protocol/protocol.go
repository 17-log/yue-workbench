package protocol

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

// Version is the legacy deployment protocol revision, also used by signed deployment plans.
const Version = "1.0.0"

// ProductVersion identifies the shipped server, CLI and desktop applications.
const ProductVersion = "1.3.0"
const Codex = "0.172.0"
const Adapter = "codex-local-skills"

func Now() string         { return time.Now().UTC().Format(time.RFC3339) }
func SHA(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }
func Token() string       { return base64.RawURLEncoding.EncodeToString(Random(32)) }
func Challenge(s string) string {
	sum := sha256.Sum256([]byte(s))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
func Random(n int) []byte {
	b := make([]byte, n)
	_, err := rand.Read(b)
	if err != nil {
		panic(err)
	}
	return b
}

type DeviceAuthorization struct {
	ID         string `json:"authorization_id"`
	DeviceCode string `json:"device_code"`
	UserCode   string `json:"user_code"`
	URL        string `json:"verification_uri"`
	Interval   int    `json:"interval"`
	Expires    int    `json:"expires_in"`
}

const DeviceLimitReached = "DEVICE_LIMIT"

type DeviceToken struct {
	Status     string `json:"status"`
	Device     string `json:"device_id,omitempty"`
	Token      string `json:"access_token,omitempty"`
	Type       string `json:"token_type,omitempty"`
	Scope      string `json:"scope,omitempty"`
	Expiry     string `json:"expires_at,omitempty"`
	RetryAfter int    `json:"retry_after_seconds,omitempty"`
}
type Validation struct {
	Installed string `json:"installed"`
	Launch    string `json:"client_launch"`
	Tools     string `json:"tools"`
	Business  string `json:"business_sample"`
}
type Task struct {
	ID                string  `json:"task_id"`
	Tenant            string  `json:"tenant_id"`
	Member            string  `json:"member_id"`
	Device            string  `json:"device_id"`
	Action            string  `json:"action"`
	Skill             string  `json:"skill_version_id,omitempty"`
	Digest            string  `json:"artifact_digest,omitempty"`
	Release           string  `json:"release_id,omitempty"`
	Scope             string  `json:"rollback_scope,omitempty"`
	SupportCase       string  `json:"support_case_id,omitempty"`
	Profile           string  `json:"diagnostic_profile,omitempty"`
	TrustSequence     int64   `json:"signing_sequence,omitempty"`
	Generation        int     `json:"lease_generation"`
	Version           int     `json:"schema_version"`
	Expires           int64   `json:"expires_unix"`
	LeaseUntil        int64   `json:"lease_until_unix"`
	PolicyRevision    int64   `json:"-"`
	ExpectedDigest    *string `json:"-"`
	CompareSkill      bool    `json:"-"`
	ConfirmedProbe    bool    `json:"-"`
	SkillCatalogID    string  `json:"-"`
	LastEventSequence int64   `json:"-"`
	ClientArtifact    string  `json:"-"`
	Configuration     string  `json:"-"`
}
type Lease struct {
	Task      json.RawMessage `json:"task"`
	Signature []byte          `json:"signature"`
}

func SignTask(ctx context.Context, t Task, signer MessageSigner) (Lease, error) {
	raw, err := json.Marshal(t)
	if err != nil {
		return Lease{}, err
	}
	sig, err := signer.Sign(ctx, raw)
	return Lease{raw, sig}, err
}
func (l Lease) Verify(key ed25519.PublicKey, device string) (Task, error) {
	var t Task
	if len(key) != ed25519.PublicKeySize || !ed25519.Verify(key, l.Task, l.Signature) {
		return t, errors.New("TASK_SIGNATURE_INVALID")
	}
	if err := json.Unmarshal(l.Task, &t); err != nil {
		return t, err
	}
	if t.Device != device || t.Version != 1 || t.Expires <= time.Now().Unix() || t.LeaseUntil <= time.Now().Unix() {
		return t, errors.New("TASK_CONTEXT_INVALID")
	}
	return t, nil
}
