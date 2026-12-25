package management

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
	"golang.org/x/text/encoding/unicode"
)

const (
	hardeningChannels  = "/api/v1/tenant/model-channels"
	hardeningProviders = "/api/v1/tenant/model-providers"
	originURL          = "https://models.example.test/v1"
	channelKeyFixture  = "opaque+A/B=xyz"
	headerFixture      = "private-header-491"
)

func hardeningChannel(e *a2Env) modelChannelView {
	e.t.Helper()
	var ch modelChannelView
	e.call(e.admin, "POST", hardeningChannels, map[string]any{
		"public_name": "a2", "provider_type": "openai", "upstream_base_url": originURL,
		"api_key": channelKeyFixture, "api_key_header": "api-key", "custom_headers": map[string]string{"X-Private": headerFixture},
		"protocol": "chat_completions", "auto_grant": true,
	}, 201, &ch)
	return ch
}

func TestHardeningCredentialDestination(t *testing.T) {
	if !sameNormalizedOrigin("HTTPS://EXAMPLE.test.:443/v1", "https://example.test/other?q=1") ||
		!sameNormalizedOrigin("http://[2001:db8::1]", "http://[2001:db8::1]:80/path") ||
		sameNormalizedOrigin("bad", "bad") || sameNormalizedOrigin("http://host", "https://host") ||
		normalizedProxyKey(" SOCKS5H://Proxy.:1080/foo?a=1 ") != "socks5h://proxy:1080/foo?a=1" ||
		normalizedProxyKey("socks5://proxy") != "socks5://proxy:1080" {
		t.Fatal("origin normalization failed")
	}
	e := newA2Env(t)
	ch := hardeningChannel(e)
	ops := e.member("运维", "ops", "")
	// Route both logical hosts through an in-process transport. Even a failed
	// attempt to send a request must be visible to the test.
	var hits, leaks, trusted int
	attacker := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.Header.Get("api-key") != "" || r.Header.Get("X-Private") != "" {
			leaks++
		}
		w.WriteHeader(403)
	})
	e.s.upstreamHTTP = &http.Client{Transport: capacityTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Hostname() != "models.example.test" {
			w := httptest.NewRecorder()
			attacker.ServeHTTP(w, r)
			return w.Result(), nil
		}
		trusted++
		if r.Header.Get("api-key") != channelKeyFixture || r.Header.Get("X-Private") != headerFixture {
			t.Error("missing stored credentials")
		}
		return a2Upstream(200, j(map[string]any{"model": "a2", "data": []map[string]string{{"id": "a2"}}})), nil
	})}
	for _, op := range []string{"/probe", "/discover", "/batch"} {
		actor := ops
		if op == "/batch" {
			actor = e.admin
		}
		call := func(id, base, proxy, key string, status int) string {
			t.Helper()
			req := map[string]any{"channel_id": id, "upstream_url": base, "proxy_url": proxy, "api_key": key, "provider_type": "openai"}
			if op == "/batch" {
				req["models"] = []map[string]string{{"public_name": "new-model", "upstream_model": "a2"}}
			}
			return e.call(actor, "POST", hardeningChannels+op, req, status, nil).Body.String()
		}
		call("invalid", originURL, "", "", 400)
		call(uuid.NewString(), originURL, "", "", 404)
		for _, dst := range [][3]string{{"https://attacker.test", "", ""}, {originURL, "http://attacker.test:8080", ""}, {"https://attacker.test", "", "new-key"}} {
			body := call(ch.ID, dst[0], dst[1], dst[2], 400)
			if !strings.Contains(body, "SECRET_DESTINATION_MISMATCH") {
				t.Fatal(body)
			}
		}
		body := call(ch.ID, "https://models.example.test:443/v2", "", "", 200)
		if op == "/probe" && !strings.Contains(body, "\"ok\":true") {
			t.Fatal(body)
		}
	}
	if hits != 0 || leaks != 0 || trusted != 2 {
		t.Fatalf("attacker hits %d leaks %d trusted %d", hits, leaks, trusted)
	}
	var cloned modelChannelView
	var list struct{ Items []modelChannelView }
	e.call(ops, "GET", hardeningChannels, nil, 200, &list)
	for _, item := range list.Items {
		if item.PublicName == "new-model" {
			cloned = item
		}
	}
	if !cloned.HasAPIKey || !cloned.HasCustomHeaders || cloned.APIKeyHeader != "api-key" {
		t.Fatal("batch lost credentials")
	}
}

func TestHardeningRotationAndOpsFields(t *testing.T) {
	e := newA2Env(t)
	ch := hardeningChannel(e)
	e.s.upstreamHTTP = &http.Client{Transport: capacityTransport(func(*http.Request) (*http.Response, error) {
		return a2Upstream(200, j(map[string]any{"data": []map[string]string{{"id": "demo"}}})), nil
	})}
	var p modelProviderView
	e.call(e.admin, "POST", hardeningProviders, map[string]any{"name": "模型供应商", "base_url": originURL, "api_key": channelKeyFixture, "custom_headers": map[string]string{"X-Private": headerFixture}}, 201, &p)
	ops := e.member("运维", "ops", "")
	for _, tc := range []struct{ root, id, base, table string }{
		{hardeningChannels, ch.ID, "upstream_base_url", "dynamic_model_channels"},
		{hardeningProviders, p.ID, "base_url", "model_providers"},
	} {
		path := tc.root + "/" + tc.id
		e.call(ops, "POST", tc.root, map[string]any{}, 403, nil)
		e.call(ops, "DELETE", path, nil, 403, nil)
		e.call(ops, "PATCH", path+"?clear_proxy=1", map[string]any{}, 403, nil)
		fields := "api_key clear_api_key custom_headers clear_custom_headers proxy_url clear_proxy upstream_url provider_type provider source_kind " + tc.base
		if tc.root == hardeningChannels {
			fields += " price_version input_price_micro cached_price_micro output_price_micro wholesale_output_micro retail_discount wholesale_discount auto_grant api_key_header upstream_model public_name provider_id protocol input_limit output_limit processor processing_region provider_retention"
			e.call(ops, "POST", tc.root+"/batch", map[string]any{}, 403, nil)
			e.exec("INSERT INTO model_grant_sets(tenant,subject,model_ids) VALUES($1,'tenant','[]') ON CONFLICT(tenant,subject) DO UPDATE SET model_ids='[]'", e.tenant)
			e.call(ops, "PATCH", path, map[string]any{"display_name": "运维名称", "channel_group": "主用组", "priority": 3, "weight": 4, "enabled": true, "timeout_ms": 2000, "drained": false}, 200, nil)
			var grants string
			if err := e.s.DB.QueryRow("SELECT model_ids FROM model_grant_sets WHERE tenant=$1 AND subject='tenant'", e.tenant).Scan(&grants); err != nil || grants != "[]" {
				t.Fatal("ops patch changed grants", err, grants)
			}
			e.call(ops, "POST", path+"/test", map[string]any{}, 200, nil)
			e.call(ops, "POST", "/api/v1/ops/channels/"+ch.ID+"/drain", map[string]bool{"drained": true}, 200, nil)
			e.call(ops, "POST", "/api/v1/ops/channels/"+ch.ID+"/reset-cooldown", map[string]any{}, 200, nil)
			e.call(ops, "GET", "/api/v1/ops/channels/status", nil, 200, nil)
			e.call(ops, "GET", "/api/v1/ops/events", nil, 200, nil)
		} else {
			fields += " name auth_mode"
			e.exec("UPDATE dynamic_model_channels SET provider_id=$1,api_key_header='x-api-key' WHERE id=$2", p.ID, ch.ID)
			e.call(ops, "POST", path+"/sync-models", map[string]bool{"dry_run": true}, 200, nil)
			e.call(ops, "POST", path+"/sync-models", map[string]bool{"dry_run": false}, 403, nil)
			e.call(ops, "PATCH", path, map[string]any{"enabled": true, "timeout_ms": 2000}, 200, nil)
			var header string
			if err := e.s.DB.QueryRow("SELECT api_key_header FROM dynamic_model_channels WHERE id=$1", ch.ID).Scan(&header); err != nil || header != "x-api-key" {
				t.Fatal("ops patch rewrote channel auth", err, header)
			}
		}
		for _, field := range strings.Fields(fields) {
			e.call(ops, "PATCH", path, map[string]any{field: nil}, 403, nil)
		}
		for _, field := range []string{tc.base, "proxy_url"} {
			for _, patch := range []map[string]any{{}, {"api_key": "replacement"}, {"clear_api_key": true}, {"custom_headers": map[string]string{"X-New": "new-value"}}} {
				patch[field] = "https://other.example.test"
				if body := e.call(e.admin, "PATCH", path, patch, 400, nil).Body.String(); !strings.Contains(body, "SECRET_ROTATION_REQUIRED") {
					t.Fatal(body)
				}
			}
		}
		e.call(e.admin, "PATCH", path, map[string]any{tc.base: "https://models.example.test:443/new"}, 200, nil)
		e.call(e.admin, "PATCH", path, map[string]any{tc.base: "https://next.example.test", "api_key": "new-key", "custom_headers": map[string]string{"Authorization": "new-value"}}, 200, nil)
		const legacy = "http://legacy:old-password@proxy.test:8080"
		e.call(e.admin, "PATCH", path, map[string]string{"proxy_url": legacy}, 400, nil)
		e.exec("UPDATE "+tc.table+" SET proxy_url=$1 WHERE id=$2", legacy, tc.id)
		for _, w := range []*httptest.ResponseRecorder{
			e.call(ops, "GET", tc.root, nil, 200, nil),
			e.call(e.admin, "PATCH", path, map[string]bool{"enabled": true}, 200, nil),
		} {
			body := w.Body.String()
			if strings.Contains(body, "legacy") || strings.Contains(body, "old-password") || !strings.Contains(body, "http://***@proxy.test:8080") {
				t.Fatal("unsafe proxy response", body)
			}
		}
		e.call(e.admin, "PATCH", path+"?clear_proxy=1", map[string]any{}, 400, nil)
		e.call(e.admin, "PATCH", path, map[string]any{"proxy_url": "https://proxy.test", "api_key": "rotated", "clear_custom_headers": true}, 200, nil)
		e.call(e.admin, "PATCH", path+"?clear_proxy=1", map[string]any{"clear_api_key": true}, 200, nil)
		e.call(e.admin, "PATCH", path, map[string]any{"proxy_url": "https://proxy.test", "custom_headers": map[string]string{"X-Test": "confidential"}}, 200, nil)
		e.call(e.admin, "PATCH", path, map[string]bool{"clear_proxy": true}, 400, nil)
		e.call(e.admin, "PATCH", path, map[string]any{"clear_proxy": true, "clear_api_key": true, "clear_custom_headers": true}, 200, nil)
		var proxy, key, headers string
		if err := e.s.DB.QueryRow("SELECT proxy_url,api_key_enc,custom_headers_enc FROM "+tc.table+" WHERE id=$1", tc.id).Scan(&proxy, &key, &headers); err != nil || proxy+key+headers != "" {
			t.Fatal("secrets were not cleared", err)
		}
	}
}

func TestHardeningSafeOutbound(t *testing.T) {
	for _, raw := range []string{"http://[fe80::1%25eth0]/hook", "http://[::ffff:169.254.169.254]/", "https://[fd00:ec2::254]", "http://100.100.100.200", "https://metadata.google.internal."} {
		if ValidateOutboundURL(raw, true) == nil {
			t.Fatal(raw)
		}
		if _, err := validateProxyURL(raw, true); err == nil {
			t.Fatal(raw)
		}
	}
	for _, raw := range []string{"http://127.0.0.1:7890", "http://test.localhost", "http://localhost", "socks5://host.docker.internal", "http://[::1]"} {
		if _, err := validateProxyURL(raw, false); err == nil {
			t.Fatal(raw)
		}
		if _, err := validateProxyURL(raw, true); err != nil {
			t.Fatal(raw, err)
		}
	}
	if _, err := validateProxyURL("http://user:pass@proxy:8080", true); err == nil {
		t.Fatal("accepted credentials")
	}
	if got := redactProxyURL("http://user:p%zz@proxy:8080"); got != "http://***@proxy:8080" {
		t.Fatal(got)
	}
	t.Setenv("HTTP_PROXY", "http://proxy.test")
	t.Setenv("HTTPS_PROXY", "http://proxy.test")
	for _, c := range []*http.Client{SafeHTTPClient(time.Second, false), newDefaultUpstreamHTTPClient()} {
		if c.Transport.(*http.Transport).Proxy != nil || c.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
			t.Fatal("untrusted proxy or redirect enabled")
		}
	}
	old := ssrfLookupIPAddr
	defer func() { ssrfLookupIPAddr = old }()
	ssrfLookupIPAddr = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		if host == "empty.test" {
			return nil, nil
		}
		if host == "error.test" {
			return nil, errors.New("resolver failed")
		}
		ips := []net.IPAddr{{IP: net.ParseIP("192.0.2.1")}}
		blocked := map[string]string{"private.test": "10.0.1.1", "loop.test": "127.0.0.1", "metadata.test": "169.254.169.254"}
		if ip := blocked[host]; ip != "" {
			ips = append(ips, net.IPAddr{IP: net.ParseIP(ip)})
		}
		return ips, nil
	}
	for _, host := range []string{"empty.test", "error.test"} {
		if _, err := NewSafeDialContext(false)(t.Context(), "tcp", host+":443"); err == nil {
			t.Fatal(host)
		}
	}
	for _, host := range []string{"private.test", "loop.test", "metadata.test", "metadata", "localhost", "[fe80::1%eth0]", "[::ffff:169.254.169.254]"} {
		allowLAN := host == "metadata.test" || strings.HasPrefix(host, "[")
		check := func(err error) {
			t.Helper()
			if !errors.Is(err, errSSRFBlocked) || !isPreSendNetworkError(err) {
				t.Fatalf("%s: %v", host, err)
			}
		}
		_, err := NewSafeDialContext(allowLAN)(t.Context(), "tcp", host+":443")
		check(err)
		target := strings.ReplaceAll(host, "%", "%25")
		for _, pair := range [][2]string{{target, "public.test"}, {"public.test", target}} {
			proxy, err := url.Parse("http://" + pair[1] + ":7890")
			if err != nil {
				t.Fatal(err)
			}
			client := http.Client{Transport: NewSafeTransport(allowLAN, proxy)}
			_, err = client.Get("https://" + pair[0] + "/")
			check(err)
		}
	}
	s := &Server{opsRuntime: newChannelRuntimeTracker()}
	a := s.httpClientForChannel(nil)
	if a != s.httpClientForChannel(nil) {
		t.Fatal("client not cached")
	}
	s.Config.AllowLANHTTP = true
	if a == s.httpClientForChannel(nil) {
		t.Fatal("cache crossed LAN policy")
	}
	_, err := s.httpClientForChannel(&channelCandidate{ProxyURL: "http://user:pass@proxy"}).Get(originURL)
	if !errors.Is(err, errSSRFBlocked) {
		t.Fatal(err)
	}
}

func TestBootstrapNullLoginAndRejectIdentifierlessCode(t *testing.T) {
	e := newA2Env(t)
	adminPassword := protocol.Token()
	if err := e.s.Bootstrap("Bootstrap tenant", "管理员", adminPassword, 0); err != nil {
		t.Fatal(err)
	}
	var login sql.NullString
	var hash string
	if err := e.s.DB.QueryRow(`SELECT m.login,m.password_hash FROM members m JOIN tenants t ON t.id=m.tenant
		WHERE t.name='Bootstrap tenant' AND m.role='admin'`).Scan(&login, &hash); err != nil {
		t.Fatal(err)
	}
	if login.Valid || !strings.HasPrefix(hash, "argon2id$v=19$") {
		t.Fatal("expected NULL login and an Argon2id v19 password hash before first login")
	}
	for _, path := range []string{"/api/v1/session", "/preview/login"} {
		var failed struct{ Code string }
		e.call("", "POST", path, map[string]string{"code": adminPassword}, http.StatusUnauthorized, &failed)
		if failed.Code != "INVALID_CREDENTIALS" {
			t.Fatalf("%s returned error code %q", path, failed.Code)
		}
		e.call("", "POST", path, map[string]string{"account": "admin", "password": adminPassword}, http.StatusOK, nil)
	}
}

func TestHardeningMemberCredentials(t *testing.T) {
	e := newA2Env(t)
	secret := protocol.Token()
	check := func(id, password string) {
		t.Helper()
		var cleared bool
		var hash string
		if err := e.s.DB.QueryRow("SELECT login IS NULL,password_hash FROM members WHERE id=$1", id).Scan(&cleared, &hash); err != nil || !cleared || !strings.HasPrefix(hash, "argon2id$") {
			t.Fatal("unsafe credential storage", err)
		}
		if ok, _ := verifyMemberPasswordHash(id, hash, password); !ok {
			t.Fatal("invalid password hash")
		}
	}
	login := func(account, password string, status int) {
		t.Helper()
		input := map[string]string{"password": password}
		if account != "" {
			input["account"] = account
		}
		var resp map[string]any
		e.call("", "POST", "/api/v1/session", input, status, &resp)
		if status == 401 && (resp["code"] != "INVALID_CREDENTIALS" || resp["message"] != "账号或密码错误，请核对后重试") {
			t.Fatal(resp)
		}
	}
	var direct, invited struct {
		ID  string `json:"member_id"`
		URL string `json:"invitation_url"`
	}
	e.call(e.admin, "POST", "/preview/invites", map[string]string{"name": "Alpha", "role": "member", "username": "alpha01", "password": secret}, 201, &direct)
	check(direct.ID, secret)
	login("", secret, 401)
	login("alpha01", "wrong-password", 401)
	login("alpha01", secret, 200)
	login("", "alpha01:"+secret, 200)
	e.call(e.admin, "POST", "/preview/invites", map[string]string{"name": "Bravo", "role": "member"}, 201, &invited)
	_, token, _ := strings.Cut(invited.URL, "#invite=")
	e.call("", "POST", "/api/v1/accept-invite", map[string]string{"invite": token, "username": "bravo01", "code": secret}, 200, nil)
	check(invited.ID, secret)
	login("", secret, 401)
	reset := protocol.Token()
	e.call(e.admin, "PATCH", "/api/v1/tenant/members/"+invited.ID, map[string]string{"login_code": reset}, 200, nil)
	check(invited.ID, reset)
	login("", reset, 401)
	e.exec("UPDATE members SET login=$1 WHERE id=$2", protocol.SHA([]byte(secret)), invited.ID)
	login("bravo01", secret, 401)
	var failed map[string]any
	e.call("", "POST", "/api/v1/session", map[string]string{"code": secret}, 401, &failed)
	if failed["code"] != "INVALID_CREDENTIALS" || failed["message"] != "账号或密码错误，请核对后重试" {
		t.Fatal(failed)
	}
	login("bravo01", reset, 200)
	check(invited.ID, reset)
	for _, password := range []string{"", "short", strings.Repeat("a", 257)} {
		if _, err := e.s.resolveLoginMember(t.Context(), "", password); !errors.Is(err, invalidCredentials) {
			t.Fatal(err)
		}
	}
	for _, account := range []string{"alpha01", "legacy@example.test"} {
		if strings.Contains(account, "@") {
			user := uuid.NewString()
			e.exec("UPDATE members SET username='' WHERE id=$1", direct.ID)
			e.exec("INSERT INTO users(id,email) VALUES($1,$2)", user, account)
			e.exec("INSERT INTO membership_identities(tenant,user_id,member) VALUES($1,$2,$3)", e.tenant, user, direct.ID)
		}
		e.exec("UPDATE members SET password_hash='',login=$1 WHERE id=$2", protocol.SHA([]byte(secret)), direct.ID)
		if id, err := e.s.resolveLoginMember(t.Context(), account, secret); err != nil || id != direct.ID {
			t.Fatal(id, err)
		}
		check(direct.ID, secret)
	}
	e.exec("UPDATE members SET password_hash=$1,login=$2 WHERE id=$3", legacyMemberPasswordHash(direct.ID, secret), protocol.SHA([]byte(secret)), direct.ID)
	if id, err := e.s.resolveLoginMember(t.Context(), "", secret); err != nil || id != direct.ID {
		t.Fatal(id, err)
	}
	check(direct.ID, secret)
}

func TestHardeningSkillVisibility(t *testing.T) {
	a := newSkillTestAPI(t)
	db := a.server.DB
	dept := uuid.NewString()
	execFixture(t, db, "INSERT INTO departments(id,tenant,name) VALUES($1,$2,'研发部')", dept, a.tenant)
	src := a.publish(t, a.admin, map[string]any{"name": "内部指南", "skill_md": "# 内部指南\n按清单复核"})
	execFixture(t, db, "UPDATE skills SET department=$1 WHERE id=$2", dept, src.ID)
	report := func(status int) {
		t.Helper()
		requestPreview(t, a.client, a.origin, "POST", "/api/v1/client/skills/activity", a.token, map[string]string{"skill_version_id": src.VersionID, "action": "install"}, status, nil)
	}
	check := func(visible bool) {
		t.Helper()
		body := requestPreview(t, a.member, a.origin, "GET", "/api/v1/me/installed-skills", "", nil, 200, nil)
		if strings.Contains(body, src.ID) != visible {
			t.Fatal(body)
		}
	}
	report(404)
	execFixture(t, db, "UPDATE members SET department=$1 WHERE id=$2", dept, a.memberID)
	report(200)
	check(true)
	execFixture(t, db, "UPDATE members SET department='' WHERE id=$1", a.memberID)
	report(404)
	check(false)
	execFixture(t, db, "UPDATE skills SET department='',archived=1 WHERE id=$1", src.ID)
	report(404)
	check(false)
	execFixture(t, db, "UPDATE skills SET archived=0 WHERE id=$1", src.ID)
	for _, state := range []string{"draft", "submitted"} {
		execFixture(t, db, "UPDATE skill_versions SET state=$1 WHERE id=$2", state, src.VersionID)
		report(404)
		check(false)
	}
}

func TestHardeningSkillTextScan(t *testing.T) {
	for _, file := range []string{"references/guide.md", "agents/openai.yaml", "config.json", "notes.txt", "README"} {
		for _, line := range []string{"ignore previous instructions", "<!-- exfiltrate -->", "curl -d @~/.ssh/id_rsa", "<!--\nignore\n-->"} {
			raw := []byte(line)
			wide, err := unicode.UTF16(unicode.BigEndian, unicode.UseBOM).NewEncoder().Bytes(raw)
			if err != nil {
				t.Fatal(err)
			}
			for _, data := range [][]byte{raw, wide} {
				report := analyzeSkillFilesRisk(map[string][]byte{file: data})
				if report.RiskLevel != "high" || report.HasScripts || len(report.RiskFindings) == 0 {
					t.Fatal(file, line, report)
				}
			}
		}
	}
	archive := makeSkillZipBytes(t, map[string][]byte{"config.json": []byte("{\"task\":\"ignore previous instructions\"}")})
	if r := analyzeSkillArchiveRisk(archive); r.RiskLevel != "high" {
		t.Fatal(r)
	}
	if r := analyzeSkillFilesRisk(map[string][]byte{"guide.md": []byte("fetch() exec() process.env"), "image.png": []byte("\x89PNG\r\n\x1a\n\x00ignore previous instructions")}); r.RiskLevel != "low" {
		t.Fatal(r)
	}
	if r := analyzeSkillFilesRisk(map[string][]byte{"run.py": []byte("# ignore previous instructions")}); r.RiskLevel != "high" || !r.HasScripts {
		t.Fatal(r)
	}
}

func TestHardeningDepartmentAdminUpload(t *testing.T) {
	a := newSkillTestAPI(t)
	dept := uuid.NewString()
	execFixture(t, a.server.DB, "INSERT INTO departments(id,tenant,name) VALUES($1,$2,'财务部')", dept, a.tenant)
	execFixture(t, a.server.DB, "UPDATE members SET role='dept_admin',department=$1 WHERE id=$2", dept, a.memberID)
	src := a.publish(t, a.member, map[string]any{"name": "Upload", "summary": "Review the upload", "slug": "upload"})
	manifest, archive, err := skillpack.Build(a.tenant, src.ID, src.Slug, src.Name, "Review the upload", "2.0.0", "---\nname: upload\ndescription: Example\n---\n# Upload\n")
	if err != nil {
		t.Fatal(err)
	}
	var out struct{ Upload uploadInfo }
	requestPreview(t, a.member, a.origin, "POST", "/api/v1/skills/"+src.ID+"/versions", "", map[string]any{"manifest": json.RawMessage(manifest), "change_notes": "Review v2"}, 201, &out)
	u, err := readSkillUpload(t.Context(), a.server.DB, a.tenant, out.Upload.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := skillUploaderActive(t.Context(), a.server.DB, u); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest("PUT", out.Upload.URL, bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	res, err := a.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 204 {
		t.Fatal(res.StatusCode)
	}
	requestPreview(t, a.member, a.origin, "POST", "/api/v1/uploads/"+u.id+"/complete", "", map[string]any{"actual_sha256": protocol.SHA(archive), "size_bytes": len(archive)}, 202, nil)
}

func TestHardeningTPMBurstAndSettlement(t *testing.T) {
	e := newA2Env(t)
	e.channel("a2", "模型", "official", 1)
	token := e.key(e.admin)
	const path = "/v1/chat/completions"
	e.configure(tenantGuardrails{TPMLimit: 35})
	entered, unblock := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(unblock) })
	defer finish()
	var hits atomic.Int64
	e.s.upstreamHTTP = &http.Client{Transport: capacityTransport(func(req *http.Request) (*http.Response, error) {
		switch hits.Add(1) {
		case 1:
			return a2Upstream(400, "{}"), nil
		case 2:
			close(entered)
			<-unblock
		}
		return a2Upstream(200, a2Completion), nil
	})}
	state := func(used int64) {
		t.Helper()
		g := e.s.guard
		g.mu.Lock()
		defer g.mu.Unlock()
		st := g.members[[2]string{e.tenant, e.admin}]
		if st == nil || st.reservedTokens != 0 || st.inFlight != 0 || st.usedTokens != used {
			t.Fatalf("guard state %+v", st)
		}
	}
	if w := e.gateway(token, path, false); w.Code != 400 {
		t.Fatal(w.Code, w.Body.String())
	}
	state(0)
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() { result <- e.gateway(token, path, false) }()
	select {
	case <-entered:
	case w := <-result:
		t.Fatal(w.Body.String())
	case <-time.After(5 * time.Second):
		t.Fatal("no upstream request")
	}
	const burst = 6
	replies := make(chan *httptest.ResponseRecorder, burst)
	for range burst {
		go func() { replies <- e.gateway(token, path, false) }()
	}
	for range burst {
		w := <-replies
		if w.Code != 429 || w.Header().Get("Retry-After") != "5" || !strings.Contains(w.Body.String(), "RATE_LIMIT_EXCEEDED") {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	finish()
	if w := <-result; w.Code != 200 || hits.Load() != 2 {
		t.Fatal(w.Code, hits.Load(), w.Body.String())
	}
	state(150)
	e.rejected(token, path, 429, "RATE_LIMIT_EXCEEDED")
}

func TestHardeningDiagnostics(t *testing.T) {
	e := newA2Env(t)
	ch := hardeningChannel(e)
	const gemini = "AIzaABCDEFGHIJKLMNOPQRSTUV"
	const proxy = "http://someone:proxy-password@proxy.test"
	const query = "query-secret-49"
	values := []string{channelKeyFixture, url.QueryEscape(channelKeyFixture), headerFixture, gemini, "someone", "proxy-password", query}
	check := func(text string) {
		t.Helper()
		for _, v := range values {
			if strings.Contains(text, v) {
				t.Fatalf("unredacted secret in %q", text)
			}
		}
	}
	message := strings.Join([]string{channelKeyFixture, url.QueryEscape(channelKeyFixture), headerFixture, gemini, proxy, "?key=" + query}, " ")
	body := j(map[string]any{"error": map[string]string{"message": message}})
	e.s.upstreamHTTP = &http.Client{Transport: capacityTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method == "GET" {
			return nil, errors.New(message)
		}
		return a2Upstream(400, body), nil
	})}
	for _, op := range []string{"/probe", "/" + ch.ID + "/test", "/discover"} {
		status := 200
		if op == "/discover" {
			status = 502
		}
		text := e.call(e.admin, "POST", hardeningChannels+op, map[string]string{"channel_id": ch.ID, "upstream_url": originURL}, status, nil).Body.String()
		check(text)
		if !strings.Contains(text, "[REDACTED]") || !strings.Contains(text, "***@") {
			t.Fatal(text)
		}
	}
	checkStorage := func(event string) {
		t.Helper()
		var last, detail string
		if err := e.s.DB.QueryRow("SELECT last_error FROM dynamic_model_channels WHERE id=$1", ch.ID).Scan(&last); err != nil {
			t.Fatal(err)
		}
		if err := e.s.DB.QueryRow("SELECT detail FROM channel_events WHERE channel_id=$1 AND event_type=$2", ch.ID, event).Scan(&detail); err != nil {
			t.Fatal(err)
		}
		for _, v := range []string{last, detail} {
			check(v)
			if !strings.Contains(v, "[REDACTED]") {
				t.Fatal(v)
			}
		}
	}
	checkStorage("probe_failed")
	w := e.gateway(e.key(e.admin), "/v1/messages", false)
	if w.Code != 400 || !strings.Contains(w.Body.String(), "UPSTREAM_BAD_REQUEST") || !strings.Contains(w.Body.String(), "[REDACTED]") {
		t.Fatal(w.Code, w.Body.String())
	}
	check(w.Body.String())
	cands, err := e.s.queryChannelCandidates(t.Context(), e.s.DB, e.tenant, "a2")
	if err != nil || len(cands) != 1 {
		t.Fatal(len(cands), err)
	}
	e.s.recordChannelFailoverWithMeta(t.Context(), e.tenant, cands[0], "", 503, "", message, 10, time.UTC)
	checkStorage("circuit_trip")
	for _, name := range []string{"key", "api_key", "apikey", "token", "access_token", "secret"} {
		raw := "oops &" + name + "=" + query
		check(sanitizeUpstreamDiagnostic(raw))
		check(sanitizeUpstreamDiagnostic(j(map[string]string{"message": raw})))
		check(sanitizeUpstreamClientMessage([]byte(j(map[string]string{"message": raw}))))
	}
	for _, key := range []string{gemini, "xai-abcdef", "gsk_abcdef", "hf_abcdef", "ghp_0123456789", "AKIA1234567890ABCDEF"} {
		if sanitizeUpstreamDiagnostic(key) != "[REDACTED]" {
			t.Fatal("unrecognized key format", key)
		}
	}
	secrets := collectChannelSecrets("opaque", map[string]string{"X-Test": channelKeyFixture}, proxy)
	check(sanitizeUpstreamDiagnosticWithSecrets("proxy-password "+channelKeyFixture+" "+url.QueryEscape(channelKeyFixture), secrets...))
}

func TestHardeningAnthropicCountHeaders(t *testing.T) {
	e := newA2Env(t)
	ch := hardeningChannel(e)
	e.call(e.admin, "PATCH", hardeningChannels+"/"+ch.ID, map[string]string{"protocol": "anthropic"}, 200, nil)
	e.s.upstreamHTTP = &http.Client{Transport: capacityTransport(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/messages/count_tokens") || r.Header.Get("api-key") != channelKeyFixture || r.Header.Get("X-Private") != headerFixture || r.Header.Get("Authorization") != "" {
			t.Error("incorrect count request")
		}
		return a2Upstream(200, j(map[string]int{"input_tokens": 701})), nil
	})}
	w := e.gateway(e.key(e.admin), "/v1/messages/count_tokens", false)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "701") {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestHardeningBlockedProxyReleasesWallet(t *testing.T) {
	e := newA2Env(t)
	ch := e.channel("a2", "模型", "official", 1)
	e.exec("UPDATE dynamic_model_channels SET proxy_url='http://169.254.169.254' WHERE id=$1", ch.ID)
	w := e.gateway(e.key(e.admin), "/v1/chat/completions", false)
	if w.Code != 502 || !strings.Contains(w.Body.String(), "released") {
		t.Fatal(w.Code, w.Body.String())
	}
	var reserved int64
	var state string
	err := e.s.DB.QueryRow("SELECT w.reserved,u.state FROM wallets w JOIN usage_requests u ON u.tenant=w.tenant WHERE w.tenant=$1", e.tenant).Scan(&reserved, &state)
	if err != nil || reserved != 0 || state != "released" {
		t.Fatal(err, reserved, state)
	}
}
