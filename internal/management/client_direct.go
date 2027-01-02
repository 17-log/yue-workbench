package management

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

type clientAuthContext struct {
	Identity
	Username      string
	Email         string
	KeyID         string
	KeyName       string
	KeyPrefix     string
	AllowedModels []string
	ScopesJSON    string
	ScopeMode     string
	Scopes        []string
	KeyCreatedAt  string
	KeyExpiresAt  string
}

type clientDirectUserView struct {
	ID             string `json:"id"`
	Username       string `json:"username"`
	Email          string `json:"email"`
	DisplayName    string `json:"display_name"`
	Role           string `json:"role"`
	DepartmentName string `json:"department_name"`
}

type clientDirectTenantView struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type clientDirectKeyView struct {
	ScopeMode     string   `json:"scope_mode"`
	Scopes        []string `json:"scopes"`
	CreatedAt     string   `json:"created_at"`
	ExpiresAt     string   `json:"expires_at"`
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Prefix        string   `json:"prefix"`
	AllowedModels []string `json:"allowed_models"`
}

type clientDirectQuotaView struct {
	BudgetMicroCNY    int64 `json:"budget_micro_cny"`
	SpentMicroCNY     int64 `json:"spent_micro_cny"`
	ReservedMicroCNY  int64 `json:"reserved_micro_cny"`
	RemainingMicroCNY int64 `json:"remaining_micro_cny"`
	Unlimited         bool  `json:"unlimited"`
}

type clientDirectModelView struct {
	ID                       string `json:"id"`
	DisplayName              string `json:"display_name"`
	Protocol                 string `json:"protocol"`
	Healthy                  bool   `json:"healthy"`
	ProviderType             string `json:"provider_type,omitempty"`
	SourceKind               string `json:"source_kind,omitempty"`
	SourceLabel              string `json:"source_label,omitempty"`
	InputPriceMicroCNY       int64  `json:"input_price_micro_cny"`
	CachedInputPriceMicroCNY int64  `json:"cached_input_price_micro_cny"`
	OutputPriceMicroCNY      int64  `json:"output_price_micro_cny"`
}

type clientDirectConnectorView struct {
	Proxied     bool              `json:"proxied"`
	ID          string            `json:"id"`
	Slug        string            `json:"slug"`
	Name        string            `json:"name"`
	Summary     string            `json:"summary,omitempty"`
	Kind        string            `json:"kind,omitempty"`
	Preset      string            `json:"preset,omitempty"`
	AuthMode    string            `json:"auth_mode,omitempty"`
	Transport   string            `json:"transport"`
	Endpoint    string            `json:"endpoint,omitempty"`
	EndpointURL string            `json:"endpoint_url,omitempty"`
	Command     string            `json:"command,omitempty"`
	Args        []string          `json:"args"`
	EnvKeys     []string          `json:"env_keys"`
	Headers     map[string]string `json:"headers,omitempty"`
	Enabled     bool              `json:"enabled"`
}

type clientDirectSkillView struct {
	SkillRiskReport
	skillProvenance
	Manifest           json.RawMessage `json:"manifest,omitempty"`
	SignatureEnvelope  json.RawMessage `json:"signature_envelope,omitempty"`
	SigningKeyID       string          `json:"signing_key_id,omitempty"`
	Category           string          `json:"category"`
	Tags               []string        `json:"tags"`
	ID                 string          `json:"id"`
	SkillID            string          `json:"skill_id"`
	Slug               string          `json:"slug"`
	Name               string          `json:"name"`
	DisplayName        string          `json:"display_name"`
	Summary            string          `json:"summary"`
	Version            string          `json:"version"`
	SHA256             string          `json:"sha256"`
	Files              []string        `json:"files"`
	HasOpenAIYAML      bool            `json:"has_openai_yaml"`
	SkillMD            string          `json:"skill_md"`
	AuthorName         string          `json:"author_name"`
	Scenario           string          `json:"scenario"`
	StepsPreview       []string        `json:"steps_preview"`
	IsDefault          bool            `json:"is_default"`
	InstalledByMe      bool            `json:"installed_by_me"`
	InstallCount       int             `json:"install_count"`
	RequiredConnectors []string        `json:"required_connectors"`
	TargetClients      []string        `json:"target_clients"`
	Ed25519Sig         string          `json:"ed25519_sig,omitempty"`
	DownloadURL        string          `json:"download_url"`
	UpdatedAt          string          `json:"updated_at"`
}

func (s *Server) clientOriginURLs() (portalURL, gatewayURL string) {
	portalURL = strings.TrimRight(s.Config.PublicURL, "/")
	gatewayOrigin := strings.TrimRight(s.Config.GatewayURL, "/")
	if gatewayOrigin == "" {
		gatewayOrigin = portalURL
	}
	return portalURL, gatewayOrigin + "/gateway/v1"
}

func (s *Server) clientAPIKey(scope string, fn func(*Server, http.ResponseWriter, *http.Request, clientAuthContext) error) http.HandlerFunc {
	return wrap(func(w http.ResponseWriter, r *http.Request) error {
		token := gatewayToken(r)
		if token == "" || !strings.HasPrefix(token, personalKeyPrefix) {
			return unauth
		}
		ac, err := s.authClientAPIKey(r.Context(), token)
		if errors.Is(err, sql.ErrNoRows) {
			return unauth
		}
		if err != nil {
			return err
		}
		if ac.TenantStatus != "active" {
			return tenantUnavailable(ac.TenantStatus)
		}
		if err := requireClientScope(ac, scope); err != nil {
			return err
		}
		return fn(s, w, r, ac)
	})
}

func (s *Server) authClientAPIKey(ctx context.Context, token string) (clientAuthContext, error) {
	var ac clientAuthContext
	var zone, allowedJSON string
	var lastUsed, created, expires int64
	now := time.Now().Unix()
	err := s.DB.QueryRowContext(ctx, `
		SELECT t.id, t.name, t.status, t.billing_timezone,
		       m.id, COALESCE(m.username,''), COALESCE(u.email,''), m.name, m.role, m.department, COALESCE(dept.name,''),
		       k.id, k.name, k.token_hint, k.allowed_models_json, k.last_used_at, k.scopes_json, k.created_at, k.expires_at
		FROM member_api_keys k
		JOIN members m ON m.id=k.member AND m.tenant=k.tenant
		JOIN tenants t ON t.id=k.tenant
		LEFT JOIN departments dept ON dept.id=m.department AND dept.tenant=m.tenant
		LEFT JOIN membership_identities mi ON mi.tenant=m.tenant AND mi.member=m.id
		LEFT JOIN users u ON u.id=mi.user_id
		WHERE k.token_hash=$1 AND k.revoked=0 AND (k.expires_at=0 OR k.expires_at>$2)
		  AND m.active=1 AND t.allow_member_api_keys=1`,
		protocol.SHA([]byte(token)), now).Scan(
		&ac.Tenant, &ac.TenantName, &ac.TenantStatus, &zone,
		&ac.Member, &ac.Username, &ac.Email, &ac.Name, &ac.Role, &ac.Department, &ac.DepartmentName,
		&ac.KeyID, &ac.KeyName, &ac.KeyPrefix, &allowedJSON, &lastUsed, &ac.ScopesJSON, &created, &expires)
	if err != nil {
		return ac, err
	}
	ac.ScopeMode, ac.Scopes = scopeMode(ac.ScopesJSON), effectiveScopes(ac.Role, ac.ScopesJSON)
	ac.KeyCreatedAt = at(created)
	if expires > 0 {
		ac.KeyExpiresAt = at(expires)
	}
	ac.Device = "pat:" + ac.KeyID
	if json.Unmarshal([]byte(allowedJSON), &ac.AllowedModels) != nil || ac.AllowedModels == nil {
		ac.AllowedModels = []string{}
	}
	if len(ac.AllowedModels) > 0 {
		slices.Sort(ac.AllowedModels)
		ac.keyAllowedModels = strings.Join(ac.AllowedModels, ",")
	}
	ac.billingZone, err = loadBillingLocation(zone)
	if err != nil {
		return ac, err
	}
	if now-lastUsed >= 60 {
		_, _ = s.DB.ExecContext(ctx, "UPDATE member_api_keys SET last_used_at=$1 WHERE id=$2", now, ac.KeyID)
	}
	return ac, nil
}

// clientDirectLogin handles POST /api/v1/client/login for native/desktop local assistants.
// Intentionally requires no browser CSRF Origin header, protected by per-IP and per-account rate limiting.
func (s *Server) clientDirectLogin(w http.ResponseWriter, r *http.Request) error {
	if s.oidc != nil {
		return fault{403, "OIDC_LOGIN_REQUIRED", "当前企业已启用统一身份认证 (OIDC)，请在网页工作台生成个人 API Key 后直连"}
	}
	var input struct {
		Account    string   `json:"account"`
		Username   string   `json:"username"`
		Email      string   `json:"email"`
		Password   string   `json:"password"`
		Code       string   `json:"code"`
		ClientName string   `json:"client_name"`
		Scopes     []string `json:"scopes"`
	}
	if err := decode(w, r, &input); err != nil {
		return err
	}
	if input.Scopes != nil && len(input.Scopes) == 0 {
		return detailedFault{fault{400, "INVALID_SCOPE", "请求包含未知权限"}, map[string]any{"unknown": []string{}}}
	}
	ident := firstNonEmptyString(input.Account, input.Username, input.Email)
	secret := input.Code
	if secret == "" {
		secret = input.Password
	}
	ctx := r.Context()
	key := loginThrottleKey(ident, secret, s.Config.SelfHosted)
	if key != "" && !s.loginAttempts.begin(key) {
		return fault{429, "RATE_LIMIT", "操作过于频繁，请稍后重试"}
	}
	memberID, err := s.resolveLoginMember(ctx, ident, secret)
	if key != "" {
		s.loginAttempts.finish(key, err)
	}
	if err != nil {
		return err
	}

	clientName := strings.TrimSpace(input.ClientName)
	if clientName == "" {
		clientName = "YUE 本地助手"
	}
	if utf8.RuneCountInString(clientName) > 80 || strings.ContainsAny(clientName, "\r\n\x00") {
		return invalid
	}

	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	out, err := s.mintClientKey(ctx, tx, w, memberID, clientName, input.Scopes, "member_api_key.client_login")
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	respond(w, http.StatusOK, out)
	return nil
}

// Both login methods re-read the member and tenant under the rotation lock.
func (s *Server) mintClientKey(ctx context.Context, tx *sql.Tx, w http.ResponseWriter, memberID, clientName string, requested []string, action string) (map[string]any, error) {
	var tenant string
	if err := tx.QueryRowContext(ctx, "SELECT tenant FROM members WHERE id=$1", memberID).Scan(&tenant); err != nil {
		return nil, err
	}
	if err := s.dialect.Lock(ctx, tx, "tenant", tenant); err != nil {
		return nil, err
	}

	var id Identity
	var username, email string
	var allowKeys int
	err := tx.QueryRowContext(ctx, `
		SELECT t.id, t.name, t.status, t.allow_member_api_keys,
		       m.id, COALESCE(m.username,''), COALESCE(u.email,''), m.name, m.role, m.department, COALESCE(dept.name,'')
		FROM members m
		JOIN tenants t ON t.id=m.tenant
		LEFT JOIN departments dept ON dept.id=m.department AND dept.tenant=m.tenant
		LEFT JOIN membership_identities mi ON mi.tenant=m.tenant AND mi.member=m.id
		LEFT JOIN users u ON u.id=mi.user_id
		WHERE m.id=$1 AND m.tenant=$2 AND m.active=1 AND `+portalTenantAccess,
		memberID, tenant).Scan(
		&id.Tenant, &id.TenantName, &id.TenantStatus, &allowKeys,
		&id.Member, &username, &email, &id.Name, &id.Role, &id.Department, &id.DepartmentName)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, unauth
	}
	if err != nil {
		return nil, err
	}
	if id.TenantStatus != "active" {
		return nil, tenantUnavailable(id.TenantStatus)
	}
	if !deploymentParticipant(id) {
		return nil, denied
	}
	if allowKeys != 1 {
		return nil, memberKeysDisabled
	}

	scopesJSON, err := grantClientScopes(id.Role, requested)
	if err != nil {
		return nil, err
	}
	mode, scopes := scopeMode(scopesJSON), effectiveScopes(id.Role, scopesJSON)

	// Rotate any previous active key created for the same client label so repeat logins stay clean.
	if _, err = tx.ExecContext(ctx, `
		UPDATE member_api_keys SET revoked=1
		WHERE tenant=$1 AND member=$2 AND name=$3 AND revoked=0`,
		id.Tenant, id.Member, clientName); err != nil {
		return nil, err
	}

	var count int
	if err = tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM member_api_keys
		WHERE tenant=$1 AND member=$2 AND revoked=0`, id.Tenant, id.Member).Scan(&count); err != nil {
		return nil, err
	}
	if count >= 50 {
		return nil, fault{409, "API_KEY_LIMIT_REACHED", "个人有效密钥数量已达上限（50 个），请先吊销不再使用的旧密钥"}
	}

	now := time.Now().Unix()
	expiresAt := now + 90*86400
	keyID := uuid.NewString()
	var randBuf [27]byte
	if _, err = rand.Read(randBuf[:]); err != nil {
		return nil, err
	}
	raw := personalKeyPrefix + base64.RawURLEncoding.EncodeToString(randBuf[:])
	hash := protocol.SHA([]byte(raw))
	prefix := personalKeyPrefix + "..." + raw[len(raw)-4:]

	if _, err = tx.ExecContext(ctx, `
		INSERT INTO member_api_keys(id, tenant, member, name, token_hash, token_hint, allowed_models_json, expires_at, last_used_at, revoked, created_at, scopes_json)
		VALUES($1, $2, $3, $4, $5, $6, '[]', $7, $8, 0, $8, $9)`,
		keyID, id.Tenant, id.Member, clientName, hash, prefix, expiresAt, now, scopesJSON); err != nil {
		return nil, err
	}
	if err = auditMutation(tx, w, id, action, "member_api_key", keyID, clientName,
		auditField("token_hint", "", prefix), auditField("scope_mode", "", mode), auditField("scopes", "", j(scopes))); err != nil {
		return nil, err
	}
	portalURL, gatewayURL := s.clientOriginURLs()
	return map[string]any{
		"scope_mode": mode,
		"scopes":     scopes,
		"expires_at": at(expiresAt),
		"api_key":    raw,
		"key_id":     keyID,
		"key_prefix": prefix,
		"user": clientDirectUserView{
			ID:             id.Member,
			Username:       username,
			Email:          email,
			DisplayName:    id.Name,
			Role:           id.Role,
			DepartmentName: id.DepartmentName,
		},
		"tenant": clientDirectTenantView{
			ID:   id.Tenant,
			Name: id.TenantName,
		},
		"portal_url":  portalURL,
		"gateway_url": gatewayURL,
	}, nil
}

func (s *Server) clientSigningPublicKeys(ctx context.Context) (activeB64, activeKeyID string, allB64 []string) {
	if signer, err := s.activeSigner(ctx, s.DB); err == nil && signer != nil {
		if pub := signer.PublicKey(); len(pub) == ed25519.PublicKeySize {
			activeB64 = base64.StdEncoding.EncodeToString(pub)
			activeKeyID = protocol.SigningKeyID(pub)
			allB64 = append(allB64, activeB64)
		}
	}
	for _, previous := range s.trust.Previous {
		if _, err := protocol.DecodePublicKey(previous); err == nil && !slices.Contains(allB64, previous) {
			allB64 = append(allB64, previous)
		}
	}
	return
}

func respondWithSigningKeys(w http.ResponseWriter, key, id string, keys []string, out map[string]any) {
	out["signing_public_key_b64"], out["signing_key_id"] = key, id
	if len(keys) > 0 {
		out["signing_public_keys_b64"] = keys
	}
	respond(w, http.StatusOK, out)
}

func clientDirectMCPViews(views connectorList) []clientDirectConnectorView {
	connectors := make([]clientDirectConnectorView, 0, len(views.MCP))
	for _, c := range views.MCP {
		connectors = append(connectors, clientDirectConnectorView{
			ID:          c.ID,
			Slug:        c.Slug,
			Name:        c.Name,
			Summary:     c.Summary,
			Kind:        c.Kind,
			Preset:      c.Preset,
			AuthMode:    c.AuthMode,
			Transport:   c.Transport,
			Endpoint:    c.EndpointURL,
			EndpointURL: c.EndpointURL,
			Command:     c.Command,
			Args:        c.Args,
			EnvKeys:     c.EnvKeys,
			Proxied:     c.Proxied,
			Headers:     c.Headers,
			Enabled:     c.Enabled,
		})
	}
	return connectors
}

// clientDirectBootstrap handles GET /api/v1/client/bootstrap authenticated with Bearer yue_sk_...
func (s *Server) clientDirectBootstrap(w http.ResponseWriter, r *http.Request, ac clientAuthContext) error {
	ctx := r.Context()
	portalURL, gatewayURL := s.clientOriginURLs()

	grants, err := s.readModelGrant(ctx, s.DB, ac.Tenant, ac.Member)
	if err != nil {
		return err
	}
	registered, err := s.registeredModelsForTenant(ctx, s.DB, ac.Tenant)
	if err != nil {
		return err
	}
	models, defaultModel := s.buildClientDirectModels(ctx, ac.Tenant, registered, grants.Effective, ac.permitsKeyModel)

	out := map[string]any{
		"server_version": protocol.ProductVersion, "deployment_protocol_version": protocol.Version,
		"tenant": clientDirectTenantView{
			ID:   ac.Tenant,
			Name: ac.TenantName,
		},
		"user": clientDirectUserView{
			ID:             ac.Member,
			Username:       ac.Username,
			Email:          ac.Email,
			DisplayName:    ac.Name,
			Role:           ac.Role,
			DepartmentName: ac.DepartmentName,
		},
		"key": clientDirectKeyView{
			ID:            ac.KeyID,
			Name:          ac.KeyName,
			Prefix:        ac.KeyPrefix,
			AllowedModels: ac.AllowedModels,
			ScopeMode:     ac.ScopeMode,
			Scopes:        ac.Scopes,
			CreatedAt:     ac.KeyCreatedAt,
			ExpiresAt:     ac.KeyExpiresAt,
		},
		"portal_url":    portalURL,
		"gateway_url":   gatewayURL,
		"default_model": defaultModel,
		"models":        models,
	}
	if slices.Contains(ac.Scopes, "budget:read") {
		quota := clientDirectQuotaView{}
		pb, err := readPeriodBudget(ctx, s.DB, ac.Tenant, ac.Member, budgetStart(time.Now(), "", ac.billingLocation()))
		if err == nil {
			quota.SpentMicroCNY, _ = strconv.ParseInt(pb.Used, 10, 64)
			quota.ReservedMicroCNY, _ = strconv.ParseInt(pb.Reserved, 10, 64)
			quota.Unlimited = pb.Limit == nil
			if pb.Limit != nil {
				quota.BudgetMicroCNY, _ = strconv.ParseInt(*pb.Limit, 10, 64)
				quota.RemainingMicroCNY = max(0, quota.BudgetMicroCNY-quota.SpentMicroCNY-quota.ReservedMicroCNY)
			}
			out["quota"] = quota
		} else {
			out["quota_error"] = "BUDGET_UNAVAILABLE"
			slog.Warn("读取客户端预算失败", "error", sanitizeErrorForLog(err))
		}
	}
	if slices.Contains(ac.Scopes, "connectors:read") {
		views, err := s.connectorViews(r, ac.Identity, false, gatewayToken(r))
		if err != nil {
			return err
		}
		out["mcp_connectors"] = clientDirectMCPViews(views)
		out["cli_tools"] = views.CLI
	}
	if slices.Contains(ac.Scopes, "skills:read") {
		var skillsCount int
		if err := s.DB.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM skills s
		JOIN skill_versions v ON v.skill=s.id
		WHERE s.tenant=$1 AND s.archived=0 AND v.state='published' AND `+visibleDepartment(2)+`
		  AND v.id=(SELECT newest.id FROM skill_versions newest WHERE newest.skill=s.id
		            AND newest.state='published' ORDER BY newest.created DESC, newest.rowid DESC LIMIT 1)`,
			ac.Tenant, ac.Department).Scan(&skillsCount); err != nil {
			return err
		}
		out["skills_count"] = skillsCount
	}
	key, id, keys := s.clientSigningPublicKeys(ctx)
	respondWithSigningKeys(w, key, id, keys, out)
	return nil
}

// buildClientDirectModels builds the enriched authorized model list (including
// channel provenance: provider_type, source_kind, source_label) shared by
// /api/v1/client/bootstrap and /api/v1/client-setup.
func (s *Server) buildClientDirectModels(ctx context.Context, tenant string, registered []modelRoute, granted []string, keyPermit func(string) bool) ([]clientDirectModelView, string) {
	_ = s.ensureChannelHAMigrated(ctx)
	now := time.Now().Unix()
	type channelProv struct {
		providerType string
		sourceKind   string
		sourceLabel  string
		healthy      bool
	}
	hasChannel := map[string]bool{}
	anyHealthy := map[string]bool{}
	channelProto := map[string]string{}
	channelMeta := map[string]channelProv{}
	if chRows, chErr := s.DB.QueryContext(ctx, `
		SELECT public_name, provider_type, source_kind, upstream_base_url, protocol, drained, cooldown_until
		FROM dynamic_model_channels
		WHERE tenant=$1 AND enabled=1
		ORDER BY priority ASC, created_at ASC`, tenant); chErr == nil {
		for chRows.Next() {
			var pubName, provType, srcKind, baseURL, proto string
			var drained int
			var cooldown int64
			if chRows.Scan(&pubName, &provType, &srcKind, &baseURL, &proto, &drained, &cooldown) == nil {
				hasChannel[pubName] = true
				chHealthy := drained == 0 && cooldown <= now
				if chHealthy {
					anyHealthy[pubName] = true
				}
				if channelProto[pubName] == "" || proto == "both" {
					channelProto[pubName] = proto
				}
				inferredKind := inferSourceKind(provType, baseURL, srcKind)
				srcLabel := sourceKindDisplayLabel(provType, inferredKind)
				existing, exists := channelMeta[pubName]
				if !exists || (!existing.healthy && chHealthy) {
					channelMeta[pubName] = channelProv{
						providerType: provType,
						sourceKind:   inferredKind,
						sourceLabel:  srcLabel,
						healthy:      chHealthy,
					}
				}
			}
		}
		chRows.Close()
	}

	models := make([]clientDirectModelView, 0, len(registered))
	defaultModel := ""
	for _, route := range registered {
		if !slices.Contains(granted, makeModelID(route.Name)) {
			continue
		}
		if keyPermit != nil && !keyPermit(route.Name) {
			continue
		}
		disp := route.Display
		if disp == "" {
			disp = route.Name
		}
		proto := route.Protocol
		if p := channelProto[route.Name]; p != "" {
			proto = p
		}
		if proto == "" {
			proto = "responses"
		}
		healthy := true
		if hasChannel[route.Name] {
			healthy = anyHealthy[route.Name]
		}
		meta := channelMeta[route.Name]
		inMicro, _ := cnyPer1MToMicro(route.Price.Input)
		cachedMicro, _ := cnyPer1MToMicro(route.Price.Cached)
		outMicro, _ := cnyPer1MToMicro(route.Price.Output)
		models = append(models, clientDirectModelView{
			ID:                       route.Name,
			DisplayName:              disp,
			Protocol:                 proto,
			Healthy:                  healthy,
			ProviderType:             meta.providerType,
			SourceKind:               meta.sourceKind,
			SourceLabel:              meta.sourceLabel,
			InputPriceMicroCNY:       inMicro,
			CachedInputPriceMicroCNY: cachedMicro,
			OutputPriceMicroCNY:      outMicro,
		})
		if defaultModel == "" && healthy {
			defaultModel = route.Name
		}
	}
	if defaultModel == "" && len(models) > 0 {
		defaultModel = models[0].ID
	}
	return models, defaultModel
}

func clientSkillsETag(f skillDirectoryFilter, limit, offset int, complete bool, page []skillDirectoryEntry, defaults int64, activeID string, keys []string) string {
	// Tag order and duplicates do not change the filter. Install counts may
	// reorder the same page, so hash the visible set in version ID order.
	slices.Sort(f.Tags)
	f.Tags = slices.Compact(f.Tags)
	type tile struct {
		ID, Slug, Version  string
		Default, Installed bool
	}
	tiles := make([]tile, len(page))
	for n := range page {
		t := &page[n].tile
		tiles[n] = tile{t.VersionID, t.Slug, t.Version, t.IsDefault, t.InstalledByMe}
	}
	slices.SortFunc(tiles, func(a, b tile) int { return strings.Compare(a.ID, b.ID) })
	var ids []string
	for _, key := range keys {
		if pub, err := protocol.DecodePublicKey(key); err == nil {
			ids = append(ids, protocol.SigningKeyID(pub))
		}
	}
	slices.Sort(ids)
	payload := j([]any{protocol.Version, f, limit, offset, complete, tiles, defaults, activeID, ids})
	return `W/"ys1-` + protocol.SHA([]byte(payload))[:32] + `"`
}

func matchesSkillETag(header http.Header, etag string) bool {
	for _, value := range header.Values("If-None-Match") {
		for item := range strings.SplitSeq(value, ",") {
			item = strings.TrimSpace(item)
			if item == "*" || strings.TrimPrefix(item, "W/") == strings.TrimPrefix(etag, "W/") {
				return true
			}
		}
	}
	return false
}

// clientDirectSkills handles GET /api/v1/client/skills authenticated with Bearer yue_sk_...
func (s *Server) clientDirectSkills(w http.ResponseWriter, r *http.Request, ac clientAuthContext) error {
	ctx := r.Context()
	q := r.URL.Query()
	filter, err := parseSkillDirectoryFilter(q, ac.Identity)
	if err != nil {
		return err
	}
	filter.Tiles = true
	limit, offset := 200, 0
	if v := q.Get("limit"); v != "" {
		limit, err = strconv.Atoi(v)
		if err != nil || limit < 1 || limit > 500 {
			return invalid
		}
	}
	if v := q.Get("offset"); v != "" {
		offset, err = strconv.Atoi(v)
		if err != nil || offset < 0 {
			return invalid
		}
	}
	page, err := s.skillDirectoryPage(ctx, filter, skillDirectoryCursor{}, limit+1, offset)
	if err != nil {
		return err
	}
	hasMore := len(page) > limit
	if hasMore {
		page = page[:limit]
	}
	complete := !hasMore
	var defaults int64
	if err := s.DB.QueryRowContext(ctx, "SELECT default_skills_version FROM tenants WHERE id=$1", ac.Tenant).Scan(&defaults); err != nil {
		return err
	}
	key, id, keys := s.clientSigningPublicKeys(ctx)
	etag := clientSkillsETag(filter, limit, offset, complete, page, defaults, id, keys)
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, no-cache")
	if matchesSkillETag(r.Header, etag) {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}
	if err := s.enrichSkillDirectoryPage(ctx, ac.Identity, page); err != nil {
		return err
	}
	skills := make([]clientDirectSkillView, 0, len(page))
	for _, entry := range page {
		t, e := entry.tile, entry.extra
		skills = append(skills, clientDirectSkillView{
			ID:                 t.VersionID,
			SkillID:            t.ID,
			Slug:               t.Slug,
			Name:               t.Name,
			DisplayName:        t.Name,
			Summary:            t.Summary,
			Version:            t.Version,
			SHA256:             e.ArchiveSHA256,
			Files:              e.Files,
			HasOpenAIYAML:      t.HasOpenAIYAML,
			SkillMD:            skillpack.StripSkillMarker(e.SkillMD),
			AuthorName:         t.AuthorName,
			Scenario:           t.Scenario,
			StepsPreview:       t.StepsPreview,
			IsDefault:          t.IsDefault,
			InstalledByMe:      t.InstalledByMe,
			InstallCount:       t.InstallCount,
			RequiredConnectors: t.RequiredConnectors,
			TargetClients:      t.TargetClients,
			Ed25519Sig:         t.Ed25519Sig,
			UpdatedAt:          t.CreatedAt,
			Manifest:           t.Manifest,
			SignatureEnvelope:  e.Signature,
			SigningKeyID:       extractEd25519KeyID(e.Signature),
			Category:           t.Category,
			Tags:               t.Tags,
			SkillRiskReport:    t.SkillRiskReport,
			skillProvenance:    t.skillProvenance,
			DownloadURL:        "/api/v1/client/skills/" + t.VersionID + "/bundle.zip",
		})
	}
	out := map[string]any{"skills": skills, "complete": complete}
	if !complete {
		out["next_offset"] = offset + len(page)
	}
	respondWithSigningKeys(w, key, id, keys, out)
	return nil
}

// clientDirectSkillBundle handles GET /api/v1/client/skills/{id}/bundle.zip authenticated with Bearer yue_sk_...
func (s *Server) clientDirectSkillBundle(w http.ResponseWriter, r *http.Request, ac clientAuthContext) error {
	rec, err := s.findSkillArchiveForMember(r.Context(), ac.Identity, r.PathValue("id"), true)
	if err != nil {
		return err
	}
	return writeSkillBundleZipResponse(w, rec.Slug, rec.Version, rec.Archive, rec.Signature)
}

type skillArchiveRecord struct {
	VersionID string
	SkillID   string
	Slug      string
	Name      string
	Summary   string
	Version   string
	Signature []byte
	Archive   []byte
	UpdatedAt int64
}

func (s *Server) findSkillArchiveForMember(ctx context.Context, i Identity, id string, publishedOnly bool) (skillArchiveRecord, error) {
	var rec skillArchiveRecord
	allowDraft := !publishedOnly && s.Config.SelfHosted
	query := `
		SELECT v.id, s.id, s.slug, s.name, s.summary, v.version, v.archive,v.signature, ` + skillPublishedAt + `
		FROM skill_versions v
		JOIN skills s ON s.id=v.skill
		WHERE v.id=$1 AND s.tenant=$2 AND s.archived=0
		  AND ((v.state='published' AND ($4 OR ` + visibleDepartment(3) + `))
		       OR ($5 AND (v.author=$6 OR $4 OR ($7 AND v.state<>'draft' AND ` + managedDepartmentSkill(3) + `))))`
	err := s.DB.QueryRowContext(ctx, query, id, i.Tenant, i.Department, !publishedOnly && i.Admin(), allowDraft, i.Member, i.DeptAdmin()).
		Scan(&rec.VersionID, &rec.SkillID, &rec.Slug, &rec.Name, &rec.Summary, &rec.Version, &rec.Archive, &rec.Signature, &rec.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		bySkillQuery := `
			SELECT v.id, s.id, s.slug, s.name, s.summary, v.version, v.archive,v.signature, ` + skillPublishedAt + `
			FROM skill_versions v
			JOIN skills s ON s.id=v.skill
			WHERE s.id=$1 AND s.tenant=$2 AND s.archived=0
			  AND ((v.state='published' AND ($4 OR ` + visibleDepartment(3) + `))
			       OR ($5 AND (v.author=$6 OR $4 OR ($7 AND v.state<>'draft' AND ` + managedDepartmentSkill(3) + `))))
			ORDER BY CASE WHEN v.state='published' THEN 0 ELSE 1 END, v.created DESC, v.rowid DESC LIMIT 1`
		err = s.DB.QueryRowContext(ctx, bySkillQuery, id, i.Tenant, i.Department, !publishedOnly && i.Admin(), allowDraft, i.Member, i.DeptAdmin()).
			Scan(&rec.VersionID, &rec.SkillID, &rec.Slug, &rec.Name, &rec.Summary, &rec.Version, &rec.Archive, &rec.Signature, &rec.UpdatedAt)
	}
	if err != nil {
		return rec, err
	}
	if len(rec.Archive) == 0 {
		return rec, notFound
	}
	return rec, nil
}

func inspectSkillZipPreview(archive []byte) (files []string, hasScripts bool, skillMD string, err error) {
	if _, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive))); err != nil {
		return nil, false, "", err
	}
	meta := extractSkillPipelineMeta(nil, archive, "", nil, nil)
	return meta.Files, meta.HasScripts, meta.SkillMD, nil
}

func writeSkillBundleZipResponse(w http.ResponseWriter, slug, version string, archive, signature []byte) error {
	if len(archive) == 0 {
		return notFound
	}
	if _, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive))); err != nil {
		return err
	}
	fileName := "skill-bundle.zip"
	if slug != "" && version != "" {
		safe := strings.Map(func(r rune) rune {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
				return r
			}
			return '-'
		}, slug+"-"+version)
		fileName = safe + ".zip"
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="`+fileName+`"`)
	w.Header().Set("X-YUE-Skill-SHA256", protocol.SHA(archive))
	if sig := extractEd25519Signature(signature); sig != "" {
		w.Header().Set("X-YUE-Skill-Signature", sig)
		w.Header().Set("X-YUE-Signing-Key-Id", extractEd25519KeyID(signature))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(archive)
	return nil
}
