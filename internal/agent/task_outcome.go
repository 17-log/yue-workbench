package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/17-log/yue-workbench/protocol"
)

type taskOutcome struct {
	Runtime string
	Config  string
	Skills  []taskSkillOutcome
	Removed []string
	Sample  string
}

type taskSkillOutcome struct {
	Slug, ID, Digest string
}

func taskTarget(t protocol.Task) string {
	// Signer rotation, policy refresh and a new lease may occur across deliveries.
	t.TrustSequence, t.Generation, t.LeaseUntil, t.PolicyRevision, t.LastEventSequence = 0, 0, 0, 0, 0
	bound, _ := json.Marshal(struct {
		Task                           protocol.Task
		Expected                       *string
		Compare, PaidProbe             bool
		SkillCatalog, Artifact, Config string
	}{t, t.ExpectedDigest, t.CompareSkill, t.ConfirmedProbe, t.SkillCatalogID, t.ClientArtifact, t.Configuration})
	return protocol.SHA(bound)
}

func (a *Agent) managedTaskConfig() (string, error) {
	raw, err := atomRead(filepath.Join(a.codexHome(), "config.toml"))
	if err != nil {
		return "", err
	}
	if len(raw) == 0 {
		return "", os.ErrNotExist
	}
	doc, err := decodeConfig(raw)
	if err != nil {
		return "", err
	}
	fields := make(map[string]string, len(managedConfigLeaves))
	for _, field := range managedConfigLeaves {
		value, err := configLeaf(doc, field)
		if err != nil {
			return "", err
		}
		fields[field] = value
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		return "", err
	}
	return protocol.SHA(encoded), nil
}

func (a *Agent) collectTaskOutcome(t protocol.Task) (*taskOutcome, error) {
	out := &taskOutcome{}
	var config, skills bool
	var selected []string
	switch t.Action {
	case "install_client":
		out.Runtime = protocol.Codex
		config = t.ClientArtifact == ""
	case "apply_config":
		config = true
	case "apply_release":
		out.Runtime, config, skills = protocol.Codex, true, true
		selected = a.State.ReleaseSkills
	case "rollback_managed_state":
		if t.Release == "" {
			selected, skills = []string{t.Skill}, true
		} else {
			config = t.Scope == "configuration" || t.Scope == "configuration_and_skills"
			skills = t.Scope == "skills" || t.Scope == "configuration_and_skills"
			selected = a.State.ReleaseSkills
		}
	case "install_skill":
		selected, skills = []string{t.Skill}, true
	case "remove_managed_skill":
		skills = true
	case "validate_sample", "probe":
		if t.Action == "validate_sample" || t.ConfirmedProbe {
			out.Sample = t.ID
			if a.State.Sample.Run != out.Sample || !a.currentSample(a.sampleConfigDigest()) {
				return nil, errTaskOutcomeChanged
			}
		}
	default:
		return nil, nil
	}
	if config {
		digest, err := a.managedTaskConfig()
		if err != nil {
			return nil, err
		}
		out.Config = digest
	}
	if len(selected) > 0 && skills {
		installed, err := a.scanManagedSkills()
		if err != nil {
			return nil, err
		}
		for _, id := range selected {
			index := slices.IndexFunc(installed, func(rec installRecord) bool { return rec.ID == id })
			if index < 0 {
				return nil, errTaskOutcomeChanged
			}
			rec := installed[index]
			if id == t.Skill && rec.Manifest.Digest != t.Digest {
				return nil, errTaskOutcomeChanged
			}
			out.Skills = append(out.Skills, taskSkillOutcome{rec.Manifest.Slug, id, rec.Manifest.Digest})
		}
	}
	if skills {
		// The same task may have retired skills from an older approved release.
		dir := a.skillBackupDir()
		entries, err := readCleanupDirectory(dir)
		if err != nil {
			return nil, err
		}
		prefix := skillDisabledPrefix + t.ID
		for _, entry := range entries {
			name := entry.Name()
			if name != prefix+".json" && !strings.HasPrefix(name, prefix+"-") {
				continue
			}
			var rec installRecord
			if err := readCleanupRecord(filepath.Join(dir, name), &rec); err != nil {
				return nil, err
			}
			if !a.validInstallRecord(rec.Manifest.Slug, &rec) {
				return nil, errTaskOutcomeChanged
			}
			out.Removed = append(out.Removed, rec.Manifest.Slug)
		}
	}
	return out, nil
}

var errTaskOutcomeChanged = errors.New(protocol.TaskOutcomeChanged)

func (a *Agent) verifyTaskOutcome(ctx context.Context, proof *taskOutcome) error {
	if proof == nil {
		return nil
	}
	if proof.Runtime != "" && (proof.Runtime != protocol.Codex || a.checkRuntime(ctx) != nil) {
		return errTaskOutcomeChanged
	}
	if proof.Config != "" {
		digest, err := a.managedTaskConfig()
		if err != nil || proof.Config != digest {
			return errTaskOutcomeChanged
		}
	}
	for _, skill := range proof.Skills {
		if len(skill.Slug) > 64 || !filepath.IsLocal(skill.Slug) || !skillSlug.MatchString(skill.Slug) {
			return errTaskOutcomeChanged
		}
		rec, err := a.foundRecord(skill.Slug)
		if err != nil || rec == nil || !a.validInstallRecord(skill.Slug, rec) || rec.ID != skill.ID ||
			rec.Manifest.Digest != skill.Digest || checkDir(a.installedDir(skill.Slug), rec) != nil {
			return errTaskOutcomeChanged
		}
	}
	for _, slug := range proof.Removed {
		if len(slug) > 64 || !filepath.IsLocal(slug) || !skillSlug.MatchString(slug) {
			return errTaskOutcomeChanged
		}
		if _, err := os.Lstat(a.installedDir(slug)); !errors.Is(err, os.ErrNotExist) {
			return errTaskOutcomeChanged
		}
		if _, err := os.Lstat(a.skillFile(slug)); !errors.Is(err, os.ErrNotExist) {
			return errTaskOutcomeChanged
		}
	}
	if proof.Sample != "" && (a.State.Sample.Run != proof.Sample || !a.currentSample(a.sampleConfigDigest())) {
		return errTaskOutcomeChanged
	}
	return ctx.Err()
}
