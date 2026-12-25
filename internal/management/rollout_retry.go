package management

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

const rolloutHistorySchema = `CREATE INDEX tasks_rollout_device ON tasks(rollout_id,device);`

type rolloutDeviceProblem struct {
	Device      string `json:"device_id"`
	Alias       string `json:"device_alias"`
	Environment string `json:"environment"`
	Stage       string `json:"stage"`
	Task        string `json:"task_id"`
	Status      string `json:"status"`
	Code        string `json:"error_code,omitempty"`
	Retryable   bool   `json:"retryable"`
}

const rolloutProblemTask = `(t.status IN ('failed','canceled') OR
	(t.status IN ('queued','leased','running','waiting_user') AND t.expires<=$2))`

var rolloutRetryBlocked = fault{409, "ROLLOUT_RETRY_BLOCKED", "请恢复灰度并核对设备、系统构建及当前分配，再重试原批次任务"}

func rolloutDeviceProblems(ctx context.Context, db rolloutQuerier, tenant string, ro rolloutRecord) ([]rolloutDeviceProblem, error) {
	rows, err := db.QueryContext(ctx, `SELECT rt.device,d.alias,rt.environment,rt.stage,t.id,
		CASE WHEN t.status IN ('failed','canceled') THEN t.status ELSE 'expired' END,t.err,
		d.revoked=0 AND d.expires>$2 AND m.active=1 AND d.desired_release=$4 AND d.agent=$5
			AND rt.environment=d.os||'/'||d.arch||'/'||d.build AND NOT EXISTS(SELECT 1 FROM tasks h
				WHERE h.device=d.id AND h.release_id<>'' AND h.expires>$2
				AND h.status IN ('queued','leased','running','waiting_user'))
		FROM rollout_targets rt JOIN tasks t ON t.id=rt.task JOIN devices d ON d.id=rt.device
		JOIN members m ON m.id=d.member WHERE d.tenant=$1 AND rt.rollout=$3 AND `+rolloutProblemTask+`
		ORDER BY rt.stage,rt.environment,d.alias,rt.device`, tenant, time.Now().Unix(), ro.ID, ro.Release, protocol.Version)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []rolloutDeviceProblem{}
	for rows.Next() {
		var item rolloutDeviceProblem
		if err = rows.Scan(&item.Device, &item.Alias, &item.Environment, &item.Stage, &item.Task, &item.Status, &item.Code, &item.Retryable); err != nil {
			return nil, err
		}
		item.Retryable = item.Retryable && ro.Status == "active"
		items = append(items, item)
	}
	return items, rows.Err()
}

func requireIdleReleaseTasks(ctx context.Context, db queryer, device string) error {
	var busy bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE device=$1 AND release_id<>''
		AND `+activeTask+` AND expires>$2)`, device, time.Now().Unix()).Scan(&busy)
	if err == nil && busy {
		return conflict
	}
	return err
}

func (s *Server) retryRolloutDevice(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.ReleaseOperator() {
		return denied
	}
	var q struct {
		Reason string `json:"reason"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	device := r.PathValue("device")
	if !validUUID(device) || !bounded(q.Reason, 2000) {
		return invalid
	}
	v, err := matchVersion(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	return s.mutate(w, r, i, []any{q, v}, func(tx *sql.Tx) (any, error) {
		ro, err := readRollout(ctx, tx, i.Tenant, r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		if ro.Version != v {
			return nil, conflict
		}
		if ro.Status != "active" {
			return nil, rolloutRetryBlocked
		}
		var oldTask, environment, desired string
		var retryable bool
		err = tx.QueryRowContext(ctx, `SELECT rt.task,rt.environment,d.desired_release,`+rolloutProblemTask+`
			FROM rollout_targets rt JOIN tasks t ON t.id=rt.task JOIN devices d ON d.id=rt.device
			WHERE d.tenant=$1 AND rt.rollout=$3 AND rt.device=$4`, i.Tenant, time.Now().Unix(), ro.ID, device).
			Scan(&oldTask, &environment, &desired, &retryable)
		if err != nil {
			return nil, err
		}
		if !retryable || desired != ro.Release {
			return nil, rolloutRetryBlocked
		}
		d, err := targetFor(ctx, tx, i.Tenant, device)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && environment != d.os+"/"+d.arch+"/"+d.build) {
			return nil, rolloutRetryBlocked
		}
		if err != nil {
			return nil, err
		}
		release, err := s.releaseReady(ctx, tx, i.Tenant, ro.Release)
		if err != nil {
			return nil, err
		}
		if err = s.checkTarget(ctx, tx, i, release, d, "apply_release", ""); err != nil {
			return nil, err
		}
		if err = requireIdleReleaseTasks(ctx, tx, device); err != nil {
			return nil, err
		}
		task, err := putReleaseTask(tx, i, d, release.ID, ro.ID, "apply_release", "")
		if err != nil {
			return nil, err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE rollout_targets SET task=$1 WHERE rollout=$2 AND device=$3", task, ro.ID, device); err != nil {
			return nil, err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE rollouts SET version=version+1 WHERE id=$1", ro.ID); err != nil {
			return nil, err
		}
		ro, err = readRollout(ctx, tx, i.Tenant, ro.ID)
		if err != nil {
			return nil, err
		}
		return ro, auditMutation(tx, w, i, "rollout.device_retry", "rollout", ro.ID, q.Reason,
			auditField("device_id", "", device), auditField("task_id", oldTask, task))
	})
}
