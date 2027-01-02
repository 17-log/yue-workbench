package management

import (
	"archive/zip"
	"bytes"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

const clientBase = "/api/v1/client/"
const memberScopesJSON = `["budget:read","connectors:read","gateway:invoke","profile:read","skills:read","skills:write","usage:read"]`

func requireV104Keys(t *testing.T, got map[string]any, names string) {
	t.Helper()
	want := strings.Fields(names)
	slices.Sort(want)
	if keys := slices.Sorted(maps.Keys(got)); !slices.Equal(keys, want) {
		t.Fatalf("keys %v, want %v", keys, want)
	}
}

func v104JSON(e *a2Env, user, method, path, token string, input any, status int, code string, headers ...string) map[string]any {
	e.t.Helper()
	if token != "" {
		headers = append(headers, "Authorization", "Bearer "+token)
	}
	if user != "" && method != "GET" {
		headers = append(headers, "X-CSRF-Token", sessionCSRF(e.cookies[user].Value))
	}
	var out map[string]any
	w := e.call(user, method, path, input, status, &out, headers...)
	if code != "" && out["code"] != code {
		e.t.Fatalf("%s error %v; want %s", path, out, code)
	}
	if code == "SLOW_DOWN" && w.Header().Get("Retry-After") != "5" {
		e.t.Fatal(w.Header())
	}
	return out
}

func v104Key(e *a2Env, user string, scopes ...string) memberAPIKeyView {
	e.t.Helper()
	var key memberAPIKeyView
	e.call(user, "POST", "/api/v1/me/api-keys", map[string]any{"name": "test client", "scopes": scopes}, 201, &key)
	return key
}

func v104Get(e *a2Env, token, path string) map[string]any {
	e.t.Helper()
	return v104JSON(e, "", "GET", clientBase+path, token, nil, 200, "")
}

// Reverse just the last migration on a disposable SQLite database so the
// fixture uses the real preceding schema without copying its upgrade list.
func upgradedClientDB(t *testing.T) (*a2Env, string) {
	t.Helper()
	e := newA2Env(t)
	cfg := e.s.Config
	e.exec("ALTER TABLE member_api_keys DROP COLUMN scopes_json")
	e.exec("ALTER TABLE authorizations DROP COLUMN scopes_json")
	e.exec("ALTER TABLE authorizations DROP COLUMN kind")
	e.exec("DELETE FROM yue_schema_migrations WHERE version=(SELECT MAX(version) FROM yue_schema_migrations)")
	token := personalKeyPrefix + protocol.Token()[:36]
	e.exec(`INSERT INTO member_api_keys(id,tenant,member,name,token_hash,token_hint,created_at)
 VALUES($1,$2,$3,'legacy',$4,'legacy',1)`, uuid.NewString(), e.tenant, e.admin, protocol.SHA([]byte(token)))
	e.exec(`INSERT INTO authorizations(id,device_code,user_code,challenge,alias,os,build,arch,version,expires)
 VALUES($1,$2,$3,$4,'legacy','linux','','x64','1.0.0',$5)`, uuid.NewString(), protocol.SHA([]byte(protocol.Token())), protocol.SHA([]byte("12345678")), protocol.Token(), time.Now().Unix()+600)
	if err := e.s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	e.s, e.h = s, s.Handler()
	return e, token
}

func TestV104A1FreshAndUpgradedScopeDefaults(t *testing.T) {
	for _, upgrade := range []bool{false, true} {
		var e *a2Env
		if upgrade {
			e, _ = upgradedClientDB(t)
		} else {
			e = newA2Env(t)
			e.key(e.admin)
			e.call("", "POST", "/api/v1/device-authorizations", map[string]string{"device_alias": "legacy", "os": "linux", "arch": "arm64", "code_challenge": protocol.Token(), "code_challenge_method": "S256"}, 201, nil)
		}
		var key, kind, scopes string
		if err := e.s.DB.QueryRow("SELECT k.scopes_json,a.kind,a.scopes_json FROM member_api_keys k CROSS JOIN authorizations a").Scan(&key, &kind, &scopes); err != nil || key != "" || kind != "device" || scopes != "" {
			t.Fatalf("upgrade=%t defaults %q %q %q: %v", upgrade, key, kind, scopes, err)
		}
	}
}

func TestV104A2MigratedPATAllLegacyClientEndpoints(t *testing.T) {
	e, token := upgradedClientDB(t)
	e.call(e.admin, "POST", "/api/v1/tenant/connectors", connectorInput{Preset: "dingtalk_cli"}, 201, nil)
	push := v104JSON(e, "", "POST", clientBase+"skills/push", token, map[string]string{"slug": "sales-report", "display_name": "销售周报", "summary": "汇总本周销售情况", "skill_md": "# 销售周报\n\n1. 汇总每周销售额\n2. 对比上周数据\n"}, 200, "")
	requireV104Keys(t, push, "has_scripts risk_level risk_findings review_reason skill_id version_id skill_version_id slug name display_name summary scenario steps_preview required_connectors target_clients has_openai_yaml files version state is_default ed25519_sig")
	if push["state"] != "published" {
		t.Fatal(push)
	}
	version := push["version_id"].(string)
	for path, keys := range map[string]string{
		"bootstrap":                "server_version deployment_protocol_version tenant user key portal_url gateway_url quota default_model models mcp_connectors cli_tools skills_count signing_public_key_b64 signing_key_id signing_public_keys_b64",
		"skills":                   "skills complete signing_public_key_b64 signing_key_id signing_public_keys_b64",
		"skills/search":            "ok query match total items",
		"skills/sales-report/show": "ok skill_id version_id slug display_name summary scenario version category tags is_default installed_by_me has_scripts risk_level required_connectors author_name risk_findings files steps_preview skill_md skill_md_clean install_command",
		"budget":                   "ok month currency fx_cny_per_usd billing_mode member_id member_name department_name limit_micro spent_micro reserved_micro remaining_micro usage_pct unlimited guardrails can_request_budget portal_budget_url",
		"usage":                    "ok days currency fx_cny_per_usd totals by_model by_skill recent",
		"connectors":               "ok cli_tools mcp_connectors",
		"connector-status":         "items",
	} {
		got := v104Get(e, token, path)
		t.Run(path, func(t *testing.T) { requireV104Keys(t, got, keys) })
	}
	download := e.call("", "GET", clientBase+"skills/"+version+"/bundle.zip", nil, 200, nil, "Authorization", "Bearer "+token)
	if _, err := zip.NewReader(bytes.NewReader(download.Body.Bytes()), int64(download.Body.Len())); err != nil || download.Header().Get("Content-Type") != "application/zip" {
		t.Fatal("invalid skill bundle", err)
	}
	activity := v104JSON(e, "", "POST", clientBase+"skills/activity", token, map[string]string{"skill_version_id": version, "action": "install", "target": "codex"}, 200, "")
	requireV104Keys(t, activity, "accepted skill_id skill_version_id slug action installed")
	item := v104Get(e, token, "connector-status")["items"].([]any)[0].(map[string]any)
	result := v104JSON(e, "", "PUT", clientBase+"connector-status", token, map[string]any{"connector_id": item["connector_id"], "status": "ready"}, 200, "")
	requireV104Keys(t, result, "items")
}

func TestV105BootstrapScopeFieldMatrix(t *testing.T) {
	e := newA2Env(t)
	for _, tc := range []struct {
		scopes []string
		want   string
	}{
		{[]string{"profile:read"}, ""},
		{[]string{"profile:read", "budget:read"}, "quota"},
		{[]string{"profile:read", "connectors:read"}, "mcp_connectors cli_tools"},
		{[]string{"profile:read", "skills:read"}, "skills_count"},
		{nil, "quota mcp_connectors cli_tools skills_count"},
	} {
		key := v104Key(e, e.admin, tc.scopes...)
		got := v104Get(e, key.Token, "bootstrap")
		for _, field := range []string{"quota", "quota_error", "mcp_connectors", "cli_tools", "skills_count"} {
			if _, ok := got[field]; ok != slices.Contains(strings.Fields(tc.want), field) {
				t.Errorf("scopes=%v: %s present=%t", tc.scopes, field, ok)
			}
		}
	}
}

func TestV104A3ScopedPATDenialAndHints(t *testing.T) {
	e := newCLIEnv(t)
	k := v104Key(e.a2Env, e.user, "skills:read", "skills:read")
	if k.ScopeMode != "scoped" || j(k.Scopes) != `["profile:read","skills:read"]` {
		t.Fatal(k.Scopes)
	}
	out := v104JSON(e.a2Env, "", "GET", clientBase+"budget", k.Token, nil, 403, "INSUFFICIENT_SCOPE")
	if out["message"] != "当前令牌缺少权限 budget:read" || out["retryable"] != false || out["trace_id"] == "" || j(out["details"]) != `{"granted_scopes":["profile:read","skills:read"],"hint":"yue auth login --scopes budget:read,profile:read,skills:read","required_scope":"budget:read","role_allows":true}` {
		t.Fatal(out)
	}
	for _, path := range []string{"skills/search", "bootstrap", "capabilities"} {
		out := v104Get(e.a2Env, k.Token, path)
		if _, ok := out["connectors"]; ok {
			t.Fatal(path, "leaked connectors")
		}
	}
	e.exec("UPDATE members SET role='finance' WHERE id=$1", e.user)
	out = v104JSON(e.a2Env, "", "GET", clientBase+"budget", k.Token, nil, 403, "INSUFFICIENT_SCOPE")
	if j(out["details"]) != `{"granted_scopes":[],"hint":"该权限超出当前角色，请联系企业管理员","required_scope":"budget:read","role_allows":false}` {
		t.Fatal(out)
	}
	e.exec("UPDATE members SET role='member' WHERE id=$1", e.user)
	e.exec("UPDATE member_api_keys SET scopes_json='broken' WHERE id=$1", k.ID)
	out = v104JSON(e.a2Env, "", "GET", clientBase+"bootstrap", k.Token, nil, 403, "INSUFFICIENT_SCOPE")
	if j(out["details"].(map[string]any)["granted_scopes"]) != "[]" {
		t.Fatal(out)
	}
}

func TestV104A4CeilingsUnknownScopesAndDemotion(t *testing.T) {
	for _, role := range []string{"member", "reviewer", "dept_admin", "admin", "ops", "finance", "system", "other"} {
		want := memberScopesJSON
		switch role {
		case "admin", "ops":
			want = strings.Replace(want, `"profile`, `"ops:read","profile`, 1)
		case "finance", "system", "other":
			want = "[]"
		}
		if got := j(effectiveScopes(role, "")); got != want {
			t.Fatalf("%s %s", role, got)
		}
	}
	e := newCLIEnv(t)
	create := func(scopes []string, status int, code string) map[string]any {
		return v104JSON(e.a2Env, e.user, "POST", "/api/v1/me/api-keys", "", map[string]any{"scopes": scopes}, status, code)
	}
	denied := create([]string{"ops:read"}, 403, "SCOPE_EXCEEDS_ROLE")
	if j(denied["details"]) != `{"allowed":`+memberScopesJSON+`,"not_allowed":["ops:read"]}` {
		t.Fatal(denied)
	}
	unknown := create([]string{"admin:write", "", "skills:read", "admin:*", "admin:write"}, 400, "INVALID_SCOPE")
	if j(unknown["details"]) != `{"unknown":["","admin:*","admin:write"]}` {
		t.Fatal(unknown)
	}
	e.exec("UPDATE members SET role='ops' WHERE id=$1", e.user)
	k := create([]string{"ops:read"}, 201, "")
	if j(k["scopes"]) != `["ops:read","profile:read"]` {
		t.Fatal(k["scopes"])
	}
	token := k["token"].(string)
	e.exec("UPDATE members SET role='member' WHERE id=$1", e.user)
	caps := v104Get(e.a2Env, token, "capabilities")["scopes"].(map[string]any)
	view := v104Get(e.a2Env, token, "bootstrap")["key"].(map[string]any)
	if j(caps["effective"]) != `["profile:read"]` || j(view["scopes"]) != `["profile:read"]` {
		t.Fatal(caps, view)
	}
	var list struct{ Items []memberAPIKeyView }
	e.call(e.user, "GET", "/api/v1/me/api-keys", nil, 200, &list)
	if !slices.ContainsFunc(list.Items, func(v memberAPIKeyView) bool {
		return v.ID == k["id"] && v.ScopeMode == "scoped" && j(v.Scopes) == `["profile:read"]` && v.Token == ""
	}) {
		t.Fatal("missing effective list entry")
	}
}

func TestV104A5GatewayAndConnectorStatusScope(t *testing.T) {
	e := newCLIEnv(t)
	blocked := v104Key(e.a2Env, e.user, "skills:read")
	allowed := v104Key(e.a2Env, e.user, "gateway:invoke")
	e.call(e.admin, "POST", "/api/v1/tenant/connectors", connectorInput{Preset: "dingtalk_cli"}, 201, nil)
	item := v104Get(e.a2Env, e.token, "connector-status")["items"].([]any)[0].(map[string]any)
	for token, status := range map[string]int{blocked.Token: 401, allowed.Token: 200, e.token: 200} {
		for _, path := range []string{"/gateway/v1/models", clientBase + "connector-status"} {
			e.call("", "GET", path, nil, status, nil, "Authorization", "Bearer "+token)
		}
		e.call("", "PUT", clientBase+"connector-status", map[string]any{"connector_id": item["connector_id"], "status": "ready"}, status, nil, "Authorization", "Bearer "+token)
	}
	e.call("", "GET", "/gateway/mcp/remote", nil, 401, nil, "Authorization", "Bearer "+blocked.Token)
	var last int64
	if err := e.s.DB.QueryRow("SELECT last_used_at FROM member_api_keys WHERE id=$1", blocked.ID).Scan(&last); err != nil || last != 0 {
		t.Fatal(last, err)
	}
}

func TestV104A5MCPProxyScope(t *testing.T) {
	e := newCLIEnv(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer shared" {
			t.Error("shared credential missing")
		}
		respond(w, 200, map[string]bool{"ok": true})
	}))
	defer upstream.Close()
	e.call(e.admin, "POST", "/api/v1/tenant/connectors", connectorInput{Slug: "remote", Name: "Remote", EndpointURL: upstream.URL, Headers: map[string]string{"Authorization": "Bearer shared"}}, 201, nil)
	for token, status := range map[string]int{v104Key(e.a2Env, e.user, "skills:read").Token: 401, v104Key(e.a2Env, e.user, "gateway:invoke").Token: 200, e.token: 200} {
		e.call("", "GET", "/gateway/mcp/remote", nil, status, nil, "Authorization", "Bearer "+token)
	}
}

func TestV104A10BootstrapKeyTimesAndScopes(t *testing.T) {
	e := newCLIEnv(t)
	for _, days := range []int{0, 90} {
		var key memberAPIKeyView
		e.call(e.user, "POST", "/api/v1/me/api-keys", map[string]any{"expires_in_days": days, "name": "test", "allowed_models": []string{"demo"}, "scopes": []string{}}, 201, &key)
		v := v104Get(e.a2Env, key.Token, "bootstrap")["key"].(map[string]any)
		requireV104Keys(t, v, "id name prefix allowed_models scope_mode scopes created_at expires_at")
		if v["id"] != key.ID || v["name"] != "test" || v["prefix"] != key.TokenHint || j(v["allowed_models"]) != `["demo"]` || v["scope_mode"] != "full" || j(v["scopes"]) != memberScopesJSON || v["created_at"] != key.CreatedAt || v["expires_at"] != key.ExpiresAt {
			t.Fatal(v)
		}
		created, err := time.Parse(time.RFC3339, key.CreatedAt)
		if err != nil {
			t.Fatal(err)
		}
		if days == 0 && key.ExpiresAt != "" || days > 0 && key.ExpiresAt != at(created.Unix()+int64(days)*86400) {
			t.Fatal(v)
		}
	}
}
