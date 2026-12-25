package management

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"time"
)

const rolloutCompletionSchema = `
ALTER TABLE rollouts ADD COLUMN verified_completed INTEGER NOT NULL DEFAULT 0;
CREATE INDEX rollouts_pending_completion ON rollouts(tenant,release_id)
	WHERE stage='full' AND state IN ('active','completed') AND verified_completed=0;
`

func (s *Server) finalizeRolloutForDevice(ctx context.Context, tx *sql.Tx, w http.ResponseWriter, i Identity, device, release string) error {
	if release == "" {
		return nil
	}
	var id string
	err := tx.QueryRowContext(ctx, `SELECT r.id FROM rollouts r JOIN rollout_targets rt ON rt.rollout=r.id
		WHERE r.tenant=$1 AND r.release_id=$2 AND rt.device=$3 AND r.stage='full'
		AND r.state IN ('active','completed') AND r.verified_completed=0`, i.Tenant, release, device).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	ro, err := readRollout(ctx, tx, i.Tenant, id)
	if err != nil {
		return err
	}
	_, err = s.finalizeRollout(ctx, tx, w, i, ro)
	return err
}

func (s *Server) finalizeRollout(ctx context.Context, tx *sql.Tx, w http.ResponseWriter, i Identity, ro rolloutRecord) (rolloutRecord, error) {
	if ro.Stage != "full" || (ro.Status != "active" && ro.Status != "completed") ||
		ro.VerifiedCompleted != "" || ro.Target == 0 || ro.CLIVerified != ro.Target {
		return ro, nil
	}
	environments, err := rolloutDesktopEnvironments(ctx, tx, i.Tenant, ro)
	if err != nil {
		return ro, err
	}
	if len(environments) == 0 || slices.ContainsFunc(environments, func(env rolloutDesktopEnvironment) bool { return !env.Witnessed }) {
		return ro, nil
	}
	if _, err = s.releaseReady(ctx, tx, i.Tenant, ro.Release); err != nil {
		if errors.Is(err, releaseUnavailable) || errors.Is(err, sql.ErrNoRows) {
			return ro, nil
		}
		return ro, err
	}
	now := time.Now().Unix()
	if _, err = tx.ExecContext(ctx, `UPDATE rollouts SET state='completed',version=version+1,verified_completed=$1 WHERE id=$2`, now, ro.ID); err != nil {
		return ro, err
	}
	previous := ro.Status
	ro.Status, ro.Version, ro.VerifiedCompleted = "completed", ro.Version+1, at(now)
	return ro, auditMutation(tx, w, i, "rollout.complete", "rollout", ro.ID, "已核对全量设备 CLI 验证与各系统环境桌面见证",
		auditField("status", previous, ro.Status), auditField("cli_verified_count", "", strconv.Itoa(ro.CLIVerified)),
		auditField("desktop_environments", "", j(environments)), auditField("verified_completed_at", "", ro.VerifiedCompleted))
}
