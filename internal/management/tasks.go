package management

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func (s *Server) createLegacyTask(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !taskCreator(i) {
		return denied
	}
	var q struct {
		Action  string `json:"action"`
		Reason  string `json:"reason"`
		Seconds int    `json:"expires_in_seconds"`
		Payload struct {
			Skill string `json:"skill_version_id"`
		} `json:"payload"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	switch q.Action {
	case "probe", "install_client", "apply_config", "launch_client", "collect_diagnostics", "validate_sample":
		if q.Payload.Skill != "" {
			return invalid
		}
	case "install_skill", "rollback_managed_state", "remove_managed_skill":
		if _, err := uuid.Parse(q.Payload.Skill); err != nil {
			return invalid
		}
	default:
		return fault{400, "TASK_ACTION_UNSUPPORTED", "当前部署器暂不支持此动作"}
	}
	if (q.Action == "install_client" || q.Action == "apply_config") && !s.Config.Demo && !s.Config.SelfHosted {
		return fault{422, "APPROVED_RELEASE_REQUIRED", "请从已签发的企业发布版本部署 Codex"}
	}
	if s.Config.SelfHosted && strings.TrimSpace(q.Reason) == "" {
		q.Reason = "自部署一键下发任务"
	}
	if len(q.Reason) == 0 || len(q.Reason) > 2000 {
		return invalid
	}
	maxSeconds := 86400
	if q.Action == "launch_client" {
		maxSeconds = 60
	}
	if q.Seconds == 0 {
		q.Seconds = maxSeconds
	}
	if q.Seconds <= 0 || q.Seconds > maxSeconds {
		return invalid
	}
	device := r.PathValue("id")
	return s.mutate(w, r, i, q, func(tx *sql.Tx) (any, error) {
		var member, department string
		err := tx.QueryRow(`SELECT d.member,m.department FROM devices d JOIN members m ON m.id=d.member WHERE d.id=$1 AND d.tenant=$2 AND (d.member=$3 OR $4) AND d.revoked=0 AND m.active=1 AND d.expires>$5`, device, i.Tenant, i.Member, i.Admin(), time.Now().Unix()).Scan(&member, &department)
		if err != nil {
			return nil, err
		}
		if q.Action == "launch_client" && member != i.Member {
			return nil, denied
		}
		if q.Payload.Skill != "" && q.Action != "remove_managed_skill" {
			access := i
			access.Department = department
			if _, err = findPublished(tx, access, q.Payload.Skill); err != nil {
				return nil, err
			}
		}
		now := time.Now().Unix()
		id := uuid.NewString()
		if _, err = tx.Exec("INSERT INTO tasks(id,tenant,member,device,creator,action,skill,status,created,expires) VALUES($1,$2,$3,$4,$5,$6,$7,'queued',$8,$9)", id, i.Tenant, member, device, i.Member, q.Action, q.Payload.Skill, now, now+int64(q.Seconds)); err != nil {
			return nil, err
		}
		if q.Action == "install_skill" {
			if err = enqueueSkillActivity(r.Context(), tx, i.Tenant, device, q.Payload.Skill, id, time.Unix(now, 0)); err != nil {
				return nil, err
			}
		}
		return map[string]any{"task_id": id, "state": "queued", "expires_at": at(now + int64(q.Seconds))}, audit(tx, i, "task.create", id, q.Action)
	})
}
func taskFailure(code, task string) any {
	return protocol.EventError(code, task)
}

func (s *Server) tryLease(r *http.Request, i Identity, legacy, runtime bool) (*taskLeaseDispatch, error) {
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := s.lockDevice(r, tx, i); err != nil {
		return nil, err
	}
	var t protocol.Task
	var rollout, skillID, command string
	t.Tenant, t.Member, t.Device, t.Version = i.Tenant, i.Member, i.Device, protocol.TaskSchema
	now := time.Now().Unix()
	// An active task blocks later work for the same device.
	var active int
	if err = tx.QueryRow("SELECT COUNT(*) FROM tasks WHERE device=$1 AND status IN ('leased','running','waiting_user') AND lease_until>$2 AND expires>$3", i.Device, now, now).Scan(&active); err != nil {
		return nil, err
	}
	if active > 0 {
		return nil, nil
	}
	err = tx.QueryRow(`SELECT id,action,skill,generation,expires,release_id,rollout_id,rollback_scope,support_case,diagnostic_profile,last_event_sequence,command
		FROM tasks WHERE tenant=$1 AND device=$2 AND `+activeTask+` AND cancel=0 AND expires>$3 AND lease_until<=$3
		AND (rollout_id='' OR EXISTS(SELECT 1 FROM rollouts WHERE rollouts.id=tasks.rollout_id AND rollouts.state='active'))
		AND (command='' OR action NOT IN ('install_client','apply_config','probe','apply_release') OR NOT EXISTS(
			SELECT 1 FROM rollouts r JOIN rollout_targets rt ON rt.rollout=r.id
			WHERE rt.device=tasks.device AND r.release_id=tasks.release_id AND r.state='paused'))
		ORDER BY created,rowid LIMIT 1`, i.Tenant, i.Device, now).Scan(&t.ID, &t.Action, &t.Skill, &t.Generation, &t.Expires,
		&t.Release, &rollout, &t.Scope, &t.SupportCase, &t.Profile, &t.LastEventSequence, &command)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if legacy && command != "" {
		return nil, taskProtocolRequired
	}
	if t.SupportCase != "" {
		if err = supportActorReady(r.Context(), tx, i, t.ID, t.SupportCase); err != nil {
			if !errors.Is(err, denied) {
				return nil, err
			}
			if _, err = tx.Exec("UPDATE tasks SET resource_version=resource_version+1,status='canceled',cancel=1 WHERE id=$1", t.ID); err != nil {
				return nil, err
			}
			if err = s.finishSupportTask(tx, i, t.ID, t.SupportCase, t.Action, "canceled", nil); err != nil {
				return nil, err
			}
			if err = tx.Commit(); err != nil {
				return nil, err
			}
			return nil, nil
		}
	}
	if t.Release != "" {
		release, readyErr := s.releaseForTask(r.Context(), tx, i, t.Release, t.Action)
		if readyErr == nil {
			d, targetErr := targetFor(r.Context(), tx, i.Tenant, i.Device)
			readyErr = targetErr
			if readyErr == nil {
				readyErr = s.checkTarget(r.Context(), tx, i, release, d, t.Action, t.Scope)
			}
		}
		if readyErr != nil {
			code := "RELEASE_UNAVAILABLE"
			switch {
			case errors.Is(readyErr, releaseInstallerMismatch):
				code = releaseInstallerMismatch.code
			case errors.Is(readyErr, releaseTargetModelDenied):
				code = releaseTargetModelDenied.code
			case errors.Is(readyErr, releaseUnavailable), errors.Is(readyErr, rolloutGate), errors.Is(readyErr, sql.ErrNoRows):
			default:
				return nil, readyErr
			}
			if _, err = tx.Exec("UPDATE tasks SET resource_version=resource_version+1,status='failed',err=$1 WHERE id=$2", code, t.ID); err != nil {
				return nil, err
			}
			if rollout != "" && code != releaseTargetModelDenied.code {
				if err = recordRolloutIncident(tx, i, rollout, "release_unavailable", t.ID, code); err != nil {
					return nil, err
				}
			}
			if err = tx.Commit(); err != nil {
				return nil, err
			}
			return nil, nil
		}
		t.Digest = release.Digest
	}
	if t.Skill != "" && t.Action != "remove_managed_skill" {
		m, err := findPublished(tx, i, t.Skill)
		if errors.Is(err, sql.ErrNoRows) {
			if _, err = tx.Exec("UPDATE tasks SET resource_version=resource_version+1,status='failed',err='SKILL_VERSION_UNAVAILABLE' WHERE id=$1", t.ID); err != nil {
				return nil, err
			}
			if err = tx.Commit(); err != nil {
				return nil, err
			}
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		var manifest struct {
			Digest string `json:"archive_sha256"`
			Skill  string `json:"skill_id"`
		}
		if err = json.Unmarshal(m.Manifest, &manifest); err != nil {
			return nil, err
		}
		t.Digest, skillID = manifest.Digest, manifest.Skill
	}
	t.Generation++
	t.LeaseUntil = min(t.Expires, now+120)
	t.TrustSequence = s.trust.Sequence
	signer, err := s.activeSigner(r.Context(), tx)
	if err != nil {
		return nil, err
	}
	var lease any
	if !legacy {
		ctx := r.Context()
		policy, desired, err := s.devicePolicy(ctx, tx, i, time.Unix(now, 0))
		if err != nil {
			return nil, err
		}
		t.PolicyRevision = policy.Revision
		cmd, digest, err := leaseCommand(ctx, tx, i, t, desired, skillID, command)
		if err != nil {
			return nil, err
		}
		if cmd != nil {
			t.Digest = digest
			if t.Action == "probe" {
				fields, err := protocol.ParseTaskCommand(t.Action, cmd)
				if err != nil {
					return nil, err
				}
				t.ConfirmedProbe = fields.PaidProbe
			}
			binding := protocol.DeviceBinding(i.Device, i.Member, protocol.SHA([]byte(bearer(r))))
			lease, err = protocol.SignTaskLease(ctx, t, binding, cmd, signer)
			if err != nil {
				return nil, err
			}
		} else if !runtime {
			return nil, taskProtocolRequired
		} else {
			t.PolicyRevision = 0
		}
	}
	if lease == nil {
		lease, err = protocol.SignTask(r.Context(), t, signer)
		if err != nil {
			return nil, err
		}
	}
	if _, err = tx.Exec("UPDATE tasks SET resource_version=resource_version+1,status='leased',generation=$1,lease_until=$2,leased_policy_revision=$3 WHERE id=$4", t.Generation, t.LeaseUntil, t.PolicyRevision, t.ID); err != nil {
		return nil, err
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return &taskLeaseDispatch{payload: lease, lastSequence: t.LastEventSequence}, nil
}
func (s *Server) renewTask(w http.ResponseWriter, r *http.Request, i Identity) error {
	var q struct {
		Generation int `json:"lease_generation"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if q.Generation < 1 {
		return invalid
	}
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.lockDevice(r, tx, i); err != nil {
		return err
	}
	now := time.Now().Unix()
	var exp, revision int64
	var cancel bool
	var release, support string
	id := r.PathValue("id")
	err = tx.QueryRow("SELECT expires,cancel,release_id,support_case,leased_policy_revision FROM tasks WHERE id=$1 AND device=$2 AND generation=$3 AND lease_until>$4 AND expires>$5 AND status IN ('leased','running','waiting_user')", id, i.Device, q.Generation, now, now).Scan(&exp, &cancel, &release, &support, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return fault{409, "LEASE_LOST", "任务租约已失效"}
	}
	if err != nil {
		return err
	}
	if revision != 0 {
		if _, err = s.activeSigner(r.Context(), tx); err != nil {
			return err
		}
		policy, _, err := s.devicePolicy(r.Context(), tx, i, time.Unix(now, 0))
		if err != nil {
			return err
		}
		if policy.Revision != revision {
			return fault{409, "LEASE_LOST", "设备策略已变化，需要重新领取任务"}
		}
	}
	if !cancel && release != "" {
		_, err = s.leasedRelease(r.Context(), tx, i, id, q.Generation)
		switch {
		case errors.Is(err, releaseUnavailable), errors.Is(err, rolloutGate), errors.Is(err, sql.ErrNoRows):
			cancel = true
		case err != nil:
			return err
		}
	}
	if !cancel && support != "" {
		err = supportActorReady(r.Context(), tx, i, id, support)
		switch {
		case errors.Is(err, denied):
			cancel = true
		case err != nil:
			return err
		}
	}
	until := min(exp, now+120)
	if _, err = tx.Exec("UPDATE tasks SET lease_until=$1 WHERE id=$2", until, id); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	w.Header().Add("Vary", "Accept")
	w.Header().Add("Vary", "User-Agent")
	if legacyDeviceRequest(r) {
		respond(w, 200, map[string]any{"lease_until_unix": until, "cancel_requested": cancel})
	} else {
		respond(w, 200, protocol.TaskRenewal{Generation: q.Generation, Expiry: at(until), Cancel: cancel})
	}
	return nil
}
func (s *Server) taskEvent(w http.ResponseWriter, r *http.Request, i Identity) error {
	report, err := readTaskEvent(w, r)
	if err != nil {
		return err
	}
	q := report.event
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.lockDevice(r, tx, i); err != nil {
		return err
	}
	id := r.PathValue("id")
	now := time.Now().Unix()
	var old, releaseID, rolloutID, scope, support, action, skill string
	var cancel bool
	var until, expires, last int64
	var generation int
	err = tx.QueryRow(`SELECT status,lease_until,expires,release_id,rollout_id,rollback_scope,cancel,support_case,action,
		skill,generation,last_event_sequence FROM tasks WHERE id=$1 AND device=$2 AND tenant=$3 AND member=$4`,
		id, i.Device, i.Tenant, i.Member).Scan(&old, &until, &expires, &releaseID, &rolloutID, &scope, &cancel, &support, &action, &skill, &generation, &last)
	if err != nil {
		return err
	}
	if q.Generation != generation {
		return fault{409, "LEASE_LOST", "任务租约代数已变化"}
	}
	if !report.modern {
		var beat int64
		if err = tx.QueryRow("SELECT heartbeat_sequence FROM devices WHERE id=$1", i.Device).Scan(&beat); err != nil {
			return err
		}
		if beat > 0 {
			return fault{409, "TASK_EVENT_PROTOCOL_REQUIRED", "已升级的设备需要发送带序号的任务回执"}
		}
	}
	var existingState, existingStage, existingCode, fingerprint string
	var existingGeneration int
	err = tx.QueryRow(`SELECT state,stage,error_code,fingerprint,generation FROM task_events WHERE task=$1 AND event_key=$2
		ORDER BY sequence DESC LIMIT 1`, id, q.ID).Scan(&existingState, &existingStage, &existingCode, &fingerprint, &existingGeneration)
	if err == nil {
		if existingGeneration != generation || (fingerprint != "" && fingerprint != report.fingerprint) ||
			(fingerprint == "" && (existingState != q.State || existingStage != q.Stage || (existingCode != "" && existingCode != report.code))) {
			return conflict
		}
		taskEventReply(w, report.modern, true, old, last)
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	waitingRestart := q.Stage == protocol.SkillWaitingRestartStage
	transition := taskTransition(old, q.State)
	if waitingRestart {
		switch action {
		case "install_skill", "remove_managed_skill", "apply_release", "rollback_managed_state":
			transition = report.modern && old == "running" && q.State == "waiting_user" &&
				report.code == protocol.SkillWaitingRestart && q.Result == nil
		default:
			transition = false
		}
	}
	if until <= now || expires <= now || !transition || (report.modern && q.Sequence != last+1) {
		return conflict
	}
	q.Sequence = last + 1
	if q.Result != nil {
		for _, ref := range []*string{q.Result.Applied, q.Result.Observed} {
			if ref != nil && (*ref == "" || (*ref != releaseID && *ref != skill)) {
				return invalid
			}
		}
	}
	if report.validation != nil && !report.modern && (support == "" || action != "validate_sample" || q.State != "succeeded") {
		return invalid
	}
	if support != "" {
		if q.State == "succeeded" {
			if cancel {
				return conflict
			}
			if err = supportActorReady(r.Context(), tx, i, id, support); err != nil {
				return err
			}
			if action == "validate_sample" {
				if report.validation == nil || !report.validation.Passed() {
					return invalid
				}
				var agent string
				if err = tx.QueryRow("SELECT agent FROM devices WHERE id=$1", i.Device).Scan(&agent); err != nil {
					return err
				}
				if agent == protocol.Version {
					usage, err := sampleUsage(r.Context(), tx, i.Tenant, i.Device, id)
					if err != nil {
						return err
					}
					if !usage.Ready() {
						return fault{409, protocol.SampleUsagePending, "该次验收的模型用量尚待核对"}
					}
				}
			}
		}
		if err = s.finishSupportTask(tx, i, id, support, action, q.State, report.validation); err != nil {
			return err
		}
	}
	if q.State == "succeeded" && releaseID != "" {
		if cancel {
			return releaseUnavailable
		}
		if _, err = s.leasedRelease(r.Context(), tx, i, id, q.Generation); err != nil {
			return err
		}
		// A scoped rollback adjusts only its selected portion, so the complete
		// applied release no longer represents the machine's managed state.
		if action == "apply_release" || action == "rollback_managed_state" {
			completeRelease := releaseID
			if scope == "configuration" || scope == "skills" {
				completeRelease = ""
			}
			if _, err = tx.Exec("UPDATE devices SET applied_release=$1,observed_release='',release_verified_at=0 WHERE id=$2", completeRelease, i.Device); err != nil {
				return err
			}
		} else if action == "install_client" || action == "apply_config" {
			if _, err = tx.Exec("UPDATE devices SET observed_release='',release_verified_at=0 WHERE id=$1", i.Device); err != nil {
				return err
			}
		}
	}
	var persisted string
	if q.Result != nil {
		persisted = j(q.Result)
	}
	if _, err = tx.Exec(`INSERT INTO task_events(task,generation,event_key,state,stage,created,error_code,sequence,occurred_at,fingerprint,report)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		id, q.Generation, q.ID, q.State, q.Stage, now, report.code, q.Sequence, q.Occurred, report.fingerprint, persisted); err != nil {
		return err
	}
	state := q.State
	if waitingRestart {
		// A new sync can claim a new generation after the in-use tree is released.
		until = 0
		if cancel {
			state = "canceled"
		}
	}
	if _, err = tx.Exec("UPDATE tasks SET resource_version=resource_version+1,status=$1,stage=$2,err=$3,last_event_sequence=$4,lease_until=$5 WHERE id=$6",
		state, q.Stage, report.code, q.Sequence, until, id); err != nil {
		return err
	}
	if q.State == "failed" {
		if _, err = tx.Exec(`UPDATE tasks SET failure_environment=(SELECT os||'/'||arch||'/'||build FROM devices WHERE id=$1),
			failure_deployer=(SELECT agent FROM devices WHERE id=$1),failure_client=(SELECT client FROM devices WHERE id=$1),
			failure_at=$2 WHERE id=$3`, i.Device, now, id); err != nil {
			return err
		}
	}
	if rolloutID != "" && q.State == "failed" {
		if err = evaluateRolloutFailure(tx, i, rolloutID, id, report.code); err != nil {
			return err
		}
	}
	if q.State != "canceled" || !cancel {
		if err = deploymentTaskResult(r.Context(), tx, i, action, releaseID, q.State, report.code, now); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	taskEventReply(w, report.modern, false, q.State, q.Sequence)
	return nil
}
func (s *Server) cancelTask(w http.ResponseWriter, r *http.Request, i Identity) error {
	id := r.PathValue("id")
	if !validUUID(id) {
		return invalid
	}
	var q struct {
		Reason string `json:"reason"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if !bounded(q.Reason, 2000) {
		return invalid
	}
	legacy := legacyTaskAPI(r)
	status := http.StatusAccepted
	var expected int64
	var input any = q
	if legacy {
		status = http.StatusOK
	} else {
		var err error
		expected, err = matchVersion(r)
		if err != nil {
			return err
		}
		input = struct {
			Reason  string
			Version int64
		}{q.Reason, expected}
	}
	return s.mutateStatus(w, r, i, input, status, func(tx *sql.Tx) (any, error) {
		var state, stage string
		var version, expires int64
		var canceled bool
		err := tx.QueryRow("SELECT status,stage,resource_version,expires,cancel FROM tasks WHERE id=$1 AND tenant=$2 AND (creator=$3 OR member=$3 OR $4)", id, i.Tenant, i.Member, i.Admin()).Scan(&state, &stage, &version, &expires, &canceled)
		if err != nil {
			return nil, err
		}
		now := time.Now().Unix()
		if (!legacy && version != expected) || expires <= now || canceled {
			return nil, conflict
		}
		if !legacy {
			if _, err = taskByID(r.Context(), tx, i, id, false, now); err != nil {
				return nil, err
			}
		}
		switch state {
		case "queued", "leased", "running", "waiting_user":
		default:
			return nil, conflict
		}
		if state == "queued" || (state == "waiting_user" && stage == protocol.SkillWaitingRestartStage) {
			state = "canceled"
		}
		if _, err = tx.Exec("UPDATE tasks SET cancel=1,status=$1,resource_version=resource_version+1 WHERE id=$2", state, id); err != nil {
			return nil, err
		}
		if err = audit(tx, i, "task.cancel", id, q.Reason); err != nil {
			return nil, err
		}
		if _, err = tx.Exec(`UPDATE deployment_attempts SET canceled=1 WHERE tenant=$1 AND member=$2 AND business_verified=0
			AND device=(SELECT device FROM tasks WHERE id=$3 AND action IN ('apply_release','install_client','apply_config','validate_sample'))`,
			i.Tenant, i.Member, id); err != nil {
			return nil, err
		}
		if legacy {
			return map[string]string{"state": state}, nil
		}
		return taskByID(r.Context(), tx, i, id, false, now)
	})
}
