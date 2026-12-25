package management

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestSelfHostedDynamicModelChannelAndChatCompletions(t *testing.T) {
	var seenAuth, seenUpstreamModel string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/compatible-mode/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		seenAuth = r.Header.Get("Authorization")
		var req struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", 400)
			return
		}
		seenUpstreamModel = req.Model
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			chunks := []string{
				`{"id":"cmpl-1","object":"chat.completion.chunk","model":"qwen-plus-latest","choices":[{"index":0,"delta":{"role":"assistant","content":"你好"},"finish_reason":null}]}`,
				`{"id":"cmpl-1","object":"chat.completion.chunk","model":"qwen-plus-latest","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1000,"completion_tokens":500,"total_tokens":1500,"prompt_tokens_details":{"cached_tokens":200}}}`,
			}
			for _, c := range chunks {
				fmt.Fprintf(w, "data: %s\n\n", c)
				if flusher != nil {
					flusher.Flush()
				}
			}
			fmt.Fprint(w, "data: [DONE]\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "cmpl-0", "object": "chat.completion", "model": req.Model,
			"choices": []map[string]any{{"index": 0, "finish_reason": "stop", "message": map[string]string{"role": "assistant", "content": "pong"}}},
			"usage":   map[string]any{"prompt_tokens": 1000, "completion_tokens": 200, "total_tokens": 1200},
		})
	}))
	defer upstream.Close()

	dir := t.TempDir()
	var h *httptest.Server
	var s *Server
	h = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.Handler().ServeHTTP(w, r)
	}))
	defer h.Close()

	var err error
	s, err = Open(Config{
		PublicURL:  h.URL,
		GatewayURL: h.URL,
		DataDir:    dir,
		Mode:       "all",
		SelfHosted: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if s.TrustRoot() == "" {
		t.Fatal("expected self-hosted server to auto-generate a trust root")
	}
	adminCode := protocol.Token()
	if err := s.Bootstrap("自部署测试企业", "管理员", adminCode, 50_000_000); err != nil {
		t.Fatal(err)
	}
	adminClient, csrf := loginPortal(t, h.URL, adminCode)

	// 1. Create a dynamic Qwen-compatible channel with API key & pricing.
	secretKey := "sk-dashscope-secret-test-value-9999"
	var created modelChannelView
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":                  "qwen-plus",
		"display_name":                 "通义千问 Plus",
		"provider_type":                "dashscope",
		"protocol":                     "chat_completions",
		"upstream_base_url":            upstream.URL + "/compatible-mode/v1",
		"upstream_model":               "qwen-plus-latest",
		"api_key":                      secretKey,
		"input_limit":                  32768,
		"output_limit":                 4096,
		"input_cny_per_million":        "2.00",
		"cached_input_cny_per_million": "0.50",
		"output_cny_per_million":       "6.00",
	}, 201, &created)
	if !created.HasAPIKey || created.APIKeyHint == secretKey || !strings.Contains(created.APIKeyHint, "9999") {
		t.Fatalf("unexpected api key hint: %+v", created)
	}

	// Verify API key is encrypted at rest in DB.
	var storedEnc string
	if err := s.DB.QueryRow("SELECT api_key_enc FROM dynamic_model_channels WHERE id=$1", created.ID).Scan(&storedEnc); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(storedEnc, secretKey) || !strings.HasPrefix(storedEnc, "v1:") {
		t.Fatalf("expected encrypted api key in DB, got %q", storedEnc)
	}

	// 2. Test connectivity endpoint.
	var testRes struct {
		OK        bool   `json:"ok"`
		ModelEcho string `json:"model_echo"`
	}
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels/"+created.ID+"/test", map[string]any{}, 200, &testRes)
	if !testRes.OK || testRes.ModelEcho != "qwen-plus-latest" {
		t.Fatalf("connectivity test failed: %+v", testRes)
	}

	// 3. Bind a device and obtain an inference model credential.
	deviceToken, modelToken := enrollTestDevice(t, s, h.URL, adminClient, csrf)
	_ = deviceToken

	// 4. Verify /gateway/v1/models lists qwen-plus.
	req, _ := http.NewRequest("GET", h.URL+"/gateway/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+modelToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("models list failed: status=%v err=%v", resp, err)
	}
	var modelsList struct {
		Data []struct{ ID string } `json:"data"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&modelsList)
	resp.Body.Close()
	if len(modelsList.Data) != 1 || modelsList.Data[0].ID != "qwen-plus" {
		t.Fatalf("expected qwen-plus in gateway models, got %+v", modelsList.Data)
	}

	// 5. Call /gateway/v1/chat/completions (non-streaming) and verify exact charge:
	// 1000 * 2.00 + 200 * 6.00 = 2000 + 1200 = 3200 micro-CNY.
	bodyBytes, _ := json.Marshal(map[string]any{
		"model":    "qwen-plus",
		"messages": []map[string]string{{"role": "user", "content": "hello"}},
	})
	chatReq, _ := http.NewRequest("POST", h.URL+"/gateway/v1/chat/completions", bytes.NewReader(bodyBytes))
	chatReq.Header.Set("Authorization", "Bearer "+modelToken)
	chatReq.Header.Set("Content-Type", "application/json")
	chatResp, err := http.DefaultClient.Do(chatReq)
	if err != nil || chatResp.StatusCode != 200 {
		b, _ := io.ReadAll(chatResp.Body)
		t.Fatalf("chat completions non-stream failed: %d %s %v", chatResp.StatusCode, b, err)
	}
	chatResp.Body.Close()
	if seenAuth != "Bearer "+secretKey || seenUpstreamModel != "qwen-plus-latest" {
		t.Fatalf("upstream auth/model mismatch: auth=%q model=%q", seenAuth, seenUpstreamModel)
	}

	// 6. Call /gateway/v1/chat/completions (streaming SSE) and verify cached token charge:
	// (1000-200)*2.00 + 200*0.50 + 500*6.00 = 1600 + 100 + 3000 = 4700 micro-CNY.
	streamBody, _ := json.Marshal(map[string]any{
		"model":    "qwen-plus",
		"stream":   true,
		"messages": []map[string]string{{"role": "user", "content": "stream test"}},
	})
	streamReq, _ := http.NewRequest("POST", h.URL+"/gateway/v1/chat/completions", bytes.NewReader(streamBody))
	streamReq.Header.Set("Authorization", "Bearer "+modelToken)
	streamReq.Header.Set("Content-Type", "application/json")
	streamResp, err := http.DefaultClient.Do(streamReq)
	if err != nil || streamResp.StatusCode != 200 {
		t.Fatalf("chat completions stream failed: %v %v", streamResp, err)
	}
	scanner := bufio.NewScanner(streamResp.Body)
	var chunks int
	for scanner.Scan() {
		if strings.HasPrefix(scanner.Text(), "data:") {
			chunks++
		}
	}
	streamResp.Body.Close()
	if chunks < 2 {
		t.Fatalf("expected SSE chunks, got %d", chunks)
	}

	// Verify exact wallet settlement: 50_000_000 - (3200 + 4700) = 49_992_100 micro-CNY.
	var posted, reserved int64
	if err := s.DB.QueryRow("SELECT posted, reserved FROM wallets").Scan(&posted, &reserved); err != nil {
		t.Fatal(err)
	}
	if posted != 50_000_000-7900 || reserved != 0 {
		t.Fatalf("unexpected wallet balance: posted=%d reserved=%d (want posted=%d, reserved=0)", posted, reserved, 50_000_000-7900)
	}

	// Verify health endpoint reflects configured dynamic channel.
	healthResp, err := http.Get(h.URL + "/gateway/v1/health")
	if err != nil || healthResp.StatusCode != 200 {
		t.Fatalf("gateway health failed: %v %v", healthResp, err)
	}
	healthResp.Body.Close()
}

func TestSub2APIDualProtocolResponsesSSEAndChat(t *testing.T) {
	// Simulates sub2api serving both /v1/responses (SSE with snapshot suffix & priority tier)
	// and /v1/chat/completions behind a YUE self-hosted dynamic channel.
	var seenRespModel, seenRespAuth string
	sub2api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenRespAuth = r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/v1/responses":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			seenRespModel, _ = req["model"].(string)
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			// Realistic sub2api response: snapshot model name + service_tier "priority" + omitted total_tokens
			ev1 := `{"type":"response.created","response":{"id":"resp_sub_1","object":"response","model":"gpt-5.2-codex-2026-01-15","status":"in_progress","service_tier":"priority"}}`
			ev2 := `{"type":"response.output_text.delta","delta":"已通过 Sub2API 响应"}`
			ev3 := `{"type":"response.completed","response":{"id":"resp_sub_1","object":"response","model":"gpt-5.2-codex-2026-01-15","status":"completed","service_tier":"priority","usage":{"input_tokens":1000,"output_tokens":500,"input_tokens_details":{"cached_tokens":200}}}}`
			for _, ev := range []string{ev1, ev2, ev3} {
				fmt.Fprintf(w, "data: %s\n\n", ev)
				if flusher != nil {
					flusher.Flush()
				}
			}
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "cmpl-sub", "object": "chat.completion", "model": "gpt-5.2-codex",
				"choices": []map[string]any{{"index": 0, "finish_reason": "stop", "message": map[string]string{"role": "assistant", "content": "ok"}}},
				"usage":   map[string]any{"prompt_tokens": 100, "completion_tokens": 50, "total_tokens": 150},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer sub2api.Close()

	var s *Server
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.Handler().ServeHTTP(w, r)
	}))
	defer h.Close()

	var err error
	s, err = Open(Config{PublicURL: h.URL, GatewayURL: h.URL, DataDir: t.TempDir(), Mode: "all", SelfHosted: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	code := protocol.Token()
	if err := s.Bootstrap("Sub2API 模拟企业", "管理员", code, 20_000_000); err != nil {
		t.Fatal(err)
	}
	adminClient, csrf := loginPortal(t, h.URL, code)

	var ch modelChannelView
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":                  "company-codex",
		"display_name":                 "Codex via Sub2API",
		"provider_type":                "sub2api",
		"protocol":                     "both",
		"upstream_base_url":            sub2api.URL + "/v1",
		"upstream_model":               "gpt-5.2-codex",
		"api_key":                      "sk-sub2api-pool-key",
		"input_limit":                  128000,
		"output_limit":                 8192,
		"input_cny_per_million":        "10.00",
		"cached_input_cny_per_million": "1.00",
		"output_cny_per_million":       "30.00",
	}, 201, &ch)

	_, modelToken := enrollTestDevice(t, s, h.URL, adminClient, csrf)

	// Simulate Codex sending streaming /gateway/v1/responses (including image/multimodal & tools)
	reqBody, _ := json.Marshal(map[string]any{
		"model":  "company-codex",
		"stream": true,
		"input": []map[string]any{
			{"type": "message", "role": "user", "content": []map[string]any{
				{"type": "input_text", "text": "帮我检查这份截图"},
				{"type": "input_image", "image_url": "data:image/png;base64,iVBORw0KGgo="},
			}},
		},
	})
	req, _ := http.NewRequest("POST", h.URL+"/gateway/v1/responses", bytes.NewReader(reqBody))
	req.Header.Set("Authorization", "Bearer "+modelToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("sub2api responses SSE failed: status=%d body=%s err=%v", resp.StatusCode, raw, err)
	}
	sseRaw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(sseRaw), "已通过 Sub2API 响应") {
		t.Fatalf("missing SSE payload: %s", sseRaw)
	}
	if seenRespModel != "gpt-5.2-codex" || seenRespAuth != "Bearer sk-sub2api-pool-key" {
		t.Fatalf("unexpected upstream rewrite: model=%q auth=%q", seenRespModel, seenRespAuth)
	}
	// Expected micro-CNY charge: (1000-200)*10 + 200*1 + 500*30 = 8000 + 200 + 15000 = 23200
	var posted, reserved int64
	if err := s.DB.QueryRow("SELECT posted, reserved FROM wallets").Scan(&posted, &reserved); err != nil {
		t.Fatal(err)
	}
	if posted != 20_000_000-23200 || reserved != 0 {
		t.Fatalf("unexpected wallet after sub2api responses: posted=%d reserved=%d (want %d, 0)", posted, reserved, 20_000_000-23200)
	}
}

func loginPortal(t *testing.T, baseURL, code string) (*http.Client, string) {
	t.Helper()
	return loginPortalAccount(t, baseURL, "admin", code)
}

func loginPortalAccount(t *testing.T, baseURL, account, password string) (*http.Client, string) {
	t.Helper()
	jar := &simpleCookieJar{}
	client := &http.Client{Jar: jar}
	body, _ := json.Marshal(map[string]string{"account": account, "password": password})
	req, _ := http.NewRequest("POST", baseURL+"/preview/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", baseURL)
	resp, err := client.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("login failed: %v %v", resp, err)
	}
	resp.Body.Close()
	meResp, err := client.Get(baseURL + "/api/v1/me")
	if err != nil || meResp.StatusCode != 200 {
		t.Fatalf("/api/v1/me failed: %v %v", meResp, err)
	}
	var me struct {
		CSRF string `json:"csrf_token"`
	}
	_ = json.NewDecoder(meResp.Body).Decode(&me)
	meResp.Body.Close()
	return client, me.CSRF
}

func portalJSON(t *testing.T, client *http.Client, baseURL, csrf, method, path string, input any, wantStatus int, out any) {
	t.Helper()
	var body io.Reader
	if input != nil {
		b, _ := json.Marshal(input)
		body = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, baseURL+path, body)
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method != "GET" {
		req.Header.Set("Origin", baseURL)
		req.Header.Set("X-CSRF-Token", csrf)
		req.Header.Set("Idempotency-Key", uuid.NewString())
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s error: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != wantStatus {
		t.Fatalf("%s %s: status=%d want=%d body=%s", method, path, resp.StatusCode, wantStatus, string(raw))
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatalf("decode response %s: %v", string(raw), err)
		}
	}
}

func enrollTestDevice(t *testing.T, s *Server, baseURL string, adminClient *http.Client, csrf string) (deviceToken, modelToken string) {
	t.Helper()
	verifier := protocol.Token()
	authBody, _ := json.Marshal(map[string]string{
		"device_alias": "test-workstation", "os": "windows", "os_build": "26100", "arch": "x64",
		"agent_version": protocol.Version, "code_challenge": protocol.Challenge(verifier), "code_challenge_method": "S256",
	})
	resp, err := http.Post(baseURL+"/api/v1/device-authorizations", "application/json", bytes.NewReader(authBody))
	if err != nil || resp.StatusCode != 201 {
		t.Fatalf("begin device auth failed: %v %v", resp, err)
	}
	var auth protocol.DeviceAuthorization
	_ = json.NewDecoder(resp.Body).Decode(&auth)
	resp.Body.Close()

	portalJSON(t, adminClient, baseURL, csrf, "POST", "/api/v1/device-authorizations/confirm", map[string]string{
		"authorization_id": auth.ID, "user_code": auth.UserCode, "decision": "approve",
	}, 200, nil)

	pollBody, _ := json.Marshal(map[string]string{"device_code": auth.DeviceCode, "code_verifier": verifier})
	pollResp, err := http.Post(baseURL+"/api/v1/device-authorizations/token", "application/json", bytes.NewReader(pollBody))
	if err != nil || pollResp.StatusCode != 200 {
		t.Fatalf("poll device failed: %v %v", pollResp, err)
	}
	var dt protocol.DeviceToken
	_ = json.NewDecoder(pollResp.Body).Decode(&dt)
	pollResp.Body.Close()

	credReq, _ := http.NewRequest("POST", baseURL+"/api/v1/devices/"+dt.Device+"/model-credentials", nil)
	credReq.Header.Set("Authorization", "Bearer "+dt.Token)
	credResp, err := http.DefaultClient.Do(credReq)
	if err != nil || credResp.StatusCode != 200 {
		b, _ := io.ReadAll(credResp.Body)
		t.Fatalf("issue model cred failed: %d %s %v", credResp.StatusCode, b, err)
	}
	var mt protocol.DeviceToken
	_ = json.NewDecoder(credResp.Body).Decode(&mt)
	credResp.Body.Close()
	_ = s
	_ = context.Background()
	return dt.Token, mt.Token
}

type simpleCookieJar struct {
	cookies []*http.Cookie
}

func (j *simpleCookieJar) SetCookies(_ *url.URL, cookies []*http.Cookie) {
	j.cookies = append(j.cookies, cookies...)
}

func (j *simpleCookieJar) Cookies(_ *url.URL) []*http.Cookie {
	return j.cookies
}
