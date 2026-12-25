package management

import (
	"database/sql"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type deploymentSummary struct {
	Started             int                 `json:"started"`
	Eligible            int                 `json:"eligible"`
	UnknownEligibility  int                 `json:"unknown_eligibility"`
	SelfServiceReady    int                 `json:"self_service_ready"`
	SelfServiceInterval *deploymentInterval `json:"self_service_interval,omitempty"`
	Stages              map[string]int      `json:"stages"`
	Outcomes            map[string]int      `json:"outcomes"`
}

type deploymentInterval struct {
	Lower float64 `json:"lower"`
	Upper float64 `json:"upper"`
}

type deploymentCumulative struct {
	Eligible         int                 `json:"eligible"`
	SelfServiceReady int                 `json:"self_service_ready"`
	Interval         *deploymentInterval `json:"self_service_interval,omitempty"`
	TargetStatus     string              `json:"target_status"`
}

const deploymentSelfService = `a.eligible=1 AND a.business_verified>0 AND a.manual_install=0 AND a.admin_intervention=0 AND a.canceled=0`

// Use the two-sided Wilson score interval so small and all-success cohorts
// retain uncertainty even when the observed rate is at a boundary.
func wilson95Interval(successes, samples int) *deploymentInterval {
	if samples == 0 {
		return nil
	}
	const z = 1.959963984540054
	n := float64(samples)
	p := float64(successes) / n
	adjustment := z * z / n
	center := p + adjustment/2
	margin := z * math.Sqrt((p*(1-p)+adjustment/4)/n)
	return &deploymentInterval{
		Lower: max(0, (center-margin)/(1+adjustment)),
		Upper: min(1, (center+margin)/(1+adjustment)),
	}
}

func deploymentTargetStatus(successes, samples int, demo bool) string {
	const minimumSamples, samplesPerFailure = 100, 50
	switch {
	case demo:
		return "demonstration"
	case samples < minimumSamples:
		return "collecting"
	case samples-successes <= samples/samplesPerFailure:
		return "met"
	default:
		return "below_target"
	}
}

type deploymentObservation struct {
	ID          string `json:"attempt_id"`
	Target      string `json:"target"`
	Started     string `json:"started_at"`
	Device      string `json:"device_id,omitempty"`
	Stage       string `json:"stage"`
	OSBuild     string `json:"os_build,omitempty"`
	Precheck    string `json:"precheck_result,omitempty"`
	Code        string `json:"precheck_code,omitempty"`
	LatestCode  string `json:"last_precheck_code,omitempty"`
	Account     string `json:"account,omitempty"`
	PortalRoute string `json:"portal_route,omitempty"`
	Failure     string `json:"failure_code,omitempty"`
	Eligible    bool   `json:"eligible"`
	Blocked     bool   `json:"blocked"`
	Unsupported bool   `json:"unsupported"`
	Failed      bool   `json:"failed"`
	Canceled    bool   `json:"user_canceled"`
	Manual      bool   `json:"manual_install"`
	Admin       bool   `json:"admin_intervention"`
}

var deploymentStages = []string{"invited", "download_started", "precheck_finished", "device_bound", "install_finished", "runtime_verified", "business_verified", "first_real_use"}

func (s *Server) deploymentStatistics(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	days := 30
	if raw := r.URL.Query().Get("days"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || (parsed != 7 && parsed != 30 && parsed != 90) {
			return invalid
		}
		days = parsed
	}
	end := skillActivityDay(time.Now()).AddDate(0, 0, 1)
	start := end.AddDate(0, 0, -days)
	ctx := r.Context()
	var invited int
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(DISTINCT target) FROM audit WHERE tenant=$1 AND created>=$2 AND created<$3
		AND action IN ('member.invite','member.email_invite')`, i.Tenant, start.Unix(), end.Unix()).Scan(&invited); err != nil {
		return err
	}
	var cumulative deploymentCumulative
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*),COUNT(CASE WHEN `+deploymentSelfService+` THEN 1 END)
		FROM deployment_attempts a WHERE a.tenant=$1 AND a.started>0 AND a.started<$2 AND a.eligible=1`,
		i.Tenant, end.Unix()).Scan(&cumulative.Eligible, &cumulative.SelfServiceReady); err != nil {
		return err
	}
	cumulative.Interval = wilson95Interval(cumulative.SelfServiceReady, cumulative.Eligible)
	cumulative.TargetStatus = deploymentTargetStatus(cumulative.SelfServiceReady, cumulative.Eligible, s.Config.Demo)
	rows, err := s.DB.QueryContext(ctx, `SELECT a.id,a.target,a.device,a.build,a.precheck_result,a.precheck_code,a.last_precheck_code,a.failure_code,
		a.precheck_account,a.precheck_portal_route,
		a.eligible=1,a.blocked=1,a.unsupported=1,a.failed=1,a.canceled=1,a.manual_install=1,a.admin_intervention=1,
		a.started, (`+deploymentSelfService+`),
		a.invited,a.downloaded,a.prechecked,a.bound,a.installed,a.runtime_verified,a.business_verified,
		COALESCE((SELECT MIN(u.created) FROM usage_requests u WHERE a.business_verified>0 AND u.device=a.device AND u.tenant=a.tenant
		AND u.deployment_use_at>0 AND u.deployment_use_at>a.business_verified AND u.state='settled' AND u.amount IS NOT NULL),0)
		FROM deployment_attempts a WHERE a.tenant=$1 AND a.started>=$2 AND a.started<$3
		ORDER BY a.started DESC,a.id DESC`, i.Tenant, start.Unix(), end.Unix())
	if err != nil {
		return err
	}
	defer rows.Close()
	result := deploymentSummary{Stages: map[string]int{}, Outcomes: map[string]int{}}
	items := make([]deploymentObservation, 0, 100)
	for rows.Next() {
		var item deploymentObservation
		var device sql.NullString
		var began int64
		var selfService bool
		var marks [8]int64
		if err = rows.Scan(&item.ID, &item.Target, &device, &item.OSBuild, &item.Precheck, &item.Code, &item.LatestCode, &item.Failure,
			&item.Account, &item.PortalRoute,
			&item.Eligible, &item.Blocked, &item.Unsupported, &item.Failed, &item.Canceled, &item.Manual, &item.Admin, &began, &selfService,
			&marks[0], &marks[1], &marks[2], &marks[3], &marks[4], &marks[5], &marks[6], &marks[7]); err != nil {
			return err
		}
		item.Device, item.Started = device.String, at(began)
		result.Started++
		for index, stage := range deploymentStages {
			if marks[index] != 0 {
				item.Stage = stage
				result.Stages[stage]++
			}
		}
		if item.Eligible {
			result.Eligible++
			if selfService {
				result.SelfServiceReady++
			}
		} else if !item.Unsupported {
			result.UnknownEligibility++
		}
		for key, found := range map[string]bool{"blocked": item.Blocked, "unsupported": item.Unsupported, "failed": item.Failed,
			"user_canceled": item.Canceled, "manual_install": item.Manual, "admin_intervention": item.Admin} {
			if found {
				result.Outcomes[key]++
			}
		}
		if len(items) < cap(items) {
			items = append(items, item)
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	result.SelfServiceInterval = wilson95Interval(result.SelfServiceReady, result.Eligible)
	respond(w, 200, map[string]any{"summary": result, "self_service_cumulative": cumulative, "items": items, "invited_members": invited,
		"start_at": start.Format(time.RFC3339), "end_at": end.Format(time.RFC3339)})
	return nil
}

func (s *Server) deploymentAssistance(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	id := r.PathValue("id")
	var q struct {
		Kind   string `json:"kind"`
		Reason string `json:"reason"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	q.Reason = strings.TrimSpace(q.Reason)
	if !validUUID(id) || (q.Kind != "manual_install" && q.Kind != "admin_intervention") || !bounded(q.Reason, 500) {
		return invalid
	}
	return s.mutate(w, r, i, q, func(tx *sql.Tx) (any, error) {
		var manual, admin, completed bool
		if err := tx.QueryRow(`SELECT manual_install=1,admin_intervention=1,business_verified>0 FROM deployment_attempts
			WHERE id=$1 AND tenant=$2 AND started>0`, id, i.Tenant).Scan(&manual, &admin, &completed); err != nil {
			return nil, err
		}
		if q.Kind == "manual_install" && manual || q.Kind == "admin_intervention" && admin {
			return map[string]bool{"recorded": true}, nil
		}
		if completed {
			return nil, conflict
		}
		if _, err := tx.Exec(`UPDATE deployment_attempts SET manual_install=CASE WHEN $1='manual_install' THEN 1 ELSE manual_install END,
			admin_intervention=CASE WHEN $1='admin_intervention' THEN 1 ELSE admin_intervention END WHERE id=$2 AND tenant=$3`,
			q.Kind, id, i.Tenant); err != nil {
			return nil, err
		}
		return map[string]bool{"recorded": true}, audit(tx, i, "deployment."+q.Kind, id, q.Reason)
	})
}
