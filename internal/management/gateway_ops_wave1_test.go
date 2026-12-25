package management

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

func TestWave1C_CacheCreationTelemetryAndPricing(t *testing.T) {
	anthUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "msg_cache_01", "type": "message", "role": "assistant", "model": "claude-sonnet-4-6",
			"content":     []map[string]any{{"type": "text", "text": "cache creation ok"}},
			"stop_reason": "end_turn",
			"usage": map[string]int64{
				"input_tokens":                1000,
				"cache_creation_input_tokens": 2000,
				"cache_read_input_tokens":     3000,
				"output_tokens":               500,
			},
		})
	}))
	defer anthUpstream.Close()

	respUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "resp_cw_01", "object": "response", "model": "gpt-5.4", "status": "completed",
			"output": []any{map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "ok"}}}},
			"usage": map[string]any{
				"input_tokens":  4000,
				"output_tokens": 200,
				"total_tokens":  4200,
				"input_tokens_details": map[string]int64{
					"cached_tokens":      1000,
					"cache_write_tokens": 1500,
				},
			},
		})
	}))
	defer respUpstream.Close()

	s, h, adminClient, csrf, modelToken := setupSelfHostedTestEnv(t, 500_000_000)

	// 1. Create Anthropic channel using retail_discount & wholesale_discount (verifies dead-field fix!)
	var anthCh modelChannelView
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":        "claude-sonnet-4-6",
		"display_name":       "Claude Sonnet 4.6 官方",
		"provider_type":      "anthropic",
		"protocol":           "anthropic",
		"upstream_base_url":  anthUpstream.URL + "/v1",
		"upstream_model":     "claude-sonnet-4-6",
		"api_key":            "sk-ant-test-key",
		"channel_group":      "研发组",
		"source_kind":        "official",
		"retail_discount":    0.8,
		"wholesale_discount": 0.5,
	}, 201, &anthCh)
	if anthCh.InputPriceMicro <= 0 || anthCh.WholesaleInputMicro <= 0 || anthCh.WholesaleInputMicro >= anthCh.InputPriceMicro {
		t.Fatalf("expected retail_discount & wholesale_discount to populate prices, got retail=%d wholesale=%d", anthCh.InputPriceMicro, anthCh.WholesaleInputMicro)
	}

	// 2. Create dynamic Responses channel for gpt-5.4
	var respCh modelChannelView
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":             "gpt-5.4",
		"display_name":            "GPT-5.4 代理",
		"provider_type":           "sub2api",
		"protocol":                "responses",
		"upstream_base_url":       respUpstream.URL + "/v1",
		"upstream_model":          "gpt-5.4",
		"api_key":                 "sk-sub-test-key",
		"channel_group":           "产品组",
		"input_price_cny_per_1m":  "10.00",
		"cached_price_cny_per_1m": "2.00",
		"output_price_cny_per_1m": "40.00",
	}, 201, &respCh)
	if respCh.SourceKind != "proxy" {
		t.Fatalf("expected auto-inferred source_kind=proxy for sub2api, got %q", respCh.SourceKind)
	}

	// 3. Call /v1/messages and verify cache_creation_tokens + full telemetry stored in usage_requests
	anthReqBody, _ := json.Marshal(map[string]any{
		"model":      "claude-sonnet-4-6",
		"max_tokens": 128,
		"messages":   []map[string]string{{"role": "user", "content": "hello"}},
	})
	req, _ := http.NewRequest("POST", h.URL+"/v1/messages", bytes.NewReader(anthReqBody))
	req.Header.Set("x-api-key", modelToken)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	reqID := res.Header.Get("X-YUE-Request-ID")
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("expected 200 on /v1/messages, got %d", res.StatusCode)
	}

	var chID, chGroup, srcKind, ep, state string
	var inTok, caRead, caCreate, outTok, stdMic, whMic, latMS, ttftMS int64
	var httpSt int
	if err := s.DB.QueryRow(`SELECT channel_id, channel_group, source_kind, endpoint, state,
		input_tokens, cached_tokens, cache_creation_tokens, output_tokens,
		standard_micro, wholesale_micro, latency_ms, ttft_ms, http_status
		FROM usage_requests WHERE id=$1`, reqID).Scan(
		&chID, &chGroup, &srcKind, &ep, &state,
		&inTok, &caRead, &caCreate, &outTok, &stdMic, &whMic, &latMS, &ttftMS, &httpSt); err != nil {
		t.Fatal(err)
	}
	if state != "settled" || chID != anthCh.ID || chGroup != "研发组" || srcKind != "official" || ep != "/v1/messages" {
		t.Fatalf("unexpected telemetry attrs: state=%s ch=%s grp=%s sk=%s ep=%s", state, chID, chGroup, srcKind, ep)
	}
	if inTok != 6000 || caRead != 3000 || caCreate != 2000 || outTok != 500 {
		t.Fatalf("unexpected token breakdown: in=%d read=%d create=%d out=%d", inTok, caRead, caCreate, outTok)
	}
	if stdMic <= 0 || whMic <= 0 || latMS < 1 || ttftMS < 1 || httpSt != 200 {
		t.Fatalf("unexpected cost/latency telemetry: std=%d wh=%d lat=%d ttft=%d status=%d", stdMic, whMic, latMS, ttftMS, httpSt)
	}

	// 4. Call /v1/responses with cache_write_tokens on dynamic channel -> MUST NOT pause route!
	respBody, _ := json.Marshal(map[string]any{
		"model":             "gpt-5.4",
		"input":             "test cache write",
		"max_output_tokens": 128,
	})
	rReq, _ := http.NewRequest("POST", h.URL+"/v1/responses", bytes.NewReader(respBody))
	rReq.Header.Set("Authorization", "Bearer "+modelToken)
	rReq.Header.Set("Content-Type", "application/json")
	rRes, err := http.DefaultClient.Do(rReq)
	if err != nil {
		t.Fatal(err)
	}
	respReqID := rRes.Header.Get("X-YUE-Request-ID")
	rRes.Body.Close()
	if rRes.StatusCode != 200 {
		t.Fatalf("expected 200 on /v1/responses, got %d", rRes.StatusCode)
	}
	var rState, rEp string
	var rCC int64
	if err := s.DB.QueryRow(`SELECT state, endpoint, cache_creation_tokens FROM usage_requests WHERE id=$1`, respReqID).Scan(&rState, &rEp, &rCC); err != nil {
		t.Fatal(err)
	}
	if rState != "settled" || rEp != "/v1/responses" || rCC != 1500 {
		t.Fatalf("expected settled /v1/responses with cache_creation_tokens=1500, got state=%s ep=%s cc=%d", rState, rEp, rCC)
	}
	var pauseCnt int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM route_pauses WHERE route='gpt-5.4'`).Scan(&pauseCnt)
	if pauseCnt != 0 {
		t.Fatalf("dynamic Responses route must NOT pause on cache_write_tokens, got %d pauses", pauseCnt)
	}
}

func TestWave1C_GatewayReliabilityStickyBackoffAndAzure(t *testing.T) {
	s, h, adminClient, csrf, modelToken := setupSelfHostedTestEnv(t, 500_000_000)

	// 1. Pre-send dial failure releases hold (0 reserved, 0 reconciliation_required)
	var deadCh modelChannelView
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":             "dead-route",
		"provider_type":           "openai_compatible",
		"protocol":                "chat_completions",
		"upstream_base_url":       "http://127.0.0.1:1/v1",
		"upstream_model":          "dead-route",
		"input_price_cny_per_1m":  "10.00",
		"output_price_cny_per_1m": "20.00",
	}, 201, &deadCh)

	body, _ := json.Marshal(map[string]any{
		"model":    "dead-route",
		"messages": []map[string]string{{"role": "user", "content": "ping"}},
	})
	req, _ := http.NewRequest("POST", h.URL+"/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+modelToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var errOut map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&errOut)
	resp.Body.Close()
	if resp.StatusCode != 502 {
		t.Fatalf("expected 502 on dial failure, got %d body=%+v", resp.StatusCode, errOut)
	}
	errObj, _ := errOut["error"].(map[string]any)
	if errObj["billing_state"] != "released" {
		t.Fatalf("expected pre-send dial error to release hold, got %+v", errObj)
	}
	var recCnt int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM usage_requests WHERE state='reconciliation_required'`).Scan(&recCnt)
	if recCnt != 0 {
		t.Fatalf("expected 0 reconciliation_required rows after dial error, got %d", recCnt)
	}

	// 2. Protocol candidate filtering on /v1/chat/completions:
	// Priority 1 is responses-only; Priority 2 is chat_completions -> must skip P1 and succeed on P2!
	var p2Hits atomic.Int32
	chatBackup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p2Hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "cmpl_p2", "object": "chat.completion", "model": "proto-mix",
			"choices": []map[string]any{{"index": 0, "finish_reason": "stop", "message": map[string]string{"role": "assistant", "content": "ok"}}},
			"usage":   map[string]int64{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
		})
	}))
	defer chatBackup.Close()

	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":       "proto-mix",
		"provider_type":     "openai",
		"protocol":          "responses",
		"upstream_base_url": "http://127.0.0.1:1/v1",
		"priority":          1,
	}, 201, nil)
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":       "proto-mix",
		"provider_type":     "openai",
		"protocol":          "chat_completions",
		"upstream_base_url": chatBackup.URL + "/v1",
		"priority":          2,
	}, 201, nil)

	pmBody, _ := json.Marshal(map[string]any{
		"model":    "proto-mix",
		"messages": []map[string]string{{"role": "user", "content": "hi"}},
	})
	pmReq, _ := http.NewRequest("POST", h.URL+"/v1/chat/completions", bytes.NewReader(pmBody))
	pmReq.Header.Set("Authorization", "Bearer "+modelToken)
	pmReq.Header.Set("Content-Type", "application/json")
	pmRes, err := http.DefaultClient.Do(pmReq)
	if err != nil {
		t.Fatal(err)
	}
	pmRes.Body.Close()
	if pmRes.StatusCode != 200 || p2Hits.Load() != 1 {
		t.Fatalf("expected /v1/chat/completions to skip responses-only P1 and hit P2, status=%d hits=%d", pmRes.StatusCode, p2Hits.Load())
	}

	// 3. Non-SSE 200 failover for streaming request
	nonSSEPrimary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"error":"upstream returned json instead of sse"}`))
	}))
	defer nonSSEPrimary.Close()
	sseBackup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"s1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":4,\"total_tokens\":14}}\n\ndata: [DONE]\n\n")
	}))
	defer sseBackup.Close()

	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":       "sse-failover",
		"protocol":          "chat_completions",
		"upstream_base_url": nonSSEPrimary.URL + "/v1",
		"priority":          1,
	}, 201, nil)
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":       "sse-failover",
		"protocol":          "chat_completions",
		"upstream_base_url": sseBackup.URL + "/v1",
		"priority":          2,
	}, 201, nil)

	sfBody, _ := json.Marshal(map[string]any{
		"model":    "sse-failover",
		"stream":   true,
		"messages": []map[string]string{{"role": "user", "content": "stream please"}},
	})
	sfReq, _ := http.NewRequest("POST", h.URL+"/v1/chat/completions", bytes.NewReader(sfBody))
	sfReq.Header.Set("Authorization", "Bearer "+modelToken)
	sfReq.Header.Set("Content-Type", "application/json")
	sfRes, err := http.DefaultClient.Do(sfReq)
	if err != nil {
		t.Fatal(err)
	}
	sfRes.Body.Close()
	if sfRes.StatusCode != 200 || !strings.Contains(sfRes.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("expected non-SSE 200 to fail over to SSE backup, status=%d ct=%q", sfRes.StatusCode, sfRes.Header.Get("Content-Type"))
	}

	// 4. Sticky session affinity across equal-priority channels + Azure query params & api-key + custom headers
	var azQuerySeen, azKeySeen, customHdrSeen string
	var nodeAHits, nodeBHits atomic.Int32
	nodeA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nodeAHits.Add(1)
		azQuerySeen = r.URL.Query().Get("api-version")
		azKeySeen = r.Header.Get("api-key")
		customHdrSeen = r.Header.Get("X-Org-Trace")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "a1", "object": "chat.completion", "model": "sticky-az",
			"choices": []map[string]any{{"index": 0, "finish_reason": "stop", "message": map[string]string{"role": "assistant", "content": "A"}}},
			"usage":   map[string]int64{"prompt_tokens": 10, "completion_tokens": 2, "total_tokens": 12},
		})
	}))
	defer nodeA.Close()
	nodeB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nodeBHits.Add(1)
		azQuerySeen = r.URL.Query().Get("api-version")
		azKeySeen = r.Header.Get("api-key")
		customHdrSeen = r.Header.Get("X-Org-Trace")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "b1", "object": "chat.completion", "model": "sticky-az",
			"choices": []map[string]any{{"index": 0, "finish_reason": "stop", "message": map[string]string{"role": "assistant", "content": "B"}}},
			"usage":   map[string]int64{"prompt_tokens": 10, "completion_tokens": 2, "total_tokens": 12},
		})
	}))
	defer nodeB.Close()

	for _, base := range []string{nodeA.URL, nodeB.URL} {
		portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels", map[string]any{
			"public_name":       "sticky-az",
			"provider_type":     "azure",
			"protocol":          "chat_completions",
			"upstream_base_url": base + "/openai/deployments/gpt?api-version=2024-10-21",
			"api_key":           "az-secret-99",
			"api_key_header":    "api-key",
			"custom_headers":    map[string]string{"X-Org-Trace": "trace-sticky-01"},
			"priority":          1,
			"weight":            100,
		}, 201, nil)
	}
	stBody, _ := json.Marshal(map[string]any{
		"model":    "sticky-az",
		"messages": []map[string]string{{"role": "user", "content": "sticky"}},
	})
	for n := 0; n < 6; n++ {
		stReq, _ := http.NewRequest("POST", h.URL+"/v1/chat/completions", bytes.NewReader(stBody))
		stReq.Header.Set("Authorization", "Bearer "+modelToken)
		stReq.Header.Set("X-Session-Id", "session-fixed-42")
		stReq.Header.Set("Content-Type", "application/json")
		stRes, err := http.DefaultClient.Do(stReq)
		if err != nil {
			t.Fatal(err)
		}
		stRes.Body.Close()
		if stRes.StatusCode != 200 {
			t.Fatalf("expected 200 on sticky call %d, got %d", n, stRes.StatusCode)
		}
	}
	if !((nodeAHits.Load() == 6 && nodeBHits.Load() == 0) || (nodeBHits.Load() == 6 && nodeAHits.Load() == 0)) {
		t.Fatalf("expected sticky session to pin all 6 calls to 1 node, got A=%d B=%d", nodeAHits.Load(), nodeBHits.Load())
	}
	if azQuerySeen != "2024-10-21" || azKeySeen != "az-secret-99" || customHdrSeen != "trace-sticky-01" {
		t.Fatalf("Azure query/header mismatch: api-version=%q api-key=%q custom=%q", azQuerySeen, azKeySeen, customHdrSeen)
	}

	// 5. Adaptive 429 Retry-After backoff
	rlPrimary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "45")
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"error":"rate limited"}`))
	}))
	defer rlPrimary.Close()
	var rlCh modelChannelView
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":       "rl-test",
		"protocol":          "chat_completions",
		"upstream_base_url": rlPrimary.URL + "/v1",
		"priority":          1,
	}, 201, &rlCh)
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":       "rl-test",
		"protocol":          "chat_completions",
		"upstream_base_url": chatBackup.URL + "/v1",
		"priority":          2,
	}, 201, nil)

	rlBody, _ := json.Marshal(map[string]any{"model": "rl-test", "messages": []map[string]string{{"role": "user", "content": "hi"}}})
	rlReq, _ := http.NewRequest("POST", h.URL+"/v1/chat/completions", bytes.NewReader(rlBody))
	rlReq.Header.Set("Authorization", "Bearer "+modelToken)
	rlReq.Header.Set("Content-Type", "application/json")
	before := time.Now().Unix()
	rlRes, err := http.DefaultClient.Do(rlReq)
	if err != nil {
		t.Fatal(err)
	}
	rlRes.Body.Close()
	if rlRes.StatusCode != 200 {
		t.Fatalf("expected 429 primary to fail over to backup, got %d", rlRes.StatusCode)
	}
	var cooldownUntil int64
	_ = s.DB.QueryRow(`SELECT cooldown_until FROM dynamic_model_channels WHERE id=$1`, rlCh.ID).Scan(&cooldownUntil)
	if cooldownUntil < before+40 || cooldownUntil > before+55 {
		t.Fatalf("expected Retry-After=45s cooldown, got delta=%ds", cooldownUntil-before)
	}
}

func TestWave1C_MeteringOnlyMode(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "m1", "object": "chat.completion", "model": "deepseek-chat",
			"choices": []map[string]any{{"index": 0, "finish_reason": "stop", "message": map[string]string{"role": "assistant", "content": "metered"}}},
			"usage":   map[string]int64{"prompt_tokens": 5000, "completion_tokens": 1000, "total_tokens": 6000},
		})
	}))
	defer upstream.Close()

	var s *Server
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.Handler().ServeHTTP(w, r)
	}))
	defer h.Close()

	var err error
	s, err = Open(Config{
		PublicURL:   h.URL,
		GatewayURL:  h.URL,
		DataDir:     t.TempDir(),
		Mode:        "all",
		SelfHosted:  true,
		BillingMode: "metering_only",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	adminCode := protocol.Token()
	// Zero initial wallet credit!
	if err := s.Bootstrap("开源自部署团队", "管理员", adminCode, 0); err != nil {
		t.Fatal(err)
	}
	adminClient, csrf := loginPortal(t, h.URL, adminCode)
	_, modelToken := enrollTestDevice(t, s, h.URL, adminClient, csrf)

	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":             "deepseek-chat",
		"provider_type":           "deepseek",
		"protocol":                "chat_completions",
		"upstream_base_url":       upstream.URL + "/v1",
		"input_price_cny_per_1m":  "2.00",
		"output_price_cny_per_1m": "8.00",
	}, 201, nil)

	callBody, _ := json.Marshal(map[string]any{
		"model":    "deepseek-chat",
		"messages": []map[string]string{{"role": "user", "content": "hello metering"}},
	})
	req, _ := http.NewRequest("POST", h.URL+"/v1/chat/completions", bytes.NewReader(callBody))
	req.Header.Set("Authorization", "Bearer "+modelToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	reqID := resp.Header.Get("X-YUE-Request-ID")
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200 in metering_only mode with 0 wallet, got %d", resp.StatusCode)
	}

	// Verify ledger still reconciles with 0 incidents!
	var tenantID, adminID string
	_ = s.DB.QueryRow(`SELECT id FROM tenants LIMIT 1`).Scan(&tenantID)
	_ = s.DB.QueryRow(`SELECT id FROM members WHERE tenant=$1 AND role='admin' LIMIT 1`, tenantID).Scan(&adminID)
	incidents, err := s.Ledger().Reconcile(context.Background())
	if err != nil || incidents != 0 {
		t.Fatalf("expected metering_only ledger Reconcile 0 incidents, err=%v incidents=%d", err, incidents)
	}
	var amt int64
	_ = s.DB.QueryRow(`SELECT amount FROM usage_requests WHERE id=$1`, reqID).Scan(&amt)
	if amt <= 0 {
		t.Fatalf("expected metered actual cost > 0, got %d", amt)
	}

	// Now set a tiny explicit member cap and verify it IS enforced even in metering_only mode!
	portalJSON(t, adminClient, h.URL, csrf, "PATCH", "/api/v1/tenant/members/"+adminID+"/budget", map[string]any{
		"limit_micro": 100,
	}, 200, nil)
	req2, _ := http.NewRequest("POST", h.URL+"/v1/chat/completions", bytes.NewReader(callBody))
	req2.Header.Set("Authorization", "Bearer "+modelToken)
	req2.Header.Set("Content-Type", "application/json")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != 402 {
		t.Fatalf("expected explicit member cap to return 402 in metering_only mode, got %d", resp2.StatusCode)
	}
}

func TestWave1C_Sub2APIAnalyticsMemberProvenanceAndInlineQuotaSlider(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "a_01", "object": "chat.completion", "model": "deepseek-chat",
			"choices": []map[string]any{{"index": 0, "finish_reason": "stop", "message": map[string]string{"role": "assistant", "content": "hi"}}},
			"usage": map[string]any{
				"prompt_tokens":               2000,
				"completion_tokens":           400,
				"total_tokens":                2400,
				"cache_creation_input_tokens": 500,
				"prompt_tokens_details":       map[string]int64{"cached_tokens": 800},
			},
		})
	}))
	defer upstream.Close()

	s, h, adminClient, csrf, modelToken := setupSelfHostedTestEnv(t, 500_000_000)

	// Create active 0-usage hire directly via invite with password
	hireCode := protocol.Token()
	var hireResp struct {
		MemberID string `json:"member_id"`
	}
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/preview/invites", map[string]any{
		"name":     "零用量新员工",
		"username": "newhire01",
		"password": hireCode,
		"role":     "member",
	}, 201, &hireResp)
	hireClient, hireCSRF := loginPortalAccount(t, h.URL, "newhire01", hireCode)

	// Configure DeepSeek official channel
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":             "deepseek-chat",
		"provider_type":           "deepseek",
		"protocol":                "chat_completions",
		"upstream_base_url":       upstream.URL + "/v1",
		"channel_group":           "核心模型组",
		"source_kind":             "official",
		"input_price_cny_per_1m":  "2.00",
		"cached_price_cny_per_1m": "0.50",
		"output_price_cny_per_1m": "8.00",
	}, 201, nil)

	// Admin executes 1 request
	callBody, _ := json.Marshal(map[string]any{
		"model":    "deepseek-chat",
		"messages": []map[string]string{{"role": "user", "content": "analytics check"}},
	})
	req, _ := http.NewRequest("POST", h.URL+"/v1/chat/completions", bytes.NewReader(callBody))
	req.Header.Set("Authorization", "Bearer "+modelToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	// Frictionless inline quota slider: omit If-Match, Idempotency-Key, reason, applies_to!
	var sliderResp periodBudget
	portalJSON(t, adminClient, h.URL, csrf, "PATCH", "/api/v1/tenant/members/"+hireResp.MemberID+"/budget", map[string]any{
		"limit_micro": 50_000_000,
	}, 200, &sliderResp)
	if sliderResp.Limit == nil || *sliderResp.Limit != "50000000" || sliderResp.PoolSummary == nil || sliderResp.PoolSummary.AllocatedMicro < 50_000_000 {
		t.Fatalf("unexpected inline slider budget response: %+v", sliderResp)
	}

	// Query Sub2API-parity tenant analytics (24h, hour)
	var out struct {
		Range       string                     `json:"range"`
		Granularity string                     `json:"granularity"`
		Totals      analyticsTotals            `json:"totals"`
		TimeSeries  []analyticsTimeSeriesPoint `json:"time_series"`
		ByModel     []analyticsModelItem       `json:"by_model"`
		ByGroup     []analyticsGroupItem       `json:"by_group"`
		ByEndpoint  []analyticsEndpointItem    `json:"by_endpoint"`
		ByMember    []analyticsMemberItem      `json:"by_member"`
		PoolSummary analyticsPoolSummary       `json:"pool_summary"`
	}
	portalJSON(t, adminClient, h.URL, csrf, "GET", "/api/v1/tenant/usage/analytics?range=24h&granularity=hour", nil, 200, &out)
	if out.Range != "24h" || out.Granularity != "hour" || len(out.TimeSeries) < 24 {
		t.Fatalf("unexpected window/series: range=%s gran=%s len=%d", out.Range, out.Granularity, len(out.TimeSeries))
	}
	if out.Totals.Requests != 1 || out.Totals.CacheReadTokens != 800 || out.Totals.CacheCreationTokens != 500 || out.Totals.CacheHitRate <= 0 {
		t.Fatalf("unexpected totals: %+v", out.Totals)
	}
	if len(out.ByModel) != 1 || out.ByModel[0].Model != "deepseek-chat" {
		t.Fatalf("unexpected by_model: %+v", out.ByModel)
	}
	if len(out.ByGroup) != 1 || out.ByGroup[0].GroupName != "核心模型组" {
		t.Fatalf("unexpected by_group: %+v", out.ByGroup)
	}
	if len(out.ByEndpoint) != 1 || out.ByEndpoint[0].Endpoint != "/v1/chat/completions" {
		t.Fatalf("unexpected by_endpoint: %+v", out.ByEndpoint)
	}
	// Verify ALL active members appear in by_member (both admin with provenance AND 0-usage new hire!)
	var sawAdmin, sawZeroHire bool
	for _, m := range out.ByMember {
		if m.MemberID == hireResp.MemberID {
			sawZeroHire = true
			if m.Requests != 0 || m.LimitMicro != 50_000_000 {
				t.Fatalf("unexpected 0-usage hire entry: %+v", m)
			}
		} else if m.Requests == 1 {
			sawAdmin = true
			if !slices.Contains(m.ModelsUsed, "deepseek-chat") || !slices.Contains(m.ChannelSources, "DeepSeek · 官方渠道") {
				t.Fatalf("expected member provenance DeepSeek · 官方渠道, got models=%v sources=%v", m.ModelsUsed, m.ChannelSources)
			}
		}
	}
	if !sawAdmin || !sawZeroHire {
		t.Fatalf("expected both active admin and 0-usage hire in by_member, got %+v", out.ByMember)
	}
	if out.PoolSummary.AllocatedMicro < 50_000_000 {
		t.Fatalf("expected pool_summary.allocated_micro >= 50000000, got %+v", out.PoolSummary)
	}

	// Verify regular member self-analytics GET /api/v1/usage/analytics sees ONLY own (0) usage, and gets 403 on tenant endpoint
	var selfOut struct {
		Totals   analyticsTotals       `json:"totals"`
		ByMember []analyticsMemberItem `json:"by_member"`
	}
	portalJSON(t, hireClient, h.URL, hireCSRF, "GET", "/api/v1/usage/analytics?range=24h", nil, 200, &selfOut)
	if selfOut.Totals.Requests != 0 || len(selfOut.ByMember) != 1 || selfOut.ByMember[0].MemberID != hireResp.MemberID {
		t.Fatalf("expected self analytics scoped to hire only, got %+v", selfOut)
	}
	portalJSON(t, hireClient, h.URL, hireCSRF, "GET", "/api/v1/tenant/usage/analytics", nil, 403, nil)
	_ = s
}

func TestWave1C_OpsRoleChannelTelemetryEventsResetDrainAndProviders(t *testing.T) {
	// Mock Ollama + OpenAI provider server
	ollamaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"models": []map[string]any{
					{"name": "qwen3:14b", "model": "qwen3:14b"},
					{"name": "llama3.3:70b", "model": "llama3.3:70b"},
				},
			})
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "ol1", "object": "chat.completion", "model": "qwen3:14b",
				"choices": []map[string]any{{"index": 0, "finish_reason": "stop", "message": map[string]string{"role": "assistant", "content": "local ok"}}},
				"usage":   map[string]int64{"prompt_tokens": 20, "completion_tokens": 10, "total_tokens": 30},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ollamaSrv.Close()

	s, h, adminClient, csrf, modelToken := setupSelfHostedTestEnv(t, 500_000_000)

	// 1. Invite member with dedicated "ops" role
	opsCode := protocol.Token()
	var opsInvite struct {
		MemberID string `json:"member_id"`
	}
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/preview/invites", map[string]any{
		"name":     "网关运维员",
		"username": "ops01",
		"password": opsCode,
		"role":     "ops",
	}, 201, &opsInvite)
	opsClient, opsCSRF := loginPortalAccount(t, h.URL, "ops01", opsCode)

	// Also verify PATCH /api/v1/tenant/members/{id} supports changing role to "ops"
	regCode := protocol.Token()
	var regInvite struct {
		MemberID string `json:"member_id"`
	}
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/preview/invites", map[string]any{
		"name":     "待晋升成员",
		"username": "promote01",
		"password": regCode,
		"role":     "member",
	}, 201, &regInvite)
	var updOut map[string]any
	portalJSON(t, adminClient, h.URL, csrf, "PATCH", "/api/v1/tenant/members/"+regInvite.MemberID, map[string]any{
		"role": "ops",
	}, 200, &updOut)
	if updOut["role"] != "ops" {
		t.Fatalf("expected role update to ops, got %+v", updOut)
	}

	// Verify ops role is blocked from org/member/wallet admin endpoints
	portalJSON(t, opsClient, h.URL, opsCSRF, "GET", "/api/v1/tenant/members", nil, 403, nil)
	portalJSON(t, opsClient, h.URL, opsCSRF, "GET", "/api/v1/tenant/wallet", nil, 403, nil)
	// Verify ops role CAN access tenant usage analytics & ops APIs
	portalJSON(t, opsClient, h.URL, opsCSRF, "GET", "/api/v1/tenant/usage/analytics?range=24h", nil, 200, nil)

	// Only administrators can create or bind providers. Ops can preview discovery.
	const providers = "/api/v1/tenant/model-providers"
	const channels = "/api/v1/tenant/model-channels"
	opsCall := func(method, path string, input any, status int) {
		t.Helper()
		portalJSON(t, opsClient, h.URL, opsCSRF, method, path, input, status, nil)
	}
	for _, path := range []string{providers, channels, channels + "/batch"} {
		opsCall("POST", path, map[string]any{}, 403)
	}
	var prov modelProviderView
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-providers", map[string]any{
		"name":          "本地 Ollama 集群",
		"provider_type": "ollama",
		"base_url":      ollamaSrv.URL + "/v1",
		"auth_mode":     "none",
	}, 201, &prov)
	if prov.SourceKind != "local" {
		t.Fatalf("expected local source_kind for ollama provider, got %q", prov.SourceKind)
	}

	p := providers + "/" + prov.ID
	opsCall("GET", providers, nil, 200)
	opsCall("DELETE", p, nil, 403)
	opsCall("POST", p+"/sync-models", map[string]bool{"dry_run": false}, 403)
	opsCall("POST", p+"/sync-models", map[string]bool{"dry_run": true}, 200)
	for _, field := range []string{"api_key", "base_url", "proxy_url", "auth_mode"} {
		opsCall("PATCH", p, map[string]string{field: ""}, 403)
	}
	opsCall("PATCH", p, map[string]any{"custom_headers": map[string]string{}}, 403)
	opsCall("PATCH", p, map[string]any{"enabled": true, "timeout_ms": 15000}, 200)
	var syncOut struct {
		Created int                `json:"created"`
		Items   []modelChannelView `json:"items"`
	}
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-providers/"+prov.ID+"/sync-models", map[string]any{
		"channel_group": "本地推理",
	}, 200, &syncOut)
	if syncOut.Created != 2 {
		t.Fatalf("expected 2 synced Ollama models from /api/tags, got %+v", syncOut)
	}

	// Update provider key -> verify cascade updates bound channels!
	portalJSON(t, adminClient, h.URL, csrf, "PATCH", "/api/v1/tenant/model-providers/"+prov.ID, map[string]any{
		"api_key":   "sk-rotated-local-1234",
		"auth_mode": "bearer",
	}, 200, &prov)
	if !prov.HasAPIKey {
		t.Fatalf("expected provider HasAPIKey=true after update")
	}

	// Find qwen3:14b channel ID
	var qwenChID string
	for _, ch := range syncOut.Items {
		if ch.PublicName == "qwen3:14b" {
			qwenChID = ch.ID
		}
	}
	if qwenChID == "" {
		t.Fatalf("qwen3:14b channel missing from sync output")
	}

	ch := channels + "/" + qwenChID
	opsCall("GET", channels, nil, 200)
	opsCall("DELETE", ch, nil, 403)
	for _, field := range []string{"api_key", "upstream_base_url", "proxy_url", "price_version", "input_cny_per_million"} {
		opsCall("PATCH", ch, map[string]string{field: ""}, 403)
	}
	opsCall("PATCH", ch, map[string]bool{"auto_grant": false}, 403)
	opsCall("PATCH", ch, map[string]any{"custom_headers": map[string]string{}}, 403)
	opsCall("PATCH", ch, map[string]any{"enabled": true, "priority": 2, "weight": 10}, 200)
	opsCall("POST", ch+"/test", map[string]any{}, 200)
	opsCall("POST", channels+"/probe", map[string]string{"channel_id": qwenChID, "upstream_url": ollamaSrv.URL + "/v1"}, 200)
	// 3. Test Ops Drain -> gateway returns 503 CHANNEL_DRAINED -> Undrain -> gateway returns 200!
	var drainOut map[string]any
	portalJSON(t, opsClient, h.URL, opsCSRF, "POST", "/api/v1/ops/channels/"+qwenChID+"/drain", map[string]any{"drained": true}, 200, &drainOut)
	if drainOut["circuit_state"] != "draining" || drainOut["drained"] != true {
		t.Fatalf("unexpected drain response: %+v", drainOut)
	}

	chatBody, _ := json.Marshal(map[string]any{"model": "qwen3:14b", "messages": []map[string]string{{"role": "user", "content": "hi"}}})
	dReq, _ := http.NewRequest("POST", h.URL+"/v1/chat/completions", bytes.NewReader(chatBody))
	dReq.Header.Set("Authorization", "Bearer "+modelToken)
	dReq.Header.Set("Content-Type", "application/json")
	dRes, err := http.DefaultClient.Do(dReq)
	if err != nil {
		t.Fatal(err)
	}
	dRes.Body.Close()
	if dRes.StatusCode != 503 {
		t.Fatalf("expected 503 CHANNEL_DRAINED when only channel is drained, got %d", dRes.StatusCode)
	}

	// Undrain & verify 200 + live ops status + events!
	portalJSON(t, opsClient, h.URL, opsCSRF, "POST", "/api/v1/ops/channels/"+qwenChID+"/drain", map[string]any{"drained": false}, 200, nil)
	okReq, _ := http.NewRequest("POST", h.URL+"/v1/chat/completions", bytes.NewReader(chatBody))
	okReq.Header.Set("Authorization", "Bearer "+modelToken)
	okReq.Header.Set("Content-Type", "application/json")
	okRes, err := http.DefaultClient.Do(okReq)
	if err != nil {
		t.Fatal(err)
	}
	okRes.Body.Close()
	if okRes.StatusCode != 200 {
		t.Fatalf("expected 200 after undrain, got %d", okRes.StatusCode)
	}

	// Force cooldown then reset via ops endpoint
	_, _ = s.DB.Exec(`UPDATE dynamic_model_channels SET cooldown_until=$1, consecutive_failures=3 WHERE id=$2`, time.Now().Unix()+120, qwenChID)
	var resetOut map[string]any
	portalJSON(t, opsClient, h.URL, opsCSRF, "POST", "/api/v1/ops/channels/"+qwenChID+"/reset-cooldown", map[string]any{}, 200, &resetOut)
	if resetOut["circuit_state"] != "closed" || resetOut["healthy"] != true {
		t.Fatalf("unexpected reset-cooldown response: %+v", resetOut)
	}

	// Query GET /api/v1/ops/channels/status and GET /api/v1/ops/events
	var opsStatus struct {
		Summary opsChannelsSummary       `json:"summary"`
		Items   []opsChannelStatusItem   `json:"items"`
		Groups  []opsChannelGroupSummary `json:"groups"`
	}
	portalJSON(t, opsClient, h.URL, opsCSRF, "GET", "/api/v1/ops/channels/status", nil, 200, &opsStatus)
	if opsStatus.Summary.TotalChannels != 2 || opsStatus.Summary.HealthyChannels != 2 || len(opsStatus.Groups) != 2 {
		t.Fatalf("unexpected ops channels status: %+v", opsStatus.Summary)
	}
	var sawQwenTelemetry bool
	for _, it := range opsStatus.Items {
		if it.ID == qwenChID {
			if it.Requests1h >= 1 && len(it.Uptime24h) == 24 && it.ProviderName == "本地 Ollama 集群" {
				sawQwenTelemetry = true
			}
		}
	}
	if !sawQwenTelemetry {
		t.Fatalf("expected live 1h requests + 24h uptime strips + provider_name on qwen channel, got %+v", opsStatus.Items)
	}

	var opsEvs struct {
		Items []opsChannelEventView `json:"items"`
	}
	portalJSON(t, opsClient, h.URL, opsCSRF, "GET", "/api/v1/ops/events?channel_id="+qwenChID, nil, 200, &opsEvs)
	if len(opsEvs.Items) < 3 {
		t.Fatalf("expected drain/undrain/manual_reset events, got %+v", opsEvs.Items)
	}
}

func TestWave1C_OfficeConnectorsAndOnboardingStatus(t *testing.T) {
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(405) // standard MCP streamable_http bare GET response
	}))
	defer mcpSrv.Close()

	modelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "ob1", "object": "chat.completion", "model": "deepseek-chat",
			"choices": []map[string]any{{"index": 0, "finish_reason": "stop", "message": map[string]string{"role": "assistant", "content": "hi"}}},
			"usage":   map[string]int64{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
		})
	}))
	defer modelSrv.Close()

	_, h, adminClient, csrf, _ := setupSelfHostedTestEnv(t, 500_000_000)

	// Create a fresh member with no devices yet
	memCode := protocol.Token()
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/preview/invites", map[string]any{
		"name":     "新成员",
		"username": "alice_ob",
		"password": memCode,
		"role":     "member",
	}, 201, nil)
	memClient, memCSRF := loginPortalAccount(t, h.URL, "alice_ob", memCode)

	// 1. Admin creates DingTalk CLI preset connector + remote MCP connector & tests both
	var dingConn connectorView
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/connectors", map[string]any{
		"preset": "dingtalk_cli",
	}, 201, &dingConn)
	if dingConn.Kind != "cli_tool" || dingConn.AuthMode != "per_user" || dingConn.Command != "dws" || dingConn.Slug != "dingtalk-cli" {
		t.Fatalf("unexpected dingtalk_cli preset defaults: %+v", dingConn)
	}
	var cliTest map[string]any
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/connectors/"+dingConn.ID+"/test", map[string]any{}, 200, &cliTest)
	if cliTest["ok"] != true {
		t.Fatalf("expected cli_tool test ok=true, got %+v", cliTest)
	}

	var httpConn connectorView
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/connectors", map[string]any{
		"slug":         "internal-mcp",
		"name":         "内部业务 MCP",
		"transport":    "streamable_http",
		"endpoint_url": mcpSrv.URL + "/mcp",
	}, 201, &httpConn)
	var httpTest map[string]any
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/connectors/"+httpConn.ID+"/test", map[string]any{}, 200, &httpTest)
	if httpTest["ok"] != true || httpTest["http_status"].(float64) != 405 {
		t.Fatalf("expected HTTP MCP 405 reachability ok=true, got %+v", httpTest)
	}

	// 2. Check member onboarding-status BEFORE any model/key/request/connector
	var ob0 onboardingStatusView
	portalJSON(t, memClient, h.URL, memCSRF, "GET", "/api/v1/me/onboarding-status", nil, 200, &ob0)
	if ob0.ModelsAvailable || ob0.KeyOrClientConnected || ob0.FirstRequestSettled || ob0.ConnectorReady || ob0.Ready {
		t.Fatalf("expected empty onboarding status initially, got %+v", ob0)
	}

	// 3. Add a model channel -> models_available becomes true; member creates personal API key -> key_or_client_connected becomes true
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":       "deepseek-chat",
		"protocol":          "chat_completions",
		"upstream_base_url": modelSrv.URL + "/v1",
	}, 201, nil)

	var keyResp struct {
		Token string `json:"token"`
	}
	portalJSON(t, memClient, h.URL, memCSRF, "POST", "/api/v1/me/api-keys", map[string]any{"name": "开发机"}, 201, &keyResp)
	if !strings.HasPrefix(keyResp.Token, "yue_sk_") {
		t.Fatalf("expected yue_sk_ personal key, got %q", keyResp.Token)
	}

	// 4. Member makes first pat:* gateway call
	cBody, _ := json.Marshal(map[string]any{"model": "deepseek-chat", "messages": []map[string]string{{"role": "user", "content": "first"}}})
	cReq, _ := http.NewRequest("POST", h.URL+"/v1/chat/completions", bytes.NewReader(cBody))
	cReq.Header.Set("Authorization", "Bearer "+keyResp.Token)
	cReq.Header.Set("Content-Type", "application/json")
	cRes, err := http.DefaultClient.Do(cReq)
	if err != nil {
		t.Fatal(err)
	}
	cRes.Body.Close()
	if cRes.StatusCode != 200 {
		t.Fatalf("expected 200 with personal API key, got %d", cRes.StatusCode)
	}

	// 5. Desktop client updates connector status using Personal API Key (`PUT /api/v1/client/connector-status`)
	stPayload, _ := json.Marshal(map[string]any{
		"slug":   "dingtalk-cli",
		"status": "ready",
		"detail": "dws v1.2 已登录个人账号",
	})
	stReq, _ := http.NewRequest("PUT", h.URL+"/api/v1/client/connector-status", bytes.NewReader(stPayload))
	stReq.Header.Set("Authorization", "Bearer "+keyResp.Token)
	stReq.Header.Set("Content-Type", "application/json")
	stRes, err := http.DefaultClient.Do(stReq)
	if err != nil {
		t.Fatal(err)
	}
	var stOut struct {
		Items []memberConnectorStatusItem `json:"items"`
	}
	_ = json.NewDecoder(stRes.Body).Decode(&stOut)
	stRes.Body.Close()
	if stRes.StatusCode != 200 || len(stOut.Items) != 2 {
		t.Fatalf("expected 200 and 2 connectors from PUT connector-status, status=%d out=%+v", stRes.StatusCode, stOut)
	}

	// Also verify GET /api/v1/client/connector-status works via Portal cookie
	var portalStOut struct {
		Items []memberConnectorStatusItem `json:"items"`
	}
	portalJSON(t, memClient, h.URL, memCSRF, "GET", "/api/v1/client/connector-status", nil, 200, &portalStOut)
	if len(portalStOut.Items) != 2 {
		t.Fatalf("expected 2 connectors via portal cookie, got %+v", portalStOut.Items)
	}

	// 6. Verify onboarding-status now reports models_available, key_or_client_connected, first_request_settled, connector_ready & ready=true!
	var ob1 onboardingStatusView
	portalJSON(t, memClient, h.URL, memCSRF, "GET", "/api/v1/me/onboarding-status", nil, 200, &ob1)
	if !ob1.ModelsAvailable || !ob1.KeyOrClientConnected || !ob1.FirstRequestSettled || !ob1.ConnectorReady || !ob1.Ready || ob1.StepsCompleted != 4 || ob1.TotalRequests != 1 {
		t.Fatalf("expected 4/5 onboarding steps ready after key+request+connector, got %+v", ob1)
	}
}

func TestOpsChannelsStatusExcludesHalfOpenFromHealthy(t *testing.T) {
	s, h, adminClient, csrf, _ := setupSelfHostedTestEnv(t, 500_000_000)

	createCh := func(publicName, displayName, baseURL string, priority int) string {
		var out struct {
			ID string `json:"id"`
		}
		portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels", map[string]any{
			"public_name":       publicName,
			"display_name":      displayName,
			"protocol":          "chat_completions",
			"upstream_base_url": baseURL,
			"priority":          priority,
			"weight":            100,
		}, 201, &out)
		if out.ID == "" {
			t.Fatalf("expected non-empty channel ID for %s", displayName)
		}
		return out.ID
	}

	_ = createCh("gpt-5", "GPT-5 Primary", "https://primary.example/v1", 1)
	backupID := createCh("gpt-5", "GPT-5 Backup", "https://backup.example/v1", 2)
	_ = createCh("deepseek-chat", "DeepSeek Primary", "https://deepseek.example/v1", 1)

	// Expire cooldown while keeping consecutive_failures > 0 so backup channel is half_open.
	expiredAt := time.Now().Unix() - 10
	if _, err := s.DB.Exec(`UPDATE dynamic_model_channels SET cooldown_until=$1, consecutive_failures=2 WHERE id=$2`, expiredAt, backupID); err != nil {
		t.Fatalf("failed to mark channel half_open: %v", err)
	}

	var status struct {
		Summary opsChannelsSummary       `json:"summary"`
		Items   []opsChannelStatusItem   `json:"items"`
		Groups  []opsChannelGroupSummary `json:"groups"`
	}
	portalJSON(t, adminClient, h.URL, csrf, "GET", "/api/v1/ops/channels/status", nil, 200, &status)

	if status.Summary.TotalChannels != 3 || status.Summary.HealthyChannels != 2 || status.Summary.HalfOpenChannels != 1 || status.Summary.OpenCircuitChannels != 0 {
		t.Fatalf("half_open must increment HalfOpenChannels and NOT HealthyChannels, got summary=%+v", status.Summary)
	}

	var sawBackup bool
	for _, it := range status.Items {
		if it.ID == backupID {
			sawBackup = true
			if it.CircuitState != "half_open" || it.Healthy {
				t.Fatalf("expected backup channel circuit_state=half_open and healthy=false, got state=%q healthy=%v", it.CircuitState, it.Healthy)
			}
		}
	}
	if !sawBackup {
		t.Fatalf("backup channel %s not found in ops status items", backupID)
	}

	var sawGPT5 bool
	for _, g := range status.Groups {
		if g.PublicName == "gpt-5" {
			sawGPT5 = true
			if g.Total != 2 || g.Healthy != 1 {
				t.Fatalf("expected gpt-5 group 1/2 healthy when backup is half_open, got %+v", g)
			}
		}
	}
	if !sawGPT5 {
		t.Fatalf("gpt-5 group missing from ops status groups: %+v", status.Groups)
	}

	// Verify channel list endpoint also reports half_open channel as unhealthy.
	var listOut struct {
		Items []modelChannelView `json:"items"`
	}
	portalJSON(t, adminClient, h.URL, csrf, "GET", "/api/v1/tenant/model-channels", nil, 200, &listOut)
	for _, ch := range listOut.Items {
		if ch.ID == backupID && (ch.CircuitState != "half_open" || ch.Healthy) {
			t.Fatalf("expected model-channels view circuit_state=half_open healthy=false, got state=%q healthy=%v", ch.CircuitState, ch.Healthy)
		}
	}

	// Reset cooldown -> channel returns to closed and healthy counts return to 3/3 and 2/2.
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/ops/channels/"+backupID+"/reset-cooldown", map[string]any{}, 200, nil)
	portalJSON(t, adminClient, h.URL, csrf, "GET", "/api/v1/ops/channels/status", nil, 200, &status)
	if status.Summary.HealthyChannels != 3 || status.Summary.HalfOpenChannels != 0 {
		t.Fatalf("expected 3/3 healthy and 0 half_open after reset, got %+v", status.Summary)
	}
	for _, g := range status.Groups {
		if g.PublicName == "gpt-5" && (g.Total != 2 || g.Healthy != 2) {
			t.Fatalf("expected gpt-5 group 2/2 healthy after reset, got %+v", g)
		}
	}
}
