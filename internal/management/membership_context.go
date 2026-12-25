package management

import (
	"context"
	"database/sql"
	"net/http"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

const membershipContextSchema = `
ALTER TABLE members ADD COLUMN record_version INTEGER NOT NULL DEFAULT 1;
ALTER TABLE members ADD COLUMN created_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE tenants ADD COLUMN record_version INTEGER NOT NULL DEFAULT 1;
ALTER TABLE tenants ADD COLUMN created_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE tenants ADD COLUMN status TEXT NOT NULL DEFAULT 'active';
UPDATE members SET created_at=COALESCE((SELECT MIN(created) FROM email_invitations WHERE member=members.id),
	(SELECT applied_at FROM yue_schema_migrations WHERE version=1),0);
UPDATE tenants SET created_at=COALESCE((SELECT applied_at FROM yue_schema_migrations WHERE version=1),0),
	status=CASE WHEN active=1 THEN 'active' ELSE 'suspended' END;
`

type memberContext struct {
	ID         string   `json:"id"`
	UID        string   `json:"user_id"`
	Tenant     string   `json:"tenant_id"`
	Name       string   `json:"display_name"`
	Email      string   `json:"email"`
	Department any      `json:"department_id"`
	Roles      []string `json:"roles"`
	Status     string   `json:"status"`
	Version    int64    `json:"version"`
	Created    string   `json:"created_at"`
	role       string
}

type tenantContext struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Status   string `json:"status"`
	Timezone string `json:"timezone"`
	Currency string `json:"currency"`
	Version  int64  `json:"version"`
	Created  string `json:"created_at"`
}

type membershipChoice struct {
	Member string `json:"membership_id"`
	Tenant string `json:"tenant_id"`
	Name   string `json:"tenant_name"`
	Role   string `json:"role"`
}

func readMemberContext(ctx context.Context, db queryer, tenant, id string) (memberContext, error) {
	var m memberContext
	var department string
	var created int64
	var active, invited bool
	err := db.QueryRowContext(ctx, `SELECT m.id,COALESCE(u.id,m.id),m.tenant,m.name,COALESCE(u.email,''),m.department,m.role,m.active,
		m.record_version,m.created_at,EXISTS(SELECT 1 FROM email_invitations e WHERE e.member=m.id AND e.state='pending')
		OR EXISTS(SELECT 1 FROM invites e WHERE e.member=m.id AND e.expires>$3)
		FROM members m LEFT JOIN membership_identities mi ON mi.tenant=m.tenant AND mi.member=m.id LEFT JOIN users u ON u.id=mi.user_id
		WHERE m.tenant=$1 AND m.id=$2 AND m.role<>'system'`, tenant, id, time.Now().Unix()).
		Scan(&m.ID, &m.UID, &m.Tenant, &m.Name, &m.Email, &department, &m.role, &active, &m.Version, &created, &invited)
	m.Department = nullable(department)
	m.Created = at(created)
	m.Status = "disabled"
	if active {
		m.Status = "active"
	} else if invited {
		m.Status = "invited"
	}
	m.Roles = []string{}
	if mapped := map[string]string{"member": "member", "admin": "tenant_admin", "dept_admin": "dept_admin", "reviewer": "skill_reviewer", "ops": "ops"}[m.role]; mapped != "" {
		m.Roles = append(m.Roles, mapped)
	}
	return m, err
}

func readTenantContext(ctx context.Context, db queryer, id string) (tenantContext, error) {
	var result tenantContext
	var created int64
	err := db.QueryRowContext(ctx, "SELECT id,name,status,record_version,created_at,billing_timezone FROM tenants WHERE id=$1", id).
		Scan(&result.ID, &result.Name, &result.Status, &result.Version, &created, &result.Timezone)
	result.Currency, result.Created = "CNY", at(created)
	return result, err
}

func otherMemberships(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, member string) ([]membershipChoice, error) {
	rows, err := db.QueryContext(ctx, `SELECT m.id,t.id,t.name,m.role FROM membership_identities mine
		JOIN membership_identities candidate ON candidate.user_id=mine.user_id
		JOIN members m ON m.id=candidate.member AND m.tenant=candidate.tenant JOIN tenants t ON t.id=m.tenant
		WHERE mine.member=$1 AND m.id<>$1 AND m.active=1 AND `+portalTenantAccess+` ORDER BY t.name,m.id LIMIT 100`, member)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]membershipChoice, 0)
	for rows.Next() {
		var row membershipChoice
		if err = rows.Scan(&row.Member, &row.Tenant, &row.Name, &row.Role); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

func (s *Server) getMember(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	member, err := readMemberContext(r.Context(), s.DB, i.Tenant, r.PathValue("id"))
	if err != nil {
		return err
	}
	if len(member.Roles) == 0 {
		return notFound
	}
	respondMutation(w, 200, j(member))
	return nil
}

func (s *Server) switchTenant(w http.ResponseWriter, r *http.Request, i Identity) error {
	if s.oidc == nil {
		return denied
	}
	var q struct {
		Member string `json:"membership_id"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if !validUUID(q.Member) {
		return invalid
	}
	key := r.Header.Get("Idempotency-Key")
	if len(key) < 8 || len(key) > 128 {
		return fault{400, "IDEMPOTENCY_REQUIRED", "请提供有效的操作编号"}
	}
	old, err := r.Cookie("yue_session")
	if err != nil {
		return unauth
	}
	ctx := r.Context()
	targetQuery := `SELECT target.tenant FROM membership_identities previous
		JOIN membership_identities next ON next.user_id=previous.user_id
		JOIN members target ON target.id=next.member AND target.tenant=next.tenant JOIN tenants t ON t.id=target.tenant
		WHERE previous.member=$1 AND target.id=$2 AND target.active=1 AND t.active=1`
	var targetTenant string
	if err = s.DB.QueryRowContext(ctx, targetQuery, i.Member, q.Member).Scan(&targetTenant); err != nil {
		return err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.lockTenants(ctx, tx, i.Tenant, targetTenant); err != nil {
		return err
	}
	if err = s.lockPortal(r, tx, i); err != nil {
		return err
	}
	var current string
	if err = tx.QueryRowContext(ctx, targetQuery, i.Member, q.Member).Scan(&current); err != nil {
		return err
	}
	if current != targetTenant {
		return conflict
	}
	now := time.Now()
	member, err := readMemberContext(ctx, tx, targetTenant, q.Member)
	if err != nil {
		return err
	}
	tenant, err := readTenantContext(ctx, tx, targetTenant)
	if err != nil {
		return err
	}
	options, err := otherMemberships(ctx, tx, q.Member)
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(options))
	for _, choice := range options {
		ids = append(ids, choice.Member)
	}
	var expire int64
	if err = tx.QueryRow("SELECT expires FROM sessions WHERE token=$1 AND expires>$2", protocol.SHA([]byte(old.Value)), now.Unix()).Scan(&expire); err != nil {
		return err
	}
	raw := protocol.Token()
	if _, err = tx.Exec("INSERT INTO sessions(token,member,expires,auth_method) VALUES($1,$2,$3,'oidc')", protocol.SHA([]byte(raw)), q.Member, expire); err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM sessions WHERE token=$1", protocol.SHA([]byte(old.Value))); err != nil {
		return err
	}
	if err = audit(tx, i, "membership.switch", q.Member, targetTenant); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.writePortalCookie(w, raw, time.Unix(expire, 0))
	platform, caps := membershipCapabilities(member)
	respond(w, 200, map[string]any{"user_id": member.UID, "current_tenant": tenant, "membership": member, "other_membership_ids": ids,
		"platform_roles": platform, "capabilities": caps, "csrf_token": sessionCSRF(raw)})
	return nil
}

func membershipCapabilities(m memberContext) ([]string, []string) {
	platform, caps := []string{}, []string{}
	switch m.role {
	case "admin":
		caps = append(caps, "tenant.members.read", "tenant.budgets.read", "tenant.support.grant", "ops.channels.manage", "ops.usage.read")
	case "dept_admin":
		caps = append(caps, "skills.read", "device.authorization.confirm", "department.members.read", "department.budgets.manage", "department.usage.read")
	case "ops":
		caps = append(caps, "skills.read", "device.authorization.confirm", "ops.channels.manage", "ops.usage.read")
	case "member", "reviewer":
		caps = append(caps, "skills.read", "device.authorization.confirm")
	case "finance":
		platform = append(platform, "platform_finance")
		caps = append(caps, "platform.finance")
	case "release":
		platform = append(platform, "platform_release")
		caps = append(caps, "platform.release")
	case "pricing":
		platform = append(platform, "platform_pricing")
		caps = append(caps, "platform.pricing")
	case "platform":
		platform = append(platform, "platform_operator")
		caps = append(caps, "platform.tenant_provisioning")
	case "support":
		platform = append(platform, "platform_support")
		caps = append(caps, "support.authorized_tenant_context_only")
	}
	return platform, caps
}
