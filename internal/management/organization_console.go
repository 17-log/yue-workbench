package management

import (
	"database/sql"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
)

const organizationConsoleSchema = `
ALTER TABLE tenants ADD COLUMN contact_email TEXT NOT NULL DEFAULT '';
`

type organizationSettings struct {
	ID                    string `json:"id"`
	Name                  string `json:"name"`
	ContactEmail          string `json:"contact_email"`
	Status                string `json:"status"`
	EnableStrictRolloutUI bool   `json:"enable_strict_rollout_ui"`
	AllowMemberAPIKeys    bool   `json:"allow_member_api_keys"`
	Version               int64  `json:"version"`
}

func (s *Server) organizationSettings(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	current := organizationSettings{ID: i.Tenant}
	var strictInt, keysInt int
	err := s.DB.QueryRowContext(r.Context(), `
		SELECT name,contact_email,status,enable_strict_rollout_ui,allow_member_api_keys,record_version FROM tenants WHERE id=$1`, i.Tenant).
		Scan(&current.Name, &current.ContactEmail, &current.Status, &strictInt, &keysInt, &current.Version)
	if err != nil {
		return err
	}
	current.EnableStrictRolloutUI = strictInt != 0
	current.AllowMemberAPIKeys = keysInt != 0
	respond(w, http.StatusOK, current)
	return nil
}

func (s *Server) editOrganizationSettings(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	var q struct {
		Name                  *string `json:"name"`
		ContactEmail          *string `json:"contact_email"`
		EnableStrictRolloutUI *bool   `json:"enable_strict_rollout_ui"`
		AllowMemberAPIKeys    *bool   `json:"allow_member_api_keys"`
		Version               int64   `json:"version"`
		Reason                string  `json:"reason"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	q.Reason = strings.TrimSpace(q.Reason)
	if !s.Config.SelfHosted && q.Version < 1 {
		return invalid
	}
	if !bounded(q.Reason, 500) {
		return invalid
	}
	var nextName string
	if q.Name != nil {
		nextName = strings.TrimSpace(*q.Name)
		if !bounded(nextName, 180) || strings.ContainsAny(nextName, "\r\n\t") {
			return invalid
		}
	} else if !s.Config.SelfHosted {
		return invalid
	}
	var nextEmail string
	if q.ContactEmail != nil {
		nextEmail = strings.TrimSpace(*q.ContactEmail)
		if nextEmail != "" {
			email, ok := normalizedEmail(nextEmail)
			if !ok {
				return invalid
			}
			nextEmail = email
		}
	}
	return s.mutate(w, r, i, q, func(tx *sql.Tx) (any, error) {
		current := organizationSettings{ID: i.Tenant}
		var strictInt, keysInt int
		if err := tx.QueryRowContext(r.Context(), `
			SELECT name,contact_email,status,enable_strict_rollout_ui,allow_member_api_keys,record_version FROM tenants WHERE id=$1`, i.Tenant).
			Scan(&current.Name, &current.ContactEmail, &current.Status, &strictInt, &keysInt, &current.Version); err != nil {
			return nil, err
		}
		current.EnableStrictRolloutUI = strictInt != 0
		current.AllowMemberAPIKeys = keysInt != 0
		if q.Version > 0 && current.Version != q.Version {
			return nil, conflict
		}
		targetName := current.Name
		if q.Name != nil {
			targetName = nextName
		}
		targetEmail := current.ContactEmail
		if q.ContactEmail != nil {
			targetEmail = nextEmail
		}
		targetStrict := current.EnableStrictRolloutUI
		if q.EnableStrictRolloutUI != nil {
			targetStrict = *q.EnableStrictRolloutUI
		}
		targetKeys := current.AllowMemberAPIKeys
		if q.AllowMemberAPIKeys != nil {
			targetKeys = *q.AllowMemberAPIKeys
		}

		var changes []auditChange
		if current.Name != targetName {
			changes = append(changes, auditField("name", current.Name, targetName))
		}
		if current.ContactEmail != targetEmail {
			changes = append(changes, auditField("contact_email", current.ContactEmail, targetEmail))
		}
		if q.EnableStrictRolloutUI != nil && current.EnableStrictRolloutUI != targetStrict {
			changes = append(changes, auditBool("enable_strict_rollout_ui", current.EnableStrictRolloutUI, targetStrict))
		}
		if q.AllowMemberAPIKeys != nil && current.AllowMemberAPIKeys != targetKeys {
			changes = append(changes, auditBool("allow_member_api_keys", current.AllowMemberAPIKeys, targetKeys))
		}
		if len(changes) == 0 {
			return current, nil
		}
		b2i := func(v bool) int {
			if v {
				return 1
			}
			return 0
		}
		_, err := tx.ExecContext(r.Context(), `
			UPDATE tenants SET name=$1,contact_email=$2,enable_strict_rollout_ui=$3,allow_member_api_keys=$4,record_version=record_version+1 WHERE id=$5`,
			targetName, targetEmail, b2i(targetStrict), b2i(targetKeys), i.Tenant)
		if err != nil {
			return nil, err
		}
		reason := q.Reason
		if reason == "" && s.Config.SelfHosted {
			reason = "更新组织设置"
		}
		if err = auditMutation(tx, w, i, "organization.update", "tenant", i.Tenant, reason, changes...); err != nil {
			return nil, err
		}
		current.Name, current.ContactEmail = targetName, targetEmail
		current.EnableStrictRolloutUI, current.AllowMemberAPIKeys = targetStrict, targetKeys
		current.Version++
		return current, nil
	})
}

func (s *Server) organizationLogin(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	settings := map[string]any{
		"oidc_enabled": s.oidc != nil,
		"callback_url": s.Config.PublicURL + "/auth/oidc/callback",
	}
	if s.oidc != nil {
		settings["issuer"] = s.Config.OIDC.Issuer
	}
	respond(w, http.StatusOK, settings)
	return nil
}

const memberDirectoryJoins = `
	FROM members m LEFT JOIN membership_identities i ON i.tenant=m.tenant AND i.member=m.id
	LEFT JOIN users u ON u.id=i.user_id`
const memberDirectoryScope = `
	WHERE m.tenant=$1 AND m.role NOT IN ('system','finance','release','support','platform','pricing')`
const memberDirectoryFrom = memberDirectoryJoins + memberDirectoryScope

const memberDirectoryFilters = `
	AND ($2='' OR LOWER(m.name) LIKE $2 ESCAPE '!' OR LOWER(COALESCE(m.username,'')) LIKE $2 ESCAPE '!' OR LOWER(COALESCE(u.email,'')) LIKE $2 ESCAPE '!')
	AND ($3='' OR m.role=$3)
	AND ($4='' OR ($4='unassigned' AND m.department='') OR m.department=$4)
	AND ($5='' OR ($5='active' AND m.active=1) OR ($5='inactive' AND m.active=0))`

func (s *Server) memberDirectory(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() && !i.DeptAdmin() {
		return denied
	}
	q := r.URL.Query()
	role, status := q.Get("role"), q.Get("status")
	department, err := i.departmentScope(q.Get("department"))
	if err != nil {
		return err
	}
	summaryDepartment := ""
	if i.DeptAdmin() {
		summaryDepartment = department
	}
	if (role != "" && role != "admin" && role != "member" && role != "reviewer" && role != "dept_admin" && role != "ops") ||
		(status != "" && status != "active" && status != "inactive") {
		return invalid
	}
	search := strings.ToLower(strings.TrimSpace(q.Get("q")))
	if len(search) > 240 {
		return invalid
	}
	if search != "" {
		search = "%" + strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(search) + "%"
	}
	page := 1
	if raw := q.Get("page"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100000 {
			return invalid
		}
		page = n
	}
	const size = 20
	ctx := r.Context()
	var total, active, pending, matched int
	err = s.DB.QueryRowContext(ctx, `SELECT
        COUNT(*),COUNT(CASE WHEN m.active=1 THEN 1 END),
        (SELECT COUNT(*) FROM email_invitations e JOIN members im ON im.tenant=e.tenant AND im.id=e.member
          WHERE e.tenant=$1 AND e.state='pending' AND e.expires>$2 AND ($3='' OR im.department=$3))
        `+memberDirectoryFrom+` AND ($3='' OR m.department=$3)`,
		i.Tenant, time.Now().Unix(), summaryDepartment).Scan(&total, &active, &pending)
	if err != nil {
		return err
	}
	args := []any{i.Tenant, search, role, department, status}
	err = s.DB.QueryRowContext(ctx, "SELECT COUNT(*)"+memberDirectoryFrom+memberDirectoryFilters, args...).Scan(&matched)
	if err != nil {
		return err
	}
	page = min(page, max(1, (matched+size-1)/size))
	rows, err := s.DB.QueryContext(ctx, `SELECT m.id,m.name,COALESCE(m.username,''),m.role,m.active,m.department,COALESCE(u.email,''),
		`+ledger.EffectiveCap("(SELECT cap FROM member_caps WHERE tenant=m.tenant AND member=m.id)")+`,
		COALESCE((SELECT version FROM member_caps WHERE tenant=m.tenant AND member=m.id),1)`+
		memberDirectoryJoins+ledger.BudgetRuleJoin("m.tenant", "m.id", "$8")+memberDirectoryScope+
		memberDirectoryFilters+` ORDER BY m.name,m.id LIMIT $6 OFFSET $7`,
		append(args, size, (page-1)*size, billingMonth(time.Now(), i.billingLocation()))...)
	if err != nil {
		return err
	}
	defer rows.Close()
	type memberRow struct {
		ID            string  `json:"member_id"`
		Name          string  `json:"display_name"`
		Username      string  `json:"username"`
		Role          string  `json:"role"`
		Active        bool    `json:"active"`
		Department    string  `json:"department_id"`
		Email         string  `json:"email"`
		Budget        *string `json:"limit_micro_cny"`
		BudgetVersion int64   `json:"budget_version"`
	}
	items := make([]memberRow, 0, size)
	for rows.Next() {
		var item memberRow
		var enabled int
		var cap sql.NullInt64
		if err = rows.Scan(&item.ID, &item.Name, &item.Username, &item.Role, &enabled, &item.Department, &item.Email, &cap, &item.BudgetVersion); err != nil {
			return err
		}
		item.Active = enabled == 1
		item.Budget = auditLimit(cap)
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	respond(w, http.StatusOK, map[string]any{
		"items": items, "page": page, "page_size": size, "matched": matched,
		"total": total, "active": active, "pending_invitations": pending,
	})
	return nil
}
