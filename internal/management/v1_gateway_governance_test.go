package management

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"

	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/17-log/yue-workbench/internal/edition"
	"github.com/17-log/yue-workbench/protocol"
)

// Exercise the actual mux, session checks, migrations, and ledger without
// requiring a network listener or an external model provider.
type a2Env struct {
	t             *testing.T
	s             *Server
	h             http.Handler
	tenant, admin string
	cookies       map[string]*http.Cookie
}

func newA2Env(t *testing.T) *a2Env {
	t.Helper()
	s, err := Open(Config{DataDir: t.TempDir(), Mode: "all", PublicURL: "http://127.0.0.1:8080", GatewayURL: "http://127.0.0.1:8080", SelfHosted: true, BillingMode: "prepaid_ledger", Currency: "CNY"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Bootstrap("测试企业", "admin", protocol.Token(), 500_000_000); err != nil {
		t.Fatal(err)
	}
	e := &a2Env{t: t, s: s, h: s.Handler(), cookies: map[string]*http.Cookie{}}
	if err := s.DB.QueryRow("SELECT tenant,id FROM members WHERE role='admin'").Scan(&e.tenant, &e.admin); err != nil {
		t.Fatal(err)
	}
	e.session(e.admin)
	return e
}

func (e *a2Env) exec(query string, args ...any) {
	e.t.Helper()
	if _, err := e.s.DB.Exec(query, args...); err != nil {
		e.t.Fatal(err)
	}
}

func (e *a2Env) session(id string) {
	e.t.Helper()
	w := httptest.NewRecorder()
	if err := e.s.setPortalSession(w, e.t.Context(), id, "preview"); err != nil {
		e.t.Fatal(err)
	}
	e.cookies[id] = w.Result().Cookies()[0]
}

func (e *a2Env) call(user, method, path string, input any, status int, out any, headers ...string) *httptest.ResponseRecorder {
	e.t.Helper()
	var body io.Reader
	if input != nil {
		body = strings.NewReader(j(input))
	}
	r := httptest.NewRequest(method, path, body)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Origin", e.s.Config.PublicURL)
	if method != "GET" {
		r.Header.Set("Idempotency-Key", uuid.NewString())
	}
	if user != "" {
		r.AddCookie(e.cookies[user])
	}
	for k := 0; k < len(headers); k += 2 {
		r.Header.Set(headers[k], headers[k+1])
	}
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	if w.Code != status {
		e.t.Fatalf("%s %s got %d, want %d: %s", method, path, w.Code, status, w.Body.String())
	}
	if out != nil {
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			e.t.Fatalf("%s: %v", path, err)
		}
	}
	return w
}

func (e *a2Env) member(name, role, dept string) string {
	e.t.Helper()
	var out struct {
		ID string `json:"member_id"`
	}
	e.call(e.admin, "POST", "/preview/invites", map[string]any{"name": name, "role": role, "department_id": dept, "password": protocol.Token()}, 201, &out)
	e.session(out.ID)
	return out.ID
}

func (e *a2Env) dept(name string, limit int64) string {
	e.t.Helper()
	var out struct{ ID string }
	e.call(e.admin, "POST", "/api/v1/tenant/departments", map[string]any{"name": name, "default_limit_micro": limit}, 201, &out)
	return out.ID
}

func (e *a2Env) key(member string) string {
	e.t.Helper()
	var out memberAPIKeyView
	e.call(member, "POST", "/api/v1/me/api-keys", map[string]string{"name": "测试"}, 201, &out)
	return out.Token
}

func (e *a2Env) channel(model, name, kind string, priority int) modelChannelView {
	e.t.Helper()
	var ch modelChannelView
	e.call(e.admin, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name": model, "display_name": name, "provider_type": "openai", "source_kind": kind,
		"upstream_base_url": fmt.Sprintf("http://127.0.0.1:%d/v1", 18000+priority), "priority": priority,
		"protocol": "chat_completions", "api_key": "test-upstream", "channel_group": "模型组",
		"input_price_cny_per_1m": "10", "cached_price_cny_per_1m": "2", "output_price_cny_per_1m": "20",
	}, 201, &ch)
	return ch
}

func (e *a2Env) configure(cfg tenantGuardrails) {
	e.t.Helper()
	var saved tenantGuardrails
	e.call(e.admin, "PUT", "/api/v1/tenant/guardrails", cfg, 200, &saved)
	if saved.UpdatedAt == "" {
		e.t.Fatal("guardrails missing timestamp")
	}
	cfg.UpdatedAt = saved.UpdatedAt
	if saved != cfg {
		e.t.Fatalf("guardrails %+v, want %+v", saved, cfg)
	}
}

func a2Upstream(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": {"application/json"}}}
}

const a2Completion = `{"id":"chat-test","model":"a2","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":50,"total_tokens":150}}`

func (e *a2Env) gateway(token, path string, stream bool) *httptest.ResponseRecorder {
	input := map[string]any{"model": "a2", "stream": stream, "messages": []map[string]string{{"role": "user", "content": "hello"}}, "max_tokens": 100}
	if path == "/v1/responses" {
		input = map[string]any{"model": "a2", "input": "hello", "stream": stream, "max_output_tokens": 100}
	}
	req := httptest.NewRequest("POST", path, strings.NewReader(j(input)))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, req)
	return w
}

func (e *a2Env) rejected(token, path string, status int, code string) {
	e.t.Helper()
	w := e.gateway(token, path, false)
	var resp map[string]any
	if w.Code != status || json.Unmarshal(w.Body.Bytes(), &resp) != nil {
		e.t.Fatalf("%s got %d: %s", path, w.Code, w.Body.String())
	}
	inner, _ := resp["error"].(map[string]any)
	for _, m := range []map[string]any{resp, inner} {
		if m["code"] != code || m["portal_url"] != "/#keys" || m["can_request_budget"] != true || m["message"] == "" || m["message"] == nil {
			e.t.Fatalf("incomplete quota error: %+v", resp)
		}
	}
	if inner["request_id"] == nil || inner["billing_state"] == nil {
		e.t.Fatalf("lost protocol fields: %+v", inner)
	}
	typ := code
	if path == "/v1/messages" {
		if resp["type"] != "error" {
			e.t.Fatal(resp)
		}
		typ = "rate_limit_error"
		if status == 402 {
			typ = "permission_error"
		}
	}
	if inner["type"] != typ {
		e.t.Fatalf("error type %v, want %q", inner, typ)
	}
	if status == 402 {
		_, next := billingPeriod(time.Now(), Identity{}.billingLocation())
		if resp["reset_at"] != next.UTC().Format(time.RFC3339) || inner["reset_at"] != resp["reset_at"] {
			e.t.Fatal(resp)
		}
	} else {
		sec, ok := resp["retry_after_sec"].(float64)
		if !ok || inner["retry_after_sec"] != sec || (code != "SINGLE_REQUEST_CAP_EXCEEDED" && (sec < 1 || strconv.Itoa(int(sec)) != w.Header().Get("Retry-After"))) {
			e.t.Fatal(resp, w.Header())
		}
	}
}

func TestA2GuardrailsAndQuotaEnvelopes(t *testing.T) {
	e := newA2Env(t)
	const path = "/api/v1/tenant/guardrails"
	var defaults tenantGuardrails
	e.call(e.admin, "GET", path, nil, 200, &defaults)
	if defaults != (tenantGuardrails{}) {
		t.Fatal(defaults)
	}
	member := e.member("同事", "member", "")
	for _, id := range []string{member, e.member("经理", "dept_admin", e.dept("研发部", 10000000))} {
		e.call(id, "GET", path, nil, 403, nil)
		e.call(id, "PUT", path, tenantGuardrails{}, 403, nil)
	}
	for field, value := range map[string]int{"rpm_limit": 100001, "tpm_limit": 1000000001, "max_concurrency": 10001, "daily_spend_micro": -1, "max_single_request_micro": -1} {
		e.call(e.admin, "PUT", path, map[string]int{field: value}, 400, nil)
	}
	ops := e.member("运维", "ops", "")
	caps := []string{"daily_spend_micro", "max_single_request_micro"}
	for _, field := range caps {
		e.call(ops, "PUT", path, map[string]int{field: 1}, 403, nil)
	}
	e.configure(tenantGuardrails{DailySpendMicro: 10000000, MaxSingleRequestMicro: 1000000})
	for _, field := range caps {
		for _, v := range []int{0, 1} {
			e.call(ops, "PUT", path, map[string]int{field: v}, 403, nil)
		}
	}
	e.call(ops, "PUT", path, map[string]bool{"allow_proxy_failover": true}, 403, nil)
	e.call(ops, "PUT", path, map[string]any{"rpm_limit": 1, "tpm_limit": 150, "max_concurrency": 2, "allow_proxy_failover": false}, 200, nil, "Idempotency-Key", "")
	var cfg tenantGuardrails
	e.call(ops, "GET", path, nil, 200, &cfg)
	var count int
	if err := e.s.DB.QueryRow("SELECT COUNT(*) FROM audit WHERE action='guardrails.update' AND actor=$1", ops).Scan(&count); err != nil || count != 1 || cfg.RPMLimit != 1 || cfg.TPMLimit != 150 || cfg.MaxConcurrency != 2 || cfg.AllowProxyFailover || cfg.DailySpendMicro != 10000000 || cfg.MaxSingleRequestMicro != 1000000 {
		t.Fatal(err, count, cfg)
	}
	e.call(ops, "PUT", path, cfg, 200, nil)
	e.channel("a2", "主渠道", "official", 1)
	e.s.upstreamHTTP = &http.Client{Transport: capacityTransport(func(r *http.Request) (*http.Response, error) { return a2Upstream(200, a2Completion), nil })}
	token := e.key(e.admin)
	const chat = "/v1/chat/completions"
	if w := e.gateway(token, chat, false); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	for _, path := range []string{chat, "/v1/responses", "/v1/messages"} {
		e.rejected(token, path, 429, "RATE_LIMIT_EXCEEDED")
	}
	if w := e.gateway(e.key(member), chat, false); w.Code != 200 {
		t.Fatal("another member was rate limited", w.Body.String())
	}
	e.configure(tenantGuardrails{TPMLimit: 150})
	e.rejected(token, chat, 429, "RATE_LIMIT_EXCEEDED")
	e.configure(tenantGuardrails{TPMLimit: 1})
	e.rejected(token, chat, 429, "RATE_LIMIT_EXCEEDED")
	// Settled spend is 2,000. A 3,000 cap allows today's spend but not the new reservation.
	for _, cap := range []int64{2000, 3000} {
		e.configure(tenantGuardrails{DailySpendMicro: cap})
		e.rejected(token, chat, 429, "DAILY_CAP_EXCEEDED")
	}
	e.configure(tenantGuardrails{MaxSingleRequestMicro: 1})
	for _, path := range []string{chat, "/v1/responses", "/v1/messages"} {
		e.rejected(token, path, 429, "SINGLE_REQUEST_CAP_EXCEEDED")
	}
	e.configure(tenantGuardrails{})
	e.exec("UPDATE wallets SET cap=0 WHERE tenant=$1", e.tenant)
	for _, path := range []string{chat, "/v1/responses", "/v1/messages"} {
		e.rejected(token, path, 402, "TENANT_BUDGET_EXCEEDED")
	}
	e.exec("UPDATE wallets SET cap=NULL WHERE tenant=$1", e.tenant)
	e.call(e.admin, "PATCH", "/api/v1/tenant/members/"+e.admin+"/budget", map[string]int{"limit_micro": 0}, 200, nil)
	e.rejected(token, chat, 402, "MEMBER_BUDGET_EXCEEDED")
	e.exec("UPDATE wallets SET posted=0 WHERE tenant=$1", e.tenant)
	e.rejected(token, chat, 402, "WALLET_INSUFFICIENT")
}

func TestA2InFlightAdmissionAndExpiry(t *testing.T) {
	e := newA2Env(t)
	e.channel("a2", "主渠道", "official", 1)
	token := e.key(e.admin)
	entered, unblock := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(unblock) })
	defer finish()
	var hits atomic.Int64
	e.s.upstreamHTTP = &http.Client{Transport: capacityTransport(func(req *http.Request) (*http.Response, error) {
		if hits.Add(1) == 1 {
			close(entered)
			<-unblock
		}
		return a2Upstream(200, a2Completion), nil
	})}
	e.configure(tenantGuardrails{MaxConcurrency: 1})
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() { result <- e.gateway(token, "/v1/chat/completions", false) }()
	select {
	case <-entered:
	case resp := <-result:
		t.Fatal(resp.Body.String())
	case <-time.After(5 * time.Second):
		t.Fatal("upstream was not reached")
	}
	e.rejected(token, "/v1/messages", 429, "CONCURRENCY_LIMIT_EXCEEDED")
	e.configure(tenantGuardrails{DailySpendMicro: 30000})
	e.rejected(token, "/v1/responses", 429, "DAILY_CAP_EXCEEDED")
	finish()
	if w := <-result; w.Code != 200 || hits.Load() != 1 {
		t.Fatal(w.Code, w.Body.String(), hits.Load())
	}
	g := e.s.guard
	g.mu.Lock()
	st := g.members[[2]string{e.tenant, e.admin}]
	if st.inFlight != 0 || st.usedTokens != 150 || len(st.reqTimes) != 2 {
		t.Errorf("unexpected tracker state %+v", st)
	}
	for k := range st.reqTimes {
		st.reqTimes[k] -= 61
	}
	st.tokenEvents[0].ts -= 61
	g.mu.Unlock()
	cfg := tenantGuardrails{MaxConcurrency: 1, RPMLimit: 1, TPMLimit: 150}
	e.configure(cfg)
	if w := e.gateway(token, "/v1/chat/completions", false); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	release, rej := e.s.acquireGatewayGuard(t.Context(), Identity{Tenant: e.tenant, Member: "different"}, cfg, 1)
	if rej != nil {
		t.Fatal(rej)
	}
	release()
	release()
	if g.members[[2]string{e.tenant, "different"}].inFlight != 0 {
		t.Fatal("duplicate release")
	}
}

func TestA2ClassifiedFailoverAndWinnerTiming(t *testing.T) {
	e := newA2Env(t)
	main := e.channel("a2", "官方渠道", "official", 1)
	backup := e.channel("a2", "代理渠道", "proxy", 2)
	token := e.key(e.admin)
	if !backup.AutoGrant {
		t.Fatal("single proxy channel lost default grant")
	}
	e.s.opsRuntime.SetStickyChannel("sticky", backup.ID, time.Now().Unix())
	for _, kind := range []string{"official", "local"} {
		e.exec("UPDATE dynamic_model_channels SET source_kind=$1,cooldown_until=$2 WHERE id=$3", kind, time.Now().Unix()+60, main.ID)
		list, known, err := e.s.resolveChannelCandidatesWithAffinity(t.Context(), e.s.DB, e.tenant, "a2", "sticky")
		if err != nil || !known || len(list) != 1 || list[0].ChannelID != main.ID {
			t.Fatalf("unsafe %s routing %+v %v", kind, list, err)
		}
	}
	var proxyHits atomic.Int64
	e.s.upstreamHTTP = &http.Client{Transport: capacityTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Port() == "18001" {
			time.Sleep(120 * time.Millisecond)
			return a2Upstream(503, `{"error":"unavailable"}`), nil
		}
		proxyHits.Add(1)
		var payload struct {
			Stream bool `json:"stream"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		if payload.Stream {
			resp := a2Upstream(200, "data: "+`{"id":"cmpl","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":50}}`+"\n\ndata: [DONE]\n\n")
			resp.Header.Set("Content-Type", "text/event-stream")
			return resp, nil
		}
		return a2Upstream(200, a2Completion), nil
	})}
	if w := e.gateway(token, "/v1/chat/completions", false); w.Code < 500 || proxyHits.Load() != 0 {
		t.Fatalf("blocked route reached proxy: %d %s", w.Code, w.Body.String())
	}
	e.configure(tenantGuardrails{AllowProxyFailover: true})
	for _, path := range []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"} {
		for _, stream := range []bool{true, false} {
			e.exec("UPDATE dynamic_model_channels SET cooldown_until=0,consecutive_failures=0 WHERE id=$1", main.ID)
			w := e.gateway(token, path, stream)
			var id, state string
			var latency, ttft, attempts int64
			err := e.s.DB.QueryRow("SELECT channel_id,state,latency_ms,ttft_ms,failover_attempts FROM usage_requests WHERE id=$1", w.Header().Get("X-YUE-Request-ID")).Scan(&id, &state, &latency, &ttft, &attempts)
			if err != nil || w.Code != 200 || id != backup.ID || state != "settled" || latency < 1 || latency >= 80 || ttft < 1 || ttft >= 80 || attempts != 1 {
				t.Fatalf("%s stream=%v status=%d id=%s state=%s latency=%d ttft=%d attempts=%d err=%v body=%s", path, stream, w.Code, id, state, latency, ttft, attempts, err, w.Body.String())
			}
		}
	}
	var events struct {
		Items []opsChannelEventView `json:"items"`
	}
	e.call(e.admin, "GET", "/api/v1/ops/events?event_type=failover&channel_id="+main.ID, nil, 200, &events)
	if len(events.Items) != 6 || events.Items[0].ChannelName != main.DisplayName || events.Items[0].FailoverToName != backup.DisplayName {
		t.Fatalf("events %+v", events)
	}
}

func TestA2ProxySyncAuthorization(t *testing.T) {
	e := newA2Env(t)
	member := e.member("测试成员", "member", "")
	token := e.key(member)
	e.s.upstreamHTTP = &http.Client{Transport: capacityTransport(func(r *http.Request) (*http.Response, error) {
		return a2Upstream(200, `{"object":"list","data":[{"id":"proxy-first"},{"id":"proxy-second"}]}`), nil
	})}
	var p modelProviderView
	e.call(e.admin, "POST", "/api/v1/tenant/model-providers", map[string]any{"name": "同步代理", "provider_type": "sub2api", "base_url": "http://127.0.0.1:18001/v1", "api_key": "test-secret"}, 201, &p)
	var out struct {
		Items []modelChannelView `json:"items"`
	}
	for idx, model := range []string{"proxy-first", "proxy-second"} {
		body := map[string]any{"models": []string{model}}
		if idx == 1 {
			body["auto_grant"] = true
		}
		e.call(e.admin, "POST", "/api/v1/tenant/model-providers/"+p.ID+"/sync-models", body, 200, &out)
		if len(out.Items) != 1 || out.Items[0].AutoGrant != (idx == 1) {
			t.Fatalf("sync %s %+v", model, out)
		}
	}
	e.call(e.admin, "POST", "/api/v1/tenant/model-channels/batch", map[string]any{"provider_type": "sub2api", "upstream_base_url": "http://127.0.0.1:18002/v1", "api_key": "test-key",
		"models": []map[string]string{{"public_name": "batch-proxy", "upstream_model": "batch-proxy", "protocol": "chat_completions"}}}, 200, &out)
	if len(out.Items) != 1 || out.Items[0].AutoGrant {
		t.Fatal(out)
	}
	grants, err := e.s.modelAccess(t.Context(), e.s.DB, e.tenant, member)
	if err != nil || !slices.Contains(grants.Platform.IDs, makeModelID("proxy-first")) || slices.Contains(grants.Tenant.IDs, makeModelID("proxy-first")) {
		t.Fatal(err, grants)
	}
	models := func() string {
		return e.call("", "GET", "/v1/models", nil, 200, nil, "Authorization", "Bearer "+token).Body.String()
	}
	if list := models(); strings.Contains(list, "proxy-first") || strings.Contains(list, "batch-proxy") || !strings.Contains(list, "proxy-second") {
		t.Fatalf("unexpected defaults %s", list)
	}
	e.call(e.admin, "PATCH", "/api/v1/tenant/model-grants", map[string]any{"allowed_model_ids": []string{"proxy-first", "proxy-second"}, "reason": "批准公开模型"}, 200, nil)
	if list := models(); !strings.Contains(list, "proxy-first") {
		t.Fatalf("explicit grant not effective: %s", list)
	}
}

func (e *a2Env) usage(member, dept, channel string, created time.Time, amount int64) string {
	e.t.Helper()
	id := uuid.NewString()
	e.exec(`INSERT INTO usage_requests(id,tenant,member,device,route,month,price_id,input_price,cached_price,output_price,reserved,amount,state,created,
        member_name,department_id,department_name,input_tokens,cached_tokens,output_tokens,channel_id,channel_group,source_kind,endpoint,
        stream,cache_creation_tokens,standard_micro,wholesale_micro,latency_ms,ttft_ms,http_status,error_code,failover_attempts)
        SELECT $1,m.tenant,m.id,'','a2',$2,'price','1','1','1',$3,$3,'settled',$4,
            m.name,$5,COALESCE(d.name,''),100,30,20,$6,'模型组','official','/v1/chat/completions',1,10,20000000,4000000,500,110,200,'',2
        FROM members m LEFT JOIN departments d ON d.tenant=m.tenant AND d.id=$5 WHERE m.id=$7`, id, billingMonth(created, Identity{}.billingLocation()), amount, created.Unix(), dept, channel, member)
	return id
}

type a2Analytics struct {
	Totals      analyticsTotals       `json:"totals"`
	Members     []analyticsMemberItem `json:"by_member"`
	Departments []analyticsDeptItem   `json:"by_department"`
	Pool        analyticsPoolSummary  `json:"pool_summary"`
}

func TestA2MonthlyAccountingAndFX(t *testing.T) {
	e := newA2Env(t)
	dept := e.dept("设计", 20_000_000)
	m := e.member("月度用户", "member", dept)
	unlimited := e.member("不限额", "dept_admin", dept)
	zero := e.member("无额度", "member", dept)
	e.exec("UPDATE tenants SET default_member_cap=5000000 WHERE id=$1", e.tenant)
	e.exec("DELETE FROM member_caps WHERE member=$1", m)
	e.exec("UPDATE member_caps SET cap=0 WHERE member=$1", zero)
	now := time.Now()
	month := billingMonth(now, Identity{}.billingLocation())
	e.exec("INSERT INTO budget_rules(id,tenant,subject,effective_month,recurring,cap) VALUES($1,$2,$3,$4,0,NULL)", uuid.NewString(), e.tenant, unlimited, month)
	e.exec("INSERT INTO periods(tenant,subject,month,spent,reserved) VALUES($1,$2,$3,999,100000),($1,$4,$3,250000,0)", e.tenant, m, month, e.admin)
	e.usage(m, dept, "", now, 1_000_000)
	old := e.usage(m, dept, "", now.Add(-25*time.Hour), 3_000_000)
	// Keep the fixture in this billing period even when this test runs on day one.
	e.exec("UPDATE usage_requests SET month=$1 WHERE id=$2", month, old)
	for _, v := range []string{"0", "-1", "NaN", "+Inf", "bad", ""} {
		t.Setenv("YUE_FX_CNY_PER_USD", v)
		if fxCNYPerUSD() != 7.25 {
			t.Fatal(v)
		}
	}
	for _, v := range []struct {
		raw  string
		want float64
	}{{"", 7.25}, {"7.81", 7.81}} {
		t.Setenv("YUE_FX_CNY_PER_USD", v.raw)
		for _, path := range []string{"/auth/config", "/api/v1/auth-options", "/api/v1/me", "/api/v1/tenant/model-channels/catalog", "/api/v1/usage/analytics", "/api/v1/tenant/usage/analytics"} {
			var out map[string]any
			e.call(e.admin, "GET", path, nil, 200, &out)
			if out["fx_cny_per_usd"] != v.want {
				t.Fatalf("%s FX %v", path, out["fx_cny_per_usd"])
			}
		}
	}
	for _, query := range []string{"range=24h", "days=1", "start_at=" + now.Add(-time.Hour).UTC().Format(time.RFC3339)} {
		var out a2Analytics
		e.call(e.admin, "GET", "/api/v1/tenant/usage/analytics?"+query, nil, 200, &out)
		var sum int64
		if len(out.Members) != 4 {
			t.Fatal(out.Members)
		}
		for _, item := range out.Members {
			sum += item.LimitMicro
			switch item.MemberID {
			case m:
				if item.RetailMicro != 1_000_000 || item.ActualMicro != 1_000_000 || item.StandardMicro != 20_000_000 || item.Tokens != 120 || item.Requests != 1 ||
					item.MonthlySpentMicro != 4_000_000 || item.MonthlyRequests != 2 || item.MonthlyTokens != 240 || item.MonthlyUsagePct != 20 || item.UsagePct != 20 ||
					item.LimitMicro != 20_000_000 || item.RemainingMicro != 15_900_000 {
					t.Fatalf("%s: %+v", query, item)
				}
			case unlimited, zero:
				if item.LimitMicro != 0 {
					t.Fatalf("explicit budget replaced by default: %+v", item)
				}
			case e.admin:
				if item.LimitMicro != 5_000_000 || item.MonthlySpentMicro != 250_000 || item.MonthlyRequests != 0 || item.RetailMicro != 0 {
					t.Fatal(item)
				}
			}
		}
		if out.Pool.AllocatedMicro != sum || sum != 25_000_000 {
			t.Fatal(out.Pool, sum)
		}
	}
	var self a2Analytics
	e.call(m, "GET", "/api/v1/usage/analytics?range=24h", nil, 200, &self)
	if len(self.Members) != 1 || self.Members[0].MonthlySpentMicro != 4_000_000 {
		t.Fatal(self)
	}
}

func TestA2StatementTraceAndDepartmentCursor(t *testing.T) {
	e := newA2Env(t)
	ch := e.channel("a2", "中文名称", "official", 1)
	a, b := e.dept("甲部", 0), e.dept("乙部", 0)
	user := e.member("甲组成员", "member", a)
	mgr := e.member("甲组主管", "dept_admin", a)
	now := time.Now()
	id := e.usage(user, a, ch.ID, now, 10)
	legacy := e.usage(user, "", ch.ID, now.Add(-time.Minute), 10)
	e.exec("UPDATE usage_requests SET endpoint='' WHERE id=$1", legacy)
	other := e.usage(e.admin, b, ch.ID, now, 10)
	loose := e.usage(e.admin, "", ch.ID, now, 10)
	const path = "/api/v1/tenant/usage"
	type page struct {
		Items  []map[string]any `json:"items"`
		Cursor string           `json:"next_cursor"`
	}
	var got page
	e.call(e.admin, "GET", path+"?department_id="+a, nil, 200, &got, "Accept", "application/vnd.yue.usage-statement+json")
	if len(got.Items) != 2 || got.Items[0]["request_id"] != id || got.Items[1]["request_id"] != legacy || got.Items[1]["endpoint"] != "/v1/responses" {
		t.Fatal(got)
	}
	check := func(row map[string]any) {
		t.Helper()
		for k, v := range map[string]any{"channel_id": ch.ID, "channel_name": ch.DisplayName, "channel_group": "模型组", "source_kind": "official", "endpoint": "/v1/chat/completions", "stream": true,
			"cache_creation_tokens": float64(10), "standard_micro": float64(20000000), "latency_ms": float64(500), "ttft_ms": float64(110),
			"http_status": float64(200), "error_code": "", "failover_attempts": float64(2)} {
			if row[k] != v {
				t.Fatalf("trace field %s=%v, want %v", k, row[k], v)
			}
		}
	}
	check(got.Items[0])
	if got.Items[0]["wholesale_micro"] != float64(4000000) {
		t.Fatal(got)
	}
	e.call(mgr, "GET", path, nil, 200, &got)
	if len(got.Items) != 2 {
		t.Fatal(got)
	}
	for _, base := range []string{path, "/api/v1/usage"} {
		var row map[string]any
		e.call(mgr, "GET", base+"/"+id, nil, 200, &row)
		check(row)
		if _, ok := row["wholesale_micro"]; ok {
			t.Fatal(row)
		}
		e.call(mgr, "GET", base+"/"+legacy, nil, 200, nil)
		e.call(mgr, "GET", base+"/"+other, nil, 403, nil)
	}
	e.call(e.admin, "GET", path+"?department_id=unassigned", nil, 200, &got)
	if len(got.Items) != 1 || got.Items[0]["request_id"] != loose {
		t.Fatal(got)
	}
	got = page{}
	contract := e.call(e.admin, "GET", path+"?department_id="+a+"&limit=1", nil, 200, &got, "Accept", "application/json")
	validateDeviceContract(t)("UsageRecordPage", contract.Body.String())
	if got.Cursor == "" || len(got.Items) != 1 || got.Items[0]["stream"] != nil || got.Items[0]["channel_id"] != nil {
		t.Fatal(got)
	}
	e.call(e.admin, "GET", path+"?department_id="+b+"&cursor="+got.Cursor, nil, 400, nil)
	e.call(e.admin, "GET", path+"?department_id=invalid", nil, 400, nil)
	e.call(mgr, "GET", path+"?department_id="+b, nil, 403, nil)
	e.call(mgr, "GET", path+"?member_id="+e.admin, nil, 403, nil)
}

func TestA2OpsAggregationAndRestart(t *testing.T) {
	if percentileInt64([]int64{100, 500}, .95) != 500 {
		t.Fatal("p95 rank")
	}
	tracker := newChannelRuntimeTracker()
	tracker.RecordSuccess("id", 3, 100, 20)
	tracker.RecordSuccess("id", 4, 500, 50)
	for range 10 {
		tracker.RecordFailure("id", 503, "fail", 1)
	}
	snap := tracker.Snapshot("id", time.Now())
	if snap.AvgLatencyMS != 300 || snap.P50LatencyMS != 100 || snap.P95LatencyMS != 500 || snap.Tokens1h != 7 || snap.Errors1h != 10 {
		t.Fatalf("latency samples: %+v", snap)
	}
	e := newA2Env(t)
	var channels []modelChannelView
	for idx := range 6 {
		ch := e.channel(fmt.Sprintf("a2-%d", idx), fmt.Sprintf("渠道%d", idx), "official", idx+1)
		channels = append(channels, ch)
		latency := int64(100)
		if idx == 0 {
			latency = 1000
		}
		e.s.opsRuntime.RecordSuccess(ch.ID, 1, latency, 10)
	}
	id := channels[0].ID
	e.exec("UPDATE dynamic_model_channels SET failover_count=99,cooldown_until=$1 WHERE id=$2", time.Now().Unix()+120, id)
	type status struct {
		Summary opsChannelsSummary     `json:"summary"`
		Items   []opsChannelStatusItem `json:"items"`
	}
	const path = "/api/v1/ops/channels/status"
	var out status
	e.call(e.admin, "GET", path, nil, 200, &out)
	if len(out.Items) != 6 || out.Summary.TotalRPM1h != .1 || out.Summary.TotalTPM1h != .1 || out.Summary.AvgLatencyMS != 100 || out.Summary.Failovers24h != 0 {
		t.Fatalf("raw totals: %+v", out.Summary)
	}
	now := time.Now()
	e.usage(e.admin, "", id, now, 200)
	failed := e.usage(e.admin, "", id, now, 0)
	e.exec("UPDATE usage_requests SET state='released',http_status=503,latency_ms=1 WHERE id=$1", failed)
	for _, ev := range []struct {
		kind string
		ts   int64
	}{{"circuit_trip", now.Unix()}, {"failover", now.Unix()}, {"circuit_open", now.Unix() - 86401}, {"failover", now.Unix() - 90000}} {
		e.exec("INSERT INTO channel_events(id,tenant,channel_id,event_type,created) VALUES($1,$2,$3,$4,$5)", uuid.NewString(), e.tenant, id, ev.kind, ev.ts)
	}
	e.s.opsRuntime = newChannelRuntimeTracker()
	e.call(e.admin, "GET", path, nil, 200, &out)
	first := out.Items[0]
	if first.ID != id || first.Failovers24h != 2 || out.Summary.Failovers24h != 2 || first.AvgLatencyMS != 500 || first.AvgTTFTMS != 110 || first.P50LatencyMS != 0 || first.P95LatencyMS != 0 || out.Summary.TotalTPM1h != 2 || out.Summary.AvgLatencyMS != 0 {
		t.Fatalf("DB fallback: %+v %+v", first, out.Summary)
	}
	var reqs, errs int64
	for _, hour := range first.Uptime24h {
		reqs += hour.Requests
		errs += hour.Errors
	}
	if reqs != 3 || errs != 2 {
		t.Fatalf("1 success, 1 terminal failure and 1 failover counted as %d/%d", reqs, errs)
	}
}

func TestA2PrometheusAuthorizationAndValues(t *testing.T) {
	e := newA2Env(t)
	ops := e.member("运维", "ops", "")
	regular := e.member("成员", "member", "")
	ch := e.channel("a2", "测试线路", "official", 1)
	e.exec("UPDATE dynamic_model_channels SET display_name=$1 WHERE id=$2", "a\"b\\c\nd", ch.ID)
	e.usage(regular, "", ch.ID, time.Now(), 100)
	failed := e.usage(regular, "", ch.ID, time.Now(), 0)
	e.exec("UPDATE usage_requests SET state='released',http_status=500 WHERE id=$1", failed)
	e.s.opsRuntime.RecordSuccess(ch.ID, 120, 500, 10)
	e.s.opsRuntime.RecordFailure(ch.ID, 500, "fail", 2)
	defer e.s.opsRuntime.StartRequest(ch.ID)()
	other := uuid.NewString()
	e.exec("INSERT INTO tenants(id,name,created_at) VALUES($1,'其他企业',$2)", other, time.Now().Unix())
	e.exec(`INSERT INTO usage_requests(id,tenant,member,device,route,month,price_id,input_price,cached_price,output_price,reserved,amount,state,created)
        VALUES($1,$2,$3,'','other','2025-10','p','1','1','1',0,0,'settled',$4)`, uuid.NewString(), other, uuid.NewString(), time.Now().Unix())
	t.Setenv("YUE_METRICS_TOKEN", "telemetry-token")
	for _, path := range []string{"/metrics", "/api/v1/ops/metrics"} {
		e.call("", "GET", path, nil, 401, nil)
		e.call("", "GET", path, nil, 401, nil, "Authorization", "Bearer wrong")
		e.call(regular, "GET", path, nil, 403, nil)
		e.call(regular, "GET", path, nil, 403, nil, "Authorization", "Bearer telemetry-token")
		w := e.call(ops, "GET", path, nil, 200, nil)
		body := w.Body.String()
		if strings.Contains(body, other) || w.Header().Get("Content-Type") != "text/plain; version=0.0.4; charset=utf-8" {
			t.Fatalf("session scope: %s", body)
		}
		for _, metric := range []string{"yue_gateway_requests_total", "yue_gateway_tokens_total", "yue_channel_circuit_state", "yue_channel_inflight", "yue_channel_latency_p95_ms", "yue_channel_error_rate"} {
			for _, prefix := range []string{"# HELP " + metric + " ", "# TYPE " + metric + " ", metric + "{"} {
				if !strings.Contains(body, prefix) {
					t.Fatalf("missing %q: %s", prefix, body)
				}
			}
		}
		for _, fragment := range []string{`channel="a\"b\\c\nd"`, `status="settled"} 1`, `status="failed"} 1`, `type="cached"} 30`, `type="input"} 100`,
			`type="cache_creation"} 10`, `type="output"} 20`, `state="closed"} 0`, `model="a2"} 500`, `model="a2"} 0.5`, `model="a2"} 1`} {
			if !strings.Contains(body, fragment) {
				t.Fatalf("missing %s in %s", fragment, body)
			}
		}
		all := e.call("", "GET", path, nil, 200, nil, "Authorization", "Bearer telemetry-token").Body.String()
		if !strings.Contains(all, other) || !strings.Contains(all, e.tenant) {
			t.Fatal(all)
		}
	}
	e.exec("UPDATE tenants SET active=0 WHERE id=$1", other)
	e.s.Config.Mode = "gateway"
	e.h = e.s.Handler()
	if w := e.call("", "GET", "/metrics", nil, 200, nil, "Authorization", "Bearer telemetry-token"); strings.Contains(w.Body.String(), other) {
		t.Fatal("inactive tenant was exported")
	}
	e.s.Config.OIDC = &OIDCConfig{}
	e.exec("UPDATE sessions SET auth_method='oidc' WHERE member=$1", ops)
	e.call(ops, "GET", "/metrics", nil, 200, nil)
	t.Setenv("YUE_METRICS_TOKEN", "")
	e.call("", "GET", "/metrics", nil, 401, nil, "Authorization", "Bearer ")
}

func (e *a2Env) budgetRequest(user, base string) string {
	e.t.Helper()
	var app budgetApplication
	e.call(user, "POST", base, map[string]any{"target_limit_micro": "38000000", "applies_to": currentBudgetPeriod, "reason": "月末扩容"}, 201, &app)
	return app.ID
}

func (e *a2Env) approve(user, path string, budgetVersion int64, status int) {
	e.t.Helper()
	e.call(user, "POST", path, map[string]any{"decision": "approved", "reason": "用量核实", "approved_limit_micro": "38000000",
		"budget_if_match": strconv.Quote(amount(budgetVersion))}, status, nil, "If-Match", `"1"`)
}

func TestA2DepartmentDelegation(t *testing.T) {
	e := newA2Env(t)
	a, b := e.dept("工程部", 10000000), e.dept("销售部", 90000000)
	mgr := e.member("工程主管", "dept_admin", a)
	user := e.member("工程师", "member", a)
	outside := e.member("销售同事", "member", b)
	for _, role := range []string{"dept_admin", "department_admin", "部门管理员"} {
		if got, ok := (inviteInput{Roles: []string{role}}).role(); !ok || got != "dept_admin" {
			t.Fatal(role, got)
		}
	}
	ctx, err := readMemberContext(t.Context(), e.s.DB, e.tenant, mgr)
	_, caps := membershipCapabilities(ctx)
	if err != nil || !slices.Contains(ctx.Roles, "dept_admin") || !slices.Contains(caps, "department.budgets.manage") || slices.Contains(caps, "ops.channels.manage") {
		t.Fatal(err, ctx, caps)
	}
	const base = "/api/v1/tenant/"
	const requests = base + "budget-requests"
	const orig = "/api/v1/budget-requests"
	mine := e.budgetRequest(mgr, requests)
	theirs := e.budgetRequest(outside, orig)
	ownTeam := e.budgetRequest(user, requests)
	check := validateDeviceContract(t)
	for _, path := range []string{requests, orig} {
		var list struct {
			Items []budgetApplication `json:"items"`
		}
		w := e.call(mgr, "GET", path, nil, 200, &list)
		check("BudgetRequestPage", w.Body.String())
		if len(list.Items) != 2 || strings.Contains(w.Body.String(), outside) {
			t.Fatal(list)
		}
		e.call(mgr, "GET", path+"?scope=me", nil, 200, &list)
		if len(list.Items) != 1 || list.Items[0].ID != mine {
			t.Fatal(list)
		}
	}
	e.usage(user, "", "", time.Now(), 3500)
	e.usage(outside, b, "", time.Now(), 999999)
	e.exec("INSERT INTO channel_usage_daily(tenant,channel_id,public_name,day,requests,retail_micro,wholesale_micro) VALUES($1,'other','private',$2,900,4000000,100000)", e.tenant, time.Now().In(Identity{}.billingLocation()).Format(time.DateOnly))
	var analytics a2Analytics
	w := e.call(mgr, "GET", base+"usage/analytics", nil, 200, &analytics)
	if analytics.Totals.Requests != 1 || analytics.Totals.TotalMembers != 2 || analytics.Totals.PendingBudgetRequests != 2 || analytics.Totals.ActualMicro != 3500 ||
		analytics.Pool.AllocatedMicro != 20000000 || len(analytics.Members) != 2 || len(analytics.Departments) != 1 || analytics.Departments[0].DepartmentID != a ||
		strings.Contains(w.Body.String(), outside) || strings.Contains(w.Body.String(), "private") {
		t.Fatalf("department totals: %s", w.Body.String())
	}
	e.call(mgr, "GET", base+"usage/analytics?member_id="+user, nil, 200, nil)
	e.call(mgr, "GET", base+"usage/analytics?member_id="+outside, nil, 403, nil)
	for _, path := range []string{"usage/analytics", "usage", "onboarding-status", "usage/export.csv", "budget-requests"} {
		e.call(mgr, "GET", base+path+"?department_id="+b, nil, 403, nil)
	}
	for _, path := range []string{"budget", "wallet", "members", "guardrails", "member-directory?department=" + b, "members/" + outside + "/budget"} {
		e.call(mgr, "GET", base+path, nil, 403, nil)
	}
	for _, id := range []string{user, outside} {
		e.exec("INSERT INTO email_invitations(id,tenant,member,token_hash,state,created,expires) VALUES($1,$2,$3,$4,'pending',1,$5)", uuid.NewString(), e.tenant, id, uuid.NewString(), time.Now().Unix()+60)
	}
	var directory struct {
		Total, Active, Matched int
		Pending                int              `json:"pending_invitations"`
		Items                  []map[string]any `json:"items"`
	}
	e.call(mgr, "GET", base+"member-directory", nil, 200, &directory)
	if directory.Total != 2 || directory.Active != 2 || directory.Matched != 2 || directory.Pending != 1 || len(directory.Items) != 2 {
		t.Fatal(directory)
	}
	e.call(mgr, "GET", base+"member-directory?role=dept_admin", nil, 200, &directory)
	if directory.Matched != 1 || directory.Items[0]["member_id"] != mgr {
		t.Fatal(directory)
	}
	memberBudget := base + "members/" + user + "/budget"
	var snapshot periodBudget
	check("BudgetSnapshot", e.call(mgr, "GET", memberBudget, nil, 200, &snapshot).Body.String())
	e.call(mgr, "PATCH", memberBudget, map[string]int{"limit_micro": 25_000_000}, 200, &snapshot)
	if snapshot.PoolSummary == nil || snapshot.PoolSummary.AllocatedMicro != 35_000_000 || snapshot.Limit == nil || *snapshot.Limit != "25000000" {
		t.Fatal(snapshot)
	}
	for _, path := range []string{base + "budget", base + "members/" + outside + "/budget"} {
		e.call(mgr, "PATCH", path, map[string]int{"limit_micro": 1}, 403, nil)
	}
	e.approve(mgr, orig+"/"+mine+"/review", 1, 403)
	e.approve(mgr, requests+"/"+theirs+"/review", 1, 403)
	reviewPath := requests + "/" + ownTeam + "/review"
	key := uuid.NewString()
	body := map[string]any{"decision": "approved", "approved_limit_micro": "38000000", "budget_if_match": strconv.Quote(amount(snapshot.Version)), "reason": "批准"}
	review := func(status int) {
		e.call(mgr, "POST", reviewPath, body, status, nil, "If-Match", `"1"`, "Idempotency-Key", key)
	}
	review(200)
	review(200)
	e.call(mgr, "GET", memberBudget, nil, 200, &snapshot)
	if *snapshot.Limit != "38000000" {
		t.Fatal(snapshot)
	}
	e.call(e.admin, "PATCH", base+"members/"+outside, map[string]string{"role": "dept_admin"}, 200, nil)
	e.call(outside, "GET", base+"member-directory", nil, 200, &directory)
	if directory.Total != 1 {
		t.Fatal(directory)
	}
	e.exec("UPDATE members SET department=$1 WHERE id=$2", b, user)
	review(403)
	e.exec("UPDATE members SET department='' WHERE id=$1", mgr)
	for _, path := range []string{"usage", "usage/analytics", "member-directory", "onboarding-status", "usage/export.csv", "budget-requests", "members/" + user + "/budget"} {
		e.call(mgr, "GET", base+path, nil, 403, nil)
	}
	e.call(mgr, "PATCH", memberBudget, map[string]int{"limit_micro": 1}, 403, nil)
}

func TestA2SingleAdminApproval(t *testing.T) {
	e := newA2Env(t)
	const path = "/api/v1/budget-requests"
	review := func() string { return path + "/" + e.budgetRequest(e.admin, path) + "/review" }
	e.approve(e.admin, review(), 1, 200)
	e.s.Config.Caps = edition.ForKind(edition.Enterprise)
	e.approve(e.admin, review(), 2, 403)
	e.s.Config.Caps = edition.ForKind(edition.Community)
	e.s.Config.SelfHosted = false
	e.approve(e.admin, review(), 2, 200)
	e.s.Config.SelfHosted = true
	second := e.member("另一位管理员", "member", "")
	e.call(e.admin, "PATCH", "/api/v1/tenant/members/"+second, map[string]string{"role": "admin"}, 200, nil)
	twoAdminRequest := review()
	e.approve(e.admin, twoAdminRequest, 3, 403)
	e.approve(second, twoAdminRequest, 3, 200)
	e.exec("UPDATE members SET active=0 WHERE id=$1", second)
	e.approve(e.admin, review(), 4, 200)
}

func TestA2TeamOnboardingBoard(t *testing.T) {
	e := newA2Env(t)
	dept := e.dept("客户服务", 0)
	key := e.member("未连接", "member", dept)
	first := e.member("已连接", "ops", dept)
	skill := e.member("已调用", "reviewer", dept)
	mgr := e.member("主管", "dept_admin", dept)
	for _, id := range []string{key, skill, mgr, e.admin} {
		e.key(id)
	}
	now := time.Now().Truncate(time.Second)
	e.exec("UPDATE member_api_keys SET expires_at=$1 WHERE member=$2", now.Unix()-1, key)
	e.exec("UPDATE member_api_keys SET last_used_at=$1 WHERE member=$2", now.Unix(), skill)
	e.exec(`INSERT INTO devices(id,tenant,member,alias,os,build,arch,agent,token,expires,heartbeat)
        VALUES($1,$2,$3,'pc','linux','1','amd64','1',$4,$5,$6)`, uuid.NewString(), e.tenant, first, uuid.NewString(), now.Unix()+60, now.Unix()-15)
	for _, id := range []string{skill, mgr, e.admin, mgr} {
		e.usage(id, "", "", now.Add(-time.Minute), 100)
	}
	e.exec("INSERT INTO audit(id,tenant,actor,action,target,detail,created) VALUES($1,$2,$3,'skill.download','sample','',1)", uuid.NewString(), e.tenant, mgr)
	e.exec("INSERT INTO skills(id,tenant,author,slug,name,summary) VALUES($1,$2,$3,'demo-onboard','示例','示例')", uuid.NewString(), e.tenant, e.admin)
	connector := uuid.NewString()
	e.exec(`INSERT INTO enterprise_connectors(id,tenant,slug,name,department,auth_mode,enabled,created_at,updated_at)
        VALUES($1,$2,'shared','共享','','shared',1,1,1),($3,$2,'personal','个人',$4,'per_user',1,1,1)`, uuid.NewString(), e.tenant, connector, dept)
	e.exec("INSERT INTO member_connector_status(tenant,member_id,connector_id,status,updated) VALUES($1,$2,$3,'ready',1)", e.tenant, mgr, connector)
	const path = "/api/v1/tenant/onboarding-status"
	var board teamOnboardingBoard
	e.call(first, "GET", path, nil, 200, &board)
	if board.TotalMembers != 5 || board.ReadyMembers != 2 || board.StuckKeyCount != 1 || board.StuckFirstRequestCount != 1 || board.StuckSkillCount != 1 || len(board.Items) != 5 {
		t.Fatalf("funnel %+v", board)
	}
	for idx, id := range []string{key, first, skill, e.admin, mgr} {
		item := board.Items[idx]
		if item.MemberID != id || item.KeyOrClientConnected != (idx >= 1) || item.FirstRequestSettled != (idx >= 2) || item.SkillInstalled != (idx >= 3) ||
			item.ConnectorReady != (idx >= 3) || item.StuckStage != []string{"key", "first_request", "skill", "ready", "ready"}[idx] {
			t.Fatalf("stage %d: %+v", idx, item)
		}
	}
	if board.Items[0].LastActiveAt != "" || board.Items[1].LastActiveAt != at(now.Unix()-15) || board.Items[2].LastActiveAt != at(now.Unix()) || board.Items[4].TotalRequests != 2 || board.Items[4].LastActiveAt != at(now.Unix()-60) {
		t.Fatal(board)
	}
	e.call(mgr, "GET", path, nil, 200, &board)
	if board.TotalMembers != 4 || board.ReadyMembers != 1 {
		t.Fatal(board)
	}
	e.call(e.admin, "GET", path+"?department_id=unassigned", nil, 200, &board)
	if board.TotalMembers != 1 || board.Items[0].MemberID != e.admin {
		t.Fatal(board)
	}
	e.call(key, "GET", path, nil, 403, nil)
	e.call(e.admin, "GET", path+"?department_id=bad", nil, 400, nil)
}

func TestA2ChargebackCSV(t *testing.T) {
	e := newA2Env(t)
	t.Setenv("YUE_FX_CNY_PER_USD", "7.25")
	a, b := e.dept("研发", 0), e.dept("财务", 0)
	mgr := e.member("主管", "dept_admin", a)
	m := e.member("=SUM(1,2)", "member", a)
	finance := e.member("财务人员", "member", b)
	e.exec("UPDATE members SET role='finance' WHERE id=$1", finance)
	ch := e.channel("a2", "渠道,甲", "official", 1)
	zone := Identity{}.billingLocation()
	start := time.Date(2026, 2, 1, 0, 0, 0, 0, zone)
	end := start.AddDate(0, 1, 0)
	e.usage(m, "", ch.ID, start, 10442500)
	e.usage(m, a, ch.ID, end.Add(-time.Second), 2500)
	e.usage(e.admin, b, ch.ID, start, 17000000)
	e.usage(m, a, ch.ID, start.Add(-time.Second), 99000000)
	e.usage(m, a, ch.ID, end, 99000000)
	nonBillable := e.usage(m, a, ch.ID, start, 101)
	e.exec("UPDATE usage_requests SET state='released' WHERE id=$1", nonBillable)
	const base = "/api/v1/tenant/usage/export.csv"
	const month = base + "?month=2026-02"
	w := e.call(mgr, "GET", month, nil, 200, nil)
	raw := w.Body.String()
	if w.Header().Get("Content-Type") != "text/csv; charset=utf-8" || w.Header().Get("Content-Disposition") != `attachment; filename="yue-usage-chargeback-2026-02.csv"` ||
		!strings.HasPrefix(raw, "\uFEFF部门汇总,请求次数,输入Token,缓存读取,缓存创建,输出Token,实际费用,标准费用\n") ||
		!strings.Contains(raw, "\n\n时间,成员,部门,模型,渠道,端点,状态码,耗时ms,输入Token,缓存读取,缓存创建,输出Token,实际费用,标准费用\n") ||
		strings.Contains(raw, "10442500") || strings.Contains(raw, "财务") {
		t.Fatalf("headers %v raw %s", w.Header(), raw)
	}
	reader := csv.NewReader(strings.NewReader(strings.TrimPrefix(raw, "\uFEFF")))
	reader.FieldsPerRecord = -1
	records, err := reader.ReadAll()
	if err != nil || len(records) != 6 || records[1][0] != "研发" || records[1][1] != "2" || records[2][0] != "合计" ||
		records[4][12] != "0.0025" || records[5][0] != "2026-02-01 00:00:00" || records[5][1] != "'=SUM(1,2)" ||
		records[5][4] != "渠道,甲" || records[5][12] != "10.44" || records[5][13] != "20.00" || len(records[5]) != 14 || len(records[1]) != 8 || strings.Contains(raw, "上游成本") {
		t.Fatalf("CSV %v %v", records, err)
	}
	usd := e.call(e.admin, "GET", month+"&department_id="+a+"&currency=USD", nil, 200, nil).Body.String()
	if strings.Count(usd, "上游成本") != 2 || !strings.Contains(usd, ",1.44,2.76,0.55") || strings.Contains(usd, "财务") {
		t.Fatal(usd)
	}
	all := e.call(finance, "GET", month+"&currency=CNY", nil, 200, nil).Body.String()
	if strings.Count(all, "上游成本") != 2 || !strings.Contains(all, "\n财务,1,") || strings.Index(all, "\n研发,2,") < strings.Index(all, "\n财务,1,") || !strings.Contains(all, "\n合计,3,") {
		t.Fatal(all)
	}
	custom := e.call(mgr, "GET", base+"?start_at="+at(start.Unix())+"&end_at="+at(end.Unix())+"&department_id="+a, nil, 200, nil)
	if custom.Body.String() != raw {
		t.Fatal(custom.Body.String())
	}
	for _, query := range []string{"", "?days=7", "?range=24h"} {
		e.call(e.admin, "GET", base+query, nil, 200, nil)
	}
	for _, query := range []string{"?month=2026-13", "?currency=GBP", "?department_id=bad", "?month=2026-03&range=7d"} {
		e.call(e.admin, "GET", base+query, nil, 400, nil)
	}
	e.call(mgr, "GET", month+"&department_id="+b, nil, 403, nil)
	e.call(m, "GET", base, nil, 403, nil)
}

func TestA2BudgetWebhookLinks(t *testing.T) {
	e := newA2Env(t)
	messages := make(chan string, 8)
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Message string `json:"message"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		messages <- payload.Message
		w.WriteHeader(http.StatusOK)
	}))
	defer sink.Close()
	e.call(e.admin, "PATCH", "/api/v1/tenant/notifications", map[string]any{"webhook_provider": "generic", "webhook_url": sink.URL,
		"notify_quota_80": true, "notify_quota_100": true, "notify_budget_request": true}, 200, nil)
	mgr := e.member("主管", "dept_admin", e.dept("运营", 10000000))
	e.budgetRequest(mgr, "/api/v1/tenant/budget-requests")
	wantLink := func(fragment string) {
		t.Helper()
		select {
		case message := <-messages:
			if !strings.Contains(message, e.s.Config.PublicURL+fragment) {
				t.Fatalf("expected %s in %s", fragment, message)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("webhook missing %s", fragment)
		}
	}
	wantLink("/#admin-members?tab=requests")
	month := billingMonth(time.Now(), Identity{}.billingLocation())
	e.exec("UPDATE wallets SET cap=10000000 WHERE tenant=$1", e.tenant)
	e.exec("INSERT INTO periods(tenant,subject,month,spent) VALUES($1,'tenant',$2,8000000),($1,$3,$2,8000000)", e.tenant, month, mgr)
	for _, spent := range []int64{8000000, 10000000} {
		e.exec("UPDATE periods SET spent=$1 WHERE tenant=$2 AND month=$3", spent, e.tenant, month)
		e.s.CheckAndNotifyQuotaThresholds(t.Context(), e.tenant, mgr)
		wantLink("/#admin-usage?tab=members")
		wantLink("/#admin-usage?tab=members")
	}
}
