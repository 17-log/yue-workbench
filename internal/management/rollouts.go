package management

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

type rolloutRecord struct {
	ID                string `json:"id"`
	Release           string `json:"release_id"`
	Stage             string `json:"stage"`
	Status            string `json:"status"`
	Target            int    `json:"target_count"`
	Queued            int    `json:"queued_count"`
	Succeeded         int    `json:"succeeded_count"`
	CLIVerified       int    `json:"cli_verified_count"`
	Failed            int    `json:"failed_count"`
	Blocked           int    `json:"blocked_count"`
	Version           int64  `json:"version"`
	Created           string `json:"created_at"`
	VerifiedCompleted string `json:"verified_completed_at,omitempty"`
}

type rolloutDesktopEnvironment struct {
	Environment string `json:"environment"`
	Witnessed   bool   `json:"witnessed"`
}

func (ro rolloutRecord) requiresDesktopWitness() bool {
	return ro.Stage == "customer_pilot" || ro.Stage == "twenty_percent" || ro.Stage == "full"
}

type rolloutIncident struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
}

type deploymentTarget struct {
	id, member, department, os, arch, build, agent string
	installerSHA256, installerVersion              string
	appliedRelease, desiredRelease                 string
}

const deployerDownloadColumns = `COALESCE(u.sha256,d.enrollment_installer_sha256),COALESCE(u.agent_version,d.enrollment_installer_version)`
const deployerDownloadJoin = `LEFT JOIN device_upgrade_downloads u ON u.device=d.id AND u.tenant=d.tenant AND u.agent_version=d.agent`

var rolloutGate = fault{409, "ROLLOUT_GATE_NOT_MET", "设备范围、阶段运行时间或验收证据未达到灰度门槛"}
var rolloutDesktopGate = fault{409, "ROLLOUT_DESKTOP_WITNESS_REQUIRED", "请先在待见证的系统环境中完成本发布版本的桌面验收，由企业管理员独立复核"}
var releaseTargetModelDenied = fault{409, "RELEASE_TARGET_MODEL_DENIED", "此设备的成员没有发布模型权限，请由企业管理员核对成员授权"}
var releaseInstallerMismatch = fault{409, protocol.ReleaseEnrollmentInstallerMismatch, "设备绑定时记录的门户安装包与目标发布不一致，请核对安装包摘要和设备范围"}

type rolloutQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// The environment is the immutable one assigned to the rollout. A device that
// moved to a different build or rolled back cannot witness this release there.
const rolloutEnvironmentCurrent = `m.active=1 AND d.release_verified_at>0 AND d.revoked=0
	AND rt.environment=d.os||'/'||d.arch||'/'||d.build`

const rolloutCurrentCLI = rolloutEnvironmentCurrent + ` AND d.observed_release=$3 AND d.expires>$2`

const rolloutCurrentDesktop = rolloutCurrentCLI + `
	AND e.release_id=$3 AND e.state='approved' AND e.reviewed>0 AND e.reviewer<>'' AND e.reviewer<>e.member
	AND ` + desktopEvidenceCurrent

func readRollout(ctx context.Context, db queryer, tenant, id string) (rolloutRecord, error) {
	var ro rolloutRecord
	var created, completed int64
	now := time.Now().Unix()
	err := db.QueryRowContext(ctx, `SELECT r.id,r.release_id,r.stage,r.state,r.version,r.created,r.verified_completed,
		COUNT(t.id),
		COUNT(CASE WHEN t.status IN ('queued','leased','running','waiting_user') AND t.expires>$3 THEN 1 END),
		COUNT(CASE WHEN t.status='succeeded' THEN 1 END),
		COUNT(CASE WHEN t.status='succeeded' AND `+rolloutEnvironmentCurrent+`
			AND d.observed_release=r.release_id AND d.expires>$3 THEN 1 END),
		COUNT(CASE WHEN t.status='failed' THEN 1 END),
		COUNT(CASE WHEN t.status='canceled' OR (t.status IN ('queued','leased','running','waiting_user') AND t.expires<=$3) THEN 1 END)
		FROM rollouts r LEFT JOIN rollout_targets rt ON rt.rollout=r.id LEFT JOIN tasks t ON t.id=rt.task
		LEFT JOIN devices d ON d.id=rt.device AND d.tenant=r.tenant LEFT JOIN members m ON m.id=d.member
		WHERE r.tenant=$1 AND r.id=$2 GROUP BY r.id,r.release_id,r.stage,r.state,r.version,r.created,r.verified_completed`,
		tenant, id, now).Scan(&ro.ID, &ro.Release, &ro.Stage, &ro.Status, &ro.Version, &created, &completed,
		&ro.Target, &ro.Queued, &ro.Succeeded, &ro.CLIVerified, &ro.Failed, &ro.Blocked)
	ro.Created = at(created)
	if completed > 0 {
		ro.VerifiedCompleted = at(completed)
	}
	return ro, err
}

func (s *Server) getRollout(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.ReleaseOperator() {
		return denied
	}
	ctx := r.Context()
	tx, err := s.usageReadTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ro, err := readRollout(ctx, tx, i.Tenant, r.PathValue("id"))
	if err != nil {
		return err
	}
	detail := struct {
		rolloutRecord
		DesktopEnvironments []rolloutDesktopEnvironment `json:"desktop_environments,omitempty"`
		DesktopGateRequired bool                        `json:"desktop_gate_required"`
		Pilot               *pilotProgress              `json:"pilot_progress,omitempty"`
		Attention           []rolloutDeviceProblem      `json:"devices_needing_attention"`
		Advancement         *rolloutAdvanceStatus       `json:"advancement,omitempty"`
	}{rolloutRecord: ro, DesktopGateRequired: ro.requiresDesktopWitness()}
	detail.DesktopEnvironments, err = rolloutDesktopEnvironments(ctx, tx, i.Tenant, ro)
	if err != nil {
		return err
	}
	detail.Attention, err = rolloutDeviceProblems(ctx, tx, i.Tenant, ro)
	if err != nil {
		return err
	}
	if nextRolloutStage[ro.Stage] != "" {
		status, err := rolloutAdvanceReadiness(ctx, tx, i, ro, detail.DesktopEnvironments, s.Config.Demo, time.Now())
		if err != nil {
			return err
		}
		if status.Blocker == nil {
			if _, err = s.releaseReady(ctx, tx, i.Tenant, ro.Release); errors.Is(err, releaseUnavailable) || errors.Is(err, sql.ErrNoRows) {
				status.block(releaseUnavailable)
			} else if err != nil {
				return err
			}
		}
		detail.Advancement = &status
	}
	if ro.Stage != "internal" {
		release, err := readRelease(ctx, tx, i.Tenant, ro.Release)
		if err != nil {
			return err
		}
		mode, err := s.pilotEvidenceMode(ctx, tx, i.Tenant, release)
		if err != nil {
			return err
		}
		detail.Pilot, err = readPilotProgress(ctx, tx, i.Tenant, ro, mode == protocol.ReleaseModeDemo)
		if err != nil {
			return err
		}
		detail.Pilot.EvidenceReview = mode == pilotEvidenceReviewRequired
	}
	respondMutation(w, 200, j(detail))
	return nil
}

func rolloutDesktopEnvironments(ctx context.Context, db rolloutQuerier, tenant string, ro rolloutRecord) ([]rolloutDesktopEnvironment, error) {
	rows, err := db.QueryContext(ctx, `SELECT rt.environment,
		COUNT(CASE WHEN `+rolloutCurrentDesktop+` THEN 1 END)>0
		FROM rollout_targets rt JOIN tasks t ON t.id=rt.task JOIN devices d ON d.id=rt.device
		JOIN members m ON m.id=d.member LEFT JOIN desktop_sample_evidence e
			ON e.device=d.id AND e.tenant=d.tenant AND e.member=d.member AND `+latestDesktopEvidence+`
		WHERE rt.rollout=$4 AND d.tenant=$1 AND t.status='succeeded'
		GROUP BY rt.environment ORDER BY rt.environment`, tenant, time.Now().Unix(), ro.Release, ro.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var environments []rolloutDesktopEnvironment
	for rows.Next() {
		var environment rolloutDesktopEnvironment
		if err := rows.Scan(&environment.Environment, &environment.Witnessed); err != nil {
			return nil, err
		}
		environments = append(environments, environment)
	}
	return environments, rows.Err()
}

func (s *Server) listRollouts(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.ReleaseOperator() {
		return denied
	}
	return s.queryList(w, `SELECT id,release_id,stage,state AS status,version,pause_reason,verified_completed
		FROM rollouts WHERE tenant=$1 ORDER BY created DESC,id DESC LIMIT 100`, i.Tenant)
}

func targetFor(ctx context.Context, db queryer, tenant, id string) (deploymentTarget, error) {
	var d deploymentTarget
	err := db.QueryRowContext(ctx, `SELECT d.id,d.member,m.department,d.os,d.arch,d.build,d.agent,`+deployerDownloadColumns+`,d.applied_release,d.desired_release
		FROM devices d
		JOIN members m ON m.id=d.member `+deployerDownloadJoin+`
		WHERE d.tenant=$1 AND d.id=$2 AND d.revoked=0 AND d.expires>$3 AND m.active=1`,
		tenant, id, time.Now().Unix()).Scan(&d.id, &d.member, &d.department, &d.os, &d.arch, &d.build, &d.agent,
		&d.installerSHA256, &d.installerVersion, &d.appliedRelease, &d.desiredRelease)
	return d, err
}

func (s *Server) checkTarget(ctx context.Context, db queryer, i Identity, release releaseRecord, d deploymentTarget, action, scope string) error {
	if d.agent != protocol.Version || !approvedEnvironment(release.manifest, d.os, d.arch, d.build, d.agent) {
		return rolloutGate
	}
	if action != "rollback_managed_state" && d.installerSHA256 != "" && d.installerVersion == d.agent &&
		d.installerSHA256 != release.manifest.DeployerFor(d.os, d.arch).SHA256 {
		return releaseInstallerMismatch
	}
	if action == "apply_release" || action == "apply_config" || (action == "rollback_managed_state" && scope != "skills") {
		err := s.modelGranted(ctx, db, Identity{Tenant: i.Tenant, Member: d.member}, release.manifest.Model)
		if errors.Is(err, errModelDenied) {
			return releaseTargetModelDenied
		}
		if err != nil {
			return err
		}
	}
	if action == "rollback_managed_state" && scope == "configuration" {
		return nil
	}
	for _, skill := range release.manifest.Skills {
		member := Identity{Tenant: i.Tenant, Member: d.member, Department: d.department}
		if _, err := findPublished(db, member, skill.ID); err != nil {
			return err
		}
	}
	return nil
}

func putReleaseTask(tx *sql.Tx, i Identity, d deploymentTarget, releaseID, rolloutID, action, scope string) (string, error) {
	now := time.Now().Unix()
	id := uuid.NewString()
	_, err := tx.Exec(`INSERT INTO tasks(id,tenant,member,device,creator,action,skill,status,created,expires,release_id,rollout_id,rollback_scope)
		VALUES($1,$2,$3,$4,$5,$6,'','queued',$7,$8,$9,$10,$11)`,
		id, i.Tenant, d.member, d.id, i.Member, action, now, now+7*86400, releaseID, rolloutID, scope)
	if err != nil {
		return "", err
	}
	_, err = tx.Exec("UPDATE devices SET desired_release=$1 WHERE id=$2", releaseID, d.id)
	return id, err
}

func (s *Server) enqueueCohort(ctx context.Context, tx *sql.Tx, i Identity, release releaseRecord, rolloutID, stage string, ids []string) error {
	for _, id := range ids {
		d, err := targetFor(ctx, tx, i.Tenant, id)
		if err != nil {
			return err
		}
		if err = s.checkTarget(ctx, tx, i, release, d, "apply_release", ""); err != nil {
			return err
		}
		if err = requireIdleReleaseTasks(ctx, tx, id); err != nil {
			return err
		}
		task, err := putReleaseTask(tx, i, d, release.ID, rolloutID, "apply_release", "")
		if err != nil {
			return err
		}
		result, err := tx.Exec(`INSERT INTO rollout_targets(rollout,device,stage,environment,task) VALUES($1,$2,$3,$4,$5)
			ON CONFLICT DO NOTHING`, rolloutID, id, stage, d.os+"/"+d.arch+"/"+d.build, task)
		if err != nil {
			return err
		}
		if count, _ := result.RowsAffected(); count != 1 {
			return conflict
		}
	}
	return nil
}

func (s *Server) createRollout(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.ReleaseOperator() {
		return denied
	}
	var q struct {
		Release string   `json:"release_id"`
		Devices []string `json:"device_ids"`
		Stage   string   `json:"stage"`
		Reason  string   `json:"reason"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if !validUUID(q.Release) || !validIDList(q.Devices, 1, 5) || q.Stage != "internal" || !bounded(q.Reason, 2000) {
		return invalid
	}
	if !s.Config.Demo && len(q.Devices) < 3 {
		return rolloutGate
	}
	return s.mutateStatus(w, r, i, q, 201, func(tx *sql.Tx) (any, error) {
		release, err := s.releaseReady(r.Context(), tx, i.Tenant, q.Release)
		if err != nil {
			return nil, err
		}
		var existing bool
		if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM rollouts WHERE release_id=$1 AND state IN ('active','paused','completed'))`, q.Release).Scan(&existing); err != nil {
			return nil, err
		}
		if existing {
			return nil, conflict
		}
		id, now := uuid.NewString(), time.Now().Unix()
		if _, err = tx.Exec(`INSERT INTO rollouts(id,tenant,release_id,creator,stage,state,created,stage_started)
			VALUES($1,$2,$3,$4,'internal','active',$5,$5)`, id, i.Tenant, q.Release, i.Member, now); err != nil {
			return nil, err
		}
		if err = s.enqueueCohort(r.Context(), tx, i, release, id, q.Stage, q.Devices); err != nil {
			return nil, err
		}
		ro, err := readRollout(r.Context(), tx, i.Tenant, id)
		if err != nil {
			return nil, err
		}
		return ro, audit(tx, i, "rollout.create", id, q.Reason)
	})
}

func rolloutEvidence(reports []protocol.CompatibilityEvidence, release releaseRecord, rolloutID, kind, incident string) bool {
	return slices.ContainsFunc(reports, func(e protocol.CompatibilityEvidence) bool {
		return e.Kind == kind && e.Model == release.manifest.Model && e.Price == release.manifest.Price &&
			e.ReleaseID == release.ID && e.RolloutID == rolloutID && e.Incident == incident
	})
}

func (s *Server) eligibleDevices(ctx context.Context, tx *sql.Tx, i Identity, release releaseRecord) (int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT d.id,d.member,m.department,d.os,d.arch,d.build,d.agent,`+deployerDownloadColumns+`
		FROM devices d JOIN members m ON m.id=d.member `+deployerDownloadJoin+`
		WHERE d.tenant=$1 AND d.revoked=0 AND d.expires>$2 AND m.active=1`, i.Tenant, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var devices []deploymentTarget
	for rows.Next() {
		var d deploymentTarget
		if err = rows.Scan(&d.id, &d.member, &d.department, &d.os, &d.arch, &d.build, &d.agent, &d.installerSHA256, &d.installerVersion); err != nil {
			return 0, err
		}
		devices = append(devices, d)
	}
	if err = rows.Err(); err != nil {
		return 0, err
	}
	count := 0
	for _, d := range devices {
		err = s.checkTarget(ctx, tx, i, release, d, "apply_release", "")
		switch {
		case err == nil:
			count++
		case errors.Is(err, sql.ErrNoRows), errors.Is(err, rolloutGate), errors.Is(err, releaseInstallerMismatch), errors.Is(err, releaseTargetModelDenied):
		default:
			return 0, err
		}
	}
	return count, nil
}

func requiredRolloutAdditions(eligible, assigned int, stage string) int {
	if assigned > eligible {
		return -1
	}
	if stage == "twenty_percent" {
		return max(0, (eligible+4)/5-assigned)
	}
	return eligible - assigned
}

func (s *Server) advanceRollout(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.ReleaseOperator() {
		return denied
	}
	var q struct {
		Stage   string   `json:"next_stage"`
		Devices []string `json:"additional_device_ids"`
		Reports []string `json:"evidence_report_ids"`
		Reason  string   `json:"reason"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	v, err := matchVersion(r)
	if err != nil {
		return err
	}
	minDevices := 0
	if q.Stage == "customer_pilot" {
		minDevices = 1
	}
	if q.Devices == nil || !validIDList(q.Devices, minDevices, 4000) || !validIDList(q.Reports, 1, 100) || !bounded(q.Reason, 2000) {
		return invalid
	}
	return s.mutate(w, r, i, []any{q, v}, func(tx *sql.Tx) (any, error) {
		ro, err := readRollout(r.Context(), tx, i.Tenant, r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		if ro.Version != v {
			return nil, conflict
		}
		if ro.Status != "active" || nextRolloutStage[ro.Stage] != q.Stage || q.Stage == "" {
			return nil, rolloutGate
		}
		release, err := s.releaseReady(r.Context(), tx, i.Tenant, ro.Release)
		if err != nil {
			return nil, err
		}
		reports, err := s.reportsFor(r.Context(), tx, i.Tenant, q.Reports)
		if err != nil {
			return nil, err
		}
		if !rolloutEvidence(reports, release, ro.ID, "rollout", "") {
			return nil, missingEvidence
		}
		var desktop []rolloutDesktopEnvironment
		if ro.requiresDesktopWitness() {
			desktop, err = rolloutDesktopEnvironments(r.Context(), tx, i.Tenant, ro)
			if err != nil {
				return nil, err
			}
		}
		status, err := rolloutAdvanceReadiness(r.Context(), tx, i, ro, desktop, s.Config.Demo, time.Now())
		if err != nil {
			return nil, err
		}
		if status.Blocker != nil {
			return nil, fault{409, status.Blocker.Code, status.Blocker.Message}
		}
		if !s.Config.Demo {
			switch q.Stage {
			case "customer_pilot":
				if len(q.Devices) < customerPilotMinimum {
					return nil, rolloutGate
				}
			case "twenty_percent", "full":
				total, err := s.eligibleDevices(r.Context(), tx, i, release)
				if err != nil {
					return nil, err
				}
				var targeted int
				if err = tx.QueryRow(`SELECT COUNT(*) FROM rollout_targets rt JOIN devices d ON d.id=rt.device JOIN members m ON m.id=d.member
					WHERE rt.rollout=$1 AND d.revoked=0 AND d.expires>$2 AND m.active=1`, ro.ID, time.Now().Unix()).Scan(&targeted); err != nil {
					return nil, err
				}
				if len(q.Devices) != requiredRolloutAdditions(total, targeted, q.Stage) {
					return nil, rolloutGate
				}
			}
		}
		if ro.Stage == "customer_pilot" {
			pilot, err := readPilotProgress(r.Context(), tx, i.Tenant, ro, s.Config.Demo)
			if err != nil {
				return nil, err
			}
			pilot.Advancement = &status
			if err = auditMutation(tx, w, i, "rollout.pilot_checkpoint", "rollout", ro.ID, q.Reason,
				auditField("release_id", "", ro.Release), auditField("pilot_progress", "", j(pilot))); err != nil {
				return nil, err
			}
		}
		if err = s.enqueueCohort(r.Context(), tx, i, release, ro.ID, q.Stage, q.Devices); err != nil {
			return nil, err
		}
		if _, err = tx.Exec("UPDATE rollouts SET stage=$1,stage_started=$2,version=version+1 WHERE id=$3",
			q.Stage, time.Now().Unix(), ro.ID); err != nil {
			return nil, err
		}
		ro, err = readRollout(r.Context(), tx, i.Tenant, ro.ID)
		if err != nil {
			return nil, err
		}
		if err = audit(tx, i, "rollout.advance", ro.ID, j(q)); err != nil {
			return nil, err
		}
		return s.finalizeRollout(r.Context(), tx, w, i, ro)
	})
}

func (s *Server) rolloutState(resume bool) AuthHandler {
	return func(w http.ResponseWriter, r *http.Request, i Identity) error {
		if !i.ReleaseOperator() {
			return denied
		}
		var q struct {
			Reason  string   `json:"reason"`
			Reports []string `json:"evidence_report_ids,omitempty"`
		}
		if err := decode(w, r, &q); err != nil {
			return err
		}
		v, err := matchVersion(r)
		if err != nil {
			return err
		}
		if !bounded(q.Reason, 2000) || (!resume && len(q.Reports) != 0) {
			return invalid
		}
		if resume && !validIDList(q.Reports, 1, 100) {
			return missingEvidence
		}
		return s.mutate(w, r, i, []any{q, v}, func(tx *sql.Tx) (any, error) {
			ro, err := readRollout(r.Context(), tx, i.Tenant, r.PathValue("id"))
			if err != nil {
				return nil, err
			}
			if ro.Version != v {
				return nil, conflict
			}
			state, reason, verb := "paused", q.Reason, "pause"
			if resume {
				if ro.Status != "paused" {
					return nil, conflict
				}
				release, err := s.releaseReady(r.Context(), tx, i.Tenant, ro.Release)
				if err != nil {
					return nil, err
				}
				if err = s.resolveRollout(r.Context(), tx, i, ro, release, q.Reports); err != nil {
					return nil, err
				}
				state, reason, verb = "active", "", "resume"
			} else if ro.Status != "active" {
				return nil, conflict
			}
			if _, err = tx.Exec("UPDATE rollouts SET state=$1,pause_reason=$2,version=version+1 WHERE id=$3", state, reason, ro.ID); err != nil {
				return nil, err
			}
			ro, err = readRollout(r.Context(), tx, i.Tenant, ro.ID)
			if err != nil {
				return nil, err
			}
			if err = audit(tx, i, "rollout."+verb, ro.ID, j(q)); err != nil {
				return nil, err
			}
			return s.finalizeRollout(r.Context(), tx, w, i, ro)
		})
	}
}

func (s *Server) resolveRollout(ctx context.Context, tx *sql.Tx, i Identity, ro rolloutRecord, release releaseRecord, ids []string) error {
	reports, err := s.reportsFor(ctx, tx, i.Tenant, ids)
	if err != nil {
		return err
	}
	rows, err := tx.Query("SELECT id,kind FROM rollout_incidents WHERE rollout=$1 AND resolved=0", ro.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var findingCount int
	var financeIncident bool
	for rows.Next() {
		var id, kind string
		if err = rows.Scan(&id, &kind); err != nil {
			return err
		}
		if !rolloutEvidence(reports, release, ro.ID, "incident_resolution", id) {
			return missingEvidence
		}
		financeIncident = financeIncident || kind == "duplicate_charge"
		findingCount++
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if findingCount == 0 && !rolloutEvidence(reports, release, ro.ID, "rollout", "") {
		return missingEvidence
	}
	if financeIncident {
		paused, err := modelPaused(ctx, tx, i.Tenant, release.manifest.Model)
		if err != nil {
			return err
		}
		if paused {
			return rolloutGate
		}
	}
	_, err = tx.Exec("UPDATE rollout_incidents SET resolved=$1 WHERE rollout=$2 AND resolved=0", time.Now().Unix(), ro.ID)
	return err
}

func recordRolloutIncident(tx *sql.Tx, i Identity, rolloutID, kind, source, reason string) error {
	res, err := tx.Exec(`INSERT INTO rollout_incidents(id,rollout,kind,source,reason,created)
		VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT DO NOTHING`, uuid.NewString(), rolloutID, kind, source, reason, time.Now().Unix())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	if _, err = tx.Exec("UPDATE rollouts SET state='paused',pause_reason=$1,version=version+1 WHERE id=$2 AND state IN ('active','paused')", kind, rolloutID); err != nil {
		return err
	}
	return audit(tx, i, "rollout.incident", rolloutID, kind)
}

func (s *Server) rolloutIncidents(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.ReleaseOperator() {
		return denied
	}
	return s.queryList(w, `SELECT x.id,x.kind,x.reason,x.created,x.resolved FROM rollout_incidents x JOIN rollouts r ON r.id=x.rollout
		WHERE r.tenant=$1 AND r.id=$2 ORDER BY x.created DESC LIMIT 100`, i.Tenant, r.PathValue("id"))
}

func (s *Server) reportRolloutIncident(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.ReleaseOperator() {
		return denied
	}
	var q rolloutIncident
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if q.ID != "" || !bounded(q.Reason, 2000) || !slices.Contains([]string{"data_loss", "privilege_violation", "unknown_artifact", "duplicate_charge"}, q.Kind) {
		return invalid
	}
	return s.mutate(w, r, i, q, func(tx *sql.Tx) (any, error) {
		ro, err := readRollout(r.Context(), tx, i.Tenant, r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		if ro.Status != "active" && ro.Status != "paused" {
			return nil, conflict
		}
		if err = recordRolloutIncident(tx, i, ro.ID, q.Kind, uuid.NewString(), q.Reason); err != nil {
			return nil, err
		}
		return readRollout(r.Context(), tx, i.Tenant, ro.ID)
	})
}

func evaluateRolloutFailure(tx *sql.Tx, i Identity, rolloutID, taskID, code string) error {
	switch code {
	case "RELEASE_SIGNATURE_INVALID", "ARTIFACT_DIGEST_INVALID", "RELEASE_CONTEXT_INVALID", "SKILL_TASK_DIGEST_MISMATCH":
		return recordRolloutIncident(tx, i, rolloutID, "unknown_artifact", taskID, code)
	}
	var environment, stage string
	if err := tx.QueryRow("SELECT environment,stage FROM rollout_targets WHERE task=$1 AND rollout=$2", taskID, rolloutID).Scan(&environment, &stage); err != nil {
		return err
	}
	var total, failed int
	var lastResolution int64
	if err := tx.QueryRow("SELECT COALESCE(MAX(resolved),0) FROM rollout_incidents WHERE rollout=$1 AND kind='environment_failure'", rolloutID).Scan(&lastResolution); err != nil {
		return err
	}
	if err := tx.QueryRow(`SELECT COUNT(*),COUNT(CASE WHEN t.status='failed' AND EXISTS
		(SELECT 1 FROM task_events e WHERE e.task=t.id AND e.state='failed' AND e.created>$1) THEN 1 END)
		FROM rollout_targets rt JOIN tasks t ON t.id=rt.task WHERE rt.rollout=$2 AND rt.environment=$3 AND rt.stage=$4`,
		lastResolution, rolloutID, environment, stage).Scan(&total, &failed); err != nil {
		return err
	}
	if failed >= 2 && failed*10 >= total {
		return recordRolloutIncident(tx, i, rolloutID, "environment_failure", stage+"/"+environment+"/"+strconv.FormatInt(lastResolution, 10), environment)
	}
	return nil
}
