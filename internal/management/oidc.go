package management

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/google/uuid"
	"golang.org/x/oauth2"
)

const oidcSchema = `
ALTER TABLE sessions ADD COLUMN auth_method TEXT NOT NULL DEFAULT 'preview';
CREATE TABLE oidc_flows (
	id TEXT PRIMARY KEY,
	verifier TEXT NOT NULL,
	nonce TEXT NOT NULL,
	invite_hash TEXT NOT NULL,
	return_to TEXT NOT NULL,
	expires INTEGER NOT NULL
);
CREATE INDEX oidc_flows_expiry ON oidc_flows(expires);
CREATE TABLE oidc_tenant_choices (
	id TEXT PRIMARY KEY,
	user_id TEXT NOT NULL REFERENCES users(id),
	return_to TEXT NOT NULL,
	expires INTEGER NOT NULL
);
CREATE INDEX oidc_choices_expiry ON oidc_tenant_choices(expires);
`
const oidcFlowCookie = "yue_oidc_flow"
const oidcChoiceCookie = "yue_oidc_choice"

var (
	oidcInviteAccount = fault{403, "OIDC_INVITE_ACCOUNT_MISMATCH", "请使用受邀请邮箱对应的企业账号"}
	oidcVerifiedEmail = fault{403, "OIDC_VERIFIED_EMAIL_REQUIRED", "身份服务需提供已验证的企业邮箱"}
)

type OIDCConfig struct {
	Issuer       string
	ClientID     string
	ClientSecret string
	httpClient   *http.Client
}
type loginOIDC struct {
	client   *http.Client
	verifier *oidc.IDTokenVerifier
	oauth    oauth2.Config
}

func openOIDC(ctx context.Context, cfg *OIDCConfig, public string) (*loginOIDC, error) {
	if cfg == nil {
		return nil, nil
	}
	if !httpsEndpoint(cfg.Issuer) || cfg.ClientID == "" || cfg.ClientSecret == "" {
		return nil, errors.New("OIDC requires an HTTPS issuer, client ID and client secret")
	}
	client := cfg.httpClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	provider, err := oidc.NewProvider(oidc.ClientContext(ctx, client), cfg.Issuer)
	if err != nil {
		return nil, errors.New("cannot discover the configured OIDC issuer")
	}
	endpoint := provider.Endpoint()
	if !httpsEndpoint(endpoint.AuthURL) || !httpsEndpoint(endpoint.TokenURL) {
		return nil, errors.New("OIDC discovery returned a non-HTTPS authorization or token endpoint")
	}
	return &loginOIDC{
		client:   client,
		verifier: provider.Verifier(&oidc.Config{ClientID: cfg.ClientID}),
		oauth: oauth2.Config{
			ClientID: cfg.ClientID, ClientSecret: cfg.ClientSecret, Endpoint: endpoint,
			RedirectURL: public + "/auth/oidc/callback",
			Scopes:      []string{oidc.ScopeOpenID, "email"},
		},
	}, nil
}

func httpsEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.Fragment == "" && u.User == nil
}
func (s *Server) authMethod() string {
	if s.oidc != nil {
		return "oidc"
	}
	return "preview"
}

func (s *Server) oidcCookie(w http.ResponseWriter, name, value string, age int) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/auth/oidc", MaxAge: age, HttpOnly: true,
		Secure: strings.HasPrefix(s.Config.PublicURL, "https:"), SameSite: http.SameSiteLaxMode})
}
func readOIDCCookie(r *http.Request, name string) string {
	c, err := r.Cookie(name)
	if err != nil || !challengePattern.MatchString(c.Value) {
		return ""
	}
	return c.Value
}

func (s *Server) startOIDC(w http.ResponseWriter, r *http.Request) error {
	if !s.validOrigin(r) {
		return denied
	}
	var q struct {
		Invite        string `json:"invite"`
		Authorization string `json:"authorization_id"`
		SelectAccount bool   `json:"select_account"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	var inviteHash string
	returnTo := "/"
	if q.Invite != "" {
		if !challengePattern.MatchString(q.Invite) {
			return invalid
		}
		inviteHash = protocol.SHA([]byte(q.Invite))
		returnTo = "/#help"
	}
	if q.Authorization != "" {
		id, err := uuid.Parse(q.Authorization)
		if err != nil || id.String() != q.Authorization {
			return invalid
		}
		returnTo = "/?authorize=" + id.String()
	}
	state, nonce, verifier := protocol.Token(), protocol.Token(), oauth2.GenerateVerifier()
	now := time.Now()
	if _, err := s.DB.ExecContext(r.Context(), "DELETE FROM oidc_flows WHERE expires<=$1", now.Unix()); err != nil {
		return err
	}
	if _, err := s.DB.ExecContext(r.Context(), `INSERT INTO oidc_flows(id,verifier,nonce,invite_hash,return_to,expires)
		VALUES($1,$2,$3,$4,$5,$6)`, protocol.SHA([]byte(state)), verifier, nonce, inviteHash, returnTo, now.Add(10*time.Minute).Unix()); err != nil {
		return err
	}
	s.oidcCookie(w, oidcFlowCookie, state, 600)
	options := []oauth2.AuthCodeOption{oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier)}
	if q.Invite != "" || q.SelectAccount {
		options = append(options, oauth2.SetAuthURLParam("prompt", "select_account"))
	}
	respond(w, 200, map[string]string{"authorization_url": s.oidc.oauth.AuthCodeURL(state, options...)})
	return nil
}

func oidcBrowserCallback(next Handler) Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		w.Header().Add("Vary", "Accept")
		err := next(w, r)
		if err == nil || !strings.Contains(r.Header.Get("Accept"), "text/html") {
			return err
		}
		var failure fault
		if !errors.As(err, &failure) && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		reason := "retry"
		switch {
		case errors.Is(err, sql.ErrNoRows):
			reason = "invite-unavailable"
			failure = notFound
		case failure == oidcInviteAccount:
			reason = "invite-account"
		case failure == oidcVerifiedEmail:
			reason = "verified-email"
		case failure == denied:
			reason = "account"
		case failure.status == http.StatusTooManyRequests:
			reason = "rate-limit"
		}
		query := url.Values{
			"login-error": {reason},
			"login-code":  {failure.code},
			"login-trace": {w.Header().Get("X-Request-Id")},
		}
		http.Redirect(w, r, "/?"+query.Encode(), http.StatusSeeOther)
		return nil
	}
}

func (s *Server) oidcCallback(w http.ResponseWriter, r *http.Request) error {
	state := r.URL.Query().Get("state")
	browser := readOIDCCookie(r, oidcFlowCookie)
	if browser == "" || subtle.ConstantTimeCompare([]byte(state), []byte(browser)) != 1 {
		return unauth
	}
	ctx := oidc.ClientContext(r.Context(), s.oidc.client)
	var verifier, nonce, inviteHash, returnTo string
	err := s.DB.QueryRowContext(ctx, `DELETE FROM oidc_flows WHERE id=$1 AND expires>$2
		RETURNING verifier,nonce,invite_hash,return_to`, protocol.SHA([]byte(state)), time.Now().Unix()).Scan(&verifier, &nonce, &inviteHash, &returnTo)
	if errors.Is(err, sql.ErrNoRows) {
		return unauth
	}
	if err != nil {
		return err
	}
	s.oidcCookie(w, oidcFlowCookie, "", -1)
	code := r.URL.Query().Get("code")
	if code == "" || len(code) > 8192 || r.URL.Query().Has("error") {
		return unauth
	}
	result, err := s.oidc.oauth.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		return fault{401, "OIDC_EXCHANGE_FAILED", "身份服务登录交换失败"}
	}
	raw, ok := result.Extra("id_token").(string)
	if !ok {
		return unauth
	}
	token, err := s.oidc.verifier.Verify(ctx, raw)
	if err != nil || token.Subject == "" || len(token.Subject) > 512 || token.Nonce != nonce {
		return unauth
	}
	if token.AccessTokenHash != "" && token.VerifyAccessToken(result.AccessToken) != nil {
		return unauth
	}
	var claims struct {
		Email           string `json:"email"`
		Verified        bool   `json:"email_verified"`
		AuthorizedParty string `json:"azp"`
	}
	if err = token.Claims(&claims); err != nil || (claims.AuthorizedParty != "" && claims.AuthorizedParty != s.oidc.oauth.ClientID) ||
		(len(token.Audience) > 1 && claims.AuthorizedParty != s.oidc.oauth.ClientID) {
		return unauth
	}
	email, valid := normalizedEmail(claims.Email)
	if !valid || !claims.Verified {
		return oidcVerifiedEmail
	}
	member, user, err := s.resolveOIDC(ctx, token.Issuer, token.Subject, email, inviteHash)
	if err != nil {
		return err
	}
	if member == "" {
		return s.startTenantChoice(w, r, user, returnTo)
	}
	if err = s.setPortalSession(w, ctx, member, "oidc"); err != nil {
		return err
	}
	http.Redirect(w, r, returnTo, http.StatusSeeOther)
	return nil
}

func (s *Server) resolveOIDC(ctx context.Context, issuer, subject, email, inviteHash string) (member, user string, err error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", "", err
	}
	defer tx.Rollback()
	if inviteHash != "" {
		claim, err := findInvite(tx, inviteHash, time.Now().Unix())
		if err != nil {
			return "", "", err
		}
		if claim.User == "" || claim.Email != email {
			return "", "", oidcInviteAccount
		}
		if err = s.dialect.Lock(ctx, tx, "tenant", claim.Tenant); err != nil {
			return "", "", err
		}
		if current, err := findInvite(tx, inviteHash, time.Now().Unix()); err != nil || current != claim {
			if err != nil {
				return "", "", err
			}
			return "", "", conflict
		}
		if err = bindOIDC(tx, claim.User, issuer, subject); err != nil {
			if errors.Is(err, denied) {
				return "", "", oidcInviteAccount
			}
			return "", "", err
		}
		if _, err = tx.Exec("UPDATE members SET active=1,record_version=record_version+1 WHERE id=$1 AND tenant=$2", claim.Member, claim.Tenant); err != nil {
			return "", "", err
		}
		if err = redeemInvite(tx, claim); err != nil {
			return "", "", err
		}
		return claim.Member, claim.User, tx.Commit()
	}

	err = tx.QueryRow("SELECT id FROM users WHERE oidc_issuer=$1 AND oidc_subject=$2", issuer, subject).Scan(&user)
	if errors.Is(err, sql.ErrNoRows) {
		// Bootstrap can pre-provision an active administrator by verified email.
		// A pending email invitation is only activated by its invitation link.
		err = tx.QueryRow(`SELECT u.id FROM users u WHERE u.email=$1 AND u.oidc_issuer IS NULL AND EXISTS(
			SELECT 1 FROM membership_identities i JOIN members m ON m.id=i.member AND m.tenant=i.tenant JOIN tenants t ON t.id=i.tenant
			WHERE i.user_id=u.id AND m.active=1 AND `+portalTenantAccess+`)`, email).Scan(&user)
		if err == nil {
			err = bindOIDC(tx, user, issuer, subject)
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", denied
	}
	if err != nil {
		return "", "", err
	}
	var count int
	if err = tx.QueryRow(`SELECT COUNT(*),COALESCE(MIN(m.id),'') FROM membership_identities i
		JOIN members m ON m.id=i.member AND m.tenant=i.tenant JOIN tenants t ON t.id=i.tenant
		WHERE i.user_id=$1 AND m.active=1 AND `+portalTenantAccess, user).Scan(&count, &member); err != nil {
		return "", "", err
	}
	if count == 0 {
		return "", "", denied
	}
	if count > 1 {
		member = ""
	}
	return member, user, tx.Commit()
}

func bindOIDC(tx *sql.Tx, user, issuer, subject string) error {
	var existing string
	err := tx.QueryRow("SELECT id FROM users WHERE oidc_issuer=$1 AND oidc_subject=$2", issuer, subject).Scan(&existing)
	if err == nil && existing != user {
		return denied
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	res, err := tx.Exec(`UPDATE users SET oidc_issuer=$1,oidc_subject=$2 WHERE id=$3
		AND (oidc_issuer IS NULL OR (oidc_issuer=$1 AND oidc_subject=$2))`, issuer, subject, user)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return denied
	}
	return nil
}

func (s *Server) startTenantChoice(w http.ResponseWriter, r *http.Request, user, returnTo string) error {
	raw := protocol.Token()
	now := time.Now()
	if _, err := s.DB.ExecContext(r.Context(), "DELETE FROM oidc_tenant_choices WHERE expires<=$1", now.Unix()); err != nil {
		return err
	}
	if _, err := s.DB.ExecContext(r.Context(), `INSERT INTO oidc_tenant_choices(id,user_id,return_to,expires) VALUES($1,$2,$3,$4)`,
		protocol.SHA([]byte(raw)), user, returnTo, now.Add(5*time.Minute).Unix()); err != nil {
		return err
	}
	s.oidcCookie(w, oidcChoiceCookie, raw, 300)
	http.Redirect(w, r, "/?choose-tenant=1", http.StatusSeeOther)
	return nil
}

func (s *Server) listTenantChoices(w http.ResponseWriter, r *http.Request) error {
	raw := readOIDCCookie(r, oidcChoiceCookie)
	if raw == "" {
		return unauth
	}
	var user string
	err := s.DB.QueryRowContext(r.Context(), "SELECT user_id FROM oidc_tenant_choices WHERE id=$1 AND expires>$2", protocol.SHA([]byte(raw)), time.Now().Unix()).Scan(&user)
	if errors.Is(err, sql.ErrNoRows) {
		return unauth
	}
	if err != nil {
		return err
	}
	return s.queryList(w, `SELECT t.id AS tenant_id,t.name AS tenant_name,m.role FROM membership_identities i
		JOIN members m ON m.id=i.member AND m.tenant=i.tenant JOIN tenants t ON t.id=i.tenant
		WHERE i.user_id=$1 AND m.active=1 AND `+portalTenantAccess+` ORDER BY t.name LIMIT 100`, user)
}

func (s *Server) chooseTenant(w http.ResponseWriter, r *http.Request) error {
	if !s.validOrigin(r) {
		return denied
	}
	raw := readOIDCCookie(r, oidcChoiceCookie)
	if raw == "" {
		return unauth
	}
	var q struct {
		Tenant string `json:"tenant_id"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if _, err := uuid.Parse(q.Tenant); err != nil {
		return invalid
	}
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.dialect.Lock(r.Context(), tx, "tenant", q.Tenant); err != nil {
		return err
	}
	hash := protocol.SHA([]byte(raw))
	var user, returnTo, member string
	err = tx.QueryRow(s.dialect.ForUpdate("SELECT user_id,return_to FROM oidc_tenant_choices WHERE id=$1 AND expires>$2"),
		hash, time.Now().Unix()).Scan(&user, &returnTo)
	if errors.Is(err, sql.ErrNoRows) {
		return unauth
	}
	if err != nil {
		return err
	}
	if err = tx.QueryRow(`SELECT m.id FROM membership_identities i JOIN members m ON m.id=i.member AND m.tenant=i.tenant
		JOIN tenants t ON t.id=i.tenant WHERE i.user_id=$1 AND i.tenant=$2 AND m.active=1 AND `+portalTenantAccess, user, q.Tenant).Scan(&member); err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM oidc_tenant_choices WHERE id=$1", hash); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.oidcCookie(w, oidcChoiceCookie, "", -1)
	if err = s.setPortalSession(w, r.Context(), member, "oidc"); err != nil {
		return err
	}
	respond(w, 200, map[string]string{"return_to": returnTo})
	return nil
}
