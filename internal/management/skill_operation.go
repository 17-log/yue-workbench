package management

import (
	"net/http"
	"time"
)

func (s *Server) skillOperations(w http.ResponseWriter, r *http.Request, i Identity) error {
	device := r.PathValue("id")
	if !validUUID(device) {
		return notFound
	}
	ctx := r.Context()
	var allowed string
	if err := s.DB.QueryRowContext(ctx, "SELECT id FROM devices WHERE tenant=$1 AND member=$2 AND id=$3",
		i.Tenant, i.Member, device).Scan(&allowed); err != nil {
		return err
	}
	rows, err := s.DB.QueryContext(ctx, `WITH latest AS (
		SELECT t.id,t.skill,t.status,t.expires,t.cancel,
			ROW_NUMBER() OVER (PARTITION BY t.skill ORDER BY t.created DESC,t.rowid DESC) AS rank
		FROM tasks t JOIN skill_versions v ON v.id=t.skill JOIN skills s ON s.id=v.skill AND s.tenant=t.tenant
		WHERE t.tenant=$1 AND t.device=$2 AND t.member=$3 AND t.action='install_skill'
			AND s.archived=0 AND `+visibleDepartment(4)+` AND v.state='published')
		SELECT id,skill,status,expires,cancel FROM latest WHERE rank=1 AND status NOT IN ('succeeded','canceled')`,
		i.Tenant, allowed, i.Member, i.Department)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	now := time.Now().Unix()
	for rows.Next() {
		var id, skill, status string
		var expiry int64
		var cancel bool
		if err = rows.Scan(&id, &skill, &status, &expiry, &cancel); err != nil {
			return err
		}
		if expiry <= now && status != "failed" {
			status = "expired"
		}
		items = append(items, map[string]any{"task_id": id, "skill_version_id": skill, "state": status,
			"expires_at": at(expiry), "cancel_requested": cancel})
	}
	if err = rows.Err(); err != nil {
		return err
	}
	list(w, items)
	return nil
}
