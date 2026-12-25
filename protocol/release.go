package protocol

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

const releaseSignatureDomain = "YUE/release/v1\x00"
const ReleaseSchema = 1

type Artifact struct {
	ID            string `json:"id"`
	Kind          string `json:"kind"`
	Version       string `json:"version"`
	SHA256        string `json:"sha256"`
	Size          int64  `json:"size_bytes"`
	Status        string `json:"status"`
	RecordVersion int64  `json:"record_version"`
}

type OSSupport struct {
	OS     string   `json:"os"`
	Arch   string   `json:"arch"`
	Builds []string `json:"approved_builds"`
}

func (s OSSupport) Matches(os, arch, build string) bool {
	return s.OS == os && s.Arch == arch && slices.Contains(s.Builds, build)
}

type AdapterVersion struct {
	ID      string `json:"adapter_id"`
	Version string `json:"version"`
}

type ReleaseDeployer struct {
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	Artifact string `json:"deployer_artifact_id"`
}

type ReleaseSpec struct {
	Version        string            `json:"version"`
	Deployer       string            `json:"deployer_artifact_id,omitempty"`
	Deployers      []ReleaseDeployer `json:"deployer_artifacts,omitempty"`
	Adapters       []AdapterVersion  `json:"adapter_versions"`
	Clients        []string          `json:"client_artifact_ids"`
	Support        []OSSupport       `json:"os_support"`
	ConfigSchema   int               `json:"configuration_schema_version"`
	ConfigArtifact string            `json:"configuration_artifact_id"`
	Skills         []string          `json:"locked_skill_version_ids"`
	Dependencies   []string          `json:"dependency_artifact_ids"`
	Reports        []string          `json:"test_report_ids"`
	Issues         []string          `json:"known_issues"`
	Recovery       string            `json:"recovery_strategy"`
	Reason         string            `json:"reason"`
}

func (s ReleaseSpec) DeployerFor(os, arch string) string {
	if len(s.Deployers) == 0 {
		return s.Deployer
	}
	for _, deployer := range s.Deployers {
		if deployer.OS == os && deployer.Arch == arch {
			return deployer.Artifact
		}
	}
	return ""
}

type ReleaseRuntime struct {
	OS       string   `json:"os"`
	Arch     string   `json:"arch"`
	Artifact Artifact `json:"artifact"`
}

type ReleaseSkill struct {
	ID      string `json:"id"`
	Digest  string `json:"archive_sha256"`
	Name    string `json:"display_name,omitempty"`
	Version string `json:"version,omitempty"`
	Bytes   int64  `json:"archive_size_bytes,omitempty"`
}

const (
	ReleaseModeProduction = "production"
	ReleaseModeDemo       = "demonstration"
)

type ReleaseManifest struct {
	Schema     int              `json:"schema_version"`
	ID         string           `json:"release_id"`
	Tenant     string           `json:"tenant_id"`
	Created    string           `json:"created_at"`
	Model      string           `json:"model"`
	Price      string           `json:"price_version"`
	Mode       string           `json:"release_mode,omitempty"`
	Spec       ReleaseSpec      `json:"release"`
	Components []Artifact       `json:"components"`
	Runtimes   []ReleaseRuntime `json:"runtimes"`
	Skills     []ReleaseSkill   `json:"skills"`
}

func (m ReleaseManifest) DeployerFor(os, arch string) Artifact {
	id := m.Spec.DeployerFor(os, arch)
	if id != "" {
		for _, artifact := range m.Components {
			if artifact.ID == id {
				return artifact
			}
		}
	}
	return Artifact{}
}

type SignedRelease struct {
	Manifest  json.RawMessage `json:"manifest"`
	Signature []byte          `json:"signature"`
}

func SignRelease(ctx context.Context, manifest ReleaseManifest, signer MessageSigner) (SignedRelease, error) {
	raw, err := json.Marshal(manifest)
	if err != nil {
		return SignedRelease{}, err
	}
	sig, err := signer.Sign(ctx, append([]byte(releaseSignatureDomain), raw...))
	return SignedRelease{raw, sig}, err
}

func (s SignedRelease) Verify(key ed25519.PublicKey, tenant, id, digest string) (ReleaseManifest, error) {
	return s.VerifyWithKeys([]ed25519.PublicKey{key}, tenant, id, digest)
}

func (s SignedRelease) VerifyWithKeys(keys []ed25519.PublicKey, tenant, id, digest string) (ReleaseManifest, error) {
	var manifest ReleaseManifest
	payload := append([]byte(releaseSignatureDomain), s.Manifest...)
	if SHA(s.Manifest) != digest || !slices.ContainsFunc(keys, func(key ed25519.PublicKey) bool {
		return len(key) == ed25519.PublicKeySize && ed25519.Verify(key, payload, s.Signature)
	}) {
		return manifest, errors.New("RELEASE_SIGNATURE_INVALID")
	}
	if err := json.Unmarshal(s.Manifest, &manifest); err != nil {
		return manifest, errors.New("RELEASE_MANIFEST_INVALID")
	}
	if manifest.Schema != ReleaseSchema || manifest.Tenant != tenant || !taskUUID(manifest.ID) || (id != "" && manifest.ID != id) {
		return manifest, errors.New("RELEASE_CONTEXT_INVALID")
	}
	if manifest.Mode != "" && manifest.Mode != ReleaseModeProduction && manifest.Mode != ReleaseModeDemo {
		return manifest, errors.New("RELEASE_MANIFEST_INVALID")
	}
	return manifest, nil
}

type ManagedConfiguration struct {
	Schema    int    `json:"schema_version"`
	Adapter   string `json:"adapter_id"`
	Model     string `json:"model"`
	Sandbox   string `json:"sandbox_mode"`
	Reasoning string `json:"reasoning_effort,omitempty"`
}

func (c ManagedConfiguration) Valid() bool {
	if c.Schema != 1 || c.Adapter != Adapter || c.Model == "" || len(c.Model) > 128 ||
		(c.Sandbox != "workspace-write" && c.Sandbox != "read-only") {
		return false
	}
	switch c.Reasoning {
	case "", "low", "medium", "high":
		return true
	default:
		return false
	}
}

type CompatibilityEvidence struct {
	Schema       int         `json:"schema_version"`
	Kind         string      `json:"kind"`
	Synthetic    bool        `json:"synthetic,omitempty"`
	Outcome      string      `json:"outcome"`
	Reference    string      `json:"evidence_reference"`
	Model        string      `json:"model"`
	Price        string      `json:"price_version"`
	ArtifactSHAs []string    `json:"verified_artifact_sha256"`
	Support      []OSSupport `json:"os_support"`
	Checks       []string    `json:"checks"`
	ReleaseID    string      `json:"release_id,omitempty"`
	RolloutID    string      `json:"rollout_id,omitempty"`
	Incident     string      `json:"incident_id,omitempty"`
}

func IsSHA256(value string) bool {
	if len(value) != 64 || value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}
