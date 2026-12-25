package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
	"github.com/pelletier/go-toml/v2"
)

func (a *Agent) releaseArchive(ctx context.Context, t protocol.Task, artifact protocol.Artifact, token string) (io.ReadCloser, error) {
	var ticket struct {
		ID       string    `json:"ticket_id"`
		Artifact string    `json:"artifact_id"`
		URL      string    `json:"archive_url"`
		Digest   string    `json:"archive_sha256"`
		Expiry   time.Time `json:"expires_at"`
	}
	path := "/api/v1/artifacts/" + artifact.ID + "/download-ticket?generation=" + strconv.Itoa(t.Generation)
	_, err := a.call(ctx, "POST", path, token, map[string]string{"purpose": "install", "device_id": t.Device, "task_id": t.ID}, &ticket)
	if err != nil {
		return nil, err
	}
	id, err := uuid.Parse(ticket.ID)
	if err != nil || id.String() != ticket.ID {
		return nil, errors.New("ARTIFACT_TICKET_INVALID")
	}
	expectedURL := a.State.Portal + "/artifact-download/" + id.String() + "/archive"
	if ticket.Artifact != artifact.ID || ticket.URL != expectedURL || ticket.Digest != artifact.SHA256 || !ticket.Expiry.After(time.Now()) {
		return nil, errors.New("ARTIFACT_TICKET_INVALID")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, expectedURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := *a.Client
	client.Timeout = 12 * time.Minute
	return archiveResponse(&client, req, artifact.Size)
}

func (a *Agent) verifyReleaseArtifact(ctx context.Context, t protocol.Task, artifact protocol.Artifact, token string, out io.Writer) error {
	if artifact.Size < 1 || artifact.Size > 512<<20 || !protocol.IsSHA256(artifact.SHA256) {
		return errors.New("RELEASE_MANIFEST_INVALID")
	}
	reader, err := a.releaseArchive(ctx, t, artifact, token)
	if err != nil {
		return err
	}
	defer reader.Close()
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(out, hash), io.LimitReader(reader, artifact.Size+1))
	if err != nil {
		return err
	}
	if size != artifact.Size || hex.EncodeToString(hash.Sum(nil)) != artifact.SHA256 {
		return errors.New("ARTIFACT_DIGEST_INVALID")
	}
	return nil
}

func (a *Agent) verifiedReleasePlan(ctx context.Context, t protocol.Task, p Policy, token string) (protocol.ReleaseManifest, error) {
	var signed protocol.SignedRelease
	planPath := "/api/v1/tasks/" + t.ID + "/release-plan?generation=" + strconv.Itoa(t.Generation)
	if _, err := a.call(ctx, "GET", planPath, token, nil, &signed); err != nil {
		return protocol.ReleaseManifest{}, err
	}
	return signed.VerifyWithKeys(p.archiveKeys(), t.Tenant, t.Release, t.Digest)
}

func (a *Agent) applyRelease(ctx context.Context, t protocol.Task, plan preparedRelease, token string, boundary func() error, phase func(string) error) error {
	m, p := plan.manifest, plan.policy
	if plan.probeOnly {
		return a.validateSample(ctx, t.ID, m.Model, false)
	}
	var err error
	if plan.config != nil {
		if err = a.checkConfigurationSnapshot(*plan.config); err != nil {
			return err
		}
	}
	if (plan.reuseRuntime || plan.runtime.ID == "") && a.version(ctx) != protocol.Codex {
		return errors.New("RELEASE_RUNTIME_CHANGED: 已核对的运行包在确认前发生变化")
	}
	if t.Configuration != "" {
		if err = phase("configuring"); err != nil {
			return err
		}
		if err = a.applyConfiguration(p.Gateway, *plan.config, boundary); err != nil {
			return err
		}
		if a.State.Release == m.ID {
			if err = a.recordReleaseConfig(); err != nil {
				return err
			}
		} else {
			a.State.Release, a.State.ReleaseConfigSHA, a.State.ReleaseSettingsSHA = "", "", ""
		}
		a.State.Result = protocol.Validation{Installed: "passed"}
		a.State.Verification = protocol.ValidationLayers{Installation: observedLayer("passed", "")}
		a.State.LastSample = ""
		a.State.ManagedSandbox = p.Configuration.Sandbox
		return a.save()
	}
	for _, dependency := range plan.dependencies {
		if err = a.verifyReleaseArtifact(ctx, t, dependency, token, io.Discard); err != nil {
			return err
		}
	}
	if err = boundary(); err != nil {
		return err
	}
	if plan.reuseRuntime {
		if err = phase("reusing_runtime"); err != nil {
			return err
		}
		if t.Action == "install_client" {
			return nil
		}
	}
	a.State.Release = ""
	a.State.ReleaseConfigSHA, a.State.ReleaseSettingsSHA = "", ""
	a.State.Result = protocol.Validation{}
	a.State.Verification = protocol.ValidationLayers{}
	a.State.LastSample = ""
	if err = a.save(); err != nil {
		return err
	}
	if plan.runtime.ID != "" && !plan.reuseRuntime {
		err = a.installRuntime(ctx, plan.runtimePin, func(ctx context.Context) (io.ReadCloser, error) {
			return a.releaseArchive(ctx, t, plan.runtime, token)
		}, boundary, phase)
		if err != nil {
			return err
		}
	}
	a.State.Result.Installed = "passed"
	a.State.Verification.Installation = observedLayer("passed", "")
	if plan.config != nil {
		if err = phase("configuring"); err != nil {
			return err
		}
		if err = a.applyConfiguration(p.Gateway, *plan.config, boundary); err != nil {
			return err
		}
		a.State.ManagedSandbox = p.Configuration.Sandbox
		if err = a.save(); err != nil {
			return err
		}
	}
	if plan.skills {
		next := make([]string, 0, len(m.Skills))

		for _, skill := range m.Skills {
			next = append(next, skill.ID)
			step := t
			step.Skill, step.Digest = skill.ID, skill.Digest
			if err = a.activate(ctx, step, p, token, boundary); err != nil {
				return err
			}
			if !slices.Contains(a.State.ReleaseSkills, skill.ID) {
				a.State.ReleaseSkills = append(a.State.ReleaseSkills, skill.ID)
				if err = a.save(); err != nil {
					return err
				}
			}
		}
		for _, old := range plan.removedSkills {
			if err = a.removeSkill(old, t.ID+"-"+old, boundary); err != nil {
				return err
			}
		}
		a.State.ReleaseSkills = next
	}
	if err = boundary(); err != nil {
		return err
	}
	if plan.config != nil && plan.skills {
		if err = a.recordReleaseConfig(); err != nil {
			return err
		}
		a.State.Release = m.ID
	}
	return nil
}

func releaseSettingsDigest(raw []byte) (string, error) {
	doc, err := decodeConfig(raw)
	if err != nil {
		return "", err
	}
	// Codex sets this session UI flag during first launch. Model, provider,
	// sandbox, project trust and the other configuration fields stay in scope.
	if tui, ok := doc["tui"].(map[string]any); ok {
		if _, writtenByCodex := tui["screen_reader_detection_done"].(bool); writtenByCodex {
			delete(tui, "screen_reader_detection_done")
		}
		if len(tui) == 0 {
			delete(doc, "tui")
		}
	}
	settings, err := toml.Marshal(doc)
	if err != nil {
		return "", err
	}
	return protocol.SHA(settings), nil
}

func (a *Agent) recordReleaseConfig() error {
	raw, err := atomRead(filepath.Join(a.codexHome(), "config.toml"))
	if err != nil || len(raw) == 0 {
		return errors.New("RELEASE_CONFIGURATION_INVALID")
	}
	settings, err := releaseSettingsDigest(raw)
	if err != nil {
		return errors.New("RELEASE_CONFIGURATION_INVALID")
	}
	a.State.ReleaseConfigSHA, a.State.ReleaseSettingsSHA = protocol.SHA(raw), settings
	return nil
}

func (a *Agent) observedRelease(client string, skills []installRecord) string {
	if a.State.Release == "" || client != protocol.Codex {
		return ""
	}
	config, err := atomRead(filepath.Join(a.codexHome(), "config.toml"))
	if err != nil || len(config) == 0 {
		return ""
	}
	settings, err := releaseSettingsDigest(config)
	if err != nil {
		return ""
	}
	if a.State.ReleaseSettingsSHA == "" {
		if protocol.SHA(config) != a.State.ReleaseConfigSHA {
			return ""
		}
		a.State.ReleaseSettingsSHA = settings
	}
	if a.State.ReleaseSettingsSHA != settings {
		return ""
	}
	verified := 0
	for _, skill := range skills {
		if slices.Contains(a.State.ReleaseSkills, skill.ID) {
			verified++
		}
	}
	if verified != len(a.State.ReleaseSkills) {
		return ""
	}
	return a.State.Release
}
