package management

import (
	"context"
	"fmt"
	"slices"
	"time"
)

const customerPilotMinimum = 5

var nextRolloutStage = map[string]string{"internal": "customer_pilot", "customer_pilot": "twenty_percent", "twenty_percent": "full"}
var rolloutTasksPending = fault{409, "ROLLOUT_TASKS_PENDING", "请先完成待执行的部署任务，并处理已取消或过期的任务"}
var rolloutCLIGate = fault{409, "ROLLOUT_CLI_VERIFICATION_REQUIRED", "请在本阶段已部署的设备上完成当前发布的 CLI 样例验证"}
var rolloutPilotMinimum = fault{409, "ROLLOUT_PILOT_MINIMUM_REQUIRED", "正式灰度至少需要 5 台客户试点设备通过当前发布的 CLI 样例"}

type rolloutAdvanceBlocker struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type rolloutAdvanceStatus struct {
	NextStage       string                 `json:"next_stage"`
	StageSucceeded  int                    `json:"stage_succeeded"`
	StageVerified   int                    `json:"stage_cli_verified"`
	PilotMinimum    int                    `json:"pilot_minimum,omitempty"`
	ObservationFrom string                 `json:"observation_started_at,omitempty"`
	EligibleAt      string                 `json:"eligible_at,omitempty"`
	Timezone        string                 `json:"timezone,omitempty"`
	Blocker         *rolloutAdvanceBlocker `json:"blocker,omitempty"`
}

func (v *rolloutAdvanceStatus) block(f fault) {
	if v.Blocker == nil {
		v.Blocker = &rolloutAdvanceBlocker{Code: f.code, Message: f.message}
	}
}

func pilotObservationDeadline(since time.Time) time.Time {
	for days, offset := 0, 1; ; offset++ {
		date := since.AddDate(0, 0, offset)
		if date.Weekday() != time.Saturday && date.Weekday() != time.Sunday {
			days++
		}
		if days == 2 {
			return date
		}
	}
}

func rolloutAdvanceReadiness(ctx context.Context, db queryer, i Identity, ro rolloutRecord, desktop []rolloutDesktopEnvironment, demo bool, now time.Time) (rolloutAdvanceStatus, error) {
	v := rolloutAdvanceStatus{NextStage: nextRolloutStage[ro.Stage]}
	var lastVerified int64
	// A phase with no new devices can build on the existing cohort. A customer
	// pilot always needs dedicated participants and cannot count internal devices.
	err := db.QueryRowContext(ctx, `SELECT COUNT(*),COUNT(CASE WHEN `+rolloutCurrentCLI+` THEN 1 END),
		COALESCE(MAX(CASE WHEN `+rolloutCurrentCLI+` THEN d.release_verified_at END),0)
		FROM rollout_targets rt JOIN devices d ON d.id=rt.device AND d.tenant=$1
		JOIN members m ON m.id=d.member AND m.tenant=d.tenant JOIN tasks t ON t.id=rt.task
		WHERE rt.rollout=$4 AND t.status='succeeded' AND (rt.stage=$5 OR ($5='twenty_percent' AND NOT EXISTS
			(SELECT 1 FROM rollout_targets current_stage WHERE current_stage.rollout=$4 AND current_stage.stage=$5)))`,
		i.Tenant, now.Unix(), ro.Release, ro.ID, ro.Stage).Scan(&v.StageSucceeded, &v.StageVerified, &lastVerified)
	if err != nil {
		return v, err
	}
	if ro.Status != "active" || v.NextStage == "" {
		v.block(rolloutGate)
	}
	if ro.Queued > 0 || ro.Blocked > 0 {
		v.block(rolloutTasksPending)
	}
	if v.StageVerified == 0 || v.StageVerified != v.StageSucceeded {
		v.block(rolloutCLIGate)
	}
	if ro.requiresDesktopWitness() && (len(desktop) == 0 || slices.ContainsFunc(desktop, func(e rolloutDesktopEnvironment) bool { return !e.Witnessed })) {
		v.block(rolloutDesktopGate)
	}
	if !demo && ro.Stage == "customer_pilot" {
		v.PilotMinimum = customerPilotMinimum
		zone := i.billingLocation()
		v.Timezone = zone.String()
		if v.StageVerified < v.PilotMinimum {
			v.block(rolloutPilotMinimum)
		} else if v.StageVerified == v.StageSucceeded {
			verified := time.Unix(lastVerified, 0).In(zone)
			deadline := pilotObservationDeadline(verified)
			v.ObservationFrom, v.EligibleAt = verified.Format(time.RFC3339), deadline.Format(time.RFC3339)
			if now.Before(deadline) {
				v.block(fault{409, "ROLLOUT_PILOT_OBSERVATION_REQUIRED", fmt.Sprintf("试点观察尚未结束，最早可于 %s（%s）扩大灰度",
					deadline.Format("2006-01-02 15:04:05"), zone)})
			}
		}
	}
	return v, nil
}
