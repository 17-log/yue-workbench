package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func (a *Agent) scanManagedSkills() ([]installRecord, error) {
	entries, err := os.ReadDir(filepath.Dir(a.skillFile("inventory")))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var found []installRecord
	for _, entry := range entries {
		slug, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || entry.IsDir() {
			continue
		}
		rec, err := a.foundRecord(slug)
		if err != nil || rec == nil || rec.Manifest.Tenant != a.State.Tenant || rec.Manifest.Slug != slug {
			continue
		}
		skill, err := uuid.Parse(rec.Manifest.Skill)
		if err != nil || skill.String() != rec.Manifest.Skill || !protocol.IsSHA256(rec.Manifest.Digest) {
			continue
		}
		if err = checkDir(a.installedDir(slug), rec); err == nil {
			found = append(found, *rec)
		}
	}
	return found, nil
}

func (a *Agent) reportInventory(ctx context.Context, token string, found []installRecord, runtimeVerified, sampleCurrent, documentCurrent bool) error {
	var discovery hostSkillList
	if runtimeVerified && len(found) > 0 {
		discovery, _ = a.hostSkills(ctx, a.workspace())
	}
	observed := protocol.WireTime(time.Now())
	report := protocol.InventoryInput{ObservedAt: observed,
		Skills: make([]protocol.InstallationObservation, 0, len(found))}
	for _, rec := range found {
		entry := protocol.InstallationObservation{Device: a.State.Device, Skill: rec.Manifest.Skill,
			Observed: &rec.ID, Digest: &rec.Manifest.Digest, Discovered: "unknown", Smoke: "unknown", Evidence: "none"}
		entry.Discovered = discovery.discovered(rec.Manifest.Slug, filepath.Join(a.installedDir(rec.Manifest.Slug), rec.Manifest.Entry))
		if entry.Discovered != "unknown" {
			entry.Evidence, entry.Verified = "automatic", &observed
		}
		if entry.Discovered == "yes" && sampleCurrent && a.State.Result.Business == "passed" && a.State.Verification.Business.VerifiedAt != nil &&
			protocol.MeetingSmoke(rec.Manifest.Slug, rec.Manifest.Smoke) && rec.ID == a.State.Sample.SkillVersion && rec.Manifest.Digest == a.State.Sample.SkillDigest {
			entry.Smoke, entry.Verified = "passed", a.State.Verification.Business.VerifiedAt
		}
		if document := a.State.DocumentSample; entry.Discovered == "yes" && documentCurrent && document != nil && document.VerifiedAt != "" &&
			rec.Manifest.Slug == protocol.DocumentDigestSkillSlug && rec.ID == document.Proof.SkillVersion && rec.Manifest.Digest == document.Proof.SkillDigest {
			entry.Smoke, entry.Verified, entry.SampleRun = "passed", &document.VerifiedAt, &document.Proof.Run
		}
		report.Skills = append(report.Skills, entry)
	}
	status, err := a.call(ctx, "POST", a.devicePath()+"/inventory", token, report, nil)
	if status == 404 {
		return nil
	}
	return err
}
