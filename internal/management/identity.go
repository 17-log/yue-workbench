package management

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/17-log/yue-workbench/protocol"
	"golang.org/x/crypto/argon2"
)

const govFinopsSchema = `
ALTER TABLE tenants ADD COLUMN enable_strict_rollout_ui INTEGER NOT NULL DEFAULT 0;
ALTER TABLE tenants ADD COLUMN allow_member_api_keys INTEGER NOT NULL DEFAULT 1;
ALTER TABLE members ADD COLUMN username TEXT NOT NULL DEFAULT '';
ALTER TABLE members ADD COLUMN password_hash TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS members_tenant_username ON members(tenant, username);
ALTER TABLE departments ADD COLUMN default_limit_micro INTEGER NOT NULL DEFAULT 0;
CREATE TABLE IF NOT EXISTS member_api_keys (
	id TEXT PRIMARY KEY,
	tenant TEXT NOT NULL REFERENCES tenants(id),
	member TEXT NOT NULL REFERENCES members(id),
	name TEXT NOT NULL,
	token_hash TEXT NOT NULL UNIQUE,
	token_hint TEXT NOT NULL,
	allowed_models_json TEXT NOT NULL DEFAULT '[]',
	expires_at BIGINT NOT NULL DEFAULT 0,
	last_used_at BIGINT NOT NULL DEFAULT 0,
	revoked INTEGER NOT NULL DEFAULT 0,
	created_at BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS member_api_keys_member ON member_api_keys(tenant, member, revoked, created_at DESC);
CREATE TABLE IF NOT EXISTS tenant_notification_settings (
	tenant TEXT PRIMARY KEY REFERENCES tenants(id),
	webhook_provider TEXT NOT NULL DEFAULT 'dingtalk',
	webhook_url TEXT NOT NULL DEFAULT '',
	webhook_secret_enc TEXT NOT NULL DEFAULT '',
	notify_quota_80 INTEGER NOT NULL DEFAULT 1,
	notify_quota_100 INTEGER NOT NULL DEFAULT 1,
	notify_budget_request INTEGER NOT NULL DEFAULT 1,
	notify_channel_failover INTEGER NOT NULL DEFAULT 1,
	updated_at BIGINT NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS notification_dispatches (
	tenant TEXT NOT NULL REFERENCES tenants(id),
	event_key TEXT NOT NULL,
	sent_at BIGINT NOT NULL,
	PRIMARY KEY(tenant, event_key)
);
CREATE TABLE IF NOT EXISTS channel_usage_daily (
	tenant TEXT NOT NULL,
	channel_id TEXT NOT NULL,
	public_name TEXT NOT NULL,
	day TEXT NOT NULL,
	requests BIGINT NOT NULL DEFAULT 0,
	failovers BIGINT NOT NULL DEFAULT 0,
	input_tokens BIGINT NOT NULL DEFAULT 0,
	cached_tokens BIGINT NOT NULL DEFAULT 0,
	output_tokens BIGINT NOT NULL DEFAULT 0,
	retail_micro BIGINT NOT NULL DEFAULT 0,
	wholesale_micro BIGINT NOT NULL DEFAULT 0,
	PRIMARY KEY(tenant, channel_id, day)
);
`

var shortUsernamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

func normalizeUsername(raw string) (string, bool) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" {
		return "", true
	}
	if !shortUsernamePattern.MatchString(v) {
		return "", false
	}
	return v, true
}

const (
	argon2Time    uint32 = 2
	argon2Memory  uint32 = 19 * 1024 // 19 MiB (OWASP Argon2id baseline)
	argon2Threads uint8  = 1
	argon2KeyLen  uint32 = 32
	argon2SaltLen        = 16
)

func legacyMemberPasswordHash(memberID, secret string) string {
	return protocol.SHA([]byte("YUE member password v1:" + memberID + "\x00" + secret))
}

func memberPasswordHash(memberID, secret string) string {
	salt := protocol.Random(argon2SaltLen)
	key := argon2.IDKey([]byte(memberID+"\x00"+secret), salt, argon2Time, argon2Memory, argon2Threads, argon2KeyLen)
	return fmt.Sprintf("argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, argon2Memory, argon2Time, argon2Threads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key))
}

func verifyMemberPasswordHash(memberID, stored, secret string) (matched bool, needsUpgrade bool) {
	if stored == "" {
		return false, false
	}
	if strings.HasPrefix(stored, "argon2id$") {
		parts := strings.Split(stored, "$")
		if len(parts) != 5 {
			return false, false
		}
		var ver int
		if _, err := fmt.Sscanf(parts[1], "v=%d", &ver); err != nil || ver != argon2.Version {
			return false, false
		}
		var mem, t uint32
		var p uint8
		for _, kv := range strings.Split(parts[2], ",") {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				return false, false
			}
			n, err := strconv.ParseUint(v, 10, 32)
			if err != nil {
				return false, false
			}
			switch k {
			case "m":
				mem = uint32(n)
			case "t":
				t = uint32(n)
			case "p":
				p = uint8(n)
			default:
				return false, false
			}
		}
		if mem == 0 || t == 0 || p == 0 {
			return false, false
		}
		salt, err := base64.RawStdEncoding.DecodeString(parts[3])
		if err != nil || len(salt) == 0 {
			return false, false
		}
		want, err := base64.RawStdEncoding.DecodeString(parts[4])
		if err != nil || len(want) == 0 {
			return false, false
		}
		got := argon2.IDKey([]byte(memberID+"\x00"+secret), salt, t, mem, p, uint32(len(want)))
		return subtle.ConstantTimeCompare(want, got) == 1, false
	}
	ok := subtle.ConstantTimeCompare([]byte(stored), []byte(legacyMemberPasswordHash(memberID, secret))) == 1
	return ok, ok
}

func (i Identity) DeptAdmin() bool { return i.Role == "dept_admin" }
func (i Identity) CanManageDepartment(deptID string) bool {
	return i.Admin() || (i.DeptAdmin() && i.Department != "" && deptID != "" && i.Department == deptID)
}

// departmentScope validates the requested filter and binds delegated views
// to the caller's assigned department, including when no filter was supplied.
func (i Identity) departmentScope(requested string) (string, error) {
	if i.DeptAdmin() {
		if i.Department == "" || (requested != "" && !i.CanManageDepartment(requested)) {
			return "", denied
		}
		return i.Department, nil
	}
	if requested != "" && requested != "unassigned" && !validUUID(requested) {
		return "", invalid
	}
	return requested, nil
}

func (i Identity) requireDepartmentMember(ctx context.Context, db queryer, member string) error {
	if !i.DeptAdmin() || i.Department == "" || member == "" {
		return denied
	}
	var dept string
	err := db.QueryRowContext(ctx, "SELECT department FROM members WHERE tenant=$1 AND id=$2", i.Tenant, member).Scan(&dept)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !i.CanManageDepartment(dept)) {
		return denied
	}
	return err
}

func (i Identity) Ops() bool { return i.Role == "admin" || i.Role == "ops" }

var invalidCredentials = fault{http.StatusUnauthorized, "INVALID_CREDENTIALS", "账号或密码错误，请核对后重试"}

const hasMemberIdentifier = `(TRIM(COALESCE(username,''))<>'' OR EXISTS (
	SELECT 1 FROM membership_identities mi JOIN users u ON u.id=mi.user_id
	WHERE mi.member=members.id AND mi.tenant=members.tenant AND TRIM(COALESCE(u.email,''))<>''))`

func (s *Server) clearLegacyMemberLogin(ctx context.Context, memberID string) {
	_, _ = s.DB.ExecContext(ctx, "UPDATE members SET login=NULL WHERE id=$1 AND password_hash LIKE 'argon2id$%' AND "+hasMemberIdentifier, memberID)
}

func (s *Server) upgradeMemberPasswordHash(ctx context.Context, memberID, secret string) {
	if memberID == "" || secret == "" {
		return
	}
	_, _ = s.DB.ExecContext(ctx, "UPDATE members SET password_hash=$1, login=CASE WHEN "+hasMemberIdentifier+" THEN NULL ELSE login END WHERE id=$2 AND COALESCE(password_hash,'') NOT LIKE 'argon2id$%'", memberPasswordHash(memberID, secret), memberID)
}

func (s *Server) minLoginCodeLength() int {
	if s.Config.SelfHosted {
		return 8
	}
	return 18
}

func (s *Server) canManageFinance(i Identity) bool {
	return i.Role == "finance" || (s.Config.SelfHosted && i.Admin())
}

func (s *Server) canManagePricing(i Identity) bool {
	return i.Role == "pricing" || (s.Config.SelfHosted && i.Admin())
}

func (s *Server) authConfig(w http.ResponseWriter, r *http.Request) {
	caps := s.Caps()
	payload := map[string]any{
		"oidc":            s.oidc != nil,
		"downloads":       s.downloads.Format(),
		"self_hosted":     s.Config.SelfHosted,
		"demo":            s.Config.Demo,
		"edition":         string(caps.Edition),
		"brand_name":      s.BrandName(),
		"billing_mode":    s.BillingMode(),
		"currency":        s.Currency(),
		"fx_cny_per_usd":  fxCNYPerUSD(),
		"capabilities":    caps,
		"trust_root":      s.TrustRoot(),
		"allow_lan_http":  s.Config.AllowLANHTTP,
		"username_login":  s.oidc == nil,
		"min_code_length": s.minLoginCodeLength(),
	}
	if s.Config.SelfHosted {
		var tenantName string
		if err := s.DB.QueryRowContext(r.Context(), "SELECT name FROM tenants WHERE active=1 ORDER BY created_at LIMIT 1").Scan(&tenantName); err == nil && tenantName != "" {
			payload["tenant_name"] = tenantName
		}
	}
	respond(w, http.StatusOK, payload)
}

func (s *Server) meProfile(w http.ResponseWriter, r *http.Request, i Identity) error {
	c, err := r.Cookie("yue_session")
	if err != nil {
		return unauth
	}
	var region, username string
	var strictRollout, allowAPIKeys int
	if err = s.DB.QueryRowContext(r.Context(), `
		SELECT t.service_region, t.enable_strict_rollout_ui, t.allow_member_api_keys, COALESCE(m.username,'')
		FROM tenants t JOIN members m ON m.tenant=t.id AND m.id=$2
		WHERE t.id=$1`, i.Tenant, i.Member).Scan(&region, &strictRollout, &allowAPIKeys, &username); err != nil {
		return err
	}
	caps := s.Caps()
	current := map[string]any{
		"tenant_timezone":          i.billingLocation().String(),
		"service_region":           region,
		"member_id":                i.Member,
		"display_name":             i.Name,
		"username":                 username,
		"tenant_id":                i.Tenant,
		"tenant_name":              i.TenantName,
		"tenant_status":            i.TenantStatus,
		"role":                     i.Role,
		"demo":                     s.Config.Demo,
		"self_hosted":              s.Config.SelfHosted,
		"edition":                  string(caps.Edition),
		"brand_name":               s.BrandName(),
		"billing_mode":             s.BillingMode(),
		"currency":                 s.Currency(),
		"fx_cny_per_usd":           fxCNYPerUSD(),
		"capabilities":             caps,
		"enable_strict_rollout_ui": strictRollout != 0,
		"allow_member_api_keys":    allowAPIKeys != 0,
		"csrf_token":               sessionCSRF(c.Value),
	}
	if s.oidc != nil {
		options, err := otherMemberships(r.Context(), s.DB, i.Member)
		if err != nil {
			return err
		}
		current["other_memberships"] = options
	}
	respond(w, http.StatusOK, current)
	return nil
}

func (s *Server) resolveLoginMember(ctx context.Context, ident, secret string) (string, error) {
	ident = strings.ToLower(strings.TrimSpace(ident))
	if secret == "" || len(secret) > 256 {
		return "", invalidCredentials
	}
	if ident == "" {
		if s.Config.SelfHosted {
			if left, right, ok := strings.Cut(secret, ":"); ok && strings.TrimSpace(left) != "" && right != "" {
				return s.resolveLoginMember(ctx, left, right)
			}
		}
		if len(secret) < 18 {
			return "", invalidCredentials
		}
		var member, pwHash string
		err := s.DB.QueryRowContext(ctx,
			"SELECT m.id, COALESCE(m.password_hash,'') FROM members m JOIN tenants t ON t.id=m.tenant WHERE m.login=$1 AND m.active=1 AND "+portalTenantAccess,
			protocol.SHA([]byte(secret))).Scan(&member, &pwHash)
		if errors.Is(err, sql.ErrNoRows) {
			return "", invalidCredentials
		}
		if err != nil {
			return "", err
		}
		upgrade := pwHash == ""
		if !upgrade {
			ok, needsUpgrade := verifyMemberPasswordHash(member, pwHash, secret)
			if !ok {
				return "", invalidCredentials
			}
			upgrade = needsUpgrade
		}
		if upgrade {
			s.upgradeMemberPasswordHash(ctx, member, secret)
		}
		return member, nil
	}

	allowPrefix := s.Config.SelfHosted && !strings.Contains(ident, "@")
	escapedPrefix := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(ident) + "@%"
	rows, err := s.DB.QueryContext(ctx, `
		SELECT DISTINCT m.id, COALESCE(m.login,''), COALESCE(m.password_hash,''), LOWER(COALESCE(m.username,'')), LOWER(COALESCE(u.email,'')), LOWER(m.name)
		FROM members m
		JOIN tenants t ON t.id=m.tenant
		LEFT JOIN membership_identities mi ON mi.tenant=m.tenant AND mi.member=m.id
		LEFT JOIN users u ON u.id=mi.user_id
		WHERE m.active=1 AND `+portalTenantAccess+`
		  AND (LOWER(m.username)=$1 OR LOWER(COALESCE(u.email,''))=$1 OR LOWER(m.name)=$1
		       OR ($2 AND LOWER(COALESCE(u.email,'')) LIKE $3 ESCAPE '!'))`,
		ident, allowPrefix, escapedPrefix)
	if err != nil {
		return "", err
	}
	defer rows.Close()

	type candidate struct {
		id, login, pwHash, username, email, name string
	}
	var all []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.login, &c.pwHash, &c.username, &c.email, &c.name); err != nil {
			return "", err
		}
		all = append(all, c)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}

	secretMatches := func(c candidate) (bool, bool) {
		if c.pwHash != "" {
			return verifyMemberPasswordHash(c.id, c.pwHash, secret)
		}
		if c.login != "" && subtle.ConstantTimeCompare([]byte(c.login), []byte(protocol.SHA([]byte(secret)))) == 1 {
			return true, true
		}
		return false, false
	}

	type matchedCandidate struct {
		id           string
		needsUpgrade bool
		clearLogin   bool
	}
	finish := func(c matchedCandidate) (string, error) {
		if c.needsUpgrade {
			s.upgradeMemberPasswordHash(ctx, c.id, secret)
		} else if c.clearLogin {
			s.clearLegacyMemberLogin(ctx, c.id)
		}
		return c.id, nil
	}
	var exactMatches []matchedCandidate
	var prefixCount int
	var fallbackMatches []matchedCandidate
	for _, c := range all {
		if allowPrefix && strings.HasPrefix(c.email, ident+"@") {
			prefixCount++
		}
		if c.username == ident || c.email == ident {
			if ok, up := secretMatches(c); ok {
				exactMatches = append(exactMatches, matchedCandidate{id: c.id, needsUpgrade: up, clearLogin: c.login != ""})
			}
			continue
		}
		if ok, up := secretMatches(c); ok {
			fallbackMatches = append(fallbackMatches, matchedCandidate{id: c.id, needsUpgrade: up, clearLogin: c.login != ""})
		}
	}
	if len(exactMatches) == 1 {
		return finish(exactMatches[0])
	}
	if len(exactMatches) > 1 {
		return "", invalidCredentials
	}
	if len(fallbackMatches) == 1 {
		// Ensure email-prefix match is unambiguous across the enterprise if matched via email local-part.
		for _, c := range all {
			if c.id == fallbackMatches[0].id && strings.HasPrefix(c.email, ident+"@") && c.name != ident && prefixCount > 1 {
				return "", invalidCredentials
			}
		}
		return finish(fallbackMatches[0])
	}
	return "", invalidCredentials
}

func (s *Server) mutateOptionalIdem(w http.ResponseWriter, r *http.Request, i Identity, input any, status int, fn func(*sql.Tx) (any, error)) error {
	if r.Header.Get("Idempotency-Key") != "" {
		return s.mutateStatus(w, r, i, input, status, fn)
	}
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.lockPortal(r, tx, i); err != nil {
		return err
	}
	output, err := fn(tx)
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	respondMutation(w, status, j(output))
	return nil
}

func deriveDefaultUsername(tx *sql.Tx, tenant, explicitUsername, email string) (string, error) {
	u, ok := normalizeUsername(explicitUsername)
	if !ok {
		return "", invalid
	}
	if u != "" {
		var exists bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM members WHERE tenant=$1 AND LOWER(username)=$2)", tenant, u).Scan(&exists); err != nil {
			return "", err
		}
		if exists {
			return "", fault{409, "USERNAME_CONFLICT", "该登录账号已被企业内其他成员占用"}
		}
		return u, nil
	}
	local, _, hasAt := strings.Cut(strings.ToLower(strings.TrimSpace(email)), "@")
	if !hasAt || !shortUsernamePattern.MatchString(local) {
		return "", nil
	}
	var exists bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM members WHERE tenant=$1 AND LOWER(username)=$2)", tenant, local).Scan(&exists); err != nil {
		return "", err
	}
	if exists {
		return "", nil
	}
	return local, nil
}
