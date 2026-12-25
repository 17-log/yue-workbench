package management

import (
	"context"
	"errors"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

type pilotCounts struct {
	Targets  int `json:"targets"`
	Reported int `json:"reported"`
	CLI      int `json:"cli_verified"`
	Desktop  int `json:"desktop_witnessed"`
	Failed   int `json:"failed"`
	Blocked  int `json:"blocked"`
	Assisted int `json:"assisted"`
}

type pilotEnvironment struct {
	Environment string      `json:"environment"`
	Account     string      `json:"account"`
	PortalRoute string      `json:"portal_route"`
	Counts      pilotCounts `json:"counts"`
}

type pilotProgress struct {
	Demonstration  bool                  `json:"demonstration"`
	EvidenceReview bool                  `json:"evidence_review_required,omitempty"`
	Totals         pilotCounts           `json:"totals"`
	Environments   []pilotEnvironment    `json:"environments"`
	Advancement    *rolloutAdvanceStatus `json:"advancement,omitempty"`
}

const pilotEvidenceReviewRequired = "review_required"

func (s *Server) pilotEvidenceMode(ctx context.Context, db queryer, tenant string, release releaseRecord) (string, error) {
	if s.Config.Demo || release.Mode == protocol.ReleaseModeDemo {
		return protocol.ReleaseModeDemo, nil
	}
	err := s.checkReleaseMode(ctx, db, tenant, release.manifest)
	if errors.Is(err, releaseUnavailable) {
		return pilotEvidenceReviewRequired, nil
	}
	return protocol.ReleaseModeProduction, err
}

// One row per original pilot device, using the same evidence for the list,
// its aggregate checkpoint, and the CSV. Prior tasks contribute failures and
// blocks even after their replacements finish successfully.
const pilotDeviceSnapshot = `WITH pilot_devices AS (
	SELECT rt.device AS device_id,rt.environment,t.id AS task_id,t.err AS task_error_code,
		CASE WHEN t.status IN ('queued','leased','running','waiting_user') AND t.expires<=$2 THEN 'expired' ELSE t.status END AS task_status,
		COALESCE(NULLIF(a.precheck_account,''),'unknown') AS precheck_account,
		COALESCE(NULLIF(a.precheck_portal_route,''),'unknown') AS precheck_portal_route,
		COALESCE(a.id,'') AS deployment_attempt_id,COALESCE(a.precheck_result,'') AS precheck_result,
		COALESCE(a.last_precheck_code,'') AS last_precheck_code,
		EXISTS(SELECT 1 FROM tasks h JOIN task_events te ON te.task=h.id WHERE h.rollout_id=rt.rollout AND h.device=rt.device) AS reported,
		CASE WHEN t.status='succeeded' AND ` + rolloutCurrentCLI + ` THEN d.release_verified_at END AS cli_verified_at,
		CASE WHEN t.status='succeeded' AND ` + rolloutCurrentDesktop + ` THEN e.id END AS desktop_receipt_id,
		EXISTS(SELECT 1 FROM tasks h WHERE h.rollout_id=rt.rollout AND h.device=rt.device AND h.status='failed') AS ever_failed,
		(COALESCE(a.blocked,0)=1 OR EXISTS(SELECT 1 FROM tasks h WHERE h.rollout_id=rt.rollout AND h.device=rt.device
			AND (h.status='canceled' OR (h.status IN ('queued','leased','running','waiting_user') AND h.expires<=$2)))) AS ever_blocked,
		COALESCE(a.manual_install,0)=1 AS manual_install,COALESCE(a.admin_intervention,0)=1 AS admin_intervention,
		COALESCE(a.canceled,0)=1 AS employee_canceled
	FROM rollout_targets rt JOIN tasks t ON t.id=rt.task JOIN devices d ON d.id=rt.device
	JOIN members m ON m.id=d.member AND m.tenant=d.tenant LEFT JOIN desktop_sample_evidence e
		ON e.device=d.id AND e.tenant=d.tenant AND e.member=d.member AND ` + latestDesktopEvidence + `
	LEFT JOIN deployment_attempts a ON a.device=d.id AND a.tenant=d.tenant
	WHERE rt.rollout=$4 AND rt.stage='customer_pilot' AND d.tenant=$1
) `

func readPilotProgress(ctx context.Context, db rolloutQuerier, tenant string, ro rolloutRecord, demo bool) (*pilotProgress, error) {
	rows, err := db.QueryContext(ctx, pilotDeviceSnapshot+`SELECT environment,precheck_account,precheck_portal_route,
		COUNT(*),COUNT(CASE WHEN reported THEN 1 END),COUNT(cli_verified_at),COUNT(desktop_receipt_id),
		COUNT(CASE WHEN ever_failed THEN 1 END),COUNT(CASE WHEN ever_blocked THEN 1 END),
		COUNT(CASE WHEN manual_install OR admin_intervention THEN 1 END)
		FROM pilot_devices GROUP BY 1,2,3 ORDER BY 1,2,3`, tenant, time.Now().Unix(), ro.Release, ro.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	p := &pilotProgress{Demonstration: demo, Environments: []pilotEnvironment{}}
	for rows.Next() {
		var env pilotEnvironment
		c := &env.Counts
		if err := rows.Scan(&env.Environment, &env.Account, &env.PortalRoute,
			&c.Targets, &c.Reported, &c.CLI, &c.Desktop, &c.Failed, &c.Blocked, &c.Assisted); err != nil {
			return nil, err
		}
		p.Environments = append(p.Environments, env)
		p.Totals.Targets += c.Targets
		p.Totals.Reported += c.Reported
		p.Totals.CLI += c.CLI
		p.Totals.Desktop += c.Desktop
		p.Totals.Failed += c.Failed
		p.Totals.Blocked += c.Blocked
		p.Totals.Assisted += c.Assisted
	}
	return p, rows.Err()
}
