package management

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
)

const inventorySchema = `
CREATE TABLE device_inventory_state(
	device TEXT PRIMARY KEY REFERENCES devices(id),observed_at INTEGER NOT NULL,snapshot TEXT NOT NULL
);
CREATE TABLE device_inventory_skills(
	device TEXT NOT NULL REFERENCES devices(id),skill TEXT NOT NULL REFERENCES skills(id),
	observed_version TEXT NOT NULL REFERENCES skill_versions(id),digest TEXT NOT NULL,
	observed_at INTEGER NOT NULL,present INTEGER NOT NULL,
	PRIMARY KEY(device,skill)
);
`

const skillEvidenceSchema = ledger.SampleSkillSchema + `
ALTER TABLE device_inventory_skills ADD COLUMN host_discovered TEXT NOT NULL DEFAULT 'unknown';
ALTER TABLE device_inventory_skills ADD COLUMN smoke_verified TEXT NOT NULL DEFAULT 'unknown';
ALTER TABLE device_inventory_skills ADD COLUMN evidence_type TEXT NOT NULL DEFAULT 'none';
ALTER TABLE device_inventory_skills ADD COLUMN verified_at TEXT NOT NULL DEFAULT '';
`

func (s *Server) reportInventory(w http.ResponseWriter, r *http.Request, i Identity) error {
	var q protocol.InventoryInput
	if err := decode(w, r, &q); err != nil {
		return err
	}
	observed, err := time.Parse(time.RFC3339Nano, q.ObservedAt)
	now := time.Now()
	if err != nil || !strings.HasSuffix(q.ObservedAt, "Z") || observed.Before(now.Add(-10*time.Minute)) ||
		observed.After(now.Add(2*time.Minute)) || q.Skills == nil || len(q.Skills) > 500 {
		return invalid
	}
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.lockDevice(r, tx, i); err != nil {
		return err
	}
	stamp := observed.UnixMicro()
	digest := protocol.SHA([]byte(j(q)))
	var last int64
	var lastDigest string
	err = tx.QueryRow("SELECT observed_at,snapshot FROM device_inventory_state WHERE device=$1", i.Device).Scan(&last, &lastDigest)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	ack := map[string]any{"accepted": true, "trace_id": w.Header().Get("X-Request-Id")}
	if stamp < last || stamp == last && digest != lastDigest {
		return conflict
	}
	if stamp == last {
		respond(w, 200, ack)
		return nil
	}
	previous, err := deployedSkillVersions(ctx, tx, i.Device)
	if err != nil {
		return err
	}
	if _, err = tx.Exec("UPDATE device_inventory_skills SET present=0 WHERE device=$1 AND present=1", i.Device); err != nil {
		return err
	}
	seen := make(map[string]bool, len(q.Skills))
	for _, entry := range q.Skills {
		// Inventory is a local observation. Desired and applied versions
		// remain within the task workflows.
		if entry.Device != i.Device || !validUUID(entry.Skill) || seen[entry.Skill] || entry.Observed == nil || !validUUID(*entry.Observed) ||
			entry.Digest == nil || !protocol.IsSHA256(*entry.Digest) ||
			entry.Applied != nil || entry.Desired != nil || entry.LastTask != nil || !validSkillEvidence(entry, observed) ||
			(entry.SampleRun != nil && (!validUUID(*entry.SampleRun) || entry.Smoke != "passed")) {
			return invalid
		}
		seen[entry.Skill] = true
		var signed []byte
		var slug, state, version string
		var system bool
		err = tx.QueryRow(`SELECT v.manifest,s.slug,v.state,v.version,m.role='system' FROM skill_versions v JOIN skills s ON s.id=v.skill
			JOIN members m ON m.id=v.author AND m.tenant=s.tenant
			WHERE s.tenant=$1 AND s.id=$2 AND v.id=$3 AND v.state IN ('published','revoked')`, i.Tenant, entry.Skill, *entry.Observed).Scan(&signed, &slug, &state, &version, &system)
		if err != nil {
			return err
		}
		var manifest struct {
			Digest string  `json:"archive_sha256"`
			Smoke  *string `json:"smoke_test_id"`
		}
		if err = json.Unmarshal(signed, &manifest); err != nil {
			return err
		}
		if manifest.Digest != *entry.Digest {
			return conflict
		}
		var verifiedSample string
		if entry.Smoke == "passed" && state == "published" {
			if entry.SampleRun == nil && !protocol.MeetingSmoke(slug, manifest.Smoke) ||
				entry.SampleRun != nil && !documentSmokeApproved(slug, version, manifest.Smoke, system) {
				return invalid
			}
			verifiedSample, err = settledSkillSample(r, tx, i, *entry.Observed, entry.SampleRun)
			if err != nil {
				return err
			}
			if verifiedSample == "" {
				entry.Smoke = "unknown"
				entry.Verified = &q.ObservedAt
			}
		}
		if state == "revoked" {
			entry.Discovered, entry.Smoke, entry.Evidence, entry.Verified = "unknown", "unknown", "none", nil
		}
		verified := ""
		if entry.Verified != nil {
			verified = *entry.Verified
		}
		if _, err = tx.Exec(`INSERT INTO device_inventory_skills(device,skill,observed_version,digest,observed_at,present,
			host_discovered,smoke_verified,evidence_type,verified_at) VALUES($1,$2,$3,$4,$5,1,$6,$7,$8,$9)
			ON CONFLICT(device,skill) DO UPDATE SET observed_version=excluded.observed_version,digest=excluded.digest,
				observed_at=excluded.observed_at,present=1,host_discovered=excluded.host_discovered,
				smoke_verified=excluded.smoke_verified,evidence_type=excluded.evidence_type,verified_at=excluded.verified_at`,
			i.Device, entry.Skill, *entry.Observed, *entry.Digest, observed.Unix(), entry.Discovered, entry.Smoke, entry.Evidence, verified); err != nil {
			return err
		}
		if state == "published" {
			if err = observedSkillActivity(ctx, tx, i, observed, entry, previous[entry.Skill], version, verifiedSample); err != nil {
				return err
			}
		}
	}
	if err = pruneSkillDiscovery(ctx, tx, i.Device, now.Unix()); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO device_inventory_state(device,observed_at,snapshot) VALUES($1,$2,$3)
		ON CONFLICT(device) DO UPDATE SET observed_at=excluded.observed_at,snapshot=excluded.snapshot`, i.Device, stamp, digest); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	respond(w, 200, ack)
	return nil
}

func validSkillEvidence(entry protocol.InstallationObservation, observed time.Time) bool {
	if entry.Discovered == "unknown" {
		return entry.Smoke == "unknown" && entry.Evidence == "none" && entry.Verified == nil
	}
	if (entry.Discovered != "yes" && entry.Discovered != "no") || entry.Evidence != "automatic" || entry.Verified == nil ||
		(entry.Smoke != "unknown" && !(entry.Smoke == "passed" && entry.Discovered == "yes")) {
		return false
	}
	stamp, ok := protocol.ParseWireTime(*entry.Verified)
	return ok && !stamp.After(observed)
}

func settledSkillSample(r *http.Request, tx *sql.Tx, i Identity, version string, sampleRun *string) (string, error) {
	var run string
	minimum := 1
	if sampleRun != nil {
		run, minimum = *sampleRun, 3
	} else {
		var raw string
		if err := tx.QueryRowContext(r.Context(), "SELECT observed_sample_run,validation FROM devices WHERE id=$1", i.Device).Scan(&run, &raw); err != nil {
			return "", err
		}
		var v protocol.Validation
		if run == "" || json.Unmarshal([]byte(raw), &v) != nil || !v.Passed() {
			return "", nil
		}
	}
	var matched bool
	err := tx.QueryRowContext(r.Context(), `SELECT COUNT(*)>=$5 AND COUNT(DISTINCT route)=1 AND COUNT(*)=COUNT(CASE
		WHEN state='settled' AND amount IS NOT NULL AND sample_skill_version=$4 AND desktop_sample=0 THEN 1 END)
		FROM usage_requests WHERE tenant=$1 AND device=$2 AND sample_run=$3 AND sample_run<>''`,
		i.Tenant, i.Device, run, version, minimum).Scan(&matched)
	if err != nil || !matched {
		return "", err
	}
	return run, nil
}
