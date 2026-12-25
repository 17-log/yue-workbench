package management

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

const deviceAuthPath = "/api/v1/device-authorizations"
const cliLoginPath = clientBase + "device-login"

type cliLoginAttempt struct {
	e                          *a2Env
	id, device, code, verifier string
}

func beginV104Login(e *a2Env, scopes ...string) cliLoginAttempt {
	e.t.Helper()
	verifier := protocol.Token()
	input := map[string]any{"client_name": "YUE CLI · host", "os": "linux", "arch": "x64", "code_challenge_method": "S256", "code_challenge": protocol.Challenge(verifier)}
	if scopes != nil {
		input["scopes"] = scopes
	}
	out := v104JSON(e, "", "POST", cliLoginPath, "", input, 201, "", "X-YUE-Client-Version", " 1.0.4 ")
	requireV104Keys(e.t, out, "authorization_id device_code user_code verification_url interval expires_in")
	a := cliLoginAttempt{e, out["authorization_id"].(string), out["device_code"].(string), out["user_code"].(string), verifier}
	if !validUUID(a.id) || !challengePattern.MatchString(a.device) || len(a.code) != 8 || out["verification_url"] != strings.TrimRight(e.s.Config.PublicURL, "/")+"/?authorize="+a.id || out["interval"] != float64(5) || out["expires_in"] != float64(600) {
		e.t.Fatal("invalid device login parameters")
	}
	return a
}

func (a cliLoginAttempt) confirm(user, code, decision string, status int, wantCode string) map[string]any {
	a.e.t.Helper()
	return v104JSON(a.e, user, "POST", deviceAuthPath+"/confirm", "", map[string]string{"authorization_id": a.id, "user_code": code, "decision": decision}, status, wantCode)
}
func (a cliLoginAttempt) poll(status int, wantCode string) map[string]any {
	a.e.t.Helper()
	return v104JSON(a.e, "", "POST", cliLoginPath+"/token", "", map[string]string{"device_code": a.device, "code_verifier": a.verifier}, status, wantCode)
}

func TestV104A6DeviceLoginPKCEOneTimeMintAndAudit(t *testing.T) {
	e := newCLIEnv(t)
	a := beginV104Login(e.a2Env, "skills:read", "budget:read", "skills:read")
	const want = `["budget:read","profile:read","skills:read"]`
	var device, user, kind, build, version, raw string
	var expires int64
	err := e.s.DB.QueryRow("SELECT device_code,user_code,kind,build,version,scopes_json,expires FROM authorizations WHERE id=$1", a.id).Scan(&device, &user, &kind, &build, &version, &raw, &expires)
	if err != nil || device != protocol.SHA([]byte(a.device)) || user != protocol.SHA([]byte(a.code)) || kind != "cli" || build != "" || version != "1.0.4" || raw != want || expires-time.Now().Unix() < 590 || expires-time.Now().Unix() > 600 {
		t.Fatal("invalid stored authorization", err)
	}
	view := v104JSON(e.a2Env, e.user, "GET", deviceAuthPath+"/"+a.id, "", nil, 200, "")
	requireV104Keys(t, view, "authorization_id device_alias os arch expires_at kind client_name scopes scopes_allowed")
	if view["kind"] != "cli" || view["client_name"] != "YUE CLI · host" || view["scopes_allowed"] != true || j(view["scopes"]) != want {
		t.Fatal(view)
	}
	wrong := a
	wrong.verifier = protocol.Token()
	wrong.poll(401, "UNAUTHORIZED")
	if out := a.poll(200, ""); j(out) != `{"retry_after":5,"status":"pending"}` {
		t.Fatal(out)
	}
	a.poll(429, "SLOW_DOWN")
	input := map[string]string{"authorization_id": a.id, "user_code": a.code, "decision": "approve"}
	e.call("", "POST", deviceAuthPath+"/confirm", input, 401, nil)
	e.call(e.user, "POST", deviceAuthPath+"/confirm", input, 403, nil)
	if a.confirm(e.user, a.code, "approve", 200, "")["status"] != "confirmed" {
		t.Fatal("not confirmed")
	}
	e.exec("UPDATE authorizations SET poll=0 WHERE id=$1", a.id)
	out := a.poll(200, "")
	requireV104Keys(t, out, "status api_key key_id key_prefix scope_mode scopes expires_at user tenant portal_url gateway_url")
	requireV104Keys(t, out["user"].(map[string]any), "id username email display_name role department_name")
	requireV104Keys(t, out["tenant"].(map[string]any), "id name")
	token := out["api_key"].(string)
	if out["status"] != "approved" || !strings.HasPrefix(token, personalKeyPrefix) || len(token) != 43 || out["scope_mode"] != "scoped" || j(out["scopes"]) != want || out["key_prefix"] != personalKeyPrefix+"..."+token[39:] {
		t.Fatal("incorrect grant")
	}
	var created int64
	var hash string
	err = e.s.DB.QueryRow("SELECT token_hash,scopes_json,created_at,expires_at FROM member_api_keys WHERE id=$1", out["key_id"]).Scan(&hash, &raw, &created, &expires)
	if err != nil || hash != protocol.SHA([]byte(token)) || raw != want || expires-created != 90*86400 || out["expires_at"] != at(expires) {
		t.Fatal("invalid stored PAT", err)
	}
	var audit string
	err = e.s.DB.QueryRow("SELECT changes FROM audit WHERE action='member_api_key.device_login' AND actor=$1 AND target=$2", e.user, out["key_id"]).Scan(&audit)
	var changes []auditChange
	if err != nil || json.Unmarshal([]byte(audit), &changes) != nil || strings.Contains(audit, token) {
		t.Fatal("invalid audit", err)
	}
	fields := map[string]string{}
	for _, c := range changes {
		if c.After != nil {
			fields[c.Field] = *c.After
		}
	}
	if fields["scopes"] != want || fields["scope_mode"] != "scoped" || fields["token_hint"] != out["key_prefix"] {
		t.Fatal(fields)
	}
	a.poll(403, "ACCESS_DENIED")
	wrong.poll(401, "UNAUTHORIZED")
	v104Get(e.a2Env, token, "budget")
	next := beginV104Login(e.a2Env)
	next.confirm(e.user, next.code, "approve", 200, "")
	full := next.poll(200, "")
	if full["scope_mode"] != "full" || j(full["scopes"]) != memberScopesJSON {
		t.Fatal("missing full grant")
	}
	e.call("", "GET", clientBase+"bootstrap", nil, 401, nil, "Authorization", "Bearer "+token)
}

func TestV104A6DeviceLoginDenialsExpiryLockoutAndRoleRecheck(t *testing.T) {
	e := newCLIEnv(t)
	begin := func(scopes ...string) cliLoginAttempt { return beginV104Login(e.a2Env, scopes...) }
	expired := begin()
	e.exec("UPDATE authorizations SET expires=$1 WHERE id=$2", time.Now().Unix(), expired.id)
	expired.poll(410, "DEVICE_LOGIN_EXPIRED")
	denied := begin()
	denied.confirm(e.user, denied.code, "deny", 200, "")
	denied.poll(403, "ACCESS_DENIED")
	attempts := begin()
	for n := 1; n <= 5; n++ {
		attempts.confirm(e.user, "wrong", "approve", 400, "USER_CODE_INVALID")
		var count int
		var state string
		if err := e.s.DB.QueryRow("SELECT attempts,state FROM authorizations WHERE id=$1", attempts.id).Scan(&count, &state); err != nil || count != n || (n < 5 && state != "pending") || (n == 5 && state != "denied") {
			t.Fatal(n, count, state, err)
		}
	}
	attempts.confirm(e.user, attempts.code, "approve", 404, "NOT_FOUND")
	attempts.poll(403, "ACCESS_DENIED")

	over := begin("ops:read")
	view := v104JSON(e.a2Env, e.user, "GET", deviceAuthPath+"/"+over.id, "", nil, 200, "")
	if view["scopes_allowed"] != false {
		t.Fatal(view)
	}
	over.confirm(e.user, over.code, "approve", 403, "SCOPE_EXCEEDS_ROLE")
	over.poll(403, "SCOPE_EXCEEDS_ROLE")
	e.exec("UPDATE members SET role='ops' WHERE id=$1", e.user)
	demoted := begin("ops:read")
	demoted.confirm(e.user, demoted.code, "approve", 200, "")
	e.exec("UPDATE members SET role='member' WHERE id=$1", e.user)
	demoted.poll(403, "SCOPE_EXCEEDS_ROLE")
	demoted.poll(403, "SCOPE_EXCEEDS_ROLE")
	for _, id := range []string{over.id, demoted.id} {
		var count int
		if err := e.s.DB.QueryRow("SELECT COUNT(*) FROM authorizations WHERE id=$1 AND state='denied_scope' AND attempts=1 AND member IS NULL", id).Scan(&count); err != nil || count != 1 {
			t.Fatal(id, count, err)
		}
	}
	disabled, confirmed := begin(), begin()
	confirmed.confirm(e.user, confirmed.code, "approve", 200, "")
	e.exec("UPDATE tenants SET allow_member_api_keys=0 WHERE id=$1", e.tenant)
	disabled.confirm(e.user, disabled.code, "approve", 403, "MEMBER_API_KEYS_DISABLED")
	confirmed.poll(403, "MEMBER_API_KEYS_DISABLED")
}

func TestV104A6DeviceLoginValidationAndFlowIsolation(t *testing.T) {
	e := newA2Env(t)
	for _, bad := range []map[string]any{
		{"client_name": ""}, {"client_name": "\nname"}, {"client_name": strings.Repeat("字", 81)}, {"arch": "amd64"}, {"os": "darwin"},
		{"code_challenge": "x"}, {"code_challenge_method": "plain"}, {"scopes": []string{"admin:write"}},
	} {
		input := map[string]any{"client_name": "CLI", "os": "linux", "arch": "arm64", "code_challenge_method": "S256", "code_challenge": protocol.Token()}
		for k, v := range bad {
			input[k] = v
		}
		code := "INVALID_REQUEST"
		if bad["scopes"] != nil {
			code = "INVALID_SCOPE"
		}
		v104JSON(e, "", "POST", cliLoginPath, "", input, 400, code)
	}
	a := beginV104Login(e)
	a.confirm(e.admin, a.code, "approve", 200, "")
	e.call("", "POST", deviceAuthPath+"/token", map[string]string{"device_code": a.device, "code_verifier": a.verifier}, 404, nil)
	verifier := protocol.Token()
	var device protocol.DeviceAuthorization
	e.call("", "POST", deviceAuthPath, map[string]string{"device_alias": "Legacy", "os": "linux", "arch": "arm64", "code_challenge": protocol.Challenge(verifier), "code_challenge_method": "S256"}, 201, &device)
	view := v104JSON(e, e.admin, "GET", deviceAuthPath+"/"+device.ID, "", nil, 200, "")
	requireV104Keys(t, view, "authorization_id device_alias os arch expires_at")
	legacy := cliLoginAttempt{e, device.ID, device.DeviceCode, device.UserCode, verifier}
	legacy.confirm(e.admin, device.UserCode, "approve", 200, "")
	legacy.poll(404, "NOT_FOUND")
}

func TestV104A6PasswordLoginScopeGrants(t *testing.T) {
	e := newCLIEnv(t)
	secret := protocol.Token()
	e.exec("UPDATE members SET username='v104user',password_hash=$1 WHERE id=$2", memberPasswordHash(e.user, secret), e.user)
	login := func(scope string, status int, code string) map[string]any {
		input := map[string]any{"username": "v104user", "password": secret}
		if scope != "" {
			input["scopes"] = []string{scope}
		}
		return v104JSON(e.a2Env, "", "POST", clientBase+"login", "", input, status, code)
	}
	if login("", 200, "")["scope_mode"] != "full" {
		t.Fatal("missing legacy grant")
	}
	out := login("skills:read", 200, "")
	requireV104Keys(t, out, "api_key key_id key_prefix scope_mode scopes expires_at user tenant portal_url gateway_url")
	if out["scope_mode"] != "scoped" || j(out["scopes"]) != `["profile:read","skills:read"]` {
		t.Fatal("incorrect grant")
	}
	login("ops:read", 403, "SCOPE_EXCEEDS_ROLE")
	login("admin:write", 400, "INVALID_SCOPE")
	v104Get(e.a2Env, out["api_key"].(string), "skills/search")
}

func TestV104A6OIDCBrowserCallbackAndDeviceLogin(t *testing.T) {
	// In-process provider with a real signed ID token and JWKS verification.
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	const issuer = "https://issuer.example.test"
	const email = "owner@example.test"
	var nonce, challenge string
	encode := base64.RawURLEncoding.EncodeToString
	client := &http.Client{Transport: capacityTransport(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			respond(w, 200, map[string]any{"issuer": issuer, "authorization_endpoint": issuer + "/authorize", "token_endpoint": issuer + "/token", "jwks_uri": issuer + "/jwks", "id_token_signing_alg_values_supported": []string{"RS256"}})
		case "/jwks":
			respond(w, 200, map[string]any{"keys": []any{map[string]string{"kty": "RSA", "alg": "RS256", "kid": "test", "use": "sig", "n": encode(key.N.Bytes()), "e": "AQAB"}}})
		case "/token":
			if protocol.Challenge(r.FormValue("code_verifier")) != challenge || r.FormValue("code") != "test-code" {
				t.Error("invalid OIDC PKCE")
			}
			claims := map[string]any{"iss": issuer, "sub": "owner", "email": email, "email_verified": true, "aud": "client", "nonce": nonce, "iat": time.Now().Unix(), "exp": time.Now().Unix() + 600}
			data := encode([]byte(`{"alg":"RS256","kid":"test"}`)) + "." + encode([]byte(j(claims)))
			digest := sha256.Sum256([]byte(data))
			sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
			if err != nil {
				return nil, err
			}
			respond(w, 200, map[string]string{"access_token": "synthetic", "token_type": "Bearer", "id_token": data + "." + encode(sig)})
		default:
			t.Errorf("unknown OIDC request %s", r.URL.Path)
		}
		return w.Result(), nil
	})}
	s := openTestServer(t, Config{DataDir: t.TempDir(), Demo: true, Mode: "all", PublicURL: "http://127.0.0.1:8080", BootstrapEmail: email, OIDC: &OIDCConfig{Issuer: issuer, ClientID: "client", ClientSecret: "secret", httpClient: client}})
	if err := s.Bootstrap("OIDC", "管理员", "", 0); err != nil {
		t.Fatal(err)
	}
	e := &a2Env{t: t, s: s, h: s.Handler(), cookies: map[string]*http.Cookie{}}
	v104JSON(e, "", "POST", clientBase+"login", "", nil, 403, "OIDC_LOGIN_REQUIRED")
	a := beginV104Login(e, "skills:read")
	var start struct {
		URL string `json:"authorization_url"`
	}
	w := e.call("", "POST", "/auth/oidc/start", map[string]string{"authorization_id": a.id}, 200, &start)
	u, err := url.Parse(start.URL)
	if err != nil {
		t.Fatal(err)
	}
	nonce, challenge = u.Query().Get("nonce"), u.Query().Get("code_challenge")
	callback := "/auth/oidc/callback?code=test-code&state=" + u.Query().Get("state")
	w = e.call("", "GET", callback, nil, 303, nil, "Cookie", w.Result().Cookies()[0].String())
	if w.Header().Get("Location") != "/?authorize="+a.id {
		t.Fatal("lost authorization on redirect")
	}
	for _, cookie := range w.Result().Cookies() {
		if cookie.Name == "yue_session" {
			e.cookies["owner"] = cookie
		}
	}
	if e.cookies["owner"] == nil {
		t.Fatal("no OIDC session")
	}
	a.confirm("owner", a.code, "approve", 200, "")
	out := a.poll(200, "")
	if out["user"].(map[string]any)["email"] != email {
		t.Fatal("wrong user")
	}
	v104Get(e, out["api_key"].(string), "bootstrap")
}

func TestV104A7LogoutRevocationAndMemberAudit(t *testing.T) {
	e := newCLIEnv(t)
	a := beginV104Login(e.a2Env, "skills:read")
	a.confirm(e.user, a.code, "approve", 200, "")
	login := a.poll(200, "")
	token := login["api_key"].(string)
	out := v104JSON(e.a2Env, "", "POST", clientBase+"logout", token, nil, 200, "")
	if j(out) != `{"ok":true,"revoked":true}` {
		t.Fatal(out)
	}
	v104JSON(e.a2Env, "", "GET", clientBase+"bootstrap", token, nil, 401, "UNAUTHORIZED")
	var count int
	err := e.s.DB.QueryRow(`SELECT COUNT(*) FROM audit a JOIN member_api_keys k ON a.target=k.id
 WHERE k.id=$1 AND k.revoked=1 AND a.actor_type='user' AND a.actor=$2 AND a.action='member_api_key.client_logout'`, login["key_id"], e.user).Scan(&count)
	if err != nil || count != 1 {
		t.Fatal(count, err)
	}
	v104Get(e.a2Env, e.token, "bootstrap")
}

func TestV104A6ConcurrentPollAndKeyLimit(t *testing.T) {
	e := newCLIEnv(t)
	a := beginV104Login(e.a2Env)
	a.confirm(e.user, a.code, "approve", 200, "")
	// One key already exists. A failed mint must leave the same approval usable.
	for n := 1; n < 50; n++ {
		id := protocol.Token()
		e.exec(`INSERT INTO member_api_keys(id,tenant,member,name,token_hash,token_hint,created_at)
    VALUES($1,$2,$3,'other',$4,'other',1)`, id, e.tenant, e.user, protocol.SHA([]byte(id)))
	}
	a.poll(409, "API_KEY_LIMIT_REACHED")
	e.exec("UPDATE member_api_keys SET name='YUE CLI · host' WHERE token_hash=$1", protocol.SHA([]byte(e.token)))
	body := j(map[string]string{"device_code": a.device, "code_verifier": a.verifier})
	start := make(chan struct{})
	responses := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() {
			r := httptest.NewRequest("POST", cliLoginPath+"/token", strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			<-start
			e.h.ServeHTTP(w, r)
			responses <- w
		}()
	}
	close(start)
	first, second := <-responses, <-responses
	if first.Code == 403 {
		first, second = second, first
	}
	var approved, denied map[string]any
	if first.Code != 200 || second.Code != 403 || json.Unmarshal(first.Body.Bytes(), &approved) != nil || json.Unmarshal(second.Body.Bytes(), &denied) != nil ||
		approved["status"] != "approved" || denied["code"] != "ACCESS_DENIED" || denied["api_key"] != nil {
		t.Fatalf("concurrent poll statuses %d %d", first.Code, second.Code)
	}
	opsCount(t, e.s.DB, 1, "SELECT COUNT(*) FROM audit WHERE actor=$1 AND action='member_api_key.device_login'", e.user)
	opsCount(t, e.s.DB, 50, "SELECT COUNT(*) FROM member_api_keys WHERE member=$1 AND revoked=0", e.user)
}
