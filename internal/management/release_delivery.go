package management

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
)

type rollbackBase struct {
	State   string `json:"state"`
	Version string `json:"version"`
	Scope   string `json:"scope,omitempty"`
}

var rollbackTargetUnavailable = fault{409, "ROLLBACK_TARGET_UNAVAILABLE", "目标发布未批准受管回退"}
var rollbackBaseMissing = fault{409, "ROLLBACK_BASE_MISSING", "此设备还没有已应用的发布或局部回退记录"}
var rollbackAlreadyApplied = fault{409, "ROLLBACK_ALREADY_APPLIED", "此设备已经应用目标发布"}
var rollbackBaseChanged = fault{409, "ROLLBACK_BASE_CHANGED", "设备已应用状态发生变化，请重新查找并核对设备"}

func (s *Server) checkRollbackTarget(ctx context.Context, db queryer, i Identity, release releaseRecord, d deploymentTarget, scope string) (rollbackBase, error) {
	var base rollbackBase
	if release.Recovery != "managed_state_rollback" {
		return base, rollbackTargetUnavailable
	}
	var err error
	if d.appliedRelease != "" {
		base.State = d.appliedRelease
		err = db.QueryRowContext(ctx, `SELECT version FROM releases WHERE tenant=$1 AND id=$2`, i.Tenant, d.appliedRelease).Scan(&base.Version)
	} else {
		err = db.QueryRowContext(ctx, `SELECT t.id,r.version,t.rollback_scope FROM tasks t JOIN releases r ON r.id=t.release_id AND r.tenant=t.tenant
			WHERE t.tenant=$1 AND t.device=$2 AND t.action='rollback_managed_state' AND t.status='succeeded'
			AND t.rollback_scope IN ('configuration','skills') ORDER BY t.rowid DESC LIMIT 1`, i.Tenant, d.id).Scan(&base.State, &base.Version, &base.Scope)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return base, rollbackBaseMissing
	}
	if err != nil {
		return base, err
	}
	if d.appliedRelease == release.ID && (d.desiredRelease == "" || d.desiredRelease == release.ID) {
		return base, rollbackAlreadyApplied
	}
	return base, s.checkTarget(ctx, db, i, release, d, "rollback_managed_state", scope)
}

func (s *Server) rollbackRelease(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.ReleaseOperator() {
		return denied
	}
	var q struct {
		Device    string `json:"device_id"`
		Scope     string `json:"scope"`
		Reason    string `json:"reason"`
		BaseState string `json:"expected_release_state,omitempty"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if !validUUID(q.Device) || !normalizedScope(q.Scope) || !bounded(q.Reason, 2000) || q.BaseState != "" && !validUUID(q.BaseState) {
		return invalid
	}
	return s.mutateStatus(w, r, i, q, 201, func(tx *sql.Tx) (any, error) {
		release, err := s.releaseReady(r.Context(), tx, i.Tenant, r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		d, err := targetFor(r.Context(), tx, i.Tenant, q.Device)
		if err != nil {
			return nil, err
		}
		base, err := s.checkRollbackTarget(r.Context(), tx, i, release, d, q.Scope)
		if q.BaseState != "" && base.State != "" && q.BaseState != base.State {
			return nil, rollbackBaseChanged
		}
		if err = releaseTargetFault(err); err != nil {
			return nil, err
		}
		if err = requireIdleReleaseTasks(r.Context(), tx, d.id); errors.Is(err, conflict) {
			return nil, releaseTargetBusy
		} else if err != nil {
			return nil, err
		}
		task, err := putReleaseTask(tx, i, d, release.ID, "", "rollback_managed_state", q.Scope)
		if err != nil {
			return nil, err
		}
		return map[string]string{"task_id": task, "state": "queued"}, audit(tx, i, "release.rollback", release.ID, j(map[string]any{
			"device_id": q.Device, "scope": q.Scope, "reason": q.Reason, "base": base,
		}))
	})
}

type leasedRelease struct {
	releaseRecord
	device        deploymentTarget
	expires       int64
	action, scope string
}

func (s *Server) releaseForTask(ctx context.Context, db queryer, i Identity, id, action string) (releaseRecord, error) {
	switch action {
	case "install_client", "apply_config", "probe", "apply_release":
		var desired string
		if err := db.QueryRowContext(ctx, "SELECT desired_release FROM devices WHERE id=$1 AND tenant=$2", i.Device, i.Tenant).Scan(&desired); err != nil {
			return releaseRecord{}, err
		}
		if desired != id {
			return releaseRecord{}, releaseUnavailable
		}
	}
	return s.releaseReady(ctx, db, i.Tenant, id)
}

func (s *Server) leasedRelease(ctx context.Context, db queryer, i Identity, task string, generation int) (leasedRelease, error) {
	var id string
	var result leasedRelease
	now := time.Now().Unix()
	err := db.QueryRowContext(ctx, `SELECT release_id,expires,action,rollback_scope FROM tasks WHERE id=$1 AND device=$2 AND tenant=$3
		AND generation=$4 AND expires>$5 AND lease_until>$5 AND release_id<>'' AND cancel=0 AND status IN ('leased','running','waiting_user')`,
		task, i.Device, i.Tenant, generation, now).Scan(&id, &result.expires, &result.action, &result.scope)
	if errors.Is(err, sql.ErrNoRows) {
		return result, fault{409, "LEASE_LOST", "发布租约已失效"}
	}
	if err != nil {
		return result, err
	}
	result.releaseRecord, err = s.releaseForTask(ctx, db, i, id, result.action)
	if err != nil {
		return result, err
	}
	result.device, err = targetFor(ctx, db, i.Tenant, i.Device)
	if err == nil {
		err = s.checkTarget(ctx, db, i, result.releaseRecord, result.device, result.action, result.scope)
	}
	return result, err
}

func releaseGeneration(r *http.Request) (int, error) {
	raw := r.URL.Query().Get("generation")
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || strconv.Itoa(n) != raw {
		return 0, invalid
	}
	return n, nil
}

func (s *Server) releasePlan(w http.ResponseWriter, r *http.Request, i Identity) error {
	gen, err := releaseGeneration(r)
	if err != nil {
		return err
	}
	release, err := s.leasedRelease(r.Context(), s.DB, i, r.PathValue("id"), gen)
	if err != nil {
		return err
	}
	respond(w, 200, release.signed)
	return nil
}

func (r leasedRelease) deliverable(id string) bool {
	config := id == r.manifest.Spec.ConfigArtifact
	runtime := func() bool {
		return id == targetRuntime(r.releaseRecord, r.device) || slices.Contains(r.manifest.Spec.Dependencies, id)
	}
	switch r.action {
	case "apply_release":
		return config || runtime()
	case "install_client":
		return runtime()
	case "apply_config":
		return config
	case "rollback_managed_state":
		return config && (r.scope == "configuration" || r.scope == "configuration_and_skills")
	}
	return false
}

func (s *Server) artifactTicket(w http.ResponseWriter, r *http.Request, i Identity) error {
	var q struct {
		Purpose string `json:"purpose"`
		Device  string `json:"device_id"`
		Task    string `json:"task_id"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if q.Purpose != "install" || q.Device != i.Device || !validUUID(q.Task) {
		return invalid
	}
	gen, err := releaseGeneration(r)
	if err != nil {
		return err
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
	release, err := s.leasedRelease(ctx, tx, i, q.Task, gen)
	if err != nil {
		return err
	}
	id := r.PathValue("id")
	if !release.deliverable(id) {
		return denied
	}
	artifact, err := readArtifact(ctx, tx, i.Tenant, id)
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	ticket := uuid.NewString()
	expiry := min(now+300, release.expires)
	if _, err = tx.Exec("DELETE FROM artifact_tickets WHERE expires<=$1 AND tenant=$2", now, i.Tenant); err != nil {
		return err
	}
	if _, err = tx.Exec(`INSERT INTO artifact_tickets(id,tenant,artifact,task,device,generation,expires) VALUES($1,$2,$3,$4,$5,$6,$7)`,
		ticket, i.Tenant, id, q.Task, i.Device, gen, expiry); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	base := s.Config.PublicURL + "/artifact-download/" + ticket
	respond(w, 200, map[string]string{"ticket_id": ticket, "artifact_id": id, "archive_url": base + "/archive", "manifest_url": base + "/manifest",
		"signature_url": base + "/signature", "archive_sha256": artifact.SHA256, "expires_at": at(expiry)})
	return nil
}
func (s *Server) downloadArtifact(w http.ResponseWriter, r *http.Request, i Identity) error {
	ctx := r.Context()
	var id, task string
	var gen int
	err := s.DB.QueryRowContext(ctx, `SELECT artifact,task,generation FROM artifact_tickets WHERE id=$1 AND tenant=$2
		AND device=$3 AND expires>$4`, r.PathValue("ticket"), i.Tenant, i.Device, time.Now().Unix()).Scan(&id, &task, &gen)
	if err != nil {
		return err
	}
	release, err := s.leasedRelease(ctx, s.DB, i, task, gen)
	if err != nil {
		return err
	}
	if !release.deliverable(id) {
		return denied
	}
	switch r.PathValue("part") {
	case "manifest":
		respond(w, 200, release.signed.Manifest)
	case "signature":
		respond(w, 200, map[string][]byte{"signature": release.signed.Signature})
	case "archive":
		a, err := readArtifact(ctx, s.DB, i.Tenant, id)
		if err != nil {
			return err
		}
		body, err := s.blobs.Open(ctx, i.Tenant, a.SHA256)
		if err != nil {
			return err
		}
		defer body.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.FormatInt(a.Size, 10))
		w.Header().Set("Content-Disposition", `attachment; filename="artifact.bin"`)
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(12 * time.Minute))
		_, _ = io.CopyN(w, body, a.Size)
	default:
		return notFound
	}
	return nil
}
