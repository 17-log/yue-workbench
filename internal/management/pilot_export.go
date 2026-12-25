package management

import (
	"database/sql"
	"net/http"
	"strconv"
	"time"
)

const pilotExportKind = "pilot-evidence"

var pilotExportEmpty = fault{409, "ROLLOUT_PILOT_EMPTY", "此批次还没有客户试点设备"}

func (s *Server) exportPilotEvidence(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.ReleaseOperator() {
		return denied
	}
	var q struct{}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	id := r.PathValue("id")
	if !validUUID(id) {
		return invalid
	}
	ctx := r.Context()
	return s.mutateStatus(w, r, i, q, http.StatusAccepted, func(tx *sql.Tx) (any, error) {
		ro, err := readRollout(ctx, tx, i.Tenant, id)
		if err != nil {
			return nil, err
		}
		release, err := readRelease(ctx, tx, i.Tenant, ro.Release)
		if err != nil {
			return nil, err
		}
		mode, err := s.pilotEvidenceMode(ctx, tx, i.Tenant, release)
		if err != nil {
			return nil, err
		}
		now := time.Now()
		rows, err := tx.QueryContext(ctx, pilotDeviceSnapshot+`SELECT CAST($4 AS TEXT) AS rollout_id,CAST($3 AS TEXT) AS release_id,
			CAST($5 AS TEXT) AS release_version,CAST($6 AS TEXT) AS evidence_mode,CAST($7 AS TEXT) AS snapshot_at,
			device_id,environment,task_id,task_status,task_error_code,CASE WHEN reported THEN 1 ELSE 0 END AS reported,cli_verified_at,desktop_receipt_id,
			CASE WHEN ever_failed THEN 1 ELSE 0 END AS ever_failed,CASE WHEN ever_blocked THEN 1 ELSE 0 END AS ever_blocked,
			CASE WHEN manual_install THEN 1 ELSE 0 END AS manual_install,CASE WHEN admin_intervention THEN 1 ELSE 0 END AS admin_intervention,
			CASE WHEN employee_canceled THEN 1 ELSE 0 END AS employee_canceled,
			deployment_attempt_id,precheck_result,last_precheck_code,precheck_account,precheck_portal_route
			FROM pilot_devices ORDER BY environment,device_id`, i.Tenant, now.Unix(), ro.Release, ro.ID, release.Version, mode, at(now.Unix()))
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		contents, count, err := csvExportRows(rows, false)
		if err != nil {
			return nil, err
		}
		if count == 0 {
			return nil, pilotExportEmpty
		}
		receipt, err := s.saveExport(ctx, tx, i, pilotExportKind, "csv", contents, now)
		if err != nil {
			return nil, err
		}
		return receipt, auditMutation(tx, w, i, "rollout.pilot_export", "rollout", ro.ID, "导出客户试点设备回执",
			auditField("release_id", "", ro.Release), auditField("export_id", "", receipt.ID),
			auditField("evidence_mode", "", mode), auditField("row_count", "", strconv.Itoa(count)))
	})
}
