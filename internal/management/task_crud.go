package management

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
	"github.com/gowebpki/jcs"
)

const taskResourceSchema = `
ALTER TABLE tasks ADD COLUMN command TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN resource_version INTEGER NOT NULL DEFAULT 1;
UPDATE tasks SET resource_version=generation+1+last_event_sequence;
CREATE INDEX tasks_listing ON tasks(device,created,id);
`

const taskColumns = `id,creator,action,skill,status,created,expires,resource_version,stage,err,cancel,
	release_id,rollback_scope,support_case,diagnostic_profile,device,command`
const contractTask = `(command<>'' OR (action IN ('apply_release','rollback_managed_state') AND release_id<>'')
	OR (action='collect_diagnostics' AND support_case<>'' AND diagnostic_profile<>''))`
const activeTask = `status IN ('queued','leased','running','waiting_user')`

var approvedTaskRelease = fault{422, "APPROVED_RELEASE_REQUIRED", "设备需要已批准并分配的发布"}
var taskRolloutPaused = fault{409, "ROLLOUT_PAUSED", "该设备所属的发布已暂停"}

func rolloutPaused(ctx context.Context, db queryer, device, release string) (bool, error) {
	var paused bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM rollouts r JOIN rollout_targets rt ON rt.rollout=r.id
		WHERE rt.device=$1 AND r.release_id=$2 AND r.state='paused')`, device, release).Scan(&paused)
	return paused, err
}

type taskSnapshot struct {
	id, creator, action, skill, state, stage, code, release, scope, support, profile, device, command string
	created, expires, version                                                                         int64
	cancel                                                                                            bool
}

func readTaskSnapshot(row interface{ Scan(...any) error }) (taskSnapshot, error) {
	var t taskSnapshot
	err := row.Scan(&t.id, &t.creator, &t.action, &t.skill, &t.state, &t.created, &t.expires, &t.version, &t.stage, &t.code, &t.cancel,
		&t.release, &t.scope, &t.support, &t.profile, &t.device, &t.command)
	return t, err
}

func (t taskSnapshot) payload(legacy bool) (json.RawMessage, bool, error) {
	if t.command != "" {
		raw := json.RawMessage(t.command)
		parsed, err := protocol.ParseTaskCommand(t.action, raw)
		if legacy && t.action == "rollback_managed_state" && err == nil {
			raw = json.RawMessage(j(map[string]string{"release_id": parsed.Release, "scope": parsed.Scope}))
		}
		return raw, t.action != "probe" || parsed.PaidProbe, err
	}
	q := map[string]string{}
	switch {
	case !legacy && t.action == "rollback_managed_state" && t.release != "":
		q["target_release_id"], q["scope"] = t.release, t.scope
	case legacy:
		for field, value := range map[string]string{"skill_version_id": t.skill, "release_id": t.release, "scope": t.scope, "support_case_id": t.support, "profile": t.profile} {
			if value != "" {
				q[field] = value
			}
		}
	case t.action == "apply_release" && t.release != "":
		q["release_id"] = t.release
	case t.action == "collect_diagnostics" && t.support != "" && t.profile != "":
		q["support_case_id"], q["profile"] = t.support, t.profile
	default:
		return nil, false, notFound
	}
	return json.RawMessage(j(q)), t.action != "probe", nil
}

func (t taskSnapshot) view(legacy bool, now int64) (map[string]any, error) {
	payload, confirm, err := t.payload(legacy)
	if err != nil {
		return nil, err
	}
	state, version := t.state, t.version
	if slices.Contains([]string{"queued", "leased", "running", "waiting_user"}, state) && t.expires <= now {
		state = "expired"
		version++
	}
	return map[string]any{"task_id": t.id, "device_id": t.device, "created_by": t.creator, "action": t.action, "payload": payload,
		"state": state, "stage": nullable(t.stage), "created_at": at(t.created), "expires_at": at(t.expires), "requires_local_confirmation": confirm,
		"error": taskFailure(t.code, t.id), "version": version, "cancel_requested": t.cancel}, nil
}

func legacyTaskAPI(r *http.Request) bool {
	return r.Header.Get("Accept") == protocol.LegacyDeviceMediaType
}

func taskCreator(i Identity) bool {
	return i.Role == "admin" || i.Role == "dept_admin" || i.Role == "member" || i.Role == "reviewer"
}

func (s *Server) createTask(w http.ResponseWriter, r *http.Request, i Identity) error {
	if legacyTaskAPI(r) {
		return s.createLegacyTask(w, r, i)
	}
	var q struct {
		Action  string          `json:"action"`
		Reason  string          `json:"reason"`
		Seconds json.RawMessage `json:"expires_in_seconds,omitempty"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if s.Config.SelfHosted {
		if strings.TrimSpace(q.Reason) == "" {
			q.Reason = "自部署一键下发任务"
		}
		if len(q.Payload) == 0 {
			q.Payload = json.RawMessage("{}")
		}
		switch q.Action {
		case "probe", "install_client", "apply_config", "validate_sample":
			rebodied, _ := json.Marshal(map[string]any{
				"action":  q.Action,
				"reason":  q.Reason,
				"payload": map[string]any{},
			})
			r.Body = io.NopCloser(bytes.NewReader(rebodied))
			r.ContentLength = int64(len(rebodied))
			return s.createLegacyTask(w, r, i)
		}
	}
	if strings.TrimSpace(q.Reason) == "" || utf8.RuneCountInString(q.Reason) > 2000 || !validUUID(r.PathValue("id")) {
		return invalid
	}
	cmd, err := protocol.ParseTaskCommand(q.Action, q.Payload)
	if err != nil {
		return invalid
	}
	q.Payload, err = jcs.Transform(q.Payload)
	if err != nil {
		return invalid
	}
	minimum, seconds := 60, 86400
	if q.Action == "launch_client" {
		minimum, seconds = 1, 60
	}
	if q.Seconds != nil {
		var value int
		if json.Unmarshal(q.Seconds, &value) != nil || value < minimum || value > seconds {
			return invalid
		}
		seconds = value
	}
	ctx := r.Context()
	return s.mutateStatus(w, r, i, q, http.StatusAccepted, func(tx *sql.Tx) (any, error) {
		d, err := targetFor(ctx, tx, i.Tenant, r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		refs, err := s.authorizeTaskCommand(ctx, tx, i, d, q.Action, cmd)
		if err != nil {
			return nil, err
		}
		now := time.Now().Unix()
		id := uuid.NewString()
		_, err = tx.ExecContext(ctx, `INSERT INTO tasks(id,tenant,member,device,creator,action,skill,status,created,expires,
			release_id,rollback_scope,support_case,diagnostic_profile,command)
			VALUES($1,$2,$3,$4,$5,$6,$7,'queued',$8,$9,$10,$11,$12,$13,$14)`,
			id, i.Tenant, d.member, d.id, i.Member, q.Action, refs.skill, now, now+int64(seconds), refs.release, cmd.Scope, cmd.SupportCase, cmd.Profile, string(q.Payload))
		if err != nil {
			return nil, err
		}
		if q.Action == "install_skill" {
			if err = enqueueSkillActivity(ctx, tx, i.Tenant, d.id, refs.skill, id, time.Unix(now, 0)); err != nil {
				return nil, err
			}
		}
		if q.Action == "rollback_managed_state" {
			if _, err = tx.ExecContext(ctx, "UPDATE devices SET desired_release=$1 WHERE id=$2", refs.release, d.id); err != nil {
				return nil, err
			}
		}
		if err = audit(tx, i, "task.create", id, j(map[string]string{"action": q.Action, "reason": q.Reason})); err != nil {
			return nil, err
		}
		return taskByID(ctx, tx, i, id, false, now)
	})
}

type taskReferences struct{ release, skill string }

func (s *Server) authorizeTaskCommand(ctx context.Context, tx *sql.Tx, i Identity, d deploymentTarget, action string, q protocol.TaskCommand) (taskReferences, error) {
	var refs taskReferences
	if action == "collect_diagnostics" {
		c, err := supportRead(ctx, tx, i, q.SupportCase)
		if err != nil {
			return refs, err
		}
		if c.Device != d.id || c.member != d.member {
			return refs, notFound
		}
		if c.Status == "recovered" || d.agent != protocol.Version {
			return refs, conflict
		}
		return refs, nil
	}
	if action == "apply_release" || action == "rollback_managed_state" {
		if !i.ReleaseOperator() {
			return refs, denied
		}
	} else if !taskCreator(i) || (d.member != i.Member && !i.Admin()) {
		return refs, notFound
	}
	switch action {
	case "launch_client":
		if d.member != i.Member || (q.Workspace != nil && *q.Workspace != i.Tenant) {
			return refs, denied
		}
		return refs, nil
	case "install_skill":
		_, err := findPublished(tx, Identity{Tenant: i.Tenant, Member: d.member, Department: d.department}, q.SkillVersion)
		refs.skill = q.SkillVersion
		return refs, err
	case "remove_managed_skill":
		err := tx.QueryRowContext(ctx, `SELECT inv.observed_version FROM device_inventory_skills inv JOIN skills s ON s.id=inv.skill
			WHERE inv.device=$1 AND inv.skill=$2 AND s.tenant=$3 AND inv.present=1 AND inv.digest=$4`,
			d.id, q.Skill, i.Tenant, *q.ExpectedDigest).Scan(&refs.skill)
		return refs, err
	}
	var desired, applied string
	if err := tx.QueryRowContext(ctx, "SELECT desired_release,applied_release FROM devices WHERE id=$1", d.id).Scan(&desired, &applied); err != nil {
		return refs, err
	}
	id := desired
	if action == "rollback_managed_state" {
		id = q.Release
		if applied == "" || applied == id {
			return refs, conflict
		}
	} else if desired == "" || (q.Release != "" && q.Release != desired) {
		if s.Config.SelfHosted && desired == "" && (action == "install_client" || action == "apply_config" || action == "probe") {
			return refs, nil
		}
		return refs, approvedTaskRelease
	}
	release, err := s.releaseReady(ctx, tx, i.Tenant, id)
	if err != nil {
		return refs, err
	}
	if err = s.checkTarget(ctx, tx, i, release, d, action, ""); err != nil {
		return refs, err
	}
	if action != "rollback_managed_state" {
		paused, err := rolloutPaused(ctx, tx, d.id, id)
		if err != nil {
			return refs, err
		}
		if paused {
			return refs, taskRolloutPaused
		}
	}
	switch action {
	case "probe":
		if !slices.Contains(release.manifest.Spec.Reports, q.CompatibilityProfile) || (q.PaidProbe && d.member != i.Member) {
			return refs, denied
		}
		if q.PaidProbe {
			if err = s.modelGranted(ctx, tx, Identity{Tenant: i.Tenant, Member: d.member}, release.manifest.Model); err != nil {
				if errors.Is(err, errModelDenied) {
					return refs, denied
				}
				return refs, err
			}
		}
		refs.release = id
		return refs, nil
	case "install_client":
		if q.ClientArtifact != targetRuntime(release, d) {
			return refs, denied
		}
	case "apply_config":
		if q.Configuration != release.manifest.Spec.ConfigArtifact {
			return refs, denied
		}
	case "apply_release", "rollback_managed_state":
		if action == "rollback_managed_state" && release.Recovery != "managed_state_rollback" {
			return refs, conflict
		}
		var busy bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE device=$1 AND release_id<>'' AND `+activeTask+` AND expires>$2)`, d.id, time.Now().Unix()).Scan(&busy)
		if err != nil {
			return refs, err
		}
		if busy {
			return refs, conflict
		}
	}
	refs.release = id
	return refs, nil
}

func targetRuntime(release releaseRecord, d deploymentTarget) string {
	for _, item := range release.manifest.Runtimes {
		if item.OS == d.os && item.Arch == d.arch {
			return item.Artifact.ID
		}
	}
	return ""
}

func taskByID(ctx context.Context, db queryer, i Identity, id string, legacy bool, now int64) (map[string]any, error) {
	task, err := readTaskSnapshot(db.QueryRowContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE id=$1 AND tenant=$2
		AND (($6<>'' AND device=$6 AND member=$3) OR ($6='' AND
		(member=$3 OR $4 OR ($5 AND release_id<>'') OR ($7 AND support_case<>'' AND EXISTS(
			SELECT 1 FROM support_case_grants g WHERE g.support_case=tasks.support_case AND g.operator=$3 AND g.expires>$8
		)))))`,
		id, i.Tenant, i.Member, i.Admin(), i.ReleaseOperator(), i.Device, i.SupportOperator(), now))
	if err != nil {
		return nil, err
	}
	return task.view(legacy, now)
}

func (s *Server) listTasks(w http.ResponseWriter, r *http.Request, i Identity) error {
	w.Header().Add("Vary", "Accept")
	id := r.PathValue("id")
	if !validUUID(id) {
		return invalid
	}
	var allowed string
	ctx := r.Context()
	if err := s.DB.QueryRowContext(ctx, `SELECT id FROM devices WHERE id=$1 AND tenant=$2
		AND (($5<>'' AND id=$5 AND member=$3) OR ($5='' AND (member=$3 OR $4)))`,
		id, i.Tenant, i.Member, i.Admin() || i.ReleaseOperator(), i.Device).Scan(&allowed); err != nil {
		return err
	}
	legacy := legacyTaskAPI(r)
	filter := r.URL.Query()
	limit := 50
	if legacy {
		limit = 100
	}
	if value := filter.Get("limit"); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > 100 {
			return invalid
		}
		limit = n
	}
	state, cursor := filter.Get("state"), filter.Get("cursor")
	if state != "" && !slices.Contains([]string{"queued", "leased", "running", "waiting_user", "succeeded", "failed", "canceled", "expired"}, state) {
		return invalid
	}
	if cursor != "" && !validUUID(cursor) {
		return invalid
	}
	mode := ` AND ` + contractTask
	if legacy {
		mode = ""
	}
	var before, order int64
	if cursor != "" {
		err := s.DB.QueryRowContext(ctx, "SELECT created,rowid FROM tasks WHERE id=$1 AND device=$2 AND tenant=$3 AND ($4 OR release_id<>'')"+mode,
			cursor, id, i.Tenant, !i.ReleaseOperator() || i.Device != "").Scan(&before, &order)
		if err != nil {
			return err
		}
	}
	now := time.Now().Unix()
	rows, err := s.DB.QueryContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE device=$1 AND tenant=$2 AND ($3 OR release_id<>'')`+mode+`
		AND ($4='' OR created<$5 OR (created=$5 AND rowid<$9))
		AND ($6='' OR (CASE WHEN expires<=$7 AND `+activeTask+` THEN 'expired' ELSE status END)=$6)
		ORDER BY created DESC,rowid DESC LIMIT $8`, id, i.Tenant, !i.ReleaseOperator() || i.Device != "", cursor, before, state, now, limit+1, order)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := make([]map[string]any, 0, limit)
	var next *string
	last := ""
	for rows.Next() {
		if len(items) == limit {
			next = &last
			break
		}
		t, err := readTaskSnapshot(rows)
		if err != nil {
			return err
		}
		view, err := t.view(legacy, now)
		if err != nil {
			return err
		}
		last = t.id
		items = append(items, view)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	respond(w, 200, map[string]any{"items": items, "next_cursor": next, "has_more": next != nil})
	return nil
}

func (s *Server) taskOptions(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !taskCreator(i) {
		return denied
	}
	ctx := r.Context()
	d, err := targetFor(ctx, s.DB, i.Tenant, r.PathValue("id"))
	if err != nil {
		return err
	}
	if d.member != i.Member && !i.Admin() {
		return notFound
	}
	var desired, digest string
	if err = s.DB.QueryRowContext(ctx, "SELECT desired_release,observed_config_digest FROM devices WHERE id=$1", d.id).Scan(&desired, &digest); err != nil {
		return err
	}
	options := map[string]any{"demo": s.Config.Demo || s.Config.SelfHosted, "self_hosted": s.Config.SelfHosted, "release_id": nil, "client_artifact_id": nil, "configuration_version_id": nil, "expected_current_digest": nullable(digest), "compatibility_profile_id": nil}
	if desired != "" {
		release, err := s.releaseReady(ctx, s.DB, i.Tenant, desired)
		if err == nil {
			err = s.checkTarget(ctx, s.DB, i, release, d, "apply_release", "")
		}
		switch {
		case err == nil:
			options["release_id"] = release.ID
			options["client_artifact_id"] = nullable(targetRuntime(release, d))
			options["configuration_version_id"] = release.manifest.Spec.ConfigArtifact
			if len(release.manifest.Spec.Reports) > 0 {
				options["compatibility_profile_id"] = release.manifest.Spec.Reports[0]
			}
		case errors.Is(err, releaseTargetModelDenied):
			options["release_blocked_code"] = releaseTargetModelDenied.code
		case !errors.Is(err, releaseUnavailable) && !errors.Is(err, rolloutGate) && !errors.Is(err, sql.ErrNoRows) && !errors.Is(err, releaseInstallerMismatch):
			return err
		}
	}
	if skill := r.URL.Query().Get("skill_version_id"); skill != "" {
		if !validUUID(skill) {
			return invalid
		}
		v, err := findPublished(s.DB, Identity{Tenant: i.Tenant, Member: d.member, Department: d.department}, skill)
		if err != nil {
			return err
		}
		var manifest struct {
			Skill string `json:"skill_id"`
		}
		if err = json.Unmarshal(v.Manifest, &manifest); err != nil {
			return err
		}
		var previous string
		err = s.DB.QueryRowContext(ctx, "SELECT digest FROM device_inventory_skills WHERE device=$1 AND skill=$2 AND present=1", d.id, manifest.Skill).Scan(&previous)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		options["expected_skill_digest"] = nullable(previous)
	}
	respond(w, 200, options)
	return nil
}
