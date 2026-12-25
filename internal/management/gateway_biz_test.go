package management

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func setupSelfHostedTestEnv(t *testing.T, initialCredit int64) (*Server, *httptest.Server, *http.Client, string, string) {
	t.Helper()
	var s *Server
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(h.Close)

	var err error
	s, err = Open(Config{
		PublicURL:  h.URL,
		GatewayURL: h.URL,
		DataDir:    t.TempDir(),
		Mode:       "all",
		SelfHosted: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })

	adminCode := protocol.Token()
	if err := s.Bootstrap("企业网关测试租户", "网关管理员", adminCode, initialCredit); err != nil {
		t.Fatal(err)
	}
	adminClient, csrf := loginPortal(t, h.URL, adminCode)
	_, modelToken := enrollTestDevice(t, s, h.URL, adminClient, csrf)
	return s, h, adminClient, csrf, modelToken
}

func TestAnthropicMessagesNativeAndOpenAIBidirectionalBridge(t *testing.T) {
	var seenOpenAISystem, seenOpenAIImageURL, seenOpenAIToolResult string
	openAIUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var payload struct {
			Model    string `json:"model"`
			Stream   bool   `json:"stream"`
			Messages []struct {
				Role       string          `json:"role"`
				Content    json.RawMessage `json:"content"`
				ToolCallID string          `json:"tool_call_id"`
			} `json:"messages"`
			Tools []map[string]any `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			http.Error(w, "invalid json", 400)
			return
		}
		for _, m := range payload.Messages {
			switch m.Role {
			case "system":
				_ = json.Unmarshal(m.Content, &seenOpenAISystem)
			case "tool":
				_ = json.Unmarshal(m.Content, &seenOpenAIToolResult)
			case "user":
				var parts []map[string]any
				if json.Unmarshal(m.Content, &parts) == nil {
					for _, p := range parts {
						if p["type"] == "image_url" {
							if img, ok := p["image_url"].(map[string]any); ok {
								seenOpenAIImageURL, _ = img["url"].(string)
							}
						}
					}
				}
			}
		}

		if payload.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			chunks := []string{
				`{"id":"cmpl-a1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"先分析目录结构"},"finish_reason":null}]}`,
				`{"id":"cmpl-a1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"准备执行工具"},"finish_reason":null}]}`,
				`{"id":"cmpl-a1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"toolu_bash_1","type":"function","function":{"name":"Bash","arguments":"{\"cmd\":"}}]},"finish_reason":null}]}`,
				`{"id":"cmpl-a1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"ls -la\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":500,"completion_tokens":100,"total_tokens":600,"prompt_tokens_details":{"cached_tokens":100}}}`,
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
			"id": "cmpl-a0", "object": "chat.completion", "model": payload.Model,
			"choices": []map[string]any{{
				"index": 0, "finish_reason": "stop",
				"message": map[string]any{
					"role":              "assistant",
					"reasoning_content": "思考完毕",
					"content":           "Claude Code 已通过国产模型响应",
				},
			}},
			"usage": map[string]any{
				"prompt_tokens":         400,
				"completion_tokens":     50,
				"total_tokens":          450,
				"prompt_tokens_details": map[string]int64{"cached_tokens": 100},
			},
		})
	}))
	defer openAIUpstream.Close()

	var seenAnthKey, seenAnthVersion string
	nativeAnthropicUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAnthKey = r.Header.Get("x-api-key")
		seenAnthVersion = r.Header.Get("anthropic-version")
		if r.URL.Path == "/v1/messages/count_tokens" {
			respond(w, 200, map[string]int64{"input_tokens": 42})
			return
		}
		if r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Stream bool `json:"stream"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_nat1\",\"type\":\"message\",\"role\":\"assistant\",\"usage\":{\"input_tokens\":180,\"cache_read_input_tokens\":20,\"output_tokens\":0}}}\n\n")
			fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
			fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"原生 Claude 流式输出\"}}\n\n")
			fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
			fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":30}}\n\n")
			fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
			return
		}
		respond(w, 200, map[string]any{
			"id": "msg_nat0", "type": "message", "role": "assistant", "model": "claude-sonnet-4-5",
			"stop_reason": "end_turn",
			"content":     []map[string]any{{"type": "text", "text": "原生 Claude 同步响应"}},
			"usage":       map[string]int64{"input_tokens": 180, "cache_read_input_tokens": 20, "output_tokens": 30},
		})
	}))
	defer nativeAnthropicUpstream.Close()

	s, h, adminClient, csrf, modelToken := setupSelfHostedTestEnv(t, 50_000_000)

	// Also mint a long yue_sk_... style token (68 chars, >43) in model_credentials to prove 20..160 token support everywhere.
	var deviceID string
	if err := s.DB.QueryRow("SELECT id FROM devices LIMIT 1").Scan(&deviceID); err != nil {
		t.Fatal(err)
	}
	longPAT := "yue_sk_" + strings.Repeat("a1b2c3d4", 7) // 63 chars
	if _, err := s.DB.Exec("INSERT INTO model_credentials(token,device,expires) VALUES($1,$2,$3)",
		protocol.SHA([]byte(longPAT)), deviceID, time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	_ = modelToken

	// Channel 1: DeepSeek (OpenAI Chat Completions) accessed via Claude Code (/v1/messages)
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":             "deepseek-chat",
		"display_name":            "DeepSeek V3",
		"provider":                "deepseek",
		"protocol":                "chat_completions",
		"upstream_url":            openAIUpstream.URL + "/v1",
		"upstream_model":          "deepseek-chat",
		"api_key":                 "sk-deepseek-test-key",
		"input_price_cny_per_1m":  "2.00",
		"cached_price_cny_per_1m": "0.50",
		"output_price_cny_per_1m": "8.00",
	}, 201, nil)

	// Channel 2: Native Anthropic channel
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":             "claude-sonnet-4-5",
		"display_name":            "Claude Sonnet 4.5",
		"provider":                "anthropic",
		"protocol":                "anthropic",
		"upstream_url":            nativeAnthropicUpstream.URL + "/v1",
		"upstream_model":          "claude-sonnet-4-5-20250929",
		"api_key":                 "sk-ant-native-9999",
		"input_price_cny_per_1m":  "20.00",
		"cached_price_cny_per_1m": "2.00",
		"output_price_cny_per_1m": "100.00",
	}, 201, nil)

	// 1. Test /v1/models root alias with x-api-key + long yue_sk_... token
	modelsReq, _ := http.NewRequest("GET", h.URL+"/v1/models", nil)
	modelsReq.Header.Set("x-api-key", longPAT)
	modelsResp, err := http.DefaultClient.Do(modelsReq)
	if err != nil || modelsResp.StatusCode != 200 {
		t.Fatalf("GET /v1/models with x-api-key failed: %v %v", modelsResp, err)
	}
	modelsResp.Body.Close()

	// 2. Test POST /v1/messages/count_tokens (both OpenAI-backed and native Anthropic)
	for _, path := range []string{"/gateway/v1/messages/count_tokens", "/v1/messages/count_tokens"} {
		ctBody, _ := json.Marshal(map[string]any{
			"model":    "deepseek-chat",
			"system":   "You are Claude Code.",
			"messages": []map[string]any{{"role": "user", "content": "统计一下这段中文和 English 的 token 数量"}},
		})
		ctReq, _ := http.NewRequest("POST", h.URL+path, bytes.NewReader(ctBody))
		ctReq.Header.Set("x-api-key", longPAT)
		ctResp, err := http.DefaultClient.Do(ctReq)
		if err != nil || ctResp.StatusCode != 200 {
			t.Fatalf("%s failed: %v %v", path, ctResp, err)
		}
		var ctOut struct {
			InputTokens int64 `json:"input_tokens"`
		}
		_ = json.NewDecoder(ctResp.Body).Decode(&ctOut)
		ctResp.Body.Close()
		if ctOut.InputTokens <= 0 {
			t.Fatalf("expected positive input_tokens, got %d", ctOut.InputTokens)
		}
	}

	// 3. Test Anthropic -> OpenAI sync translation (with system blocks, image base64, tool_use & tool_result)
	syncPayload, _ := json.Marshal(map[string]any{
		"model":      "deepseek-chat",
		"max_tokens": 1024,
		"system":     []map[string]any{{"type": "text", "text": "企业代码规范守卫"}},
		"messages": []map[string]any{
			{"role": "user", "content": []map[string]any{
				{"type": "text", "text": "请看架构图"},
				{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "iVBORw0KGgo="}},
			}},
			{"role": "assistant", "content": []map[string]any{
				{"type": "tool_use", "id": "toolu_prev", "name": "Read", "input": map[string]any{"path": "README.md"}},
			}},
			{"role": "user", "content": []map[string]any{
				{"type": "tool_result", "tool_use_id": "toolu_prev", "content": "# YUE Project"},
				{"type": "text", "text": "总结"},
			}},
		},
	})
	syncReq, _ := http.NewRequest("POST", h.URL+"/v1/messages", bytes.NewReader(syncPayload))
	syncReq.Header.Set("x-api-key", longPAT)
	syncReq.Header.Set("Content-Type", "application/json")
	syncResp, err := http.DefaultClient.Do(syncReq)
	if err != nil || syncResp.StatusCode != 200 {
		b, _ := io.ReadAll(syncResp.Body)
		t.Fatalf("POST /v1/messages sync failed: %d %s %v", syncResp.StatusCode, b, err)
	}
	var anthSync struct {
		Type    string           `json:"type"`
		Content []map[string]any `json:"content"`
		Usage   struct {
			InputTokens          int64 `json:"input_tokens"`
			CacheReadInputTokens int64 `json:"cache_read_input_tokens"`
			OutputTokens         int64 `json:"output_tokens"`
		} `json:"usage"`
	}
	_ = json.NewDecoder(syncResp.Body).Decode(&anthSync)
	syncResp.Body.Close()
	if anthSync.Type != "message" || len(anthSync.Content) < 2 || anthSync.Usage.InputTokens != 300 || anthSync.Usage.CacheReadInputTokens != 100 || anthSync.Usage.OutputTokens != 50 {
		t.Fatalf("unexpected Anthropic sync response: %+v", anthSync)
	}
	if seenOpenAISystem != "企业代码规范守卫" || !strings.HasPrefix(seenOpenAIImageURL, "data:image/png;base64,") || seenOpenAIToolResult != "# YUE Project" {
		t.Fatalf("Anthropic->OpenAI translation mismatch: sys=%q img=%q tool=%q", seenOpenAISystem, seenOpenAIImageURL, seenOpenAIToolResult)
	}

	// 4. Test Anthropic -> OpenAI SSE streaming translation (thinking_delta + text_delta + input_json_delta)
	streamPayload, _ := json.Marshal(map[string]any{
		"model":      "deepseek-chat",
		"max_tokens": 1024,
		"stream":     true,
		"tools":      []map[string]any{{"name": "Bash", "description": "run shell", "input_schema": map[string]any{"type": "object"}}},
		"messages":   []map[string]any{{"role": "user", "content": "ls"}},
	})
	streamReq, _ := http.NewRequest("POST", h.URL+"/gateway/v1/messages", bytes.NewReader(streamPayload))
	streamReq.Header.Set("Authorization", "Bearer "+longPAT)
	streamReq.Header.Set("Content-Type", "application/json")
	streamResp, err := http.DefaultClient.Do(streamReq)
	if err != nil || streamResp.StatusCode != 200 {
		t.Fatalf("POST /gateway/v1/messages stream failed: %v %v", streamResp, err)
	}
	sseTextBytes, _ := io.ReadAll(streamResp.Body)
	streamResp.Body.Close()
	sseText := string(sseTextBytes)
	for _, wantEvent := range []string{"event: message_start", "thinking_delta", "text_delta", "input_json_delta", "event: content_block_stop", "event: message_delta", `"stop_reason":"tool_use"`, "event: message_stop"} {
		if !strings.Contains(sseText, wantEvent) {
			t.Fatalf("Anthropic SSE missing %q in:\n%s", wantEvent, sseText)
		}
	}

	// 5. Test Native Anthropic channel via /v1/messages (streaming) AND reverse OpenAI /v1/chat/completions -> Anthropic!
	natStreamBody, _ := json.Marshal(map[string]any{
		"model":      "claude-sonnet-4-5",
		"max_tokens": 512,
		"stream":     true,
		"messages":   []map[string]any{{"role": "user", "content": "hi claude"}},
	})
	natReq, _ := http.NewRequest("POST", h.URL+"/v1/messages", bytes.NewReader(natStreamBody))
	natReq.Header.Set("x-api-key", longPAT)
	natReq.Header.Set("anthropic-version", "2023-06-01")
	natResp, err := http.DefaultClient.Do(natReq)
	if err != nil || natResp.StatusCode != 200 {
		t.Fatalf("native anthropic stream failed: %v %v", natResp, err)
	}
	natSSE, _ := io.ReadAll(natResp.Body)
	natResp.Body.Close()
	if !strings.Contains(string(natSSE), "原生 Claude 流式输出") || seenAnthKey != "sk-ant-native-9999" || seenAnthVersion != "2023-06-01" {
		t.Fatalf("native anthropic forwarding mismatch: key=%q ver=%q body=%s", seenAnthKey, seenAnthVersion, natSSE)
	}

	// Reverse bridge: OpenAI client calling native Anthropic channel via /v1/chat/completions!
	revBody, _ := json.Marshal(map[string]any{
		"model":    "claude-sonnet-4-5",
		"messages": []map[string]string{{"role": "user", "content": "reverse call"}},
	})
	revReq, _ := http.NewRequest("POST", h.URL+"/v1/chat/completions", bytes.NewReader(revBody))
	revReq.Header.Set("Authorization", "Bearer "+longPAT)
	revResp, err := http.DefaultClient.Do(revReq)
	if err != nil || revResp.StatusCode != 200 {
		b, _ := io.ReadAll(revResp.Body)
		t.Fatalf("OpenAI->Anthropic reverse chat failed: %d %s %v", revResp.StatusCode, b, err)
	}
	var revParsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	_ = json.NewDecoder(revResp.Body).Decode(&revParsed)
	revResp.Body.Close()
	if len(revParsed.Choices) != 1 || revParsed.Choices[0].Message.Content != "原生 Claude 同步响应" {
		t.Fatalf("unexpected reverse chat completion: %+v", revParsed)
	}

	if bad, err := s.Ledger().Reconcile(context.Background()); err != nil || bad != 0 {
		t.Fatalf("ledger reconcile failed: bad=%d err=%v", bad, err)
	}
}

func TestResponsesToChatBridgeAndRootV1Aliases(t *testing.T) {
	chatOnlyUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/compatible-mode/v1/chat/completions" {
			// Bailian / DeepSeek does NOT have /responses!
			http.NotFound(w, r)
			return
		}
		var req struct {
			Model    string           `json:"model"`
			Stream   bool             `json:"stream"`
			Messages []map[string]any `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"百炼通过 Responses 桥接成功\"},\"finish_reason\":null}]}\n\n")
			fmt.Fprint(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_qwen_1\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{\\\"k\\\":1}\"}}]},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":200,\"completion_tokens\":40,\"total_tokens\":240}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		respond(w, 200, map[string]any{
			"id": "c0", "object": "chat.completion", "model": req.Model,
			"choices": []map[string]any{{
				"index": 0, "finish_reason": "stop",
				"message": map[string]any{"role": "assistant", "content": "同步 Responses 桥接成功"},
			}},
			"usage": map[string]int64{"prompt_tokens": 100, "completion_tokens": 20, "total_tokens": 120},
		})
	}))
	defer chatOnlyUpstream.Close()

	s, h, adminClient, csrf, modelToken := setupSelfHostedTestEnv(t, 20_000_000)

	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":             "qwen3-coder-plus",
		"display_name":            "Qwen3 Coder Plus",
		"provider":                "dashscope",
		"protocol":                "chat_completions",
		"upstream_url":            chatOnlyUpstream.URL + "/compatible-mode/v1",
		"upstream_model":          "qwen3-coder-plus",
		"api_key":                 "sk-bailian-key",
		"input_price_cny_per_1m":  "3.50",
		"output_price_cny_per_1m": "7.00",
	}, 201, nil)

	// 1. Sync POST /v1/responses against chat_completions channel
	syncBody, _ := json.Marshal(map[string]any{
		"model":        "qwen3-coder-plus",
		"instructions": "你是企业研发助手",
		"input":        "测试同步桥接",
	})
	req1, _ := http.NewRequest("POST", h.URL+"/v1/responses", bytes.NewReader(syncBody))
	req1.Header.Set("Authorization", "Bearer "+modelToken)
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil || resp1.StatusCode != 200 {
		b, _ := io.ReadAll(resp1.Body)
		t.Fatalf("POST /v1/responses bridge sync failed: %d %s %v", resp1.StatusCode, b, err)
	}
	var out1 struct {
		Object string `json:"object"`
		Status string `json:"status"`
		Output []struct {
			Type string `json:"type"`
		} `json:"output"`
	}
	_ = json.NewDecoder(resp1.Body).Decode(&out1)
	resp1.Body.Close()
	if out1.Object != "response" || out1.Status != "completed" || len(out1.Output) != 1 {
		t.Fatalf("unexpected bridged sync response: %+v", out1)
	}

	// 2. Streaming POST /gateway/v1/responses (Codex CLI style with tools & image)
	streamBody, _ := json.Marshal(map[string]any{
		"model":  "qwen3-coder-plus",
		"stream": true,
		"tools":  []map[string]any{{"type": "function", "name": "lookup", "parameters": map[string]any{"type": "object"}}},
		"input": []map[string]any{
			{"type": "message", "role": "user", "content": []map[string]any{
				{"type": "input_text", "text": "查一下"},
				{"type": "input_image", "image_url": "data:image/png;base64,iVBORw0KGgo="},
			}},
		},
	})
	req2, _ := http.NewRequest("POST", h.URL+"/gateway/v1/responses", bytes.NewReader(streamBody))
	req2.Header.Set("Authorization", "Bearer "+modelToken)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil || resp2.StatusCode != 200 {
		b, _ := io.ReadAll(resp2.Body)
		t.Fatalf("POST /gateway/v1/responses bridge stream failed: %d %s %v", resp2.StatusCode, b, err)
	}
	sseRaw, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	sse := string(sseRaw)
	for _, want := range []string{"event: response.created", "百炼通过 Responses 桥接成功", "response.function_call_arguments.delta", "call_qwen_1", "event: response.completed"} {
		if !strings.Contains(sse, want) {
			t.Fatalf("bridged Responses SSE missing %q in:\n%s", want, sse)
		}
	}

	if bad, err := s.Ledger().Reconcile(context.Background()); err != nil || bad != 0 {
		t.Fatalf("ledger reconcile failed: bad=%d err=%v", bad, err)
	}
}

func TestPrimaryBackupFailoverCircuitBreakerAndMarginTelemetry(t *testing.T) {
	var primaryHits, backupHits atomic.Int64
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"message":"upstream overloaded sk-primary-secret-leak-999999"}}`))
	}))
	defer primarySrv.Close()

	backupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backupHits.Add(1)
		respond(w, 200, map[string]any{
			"id": "cmpl-bak", "object": "chat.completion", "model": "deepseek-chat",
			"choices": []map[string]any{{
				"index": 0, "finish_reason": "stop",
				"message": map[string]string{"role": "assistant", "content": "备用线路已无缝接管"},
			}},
			"usage": map[string]int64{"prompt_tokens": 1000, "completion_tokens": 500, "total_tokens": 1500},
		})
	}))
	defer backupSrv.Close()

	s, h, adminClient, csrf, modelToken := setupSelfHostedTestEnv(t, 50_000_000)

	// Simulate an existing v0.79 SQLite schema WITH UNIQUE(tenant, public_name) and pre-existing encrypted row,
	// then run ensureChannelHAMigrated to prove zero data loss & dropped UNIQUE constraint!
	var tenantID string
	if err := s.DB.QueryRow("SELECT id FROM tenants LIMIT 1").Scan(&tenantID); err != nil {
		t.Fatal(err)
	}
	legacyEnc, err := s.encryptChannelKey("sk-primary-secret-leak-999999")
	if err != nil {
		t.Fatal(err)
	}
	primaryID := uuid.NewString()
	if _, err := s.DB.Exec(`DROP TABLE dynamic_model_channels`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`CREATE TABLE dynamic_model_channels (
		id TEXT PRIMARY KEY,
		tenant TEXT NOT NULL REFERENCES tenants(id),
		public_name TEXT NOT NULL,
		display_name TEXT NOT NULL,
		provider_type TEXT NOT NULL DEFAULT 'openai_compatible',
		protocol TEXT NOT NULL DEFAULT 'chat_completions',
		upstream_base_url TEXT NOT NULL,
		upstream_model TEXT NOT NULL,
		api_key_enc TEXT NOT NULL DEFAULT '',
		input_limit BIGINT NOT NULL DEFAULT 128000,
		output_limit BIGINT NOT NULL DEFAULT 8192,
		price_version TEXT NOT NULL DEFAULT 'byok-v1',
		input_price TEXT NOT NULL DEFAULT '1.80',
		cached_price TEXT NOT NULL DEFAULT '0.45',
		output_price TEXT NOT NULL DEFAULT '7.20',
		processor TEXT NOT NULL DEFAULT '',
		region TEXT NOT NULL DEFAULT '',
		retention TEXT NOT NULL DEFAULT '',
		enabled INTEGER NOT NULL DEFAULT 1,
		created_at BIGINT NOT NULL,
		updated_at BIGINT NOT NULL,
		UNIQUE(tenant, public_name)
	)`); err != nil {
		t.Fatal(err)
	}
	nowUnix := time.Now().Unix()
	if _, err := s.DB.Exec(`INSERT INTO dynamic_model_channels
		(id,tenant,public_name,display_name,provider_type,protocol,upstream_base_url,upstream_model,api_key_enc,input_price,cached_price,output_price,created_at,updated_at)
		VALUES($1,$2,'deepseek-chat','DeepSeek 主线路 (v0.79)','deepseek','chat_completions',$3,'deepseek-chat',$4,'1.80','0.45','7.20',$5,$5)`,
		primaryID, tenantID, primarySrv.URL+"/v1", legacyEnc, nowUnix); err != nil {
		t.Fatal(err)
	}
	migratedChannelDBs.Delete(s.DB)
	if err := s.ensureChannelHAMigrated(context.Background()); err != nil {
		t.Fatalf("v0.79->v0.80 SQLite channel migration failed: %v", err)
	}

	// Add Backup channel (priority=2) under the SAME public_name "deepseek-chat" with wholesale & retail pricing!
	var backupView modelChannelView
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":                 "deepseek-chat",
		"display_name":                "DeepSeek 官方备用线路",
		"provider":                    "deepseek",
		"protocol":                    "chat_completions",
		"upstream_url":                backupSrv.URL + "/v1",
		"upstream_model":              "deepseek-chat",
		"api_key":                     "sk-backup-healthy-key",
		"priority":                    2,
		"weight":                      100,
		"input_price_cny_per_1m":      "2.00",
		"cached_price_cny_per_1m":     "0.50",
		"output_price_cny_per_1m":     "8.00",
		"wholesale_input_cny_per_1m":  "0.60",
		"wholesale_cached_cny_per_1m": "0.15",
		"wholesale_output_cny_per_1m": "2.40",
	}, 201, &backupView)

	// Call 1: Primary fails with 503 -> marks 60s cooldown + failover_count=1 -> transparently retries Backup -> 200 OK!
	callChat := func() {
		t.Helper()
		b, _ := json.Marshal(map[string]any{
			"model":    "deepseek-chat",
			"messages": []map[string]string{{"role": "user", "content": "测试主备切换"}},
		})
		req, _ := http.NewRequest("POST", h.URL+"/v1/chat/completions", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+modelToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != 200 {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("failover chat call failed: %d %s %v", resp.StatusCode, raw, err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !strings.Contains(string(raw), "备用线路已无缝接管") {
			t.Fatalf("expected backup response, got %s", raw)
		}
	}
	callChat()
	// Call 2: Primary is in 60s circuit-breaker cooldown, so Call 2 routes directly to Backup!
	callChat()

	if primaryHits.Load() != 1 || backupHits.Load() != 2 {
		t.Fatalf("expected primaryHits=1 (cooled down on 2nd call) and backupHits=2, got primary=%d backup=%d", primaryHits.Load(), backupHits.Load())
	}

	// Verify channel list shows Primary unhealthy/cooling with sanitized last_error & failover_count=1, Backup healthy!
	var listed struct {
		Items []modelChannelView `json:"items"`
	}
	portalJSON(t, adminClient, h.URL, csrf, "GET", "/api/v1/tenant/model-channels", nil, 200, &listed)
	if len(listed.Items) != 2 {
		t.Fatalf("expected 2 channels for deepseek-chat, got %d", len(listed.Items))
	}
	var primCh, bakCh modelChannelView
	for _, ch := range listed.Items {
		if ch.ID == primaryID {
			primCh = ch
		} else if ch.ID == backupView.ID {
			bakCh = ch
		}
	}
	if primCh.Healthy || primCh.FailoverCount != 1 || primCh.CooldownUntil <= time.Now().Unix() || strings.Contains(primCh.LastError, "sk-primary-secret-leak") {
		t.Fatalf("unexpected primary circuit-breaker state: %+v", primCh)
	}
	if !bakCh.Healthy || bakCh.Priority != 2 || bakCh.WholesaleInputMicro != 600_000 {
		t.Fatalf("unexpected backup channel state: %+v", bakCh)
	}

	// Verify wallet settled at Backup's retail price:
	// Per call: 1000 * 2.00 + 500 * 8.00 = 2000 + 4000 = 6000 micro-CNY; 2 calls = 12,000 micro-CNY.
	var posted, reserved int64
	if err := s.DB.QueryRow("SELECT posted, reserved FROM wallets WHERE tenant=$1", tenantID).Scan(&posted, &reserved); err != nil {
		t.Fatal(err)
	}
	if posted != 50_000_000-12_000 || reserved != 0 {
		t.Fatalf("unexpected wallet after failover settlement: posted=%d reserved=%d (want %d, 0)", posted, reserved, 50_000_000-12_000)
	}

	// Verify channel_usage_daily recorded failovers on Primary and retail + wholesale micro-CNY on Backup:
	// Wholesale per call: 1000 * 0.60 + 500 * 2.40 = 600 + 1200 = 1800 micro-CNY; 2 calls = 3600 micro-CNY.
	var primFailovers, bakRequests, bakRetail, bakWholesale int64
	if err := s.DB.QueryRow("SELECT failovers FROM channel_usage_daily WHERE tenant=$1 AND channel_id=$2", tenantID, primaryID).Scan(&primFailovers); err != nil {
		t.Fatal(err)
	}
	if err := s.DB.QueryRow("SELECT requests, retail_micro, wholesale_micro FROM channel_usage_daily WHERE tenant=$1 AND channel_id=$2", tenantID, backupView.ID).
		Scan(&bakRequests, &bakRetail, &bakWholesale); err != nil {
		t.Fatal(err)
	}
	if primFailovers != 1 || bakRequests != 2 || bakRetail != 12_000 || bakWholesale != 3600 {
		t.Fatalf("unexpected channel_usage_daily telemetry: primFailovers=%d bakReq=%d retail=%d wholesale=%d",
			primFailovers, bakRequests, bakRetail, bakWholesale)
	}

	if bad, err := s.Ledger().Reconcile(context.Background()); err != nil || bad != 0 {
		t.Fatalf("ledger reconcile failed: bad=%d err=%v", bad, err)
	}
}

func TestModelCatalogProbeDiscoverAndBatchImport(t *testing.T) {
	vendorSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			respond(w, 200, map[string]any{
				"object": "list",
				"data": []map[string]any{
					{"id": "deepseek-chat"},
					{"id": "qwen-plus"},
					{"id": "claude-sonnet-4-5-20250929"},
					{"id": "internal-finetune-7b"},
				},
			})
		case "/v1/chat/completions":
			respond(w, 200, map[string]any{
				"id": "probe-1", "object": "chat.completion", "model": "deepseek-chat",
				"choices": []map[string]any{{"index": 0, "finish_reason": "stop", "message": map[string]string{"role": "assistant", "content": "pong"}}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer vendorSrv.Close()

	_, h, adminClient, csrf, modelToken := setupSelfHostedTestEnv(t, 10_000_000)

	// 1. GET /api/v1/tenant/model-channels/catalog
	var cat struct {
		Items []ModelCatalogPreset `json:"items"`
	}
	portalJSON(t, adminClient, h.URL, csrf, "GET", "/api/v1/tenant/model-channels/catalog", nil, 200, &cat)
	if len(cat.Items) < 35 {
		t.Fatalf("expected >= 35 mainstream CNY models in catalog, got %d", len(cat.Items))
	}

	// 2. POST /api/v1/tenant/model-channels/probe
	var probeOut struct {
		OK               bool   `json:"ok"`
		DetectedProtocol string `json:"detected_protocol"`
		Message          string `json:"message"`
	}
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels/probe", map[string]any{
		"provider":       "deepseek",
		"protocol":       "auto",
		"upstream_url":   vendorSrv.URL + "/v1",
		"upstream_model": "deepseek-chat",
		"api_key":        "sk-probe-key",
	}, 200, &probeOut)
	if !probeOut.OK || probeOut.DetectedProtocol != "chat_completions" {
		t.Fatalf("unexpected probe response: %+v", probeOut)
	}

	// 3. POST /api/v1/tenant/model-channels/discover
	var discOut struct {
		Models []discoveredModelItem `json:"models"`
	}
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels/discover", map[string]any{
		"provider":     "newapi",
		"upstream_url": vendorSrv.URL + "/v1",
		"api_key":      "sk-discover-key",
	}, 200, &discOut)
	if len(discOut.Models) != 4 || !discOut.Models[0].MatchedCatalog || !discOut.Models[1].MatchedCatalog || !discOut.Models[2].MatchedCatalog || discOut.Models[3].MatchedCatalog {
		t.Fatalf("unexpected discover results: %+v", discOut.Models)
	}

	// 4. POST /api/v1/tenant/model-channels/batch
	var batchOut struct {
		Created int                `json:"created"`
		Items   []modelChannelView `json:"items"`
	}
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels/batch", map[string]any{
		"provider":           "newapi",
		"upstream_url":       vendorSrv.URL + "/v1",
		"api_key":            "sk-batch-key",
		"priority":           1,
		"weight":             100,
		"retail_discount":    0.9,
		"wholesale_discount": 0.3,
		"auto_grant":         true,
		"models": []map[string]any{
			{
				"public_name":            "deepseek-chat",
				"display_name":           "DeepSeek V3",
				"upstream_model":         "deepseek-chat",
				"protocol":               "chat_completions",
				"input_price_micro":      1_800_000,
				"cached_price_micro":     450_000,
				"output_price_micro":     7_200_000,
				"wholesale_input_micro":  600_000,
				"wholesale_cached_micro": 150_000,
				"wholesale_output_micro": 2_400_000,
				"input_limit":            128000,
				"output_limit":           8192,
			},
			{
				"public_name":            "qwen-plus",
				"display_name":           "通义千问 Plus",
				"upstream_model":         "qwen-plus",
				"protocol":               "chat_completions",
				"official_input_cny_1m":  0.8,
				"official_cached_cny_1m": 0.2,
				"official_output_cny_1m": 2.0,
				"input_limit":            131072,
				"output_limit":           8192,
			},
		},
	}, 200, &batchOut)
	if batchOut.Created != 2 || batchOut.Items[0].InputPrice1M != "1.80" || batchOut.Items[1].InputPrice1M != "0.72" || batchOut.Items[1].WholesaleInput1M != "0.24" {
		t.Fatalf("unexpected batch creation result: %+v", batchOut)
	}

	// Verify batch-created models appear in GET /v1/models immediately via auto_grant
	mReq, _ := http.NewRequest("GET", h.URL+"/v1/models", nil)
	mReq.Header.Set("Authorization", "Bearer "+modelToken)
	mResp, err := http.DefaultClient.Do(mReq)
	if err != nil || mResp.StatusCode != 200 {
		t.Fatalf("GET /v1/models failed: %v %v", mResp, err)
	}
	rawList, _ := io.ReadAll(mResp.Body)
	mResp.Body.Close()
	if !strings.Contains(string(rawList), "deepseek-chat") || !strings.Contains(string(rawList), "qwen-plus") {
		t.Fatalf("batch-imported models missing from /v1/models: %s", rawList)
	}
}

func TestSmartReservation4xxHoldReleaseStreamFallbackAndRoutePausesFix(t *testing.T) {
	mode := atomic.Int32{} // 0=ok, 1=401 leak, 2=400 leak, 3=stream no usage, 4=usage exceeds limits
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 1:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"error":{"message":"Incorrect API key provided: sk-secret-vendor-key-12345678 in org-vendor9999 at https://internal.vendor.example/v1"}}`))
		case 2:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":{"message":"Invalid temperature for sk-secret-vendor-key-12345678 on https://internal.vendor.example/v1"}}`))
		case 3:
			// SSE stream that omits usage chunk (common on local Ollama / vLLM / interrupted streams)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"id\":\"s1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"本地模型流式输出但未附带 usage 块\"},\"finish_reason\":\"stop\"}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
		case 4:
			// Returns token usage exceeding configured channel InputLimit/OutputLimit
			respond(w, 200, map[string]any{
				"id": "over-1", "object": "chat.completion", "model": "high-ctx-model",
				"choices": []map[string]any{{"index": 0, "finish_reason": "stop", "message": map[string]string{"role": "assistant", "content": "ok"}}},
				"usage":   map[string]int64{"prompt_tokens": 9000, "completion_tokens": 500, "total_tokens": 9500},
			})
		default:
			respond(w, 200, map[string]any{
				"id": "ok-1", "object": "chat.completion", "model": "high-ctx-model",
				"choices": []map[string]any{{"index": 0, "finish_reason": "stop", "message": map[string]string{"role": "assistant", "content": "hi!"}}},
				"usage":   map[string]int64{"prompt_tokens": 20, "completion_tokens": 10, "total_tokens": 30},
			})
		}
	}))
	defer upstream.Close()

	// Wallet only has ¥0.50 (500,000 micro-CNY)!
	// On a 128k InputLimit channel priced at ¥15/1M input & ¥60/1M output, old worst-case reservation
	// locked ¥2.41 upfront and rejected "hi" with 402! Smart reservation locks ~¥0.046 and succeeds!
	s, h, adminClient, csrf, modelToken := setupSelfHostedTestEnv(t, 500_000)

	var created modelChannelView
	portalJSON(t, adminClient, h.URL, csrf, "POST", "/api/v1/tenant/model-channels", map[string]any{
		"public_name":             "high-ctx-model",
		"display_name":            "128K 高单价模型",
		"provider":                "openai",
		"protocol":                "both",
		"upstream_url":            upstream.URL + "/v1",
		"upstream_model":          "high-ctx-model",
		"api_key":                 "sk-secret-vendor-key-12345678",
		"input_limit":             128000,
		"output_limit":            8192,
		"input_price_cny_per_1m":  "15.00",
		"output_price_cny_per_1m": "60.00",
	}, 201, &created)

	// 1. Smart Reservation: tiny "hi" prompt with max_tokens=256 succeeds on ¥0.50 wallet!
	hiBody, _ := json.Marshal(map[string]any{
		"model":      "high-ctx-model",
		"max_tokens": 256,
		"messages":   []map[string]string{{"role": "user", "content": "hi"}},
	})
	hiReq, _ := http.NewRequest("POST", h.URL+"/v1/chat/completions", bytes.NewReader(hiBody))
	hiReq.Header.Set("Authorization", "Bearer "+modelToken)
	hiResp, err := http.DefaultClient.Do(hiReq)
	if err != nil || hiResp.StatusCode != 200 {
		b, _ := io.ReadAll(hiResp.Body)
		t.Fatalf("smart reservation failed on 'hi': %d %s %v", hiResp.StatusCode, b, err)
	}
	hiResp.Body.Close()

	// 2. Upstream 401 & 400 across /v1/chat/completions, /v1/responses, and /v1/messages:
	// MUST release hold (reserved == 0, 0 reconciliation_required) AND sanitize leaked vendor secrets!
	for _, m := range []int32{1, 2} {
		mode.Store(m)
		for _, ep := range []struct {
			path string
			body map[string]any
		}{
			{"/v1/chat/completions", map[string]any{"model": "high-ctx-model", "max_tokens": 128, "messages": []map[string]string{{"role": "user", "content": "x"}}}},
			{"/v1/responses", map[string]any{"model": "high-ctx-model", "max_output_tokens": 128, "input": "x"}},
			{"/v1/messages", map[string]any{"model": "high-ctx-model", "max_tokens": 128, "messages": []map[string]string{{"role": "user", "content": "x"}}}},
		} {
			b, _ := json.Marshal(ep.body)
			req, _ := http.NewRequest("POST", h.URL+ep.path, bytes.NewReader(b))
			req.Header.Set("x-api-key", modelToken)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			errBytes, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			errStr := string(errBytes)
			for _, forbidden := range []string{"sk-secret-vendor-key", "org-vendor9999", "internal.vendor.example"} {
				if strings.Contains(errStr, forbidden) {
					t.Fatalf("%s leaked upstream secret %q in 4xx body: %s", ep.path, forbidden, errStr)
				}
			}
		}
	}
	var reconCount, walletReserved int64
	if err := s.DB.QueryRow("SELECT COUNT(*) FROM usage_requests WHERE state='reconciliation_required'").Scan(&reconCount); err != nil {
		t.Fatal(err)
	}
	if err := s.DB.QueryRow("SELECT reserved FROM wallets").Scan(&walletReserved); err != nil {
		t.Fatal(err)
	}
	if reconCount != 0 || walletReserved != 0 {
		t.Fatalf("expected 0 reconciliation_required and 0 reserved after upstream 4xx, got recon=%d reserved=%d", reconCount, walletReserved)
	}

	// 3. SSE Stream missing usage chunk -> settles via character-based estimation instead of freezing hold!
	mode.Store(3)
	streamBody, _ := json.Marshal(map[string]any{
		"model":      "high-ctx-model",
		"max_tokens": 256,
		"stream":     true,
		"messages":   []map[string]string{{"role": "user", "content": "stream without usage"}},
	})
	sReq, _ := http.NewRequest("POST", h.URL+"/v1/chat/completions", bytes.NewReader(streamBody))
	sReq.Header.Set("Authorization", "Bearer "+modelToken)
	sResp, err := http.DefaultClient.Do(sReq)
	if err != nil || sResp.StatusCode != 200 {
		t.Fatalf("stream without usage failed: %v %v", sResp, err)
	}
	_, _ = io.ReadAll(sResp.Body)
	sResp.Body.Close()
	if err := s.DB.QueryRow("SELECT COUNT(*) FROM usage_requests WHERE state='reconciliation_required'").Scan(&reconCount); err != nil {
		t.Fatal(err)
	}
	if reconCount != 0 {
		t.Fatalf("expected 0 reconciliation_required after stream missing usage, got %d", reconCount)
	}

	// 4. Dynamic BYOK channel NEVER gets bricked in route_pauses even when usage > limits/reserved,
	// AND updating/deleting a channel clears any stale route_pauses entry!
	var tenantID string
	if err := s.DB.QueryRow("SELECT id FROM tenants LIMIT 1").Scan(&tenantID); err != nil {
		t.Fatal(err)
	}
	tx, err := s.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := ledger.Credit(tx, tenantID, "topup-extra", 49_500_000); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Shrink channel input_limit to 2048 while upstream returns prompt_tokens=9000
	portalJSON(t, adminClient, h.URL, csrf, "PATCH", "/api/v1/tenant/model-channels/"+created.ID, map[string]any{
		"input_limit": 2048,
	}, 200, nil)
	mode.Store(4)
	for attempt := 0; attempt < 2; attempt++ {
		overReq, _ := http.NewRequest("POST", h.URL+"/v1/chat/completions", bytes.NewReader(hiBody))
		overReq.Header.Set("Authorization", "Bearer "+modelToken)
		overResp, err := http.DefaultClient.Do(overReq)
		if err != nil || overResp.StatusCode != 200 {
			b, _ := io.ReadAll(overResp.Body)
			t.Fatalf("attempt %d failed (dynamic channel should not pause in route_pauses!): %d %s %v", attempt+1, overResp.StatusCode, b, err)
		}
		overResp.Body.Close()
	}

	// Inject a stale route_pauses entry and verify channel PATCH clears it
	if _, err := s.DB.Exec("INSERT INTO route_pauses(tenant,route,request,event_id) VALUES($1,'high-ctx-model','stale-req','stale-ev')", tenantID); err != nil {
		t.Fatal(err)
	}
	portalJSON(t, adminClient, h.URL, csrf, "PATCH", "/api/v1/tenant/model-channels/"+created.ID, map[string]any{
		"input_limit": 64000,
	}, 200, nil)
	var pausedCount int
	if err := s.DB.QueryRow("SELECT COUNT(*) FROM route_pauses WHERE tenant=$1 AND route='high-ctx-model'", tenantID).Scan(&pausedCount); err != nil || pausedCount != 0 {
		t.Fatalf("expected channel PATCH to clear route_pauses, got count=%d err=%v", pausedCount, err)
	}

	if bad, err := s.Ledger().Reconcile(context.Background()); err != nil || bad != 0 {
		t.Fatalf("ledger reconcile failed: bad=%d err=%v", bad, err)
	}
}
