package management

import (
	"database/sql"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const tenantPlatformSchema = `
ALTER TABLE tenants ADD COLUMN service_plan TEXT NOT NULL DEFAULT '';
ALTER TABLE tenants ADD COLUMN initial_invitation TEXT NOT NULL DEFAULT '';
`

func (i Identity) TenantOperator() bool { return i.Role == "platform" }
func (s *Server) AddTenantOperator(tenant, name, code, email string) error {
	return s.addOperator(tenant, name, "platform", code, email)
}

var tenantOIDCRequired = fault{422, "TENANT_OIDC_REQUIRED", "企业开通需要配置 OIDC 身份服务"}
var tenantSuspended = fault{403, "TENANT_SUSPENDED", "企业服务已暂停"}
var tenantClosed = fault{403, "TENANT_CLOSED", "企业服务已关闭"}

func tenantUnavailable(status string) fault {
	if status == "closed" {
		return tenantClosed
	}
	return tenantSuspended
}

const portalTenantAccess = "(t.active=1 OR (t.status IN ('suspended','closed') AND m.role IN ('admin','finance')))"

func restrictedTenantPath(r *http.Request) bool {
	path := r.URL.Path
	switch {
	case path == "/api/v1/me" || path == "/preview/logout" || path == "/api/v1/me/switch-tenant":
		return true
	case path == "/api/v1/tenant/exports" || r.Method == http.MethodGet && (r.PathValue("id") != "" &&
		(strings.HasPrefix(path, "/api/v1/tenant/exports/") || strings.HasPrefix(path, "/tenant-export/"))):
		return true
	case path == "/api/v1/tenant/wallet/reconciliation" || path == "/api/v1/tenant/wallet/reconciliation/resume":
		return true
	case r.PathValue("month") != "" && strings.HasPrefix(path, "/api/v1/tenant/monthly-bills/") &&
		(r.Method == http.MethodGet || r.Method == http.MethodPost && strings.HasSuffix(path, "/versions")):
		return true
	case path == "/api/v1/tenant/billing-reviews" ||
		(r.Method == http.MethodPost && r.PathValue("id") != "" && strings.HasPrefix(path, "/api/v1/tenant/billing-reviews/") && strings.HasSuffix(path, "/resolve")):
		return true
	case r.Method == http.MethodGet:
		if r.PathValue("id") != "" && strings.HasPrefix(path, "/api/v1/tenant/usage/") {
			return true
		}
		switch path {
		case "/api/v1/tenant/wallet", "/api/v1/tenant/wallet-entries", "/api/v1/tenant/usage", "/api/v1/tenant/usage/summary", "/api/v1/tenant/usage/options", "/api/v1/tenant/topups":
			return true
		}
	}
	return false
}

func (s *Server) listPlatformTenants(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.TenantOperator() {
		return denied
	}
	q := r.URL.Query()
	cursor := q.Get("cursor")
	if cursor != "" && !validUUID(cursor) {
		return invalid
	}
	limit := 50
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 100 {
			return invalid
		}
		limit = n
	}
	rows, err := s.DB.QueryContext(r.Context(), `SELECT id,name,status,record_version,created_at,billing_timezone FROM tenants
		WHERE id>$1 ORDER BY id LIMIT $2`, cursor, limit+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := make([]tenantContext, 0, limit)
	var next any
	for rows.Next() {
		if len(items) == limit {
			next = items[limit-1].ID
			break
		}
		var rec tenantContext
		var created int64
		if err = rows.Scan(&rec.ID, &rec.Name, &rec.Status, &rec.Version, &created, &rec.Timezone); err != nil {
			return err
		}
		rec.Currency, rec.Created = "CNY", at(created)
		items = append(items, rec)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	respond(w, 200, map[string]any{"items": items, "next_cursor": next, "has_more": next != nil})
	return nil
}

func (s *Server) createPlatformTenant(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.TenantOperator() {
		return denied
	}
	if s.oidc == nil {
		return tenantOIDCRequired
	}
	var q struct {
		tenantServiceSettings
		Name  string `json:"name"`
		Email string `json:"admin_email"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if q.Timezone == "" {
		q.Timezone = budgetZone
	}
	email, valid := normalizedEmail(q.Email)
	if !valid || !validSkillText(q.Name, 120) || !q.valid() || q.Plan == "" {
		return invalid
	}
	q.Email = email
	if s.resolveSeedSkillsMode() != "none" {
		if err := s.ensureSkillPipelineSchema(r.Context()); err != nil {
			return err
		}
	}
	return s.mutateStatus(w, r, i, q, 201, func(tx *sql.Tx) (any, error) {
		ctx := r.Context()
		if err := s.dialect.Lock(ctx, tx, "bootstrap", q.Name); err != nil {
			return nil, err
		}
		var exists bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM tenants WHERE name=$1)", q.Name).Scan(&exists); err != nil {
			return nil, err
		}
		if exists {
			return nil, conflict
		}
		id, seed, now := uuid.NewString(), uuid.NewString(), time.Now().Unix()
		if _, err := tx.Exec("INSERT INTO tenants(id,name,service_plan,created_at,billing_timezone,service_region) VALUES($1,$2,$3,$4,$5,$6)", id, q.Name, q.Plan, now, q.Timezone, q.Region); err != nil {
			return nil, err
		}
		if _, err := tx.Exec("INSERT INTO wallets(tenant) VALUES($1)", id); err != nil {
			return nil, err
		}
		if _, err := tx.Exec("INSERT INTO members(id,tenant,name,role,created_at) VALUES($1,$2,'企业模板','system',$3)", seed, id, now); err != nil {
			return nil, err
		}
		if err := s.seedTenantSkills(tx, id, seed); err != nil {
			return nil, err
		}
		actor := Identity{Tenant: id, Member: i.Member, Role: i.Role}
		inv, err := s.createEmailInvitation(tx, actor, inviteInput{Email: q.Email, Name: "企业管理员", Roles: []string{"tenant_admin"}}, false)
		if err != nil {
			return nil, err
		}
		if _, err = tx.Exec("UPDATE tenants SET initial_invitation=$1 WHERE id=$2", inv.ID, id); err != nil {
			return nil, err
		}
		if err = audit(tx, actor, "platform.tenant.create", id, j(q.tenantServiceSettings)); err != nil {
			return nil, err
		}
		return readTenantContext(ctx, tx, id)
	})
}

func (s *Server) platformInitialInvitation(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.TenantOperator() {
		return denied
	}
	var id string
	tenant := r.PathValue("id")
	err := s.DB.QueryRowContext(r.Context(), `SELECT e.id FROM tenants t JOIN email_invitations e ON e.id=t.initial_invitation AND e.tenant=t.id
		WHERE t.id=$1 AND t.active=1 AND e.state='pending' AND e.expires>$2`, tenant, time.Now().Unix()).Scan(&id)
	if err != nil {
		return err
	}
	respond(w, 200, map[string]string{"invitation_url": s.Config.PublicURL + "/#invite=" + s.invitationToken(id)})
	return nil
}

func (s *Server) updatePlatformTenant(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.TenantOperator() {
		return denied
	}
	id := r.PathValue("id")
	var q struct {
		Status string `json:"status"`
		Reason string `json:"reason"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	version, err := matchVersion(r)
	if err != nil {
		return err
	}
	if !validUUID(id) || !bounded(q.Reason, 2000) || q.Status != "active" && q.Status != "suspended" && q.Status != "closed" {
		return invalid
	}
	if id == i.Tenant && q.Status != "active" {
		return denied
	}
	return s.mutateForTenant(w, r, i, []any{q, version}, 200, id, func(tx *sql.Tx) (any, error) {
		var state string
		var current int64
		query := s.dialect.ForUpdate("SELECT status,record_version FROM tenants WHERE id=$1")
		if err := tx.QueryRow(query, id).Scan(&state, &current); err != nil {
			return nil, err
		}
		if current != version || state == "closed" || state == q.Status {
			return nil, conflict
		}
		if q.Status != "active" {
			var platformAnchor bool
			if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM members WHERE tenant=$1 AND active=1 AND role='platform')", id).Scan(&platformAnchor); err != nil {
				return nil, err
			}
			if platformAnchor {
				return nil, fault{409, "OPERATOR_TENANT_REQUIRED", "存在平台运营账号的企业须保持可用"}
			}
		}
		if _, err := tx.Exec(`UPDATE tenants SET status=$1,active=CASE WHEN $1='active' THEN 1 ELSE 0 END,record_version=record_version+1
			WHERE id=$2`, q.Status, id); err != nil {
			return nil, err
		}
		if q.Status != "active" {
			if _, err := tx.Exec(`UPDATE tasks SET resource_version=resource_version+1,cancel=1,status=CASE WHEN status='queued' THEN 'canceled' ELSE status END
				WHERE tenant=$1 AND status IN ('queued','leased','running','waiting_user')`, id); err != nil {
				return nil, err
			}
			if _, err := tx.Exec(`UPDATE rollouts SET state='paused',version=version+1,pause_reason='TENANT_UNAVAILABLE' WHERE tenant=$1 AND state='active'`, id); err != nil {
				return nil, err
			}
		}
		if q.Status == "closed" {
			if _, err := tx.Exec("UPDATE devices SET revoked=1 WHERE tenant=$1", id); err != nil {
				return nil, err
			}
		}
		actor := Identity{Tenant: id, Member: i.Member, Role: i.Role}
		detail := map[string]string{"previous_status": state, "status": q.Status, "reason": q.Reason}
		if err := audit(tx, actor, "platform.tenant.status", id, j(detail)); err != nil {
			return nil, err
		}
		return readTenantContext(r.Context(), tx, id)
	})
}
