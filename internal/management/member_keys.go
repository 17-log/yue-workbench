package management

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

const personalKeyPrefix = "yue_sk_"

var memberKeysDisabled = fault{403, "MEMBER_API_KEYS_DISABLED", "企业管理员已关闭员工自助签发个人 API Key"}

type memberAPIKeyView struct {
	ScopeMode     string   `json:"scope_mode"`
	Scopes        []string `json:"scopes"`
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Token         string   `json:"token,omitempty"`
	TokenHint     string   `json:"token_hint"`
	AllowedModels []string `json:"allowed_models"`
	ExpiresAt     string   `json:"expires_at"`
	LastUsedAt    string   `json:"last_used_at"`
	CreatedAt     string   `json:"created_at"`
}

func (s *Server) listMyAPIKeys(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !deploymentParticipant(i) {
		return denied
	}
	rows, err := s.DB.QueryContext(r.Context(), `
		SELECT id, name, token_hint, allowed_models_json, expires_at, last_used_at, created_at, scopes_json
		FROM member_api_keys
		WHERE tenant=$1 AND member=$2 AND revoked=0
		ORDER BY created_at DESC, id DESC LIMIT 100`, i.Tenant, i.Member)
	if err != nil {
		return err
	}
	defer rows.Close()

	items := make([]memberAPIKeyView, 0)
	for rows.Next() {
		var k memberAPIKeyView
		var modelsRaw, scopesJSON string
		var exp, lastUsed, created int64
		if err := rows.Scan(&k.ID, &k.Name, &k.TokenHint, &modelsRaw, &exp, &lastUsed, &created, &scopesJSON); err != nil {
			return err
		}
		if json.Unmarshal([]byte(modelsRaw), &k.AllowedModels) != nil || k.AllowedModels == nil {
			k.AllowedModels = []string{}
		}
		if exp > 0 {
			k.ExpiresAt = at(exp)
		}
		if lastUsed > 0 {
			k.LastUsedAt = at(lastUsed)
		}
		k.CreatedAt = at(created)
		k.ScopeMode, k.Scopes = scopeMode(scopesJSON), effectiveScopes(i.Role, scopesJSON)
		items = append(items, k)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	respond(w, http.StatusOK, map[string]any{"items": items})
	return nil
}

func (s *Server) createMyAPIKey(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !deploymentParticipant(i) {
		return denied
	}
	var q struct {
		Name          string   `json:"name"`
		Scopes        []string `json:"scopes"`
		ExpiresInDays *int     `json:"expires_in_days"`
		AllowedModels []string `json:"allowed_models"`
	}
	if r.ContentLength != 0 {
		if err := decode(w, r, &q); err != nil {
			return err
		}
	}
	name := strings.TrimSpace(q.Name)
	if name == "" {
		name = "个人访问密钥"
	}
	if utf8.RuneCountInString(name) > 80 || strings.ContainsAny(name, "\r\n\x00") {
		return invalid
	}
	days := 90
	if q.ExpiresInDays != nil {
		days = *q.ExpiresInDays
		if days < 0 || days > 3650 {
			return invalid
		}
	}
	allowed := make([]string, 0, len(q.AllowedModels))
	for _, m := range q.AllowedModels {
		m = strings.TrimSpace(m)
		if m == "" {
			continue
		}
		if !modelNamePattern.MatchString(m) || len(allowed) >= maxModelRoutes {
			return invalid
		}
		if !slices.Contains(allowed, m) {
			allowed = append(allowed, m)
		}
	}
	slices.Sort(allowed)
	scopesJSON, err := grantClientScopes(i.Role, q.Scopes)
	if err != nil {
		return err
	}

	// Personal API key plaintext is returned once on creation and never persisted in idempotency logs.
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.lockPortal(r, tx, i); err != nil {
		return err
	}
	var allowKeys int
	if err = tx.QueryRowContext(r.Context(), "SELECT allow_member_api_keys FROM tenants WHERE id=$1", i.Tenant).Scan(&allowKeys); err != nil {
		return err
	}
	if allowKeys != 1 {
		return memberKeysDisabled
	}
	var count int
	if err = tx.QueryRowContext(r.Context(), "SELECT COUNT(*) FROM member_api_keys WHERE tenant=$1 AND member=$2 AND revoked=0", i.Tenant, i.Member).Scan(&count); err != nil {
		return err
	}
	if count >= 50 {
		return fault{409, "API_KEY_LIMIT_REACHED", "个人有效密钥数量已达上限（50 个），请先吊销不再使用的旧密钥"}
	}

	now := time.Now().Unix()
	var expiresAt int64
	if days > 0 {
		expiresAt = now + int64(days)*86400
	}
	id := uuid.NewString()
	// 27 CSPRNG bytes (216 bits entropy) -> 36 base64url chars + 7-char "yue_sk_" = 43 chars,
	// matching both legacy 43-char bearer() checks and 20..160-char gatewayToken() checks.
	var randBuf [27]byte
	if _, err = rand.Read(randBuf[:]); err != nil {
		return err
	}
	raw := personalKeyPrefix + base64.RawURLEncoding.EncodeToString(randBuf[:])
	hash := protocol.SHA([]byte(raw))
	hint := personalKeyPrefix + "..." + raw[len(raw)-4:]
	modelsJSON := j(allowed)

	if _, err = tx.ExecContext(r.Context(), `
		INSERT INTO member_api_keys(id, tenant, member, name, token_hash, token_hint, allowed_models_json, expires_at, last_used_at, revoked, created_at, scopes_json)
		VALUES($1, $2, $3, $4, $5, $6, $7, $8, 0, 0, $9, $10)`,
		id, i.Tenant, i.Member, name, hash, hint, modelsJSON, expiresAt, now, scopesJSON); err != nil {
		return err
	}
	if err = auditMutation(tx, w, i, "member_api_key.create", "member_api_key", id, name,
		auditField("token_hint", "", hint)); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}

	out := memberAPIKeyView{
		ScopeMode:     scopeMode(scopesJSON),
		Scopes:        effectiveScopes(i.Role, scopesJSON),
		ID:            id,
		Name:          name,
		Token:         raw,
		TokenHint:     hint,
		AllowedModels: allowed,
		CreatedAt:     at(now),
	}
	if expiresAt > 0 {
		out.ExpiresAt = at(expiresAt)
	}
	respond(w, http.StatusCreated, out)
	return nil
}

func (s *Server) revokeMyAPIKey(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !deploymentParticipant(i) {
		return denied
	}
	id := r.PathValue("id")
	if !validUUID(id) {
		return notFound
	}
	return s.mutateOptionalIdem(w, r, i, map[string]string{"id": id}, http.StatusOK, func(tx *sql.Tx) (any, error) {
		var name string
		var revoked int
		err := tx.QueryRowContext(r.Context(), `
			SELECT name, revoked FROM member_api_keys
			WHERE id=$1 AND tenant=$2 AND (member=$3 OR $4)`,
			id, i.Tenant, i.Member, i.Admin()).Scan(&name, &revoked)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, notFound
		}
		if err != nil {
			return nil, err
		}
		if revoked == 0 {
			if _, err := tx.ExecContext(r.Context(), "UPDATE member_api_keys SET revoked=1 WHERE id=$1 AND tenant=$2", id, i.Tenant); err != nil {
				return nil, err
			}
			if err := auditMutation(tx, w, i, "member_api_key.revoke", "member_api_key", id, name,
				auditBool("revoked", false, true)); err != nil {
				return nil, err
			}
		}
		return map[string]bool{"revoked": true}, nil
	})
}

func authMemberAPIKey(ctx context.Context, db queryer, token string) (Identity, error) {
	var id Identity
	var zone, keyID, allowedJSON, scopesJSON string
	var lastUsed int64
	now := time.Now().Unix()
	err := db.QueryRowContext(ctx, `
		SELECT t.id, t.name, m.id, m.name, m.role, m.department, k.id, k.allowed_models_json, k.last_used_at,
		       COALESCE(dept.name,''), t.status, t.billing_timezone, k.scopes_json
		FROM member_api_keys k
		JOIN members m ON m.id=k.member AND m.tenant=k.tenant
		JOIN tenants t ON t.id=k.tenant
		LEFT JOIN departments dept ON dept.id=m.department AND dept.tenant=m.tenant
		WHERE k.token_hash=$1 AND k.revoked=0 AND (k.expires_at=0 OR k.expires_at>$2)
		  AND m.active=1 AND t.allow_member_api_keys=1`,
		protocol.SHA([]byte(token)), now).Scan(
		&id.Tenant, &id.TenantName, &id.Member, &id.Name, &id.Role, &id.Department,
		&keyID, &allowedJSON, &lastUsed, &id.DepartmentName, &id.TenantStatus, &zone, &scopesJSON)
	if err != nil {
		return id, err
	}
	if !slices.Contains(effectiveScopes(id.Role, scopesJSON), "gateway:invoke") {
		return Identity{}, sql.ErrNoRows
	}
	id.Device = "pat:" + keyID
	var allowed []string
	if json.Unmarshal([]byte(allowedJSON), &allowed) == nil && len(allowed) > 0 {
		slices.Sort(allowed)
		id.keyAllowedModels = strings.Join(allowed, ",")
	}
	id.billingZone, err = loadBillingLocation(zone)
	if err != nil {
		return id, err
	}
	if _, isTx := db.(*sql.Tx); !isTx && now-lastUsed >= 60 {
		if execDB, ok := db.(*sql.DB); ok {
			_, _ = execDB.ExecContext(ctx, "UPDATE member_api_keys SET last_used_at=$1 WHERE id=$2", now, keyID)
		}
	}
	return id, nil
}

func (i Identity) permitsKeyModel(modelName string) bool {
	if i.keyAllowedModels == "" {
		return true
	}
	for _, allowed := range strings.Split(i.keyAllowedModels, ",") {
		if allowed == modelName || makeModelID(allowed) == modelName {
			return true
		}
	}
	return false
}
