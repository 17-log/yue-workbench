package protocol

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/gowebpki/jcs"
)

const TaskSchema = 1
const RenewAfter = 30

type TaskLeaseInput struct {
	Wait     *int  `json:"wait_seconds,omitempty"`
	Versions []int `json:"supported_schema_versions"`
}

type taskPayload struct {
	ID       string          `json:"task_id"`
	Tenant   string          `json:"tenant_id"`
	Member   string          `json:"member_id"`
	Device   string          `json:"device_id"`
	Binding  string          `json:"os_user_binding_digest"`
	Action   string          `json:"action"`
	Command  json.RawMessage `json:"payload"`
	Protocol int             `json:"schema_version"`
	Expiry   string          `json:"expires_at"`
	Nonce    string          `json:"nonce"`
	Digest   *string         `json:"artifact_digest"`
	Confirm  *bool           `json:"requires_local_confirmation"`
	Revision int64           `json:"policy_revision"`
}

type TaskLease struct {
	Envelope struct {
		Payload   json.RawMessage `json:"payload"`
		Signature struct {
			Algorithm string `json:"algorithm"`
			KeyID     string `json:"key_id"`
			Digest    string `json:"payload_sha256"`
			Bytes     []byte `json:"signature_base64"`
		} `json:"signature"`
	} `json:"task"`
	Generation int    `json:"lease_generation"`
	Expiry     string `json:"lease_expires_at"`
	Renew      int    `json:"renew_after_seconds"`
}

type TaskRenewal struct {
	Generation int    `json:"lease_generation"`
	Expiry     string `json:"lease_expires_at"`
	Cancel     bool   `json:"cancel_requested"`
}

type TaskCommand struct {
	Release              string
	Scope                string
	SkillVersion         string
	Skill                string
	SupportCase          string
	Profile              string
	CompatibilityProfile string
	PaidProbe            bool
	ClientArtifact       string
	Configuration        string
	ExpectedDigest       *string
	Workspace            *string
}

// DeviceBinding uses the digest of the credential stored in the employee's
// OS credential store. A lease cannot be moved to another device enrollment.
func DeviceBinding(device, member, credentialHash string) string {
	return SHA([]byte("YUE/device-binding/v1\x00" + device + "\x00" + member + "\x00" + credentialHash))
}

// The signed nonce binds the otherwise unsigned lease metadata to the payload.
func leaseNonce(task string, generation int, expiry int64) string {
	sum := sha256.Sum256([]byte("YUE/task-lease/v1\x00" + task + "\x00" + strconv.Itoa(generation) + "\x00" + strconv.FormatInt(expiry, 10)))
	sum[6] = (sum[6] & 15) | 128
	sum[8] = (sum[8] & 63) | 128
	return uuid.UUID(sum[:16]).String()
}

func TaskTimestamp(unix int64) string { return time.Unix(unix, 0).UTC().Format(time.RFC3339) }

func SignTaskLease(ctx context.Context, t Task, binding string, command json.RawMessage, signer MessageSigner) (TaskLease, error) {
	var result TaskLease
	confirmation := t.Action != "probe" || t.ConfirmedProbe
	p := taskPayload{
		ID: t.ID, Tenant: t.Tenant, Member: t.Member, Device: t.Device, Binding: binding, Action: t.Action, Command: command,
		Protocol: TaskSchema, Expiry: TaskTimestamp(t.Expires), Nonce: leaseNonce(t.ID, t.Generation, t.LeaseUntil), Revision: t.PolicyRevision,
		Confirm: &confirmation,
	}
	if t.Digest != "" {
		p.Digest = &t.Digest
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return result, err
	}
	canonical, err := jcs.Transform(raw)
	if err != nil {
		return result, err
	}
	sig, err := signer.Sign(ctx, canonical)
	if err != nil {
		return result, err
	}
	result.Envelope.Payload = canonical
	result.Envelope.Signature.Algorithm = "Ed25519"
	result.Envelope.Signature.KeyID = SigningKeyID(signer.PublicKey())
	result.Envelope.Signature.Digest = SHA(canonical)
	result.Envelope.Signature.Bytes = sig
	result.Generation, result.Expiry, result.Renew = t.Generation, TaskTimestamp(t.LeaseUntil), RenewAfter
	return result, nil
}

func (l TaskLease) Verify(key ed25519.PublicKey, binding, device, tenant, member string, now time.Time) (Task, error) {
	var t Task
	canonical, err := jcs.Transform(l.Envelope.Payload)
	signature := l.Envelope.Signature
	if err != nil || len(key) != ed25519.PublicKeySize || signature.Algorithm != "Ed25519" || signature.KeyID != SigningKeyID(key) ||
		signature.Digest != SHA(canonical) || !ed25519.Verify(key, canonical, signature.Bytes) {
		return t, errors.New("TASK_SIGNATURE_INVALID")
	}
	var p taskPayload
	if err = decodeTaskJSON(canonical, &p); err != nil {
		return t, errors.New("TASK_CONTEXT_INVALID")
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(canonical, &fields) != nil || fields["artifact_digest"] == nil || p.Confirm == nil {
		return t, errors.New("TASK_CONTEXT_INVALID")
	}
	deadline, err := time.Parse(time.RFC3339, l.Expiry)
	expires, expErr := time.Parse(time.RFC3339, p.Expiry)
	if err != nil || expErr != nil || !deadline.After(now) || deadline.After(expires) || l.Generation < 1 || l.Renew != RenewAfter ||
		!taskUUID(p.ID) || p.Device != device || p.Tenant != tenant || p.Member != member || p.Binding != binding ||
		p.Nonce != leaseNonce(p.ID, l.Generation, deadline.Unix()) || p.Protocol != TaskSchema || p.Revision < 1 ||
		(p.Digest != nil && !IsSHA256(*p.Digest)) {
		return t, errors.New("TASK_CONTEXT_INVALID")
	}
	q, err := ParseTaskCommand(p.Action, p.Command)
	if err != nil || *p.Confirm != (p.Action != "probe" || q.PaidProbe) || (q.Workspace != nil && *q.Workspace != tenant) {
		return t, errors.New("TASK_ACTION_UNSUPPORTED")
	}
	t = Task{
		ID: p.ID, Tenant: p.Tenant, Member: p.Member, Device: p.Device, Action: p.Action, Release: q.Release, Scope: q.Scope,
		Skill: q.SkillVersion, SkillCatalogID: q.Skill, SupportCase: q.SupportCase, Profile: q.Profile, Version: p.Protocol,
		Generation: l.Generation, Expires: expires.Unix(), LeaseUntil: deadline.Unix(), PolicyRevision: p.Revision,
		ExpectedDigest: q.ExpectedDigest, CompareSkill: p.Action == "install_skill" || p.Action == "remove_managed_skill", ConfirmedProbe: q.PaidProbe,
		ClientArtifact: q.ClientArtifact, Configuration: q.Configuration,
	}
	if p.Digest != nil {
		t.Digest = *p.Digest
	}
	if (t.Release != "" || t.Configuration != "" || t.Skill != "" || t.SkillCatalogID != "") && t.Digest == "" {
		return Task{}, errors.New("TASK_CONTEXT_INVALID")
	}
	return t, nil
}

func taskUUID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id.String() == value && id != uuid.Nil
}

func decodeTaskJSON(raw []byte, dest any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dest); err != nil {
		return err
	}
	if dec.Decode(new(any)) != io.EOF {
		return errors.New("invalid JSON")
	}
	return nil
}

func ParseTaskCommand(action string, raw json.RawMessage) (TaskCommand, error) {
	var q TaskCommand
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return q, errors.New("TASK_ACTION_UNSUPPORTED")
	}
	required := func(name string, dest any) bool {
		value, exists := fields[name]
		return exists && decodeTaskJSON(value, dest) == nil
	}
	digest := func() bool {
		return required("expected_current_digest", &q.ExpectedDigest) && (q.ExpectedDigest == nil || IsSHA256(*q.ExpectedDigest))
	}
	valid := false
	switch action {
	case "probe":
		valid = len(fields) == 2 && required("compatibility_profile_id", &q.CompatibilityProfile) && taskUUID(q.CompatibilityProfile) &&
			required("run_paid_smoke_test", &q.PaidProbe) && string(fields["run_paid_smoke_test"]) != "null"
	case "install_client":
		valid = len(fields) == 2 && required("release_id", &q.Release) && taskUUID(q.Release) &&
			required("client_artifact_id", &q.ClientArtifact) && taskUUID(q.ClientArtifact)
	case "apply_config":
		valid = len(fields) == 2 && required("configuration_version_id", &q.Configuration) && taskUUID(q.Configuration) && digest()
	case "install_skill":
		valid = len(fields) == 2 && required("skill_version_id", &q.SkillVersion) && taskUUID(q.SkillVersion) && digest()
	case "remove_managed_skill":
		valid = len(fields) == 2 && required("skill_id", &q.Skill) && taskUUID(q.Skill) && digest() && q.ExpectedDigest != nil
	case "launch_client":
		var adapter string
		valid = len(fields) == 2 && required("adapter_id", &adapter) && adapter == Adapter && required("workspace_id", &q.Workspace) &&
			(q.Workspace == nil || taskUUID(*q.Workspace))
	case "collect_diagnostics":
		valid = len(fields) == 2 && required("support_case_id", &q.SupportCase) && taskUUID(q.SupportCase) &&
			required("profile", &q.Profile) && ValidDiagnosticProfile(q.Profile)
	case "apply_release":
		valid = len(fields) == 1 && required("release_id", &q.Release) && taskUUID(q.Release)
	case "rollback_managed_state":
		valid = len(fields) == 2 && required("target_release_id", &q.Release) && taskUUID(q.Release) && required("scope", &q.Scope) &&
			(q.Scope == "configuration" || q.Scope == "skills" || q.Scope == "configuration_and_skills")
	}
	if !valid {
		return q, errors.New("TASK_ACTION_UNSUPPORTED")
	}
	return q, nil
}
