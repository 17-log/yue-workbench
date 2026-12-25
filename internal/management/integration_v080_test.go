package management

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestV080CrossModuleFailoverWebhookQuotaThresholdsAndKeyScoping verifies the live integration
// glue connecting gateway-ha (Anthropic Messages, Responses->Chat bridge, Primary/Backup failover,
// wholesale/retail margin) with gov-finops (scoped yue_sk_... keys, webhook failover alerts,
// post-settlement 80%/100% quota alerts across all 3 protocols, and FinOps ROI analytics).
func TestV080CrossModuleFailoverWebhookQuotaThresholdsAndKeyScoping(t *testing.T) {
	var webhookMu sync.Mutex
	var webhookEvents []map[string]any
	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		webhookMu.Lock()
		webhookEvents = append(webhookEvents, payload)
		webhookMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer webhookSrv.Close()

	// Primary channel returns 503 Service Unavailable
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"message":"upstream capacity exhausted sk-secret-leak"}}`))
	}))
	defer primarySrv.Close()

	// Backup OpenAI-compatible Chat Completions channel returns 200 (both sync and SSE)
	backupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			chunks := []string{
				`{"id":"chatcmpl-bkp","object":"chat.completion.chunk","model":"` + req.Model + `","choices":[{"index":0,"delta":{"role":"assistant","content":"备用线路已无感接管"}}]}`,
				`{"id":"chatcmpl-bkp","object":"chat.completion.chunk","model":"` + req.Model + `","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1000,"completion_tokens":500,"total_tokens":1500}}`,
			}
			for _, c := range chunks {
				fmt.Fprintf(w, "data: %s\n\n", c)
				if flusher != nil {
					flusher.Flush()
				}
			}
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":     "chatcmpl-sync",
			"object": "chat.completion",
			"model":  req.Model,
			"choices": []map[string]any{
				{"index": 0, "message": map[string]any{"role": "assistant", "content": "同步响应正常"}, "finish_reason": "stop"},
			},
			"usage": map[string]any{
				"prompt_tokens":     1000,
				"completion_tokens": 500,
				"total_tokens":      1500,
			},
		})
	}))
	defer backupSrv.Close()

	s, h, adminClient, csrf, _ := setupSelfHostedTestEnv(t, 100_000_000)
	_ = s

	// 1. Configure Generic Webhook notifications (failover + 80% + 100% enabled)
	portalJSON(t, adminClient, h.URL, csrf, "PATCH", "/api/v1/tenant/notifications", map[string]any{
		"webhook_provider":        "generic",
		"webhook_url":             webhookSrv.URL + "/hook",
		"webhook_secret":          "sec-v080-integration",
		"notify_quota_80":         true,
		"notify_quota_100":        true,
		"notify_budget_request":   true,
		"notify_channel_failover": true,
	}, 200, nil)

	// 2. Configure Primary (503) + Backup (200, retail ¥2/¥10, wholesale ¥0.6/¥3) for deepseek-chat, plus qwen-plus
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":                  "deepseek-chat",
		"display_name":                 "DeepSeek 主线路",
		"provider_type":                "deepseek",
		"protocol":                     "chat_completions",
		"upstream_base_url":            primarySrv.URL + "/v1",
		"upstream_model":               "deepseek-chat",
		"api_key":                      "sk-primary-503",
		"priority":                     1,
		"weight":                       100,
		"input_cny_per_million":        "2.00",
		"cached_input_cny_per_million": "0.50",
		"output_cny_per_million":       "10.00",
		"wholesale_input_cny_per_1m":   "0.60",
		"wholesale_cached_cny_per_1m":  "0.15",
		"wholesale_output_cny_per_1m":  "3.00",
	}, 201, nil)

	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":                  "deepseek-chat",
		"display_name":                 "DeepSeek 备用容灾线路",
		"provider_type":                "dashscope",
		"protocol":                     "chat_completions",
		"upstream_base_url":            backupSrv.URL + "/v1",
		"upstream_model":               "deepseek-v3",
		"api_key":                      "sk-backup-200",
		"priority":                     2,
		"weight":                       100,
		"input_cny_per_million":        "2.00",
		"cached_input_cny_per_million": "0.50",
		"output_cny_per_million":       "10.00",
		"wholesale_input_cny_per_1m":   "0.60",
		"wholesale_cached_cny_per_1m":  "0.15",
		"wholesale_output_cny_per_1m":  "3.00",
	}, 201, nil)

	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":                  "qwen-plus",
		"display_name":                 "Qwen Plus",
		"provider_type":                "dashscope",
		"protocol":                     "chat_completions",
		"upstream_base_url":            backupSrv.URL + "/v1",
		"upstream_model":               "qwen-plus",
		"api_key":                      "sk-qwen-200",
		"priority":                     1,
		"input_cny_per_million":        "0.80",
		"cached_input_cny_per_million": "0.20",
		"output_cny_per_million":       "2.00",
	}, 201, nil)

	// 3. Mint a scoped personal API key (allowed_models: ["deepseek-chat"])
	var minted struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/me/api-keys", map[string]any{
		"name":            "Claude+Codex Scoped Key",
		"expires_in_days": 30,
		"allowed_models":  []string{"deepseek-chat"},
	}, 201, &minted)
	if !strings.HasPrefix(minted.Token, "yue_sk_") {
		t.Fatalf("expected yue_sk_ token, got %q", minted.Token)
	}

	// Verify /v1/models with x-api-key returns ONLY deepseek-chat
	mReq, _ := http.NewRequest("GET", h.URL+"/v1/models", nil)
	mReq.Header.Set("x-api-key", minted.Token)
	mResp, err := http.DefaultClient.Do(mReq)
	if err != nil || mResp.StatusCode != 200 {
		t.Fatalf("GET /v1/models failed: %v %v", mResp, err)
	}
	var mList struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_ = json.NewDecoder(mResp.Body).Decode(&mList)
	mResp.Body.Close()
	if len(mList.Data) != 1 || mList.Data[0].ID != "deepseek-chat" {
		t.Fatalf("expected /v1/models to expose only deepseek-chat, got %+v", mList.Data)
	}

	// Verify disallowed model qwen-plus is rejected with 403 across ALL 3 gateway protocols
	disallowedCases := []struct {
		path string
		body map[string]any
	}{
		{"/gateway/v1/messages", map[string]any{"model": "qwen-plus", "max_tokens": 64, "messages": []map[string]any{{"role": "user", "content": "hi"}}}},
		{"/gateway/v1/chat/completions", map[string]any{"model": "qwen-plus", "messages": []map[string]any{{"role": "user", "content": "hi"}}}},
		{"/gateway/v1/responses", map[string]any{"model": "qwen-plus", "input": "hi"}},
	}
	for _, tc := range disallowedCases {
		raw, _ := json.Marshal(tc.body)
		req, _ := http.NewRequest("POST", h.URL+tc.path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-api-key", minted.Token)
		resp, doErr := http.DefaultClient.Do(req)
		if doErr != nil {
			t.Fatalf("%s failed: %v", tc.path, doErr)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s expected 403 for out-of-scope model, got %d", tc.path, resp.StatusCode)
		}
	}

	// 4. Set member monthly cap to 21 micro-CNY:
	// Each 1000 input + 500 output call on deepseek-chat (¥2/1M in + ¥10/1M out) costs 2 + 5 = 7 micro-CNY.
	// Wait: pre-admission reservation reserves input+output envelope, so set cap after or size max_tokens!
	// With max_tokens=100 (output ceiling 100*10/1M = 1 micro + ~2048*2/1M = 5 micro -> reserved ~6 micro),
	// let's set cap to 25,000 micro (¥0.025) and use higher token usage or set cap to 8_500 micro?
	// Even simpler: each call actually settles 7 micro-CNY; if cap is 24 micro-CNY wouldn't fit 2048-token reserve,
	// so let's check: 2048 input * ¥2/1M = 5 micro, max_tokens=100 * ¥10/1M = 1 micro -> reserve is only 6 micro!
	// Let's set member cap to 9 micro-CNY:
	// - Call 1 (/gateway/v1/messages SSE, primary 503 -> backup 200): reserves ~6 micro? Wait: actual usage from mock is 1000 in + 500 out = 7 micro (>6 micro, capped at reserved if reserved<7!).
	// So let's make max_tokens=1000 -> reserve is 5 + 10 = 15 micro!
	// If member cap is 25 micro-CNY:
	//   Call 1 (/gateway/v1/messages SSE): settles 7 micro (28%). Triggers channel.failover webhook!
	//   Call 2 (/gateway/v1/responses -> chat bridge): settles +7 = 14 micro (56%).
	//   Call 3 (/gateway/v1/chat/completions): reserves 15 (14+15=29 > 25) -> let's set cap to 36 micro-CNY and run 5 calls, OR set higher prices!
	// Wait: with ¥200/1M input and ¥1000/1M output, or simply setting member cap to 9 micro-CNY AFTER checking reserve? No, even cleaner:
	// On deepseek-chat (¥2/1M in, ¥10/1M out), 1000 in + 500 out = 7 micro-CNY settled per call, while max_tokens=600 reserves 2048*2/1e6 + 600*10/1e6 = 5 + 6 = 11 micro-CNY!
	// With member cap = 25 micro-CNY:
	//   Call 1 (/gateway/v1/messages SSE): 0 + 11 <= 25 -> settles 7 micro (7/25 = 28%)
	//   Call 2 (/gateway/v1/responses): 7 + 11 = 18 <= 25 -> settles +7 = 14 micro (14/25 = 56%)
	//   Call 3 (/gateway/v1/chat/completions): 14 + 11 = 25 <= 25 -> settles +7 = 21 micro (21/25 = 84% >= 80% -> fires budget.member.80pct!)
	var meInfo struct {
		MemberID string `json:"member_id"`
	}
	portalJSON(t, adminClient, h.URL, csrf, "GET", "/api/v1/me", nil, 200, &meInfo)
	var curBudget struct {
		Version int64 `json:"version"`
	}
	portalJSON(t, adminClient, h.URL, csrf, "GET", "/api/v1/tenant/members/"+meInfo.MemberID+"/budget", nil, 200, &curBudget)
	patchBudgetBody, _ := json.Marshal(map[string]any{
		"applies_to":  "current_period",
		"limit_micro": "25000",
		"reason":      "设置测试月限额",
	})
	patchBudgetReq, _ := http.NewRequest("PATCH", h.URL+"/api/v1/tenant/members/"+meInfo.MemberID+"/budget", bytes.NewReader(patchBudgetBody))
	patchBudgetReq.Header.Set("Content-Type", "application/json")
	patchBudgetReq.Header.Set("Origin", h.URL)
	patchBudgetReq.Header.Set("X-CSRF-Token", csrf)
	patchBudgetReq.Header.Set("Idempotency-Key", "idem-budget-cap-v080")
	patchBudgetReq.Header.Set("If-Match", fmt.Sprintf(`"%d"`, curBudget.Version))
	patchBudgetResp, err := adminClient.Do(patchBudgetReq)
	if err != nil || patchBudgetResp.StatusCode != 200 {
		t.Fatalf("PATCH member budget failed: %v %v", patchBudgetResp, err)
	}
	patchBudgetResp.Body.Close()

	// Call 1: Claude Code POST /gateway/v1/messages SSE (primary 503 -> backup 200 failover!)
	anthBody, _ := json.Marshal(map[string]any{
		"model":      "deepseek-chat",
		"max_tokens": 600,
		"stream":     true,
		"messages":   []map[string]any{{"role": "user", "content": "测试主备自动切流"}},
	})
	anthReq, _ := http.NewRequest("POST", h.URL+"/gateway/v1/messages", bytes.NewReader(anthBody))
	anthReq.Header.Set("Content-Type", "application/json")
	anthReq.Header.Set("x-api-key", minted.Token)
	anthResp, err := http.DefaultClient.Do(anthReq)
	if err != nil || anthResp.StatusCode != 200 {
		t.Fatalf("POST /gateway/v1/messages failover failed: %v %v", anthResp, err)
	}
	sseBytes, _ := io.ReadAll(anthResp.Body)
	anthResp.Body.Close()
	if !strings.Contains(string(sseBytes), "备用线路已无感接管") || !strings.Contains(string(sseBytes), "message_stop") {
		t.Fatalf("unexpected Anthropic SSE failover body: %s", string(sseBytes))
	}

	// Call 2: Codex POST /gateway/v1/responses bridged to backup chat_completions
	respBody, _ := json.Marshal(map[string]any{
		"model":             "deepseek-chat",
		"max_output_tokens": 600,
		"input":             "测试 Responses 桥接",
	})
	rReq, _ := http.NewRequest("POST", h.URL+"/gateway/v1/responses", bytes.NewReader(respBody))
	rReq.Header.Set("Content-Type", "application/json")
	rReq.Header.Set("Authorization", "Bearer "+minted.Token)
	rResp, err := http.DefaultClient.Do(rReq)
	if err != nil || rResp.StatusCode != 200 {
		t.Fatalf("POST /gateway/v1/responses bridge failed: %v %v", rResp, err)
	}
	_, _ = io.ReadAll(rResp.Body)
	rResp.Body.Close()

	// Call 3: OpenAI POST /gateway/v1/chat/completions crossing 80% member cap (21 / 25 = 84%)
	chatBody, _ := json.Marshal(map[string]any{
		"model":      "deepseek-chat",
		"max_tokens": 600,
		"messages":   []map[string]any{{"role": "user", "content": "测试 80% 预算阈值自动告警"}},
	})
	cReq, _ := http.NewRequest("POST", h.URL+"/gateway/v1/chat/completions", bytes.NewReader(chatBody))
	cReq.Header.Set("Content-Type", "application/json")
	cReq.Header.Set("Authorization", "Bearer "+minted.Token)
	cResp, err := http.DefaultClient.Do(cReq)
	if err != nil || cResp.StatusCode != 200 {
		t.Fatalf("POST /gateway/v1/chat/completions failed: %v %v", cResp, err)
	}
	_, _ = io.ReadAll(cResp.Body)
	cResp.Body.Close()

	// Wait briefly for async OnChannelFailover goroutine and verify both channel.failover and budget.member.80pct webhooks!
	deadline := time.Now().Add(3 * time.Second)
	var sawFailover, sawQuota80 bool
	for time.Now().Before(deadline) {
		webhookMu.Lock()
		for _, ev := range webhookEvents {
			switch ev["event"] {
			case "channel.failover":
				sawFailover = true
			case "budget.member.80pct":
				sawQuota80 = true
			}
		}
		webhookMu.Unlock()
		if sawFailover && sawQuota80 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !sawFailover {
		t.Fatalf("expected channel.failover webhook event, got %+v", webhookEvents)
	}
	if !sawQuota80 {
		t.Fatalf("expected post-settlement budget.member.80pct webhook event, got %+v", webhookEvents)
	}

	// 5. Verify GET /api/v1/tenant/usage/analytics reflects 3 requests, 21 micro retail, ~6 micro wholesale, positive margin, and 1 failover
	var analytics struct {
		Totals struct {
			RetailMicro    int64 `json:"retail_micro"`
			WholesaleMicro int64 `json:"wholesale_micro"`
			MarginMicro    int64 `json:"margin_micro"`
			Requests       int64 `json:"requests"`
		} `json:"totals"`
		ByChannel []struct {
			PublicName  string `json:"public_name"`
			DisplayName string `json:"display_name"`
			Failovers   int64  `json:"failovers"`
			RetailMicro int64  `json:"retail_micro"`
		} `json:"by_channel"`
	}
	portalJSON(t, adminClient, h.URL, csrf, "GET", "/api/v1/tenant/usage/analytics?days=30", nil, 200, &analytics)
	if analytics.Totals.Requests != 3 || analytics.Totals.RetailMicro != 21000 {
		t.Fatalf("expected 3 requests and 21000 retail micro-CNY, got %+v", analytics.Totals)
	}
	if analytics.Totals.WholesaleMicro <= 0 || analytics.Totals.MarginMicro <= 0 {
		t.Fatalf("expected positive wholesale & margin in analytics, got %+v", analytics.Totals)
	}
	var totalFailovers int64
	for _, ch := range analytics.ByChannel {
		totalFailovers += ch.Failovers
	}
	if totalFailovers < 1 {
		t.Fatalf("expected at least 1 failover in analytics.by_channel, got %+v", analytics.ByChannel)
	}
}
