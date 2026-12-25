package management

import (
	"net/http"
	"strconv"
	"time"
)

type skillROIItem struct {
	Slug        string `json:"slug"`
	DisplayName string `json:"display_name"`
	Invocations int64  `json:"invocations"`
	UniqueUsers int64  `json:"unique_users"`
	Requests    int64  `json:"requests"`
	TotalTokens int64  `json:"total_tokens"`
	ActualMicro int64  `json:"actual_micro"`
	LastUsedAt  string `json:"last_used_at"`
}

func (s *Server) skillROI(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !tenantUsageAccess(i) && !(i.DeptAdmin() && i.Department != "") {
		return denied
	}
	days := 30
	if values, ok := r.URL.Query()["days"]; ok {
		n, err := strconv.Atoi(values[0])
		if len(values) != 1 || err != nil || n < 1 || n > 365 {
			return invalid
		}
		days = n
	}
	to := time.Now().UTC()
	from := to.AddDate(0, 0, -days)
	// Compute window totals before limiting the leaderboard.
	rows, err := s.DB.QueryContext(r.Context(), `WITH ranked AS (
		SELECT skill_slug, COUNT(DISTINCT skill_invocation_key) AS invocations,
			COUNT(DISTINCT member) AS users, COUNT(*) AS requests,
			SUM(COALESCE(input_tokens,0)+COALESCE(output_tokens,0)) AS tokens,
			SUM(CASE WHEN state='settled' THEN COALESCE(amount,0) ELSE 0 END) AS actual_micro,
			MAX(created) AS last_used
		FROM usage_requests
		WHERE tenant=$1 AND created BETWEEN $2 AND $3 AND skill_slug<>'' AND sample_run=''
			AND (NOT $4 OR department_id=$5)
		GROUP BY skill_slug
	)
	SELECT r.skill_slug, COALESCE(NULLIF(s.name,''),r.skill_slug), r.invocations, r.users,
		r.requests, r.tokens, r.actual_micro, r.last_used, SUM(r.invocations) OVER (), COUNT(*) OVER ()
	FROM ranked r LEFT JOIN skills s ON s.tenant=$1 AND s.slug=r.skill_slug
	ORDER BY r.invocations DESC, r.actual_micro DESC, r.skill_slug LIMIT 50`,
		i.Tenant, from.Unix(), to.Unix(), i.DeptAdmin(), i.Department)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := []skillROIItem{}
	var total, active int64
	for rows.Next() {
		var item skillROIItem
		var last int64
		if err := rows.Scan(&item.Slug, &item.DisplayName, &item.Invocations, &item.UniqueUsers,
			&item.Requests, &item.TotalTokens, &item.ActualMicro, &last, &total, &active); err != nil {
			return err
		}
		item.LastUsedAt = at(last)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	respond(w, http.StatusOK, map[string]any{
		"window_days": days, "from": at(from.Unix()), "to": at(to.Unix()),
		"items": items, "total_invocations": total, "active_skills": active,
	})
	return nil
}
