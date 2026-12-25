package management

import (
	"database/sql"
	"errors"
	"net/http"
)

type releaseTargetOption struct {
	ID      string        `json:"device_id"`
	Allowed bool          `json:"selectable"`
	Code    string        `json:"code,omitempty"`
	Message string        `json:"message,omitempty"`
	Base    *rollbackBase `json:"rollback_base,omitempty"`
}

var releaseTargetBusy = fault{409, "RELEASE_TARGET_BUSY", "此设备已有进行中的发布任务"}
var releaseTargetAssigned = fault{409, "RELEASE_TARGET_ASSIGNED", "此设备已在当前灰度批次"}
var releaseTargetUnsupported = fault{409, "RELEASE_TARGET_ENVIRONMENT", "设备系统构建、架构或部署器版本与发布不匹配"}
var releaseTargetSkills = fault{409, "RELEASE_TARGET_SKILLS", "设备所属成员无法领取此发布包含的技能"}

func releaseTargetFault(err error) error {
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return releaseTargetSkills
	case errors.Is(err, rolloutGate):
		return releaseTargetUnsupported
	default:
		return err
	}
}

func (s *Server) checkReleaseTargets(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.ReleaseOperator() {
		return denied
	}
	q := r.URL.Query()
	releaseID, rolloutID := r.PathValue("id"), q.Get("rollout_id")
	scope := q.Get("rollback_scope")
	ids := q["device_id"]
	if !validUUID(releaseID) || rolloutID != "" && !validUUID(rolloutID) || !validIDList(ids, 1, 20) ||
		scope != "" && (!normalizedScope(scope) || rolloutID != "") {
		return invalid
	}
	ctx := r.Context()
	tx, err := s.usageReadTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	release, err := s.releaseReady(ctx, tx, i.Tenant, releaseID)
	if err != nil {
		return err
	}
	if rolloutID != "" {
		var found string
		if err = tx.QueryRowContext(ctx, "SELECT id FROM rollouts WHERE tenant=$1 AND release_id=$2 AND id=$3",
			i.Tenant, releaseID, rolloutID).Scan(&found); err != nil {
			return err
		}
	}
	options := make([]releaseTargetOption, 0, len(ids))
	for _, id := range ids {
		option := releaseTargetOption{ID: id}
		d, err := targetFor(ctx, tx, i.Tenant, id)
		if errors.Is(err, sql.ErrNoRows) {
			err = notFound
		} else if err == nil && scope != "" {
			base, checkErr := s.checkRollbackTarget(ctx, tx, i, release, d, scope)
			err = releaseTargetFault(checkErr)
			if base.State != "" && base.Version != "" {
				option.Base = &base
			}
		} else if err == nil {
			err = releaseTargetFault(s.checkTarget(ctx, tx, i, release, d, "apply_release", ""))
		}
		if err == nil && rolloutID != "" {
			var assigned bool
			err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM rollout_targets WHERE rollout=$1 AND device=$2)",
				rolloutID, id).Scan(&assigned)
			if err == nil && assigned {
				err = releaseTargetAssigned
			}
		}
		if err == nil {
			err = requireIdleReleaseTasks(ctx, tx, id)
			if errors.Is(err, conflict) {
				err = releaseTargetBusy
			}
		}
		var reason fault
		switch {
		case err == nil:
			option.Allowed = true
		case errors.As(err, &reason):
			option.Code, option.Message = reason.code, reason.message
		default:
			return err
		}
		options = append(options, option)
	}
	respond(w, http.StatusOK, map[string]any{"items": options})
	return nil
}
