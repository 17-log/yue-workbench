package management

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

type oidcTestCode struct {
	Nonce, Challenge, Subject, Email string
	Verified                         bool
}

func TestOIDCBootstrapInvitationAndTenantChoice(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var authCodes sync.Map
	var provider *httptest.Server
	provider = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			respond(w, 200, map[string]any{
				"issuer": provider.URL, "authorization_endpoint": provider.URL + "/authorize",
				"token_endpoint": provider.URL + "/token", "jwks_uri": provider.URL + "/jwks",
				"id_token_signing_alg_values_supported": []string{"RS256"}, "token_endpoint_auth_methods_supported": []string{"client_secret_basic"},
			})
		case "/jwks":
			respond(w, 200, map[string]any{"keys": []any{map[string]string{"kty": "RSA", "use": "sig", "alg": "RS256", "kid": "test-key",
				"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes())}}})
		case "/token":
			client, secret, ok := r.BasicAuth()
			if !ok || client != "yue-test" || secret != "test-client-secret" {
				respond(w, 401, map[string]string{"error": "invalid_client"})
				return
			}
			if err := r.ParseForm(); err != nil {
				w.WriteHeader(400)
				return
			}
			value, ok := authCodes.LoadAndDelete(r.Form.Get("code"))
			if !ok {
				respond(w, 400, map[string]string{"error": "invalid_grant"})
				return
			}
			rec := value.(oidcTestCode)
			if protocol.Challenge(r.Form.Get("code_verifier")) != rec.Challenge {
				respond(w, 400, map[string]string{"error": "invalid_grant"})
				return
			}
			head := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"test-key","typ":"JWT"}`))
			raw, _ := json.Marshal(map[string]any{
				"iss": provider.URL, "sub": rec.Subject, "aud": "yue-test", "exp": time.Now().Add(time.Hour).Unix(),
				"iat": time.Now().Unix(), "nonce": rec.Nonce, "email": rec.Email, "email_verified": rec.Verified,
			})
			encoded := head + "." + base64.RawURLEncoding.EncodeToString(raw)
			hash := sha256.Sum256([]byte(encoded))
			sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, hash[:])
			if err != nil {
				w.WriteHeader(500)
				return
			}
			respond(w, 200, map[string]any{"access_token": "synthetic-access", "token_type": "Bearer",
				"id_token": encoded + "." + base64.RawURLEncoding.EncodeToString(sig)})
		default:
			http.NotFound(w, r)
		}
	}))
	defer provider.Close()
	portal := httptest.NewUnstartedServer(nil)
	origin := "http://" + portal.Listener.Addr().String()
	s := openTestServer(t, Config{Mode: "all", Demo: true, DataDir: t.TempDir(), PublicURL: origin, BootstrapEmail: "owner@example.test",
		OIDC: &OIDCConfig{Issuer: provider.URL, ClientID: "yue-test", ClientSecret: "test-client-secret", httpClient: provider.Client()}})
	if err = s.Bootstrap("OIDC A", "管理员甲", "", 0); err != nil {
		t.Fatal(err)
	}
	s.Config.BootstrapEmail = "other@example.test"
	if err = s.Bootstrap("OIDC B", "管理员乙", "", 0); err != nil {
		t.Fatal(err)
	}
	portal.Config.Handler = s.Handler()
	portal.Start()
	defer portal.Close()

	newBrowser := func() *http.Client {
		t.Helper()
		c := *portal.Client()
		c.Jar, _ = cookiejar.New(nil)
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		return &c
	}
	auth := func(c *http.Client, email, sub, offer, device string, verified, badNonce bool, accept ...string) (*http.Response, string) {
		t.Helper()
		var result struct {
			URL string `json:"authorization_url"`
		}
		requestPreview(t, c, origin, "POST", "/auth/oidc/start", "", map[string]string{"authorization_id": device, "invite": offer}, 200, &result)
		u, err := url.Parse(result.URL)
		if err != nil || u.Host != strings.TrimPrefix(provider.URL, "https://") || u.Query().Get("code_challenge_method") != "S256" {
			t.Fatalf("invalid authorization URL: %v", err)
		}
		q := u.Query()
		if (q.Get("prompt") == "select_account") != (offer != "") {
			t.Fatal("account selection should be requested for invitations")
		}
		nonce := q.Get("nonce")
		if badNonce {
			nonce = "unexpected"
		}
		code := uuid.NewString()
		authCodes.Store(code, oidcTestCode{Nonce: nonce, Challenge: q.Get("code_challenge"), Subject: sub, Email: email, Verified: verified})
		path := "/auth/oidc/callback?" + url.Values{"state": {q.Get("state")}, "code": {code}}.Encode()
		callback, err := http.NewRequest("GET", origin+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(accept) > 0 {
			callback.Header.Set("Accept", accept[0])
		}
		response, err := c.Do(callback)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response, path
	}
	checkLoginFailure := func(response *http.Response, reason, code string) {
		t.Helper()
		location, err := url.Parse(response.Header.Get("Location"))
		if err != nil {
			t.Fatal(err)
		}
		params := location.Query()
		if response.StatusCode != 303 || location.IsAbs() || location.Host != "" || location.Path != "/" ||
			params.Get("login-error") != reason || params.Get("login-code") != code || !validUUID(params.Get("login-trace")) {
			t.Fatalf("missing login recovery or support reference: status=%d location=%q", response.StatusCode, location)
		}
	}
	const invites = "/api/v1/tenant/members/invitations"
	first, second := newBrowser(), newBrowser()
	bind := uuid.NewString()
	if response, path := auth(first, "owner@example.test", "owner", "", bind, true, false); response.StatusCode != 303 || response.Header.Get("Location") != "/?authorize="+bind {
		t.Fatalf("OIDC bootstrap callback %d %s", response.StatusCode, path)
	}
	if response, _ := auth(second, "other@example.test", "other", "", "", true, false); response.StatusCode != 303 {
		t.Fatalf("second tenant status %d", response.StatusCode)
	}
	var tenantA struct {
		Tenant string `json:"tenant_id"`
		Role   string `json:"role"`
	}
	requestPreview(t, first, origin, "GET", "/api/v1/me", "", nil, 200, &tenantA)
	if tenantA.Role != "admin" {
		t.Fatal("OIDC bootstrap role not applied")
	}
	var loginSettings map[string]any
	requestPreview(t, first, origin, "GET", "/api/v1/tenant/organization/login", "", nil, 200, &loginSettings)
	if len(loginSettings) != 3 || loginSettings["oidc_enabled"] != true ||
		loginSettings["issuer"] != provider.URL || loginSettings["callback_url"] != origin+"/auth/oidc/callback" {
		t.Fatalf("OIDC settings metadata %+v", loginSettings)
	}
	untrusted, err := http.NewRequest("POST", origin+"/preview/logout", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	untrusted.Header.Set("Origin", origin)
	response, err := first.Do(untrusted)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 403 {
		t.Fatalf("portal accepted a write without X-CSRF-Token (%d)", response.StatusCode)
	}

	var tenantB struct {
		Tenant string `json:"tenant_id"`
	}
	requestPreview(t, second, origin, "GET", "/api/v1/me", "", nil, 200, &tenantB)
	offer := func(c *http.Client) string {
		t.Helper()
		var inv invitation
		requestPreview(t, c, origin, "POST", invites, "", inviteInput{Email: "shared@example.test", Name: "Shared user", Roles: []string{"member"}}, 201, &inv)
		var link struct {
			URL string `json:"invitation_url"`
		}
		requestPreview(t, c, origin, "GET", invites+"/"+inv.ID+"/link", "", nil, 200, &link)
		_, token, _ := strings.Cut(link.URL, "#invite=")
		return token
	}
	a, b := offer(first), offer(second)
	member := newBrowser()
	if response, _ := auth(member, "shared@example.test", "shared", a, "", false, false); response.StatusCode != 403 {
		t.Fatalf("unverified identity status %d", response.StatusCode)
	}
	if response, _ := auth(member, "shared@example.test", "shared", a, "", true, true); response.StatusCode != 401 {
		t.Fatalf("wrong nonce status %d", response.StatusCode)
	}
	if response, _ := auth(member, "wrong@example.test", "wrong", a, "", true, false); response.StatusCode != 403 {
		t.Fatalf("wrong email status %d", response.StatusCode)
	}
	wrongAccount, _ := auth(member, "wrong@example.test", "wrong", a, "", true, false, "text/html")
	checkLoginFailure(wrongAccount, "invite-account", oidcInviteAccount.code)
	if response, path := auth(member, "shared@example.test", "shared", a, "", true, false); response.StatusCode != 303 ||
		response.Header.Get("Location") != "/#help" {
		t.Fatalf("invite join failed %d %s", response.StatusCode, path)
	} else {
		requestPreview(t, member, origin, "GET", path, "", nil, 401, nil)
	}
	reusedInvite, _ := auth(member, "shared@example.test", "shared", a, "", true, false, "text/html")
	checkLoginFailure(reusedInvite, "invite-unavailable", notFound.code)
	if response, _ := auth(member, "shared@example.test", "different-sub", b, "", true, false); response.StatusCode != 403 {
		t.Fatalf("different OIDC subject re-bound %d", response.StatusCode)
	}
	if response, _ := auth(member, "shared@example.test", "shared", b, "", true, false); response.StatusCode != 303 {
		t.Fatalf("second membership activation failed %d", response.StatusCode)
	}
	if response, _ := auth(member, "shared@example.test", "shared", "", "", true, false); response.StatusCode != 303 || response.Header.Get("Location") != "/?choose-tenant=1" {
		t.Fatalf("tenant chooser %d %s", response.StatusCode, response.Header.Get("Location"))
	}
	var choices struct{ Items []map[string]any }
	requestPreview(t, member, origin, "GET", "/auth/oidc/tenants", "", nil, 200, &choices)
	if len(choices.Items) != 2 {
		t.Fatalf("unexpected tenant choices %+v", choices)
	}
	requestPreview(t, member, origin, "POST", "/auth/oidc/tenants", "", map[string]string{"tenant_id": uuid.NewString()}, 404, nil)
	requestPreview(t, member, origin, "POST", "/auth/oidc/tenants", "", map[string]string{"tenant_id": tenantA.Tenant}, 200, nil)
	var selected struct {
		Tenant  string             `json:"tenant_id"`
		Member  string             `json:"member_id"`
		CSRF    string             `json:"csrf_token"`
		Choices []membershipChoice `json:"other_memberships"`
		Role    string
	}
	requestPreview(t, member, origin, "GET", "/api/v1/me", "", nil, 200, &selected)
	if selected.Tenant != tenantA.Tenant || selected.Role != "member" || selected.Tenant == tenantB.Tenant {
		t.Fatalf("wrong membership %+v", selected)
	}
	requestPreview(t, member, origin, "POST", "/auth/oidc/tenants", "", map[string]string{"tenant_id": tenantB.Tenant}, 401, nil)
	if len(selected.Choices) != 1 || selected.Choices[0].Tenant != tenantB.Tenant {
		t.Fatalf("swappable memberships %+v", selected.Choices)
	}
	var profile memberContext
	requestPreview(t, first, origin, "GET", "/api/v1/tenant/members/"+selected.Member, "", nil, 200, &profile)
	if profile.Email != "shared@example.test" || profile.Status != "active" || len(profile.Roles) != 1 || profile.Roles[0] != "member" {
		t.Fatalf("incorrect member profile %+v", profile)
	}
	requestPreview(t, second, origin, "GET", "/api/v1/tenant/members/"+selected.Member, "", nil, 404, nil)
	requestPreview(t, member, origin, "POST", "/api/v1/me/switch-tenant", "", map[string]string{"membership_id": uuid.NewString()}, 404, nil)
	previous := newBrowser()
	targetURL, err := url.Parse(origin)
	if err != nil {
		t.Fatal(err)
	}
	previous.Jar.SetCookies(targetURL, member.Jar.Cookies(targetURL))
	var changed struct {
		Current    tenantContext `json:"current_tenant"`
		Membership memberContext
		CSRF       string `json:"csrf_token"`
	}
	input := map[string]string{"membership_id": selected.Choices[0].Member}
	requestPreviewKey(t, member, origin, "POST", "/api/v1/me/switch-tenant", "", uuid.NewString(), input, 403, nil, map[string]string{"X-CSRF-Token": "stale"})
	requestPreview(t, member, origin, "POST", "/api/v1/me/switch-tenant", "", input, 200, &changed)
	if changed.Current.ID != tenantB.Tenant || changed.Membership.UID != profile.UID || changed.CSRF == selected.CSRF || changed.CSRF == "" {
		t.Fatalf("incorrect switched membership %+v", changed)
	}
	requestPreview(t, previous, origin, "GET", "/api/v1/me", "", nil, 401, nil)
	requestPreview(t, member, origin, "GET", "/api/v1/me", "", nil, 200, &selected)
	if selected.Tenant != tenantB.Tenant || selected.Member != changed.Membership.ID || selected.CSRF != changed.CSRF {
		t.Fatalf("new cookie did not activate selected context %+v", selected)
	}

}
