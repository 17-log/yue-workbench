package management

import (
	"context"
	"database/sql"
	"net/http"
	"strconv"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/blang/semver/v4"
)

const skillActivitySchema = `
ALTER TABLE skill_versions ADD COLUMN guide_json TEXT NOT NULL DEFAULT '';
CREATE TABLE skill_activity(
	tenant TEXT NOT NULL REFERENCES tenants(id), skill TEXT NOT NULL REFERENCES skills(id),
	skill_version TEXT NOT NULL REFERENCES skill_versions(id), kind TEXT NOT NULL,
	event_key TEXT NOT NULL, feedback TEXT NOT NULL DEFAULT '', occurred INTEGER NOT NULL,
	PRIMARY KEY(tenant,skill_version,kind,event_key)
);
CREATE INDEX skill_activity_range ON skill_activity(tenant,skill,occurred);
`

const (
	skillView         = "skill_view"
	skillDetail       = "skill_detail"
	exampleCopied     = "example_copied"
	feedbackSubmitted = "feedback_submitted"
	installRequested  = "install_requested"
	updateRequested   = "update_requested"
	installVerified   = "install_verified"
	updateVerified    = "update_verified"
	rollbackVerified  = "rollback_verified"
	hostDiscovered    = "host_discovered"
	samplePassed      = "smoke_passed"
)

func skillActivityDay(t time.Time) time.Time {
	local := t.In(time.FixedZone(budgetZone, 8*3600))
	y, m, d := local.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, local.Location())
}

func recordSkillActivity(ctx context.Context, tx *sql.Tx, tenant, skill, version, kind, key string, when time.Time) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO skill_activity(tenant,skill,skill_version,kind,event_key,occurred)
		VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT(tenant,skill_version,kind,event_key) DO NOTHING`, tenant, skill, version, kind, key, when.Unix())
	return err
}

func (s *Server) portalSkillActivity(w http.ResponseWriter, r *http.Request, i Identity) error {
	var q struct {
		Kind     string `json:"kind"`
		Feedback string `json:"feedback,omitempty"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	id := r.PathValue("id")
	if !validUUID(id) {
		return invalid
	}
	switch q.Kind {
	case skillView, skillDetail, exampleCopied:
		if q.Feedback != "" {
			return invalid
		}
	case feedbackSubmitted:
		switch q.Feedback {
		case "useful", "guide", "output", "permission":
		default:
			return invalid
		}
	default:
		return invalid
	}

	// Each visible action is counted at most once per member, version and day.
	// Browser telemetry cannot report outcomes on behalf of a device.
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.lockPortal(r, tx, i); err != nil {
		return err
	}
	skill, err := visibleSkillVersion(tx, i, id)
	if err != nil {
		return err
	}
	if q.Kind == exampleCopied {
		guide, err := skill.usageGuide()
		if err != nil {
			return err
		}
		if guide == nil {
			return missingSkillGuide
		}
	}
	now := time.Now()
	key := protocol.SHA([]byte(i.Member + "\x00" + skillActivityDay(now).Format(time.DateOnly)))
	if q.Kind == feedbackSubmitted {
		_, err = tx.ExecContext(ctx, `INSERT INTO skill_activity(tenant,skill,skill_version,kind,event_key,occurred,feedback)
			VALUES($1,$2,$3,$4,$5,$6,$7) ON CONFLICT(tenant,skill_version,kind,event_key) DO UPDATE SET feedback=excluded.feedback`,
			i.Tenant, skill.ID, id, q.Kind, key, now.Unix(), q.Feedback)
	} else {
		err = recordSkillActivity(ctx, tx, i.Tenant, skill.ID, id, q.Kind, key, now)
	}
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	respond(w, 200, map[string]bool{"accepted": true})
	return nil
}

func skillVersionChange(previous, next string) string {
	if previous == "" {
		return installVerified
	}
	from, err := semver.Parse(previous)
	to, nextErr := semver.Parse(next)
	if err != nil || nextErr != nil || from.EQ(to) {
		return ""
	}
	if from.LT(to) {
		return updateVerified
	}
	return rollbackVerified
}

func enqueueSkillActivity(ctx context.Context, tx *sql.Tx, tenant, device, version, task string, started time.Time) error {
	var skill, previous, next string
	err := tx.QueryRowContext(ctx, `SELECT v.skill,v.version,COALESCE((
		SELECT prior.version FROM device_inventory_skills o JOIN skill_versions prior ON o.observed_version=prior.id
		WHERE o.device=$3 AND o.skill=v.skill AND o.present=1),'')
		FROM skill_versions v JOIN skills s ON s.id=v.skill WHERE s.tenant=$1 AND v.id=$2`,
		tenant, version, device).Scan(&skill, &next, &previous)
	if err != nil {
		return err
	}
	kind := installRequested
	switch skillVersionChange(previous, next) {
	case updateVerified:
		kind = updateRequested
	case rollbackVerified:
		// A request to an older version is not an update or a first installation.
		return nil
	}
	return recordSkillActivity(ctx, tx, tenant, skill, version, kind, task, started)
}

func deployedSkillVersions(ctx context.Context, tx *sql.Tx, device string) (map[string]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT o.skill,v.version FROM device_inventory_skills o JOIN skill_versions v ON v.id=o.observed_version
		WHERE o.device=$1 AND o.present=1`, device)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var id, version string
		if err = rows.Scan(&id, &version); err != nil {
			return nil, err
		}
		out[id] = version
	}
	return out, rows.Err()
}

func observedSkillActivity(ctx context.Context, tx *sql.Tx, i Identity, observed time.Time, entry protocol.InstallationObservation, prior, next, sample string) error {
	record := func(kind, key string) error {
		return recordSkillActivity(ctx, tx, i.Tenant, entry.Skill, *entry.Observed, kind, key, observed)
	}
	if move := skillVersionChange(prior, next); move != "" {
		if err := record(move, i.Device+":"+strconv.FormatInt(observed.UnixMicro(), 10)); err != nil {
			return err
		}
	}
	if entry.Discovered == "yes" {
		if err := record(hostDiscovered, i.Device); err != nil {
			return err
		}
	}
	if sample != "" {
		return record(samplePassed, sample)
	}
	return nil
}
