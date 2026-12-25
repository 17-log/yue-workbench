package management

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/google/uuid"
)

var urlScrubRegex = regexp.MustCompile(`https?://[^\s"'<>]+`)

// gatewayToken extracts a YUE model/personal API credential from either
// Authorization: Bearer <token> or x-api-key: <token> (20..160 printable ASCII chars).
func gatewayToken(r *http.Request) string {
	var token string
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		typ, rest, ok := strings.Cut(auth, " ")
		if ok && strings.EqualFold(typ, "Bearer") {
			token = strings.TrimSpace(rest)
		}
	}
	if token == "" {
		token = strings.TrimSpace(r.Header.Get("x-api-key"))
	}
	if len(token) < 20 || len(token) > 160 {
		return ""
	}
	for i := 0; i < len(token); i++ {
		if token[i] <= 0x20 || token[i] >= 0x7f {
			return ""
		}
	}
	return token
}

// gatewayModelsV2 serves GET /gateway/v1/models and GET /v1/models,
// accepting both Bearer and x-api-key credentials (including yue_sk_... keys).
func (s *Server) gatewayModelsV2(w http.ResponseWriter, r *http.Request) {
	ctx, token := r.Context(), gatewayToken(r)
	if token == "" {
		gatewayError(w, 401, "INVALID_MODEL_CREDENTIAL", "模型凭证无效", "", "")
		return
	}
	i, err := authDevice(ctx, s.DB, "model", token)
	if errors.Is(err, sql.ErrNoRows) {
		gatewayError(w, 401, "INVALID_MODEL_CREDENTIAL", "模型凭证已失效", "", "")
		return
	}
	if err != nil {
		gatewayError(w, 503, "AUTH_UNAVAILABLE", "暂时无法验证模型准入", "", "")
		return
	}
	if i.TenantStatus != "active" {
		reason := tenantUnavailable(i.TenantStatus)
		gatewayError(w, reason.status, reason.code, reason.message, "", "")
		return
	}
	grants, err := s.readModelGrant(ctx, s.DB, i.Tenant, i.Member)
	if err != nil {
		gatewayError(w, 503, "AUTH_UNAVAILABLE", "暂时无法验证模型准入", "", "")
		return
	}
	items := make([]map[string]any, 0, len(grants.Effective))
	registered, err := s.registeredModelsForTenant(ctx, s.DB, i.Tenant)
	if err != nil {
		gatewayError(w, 503, "AUTH_UNAVAILABLE", "暂时无法读取模型目录", "", "")
		return
	}
	for _, route := range registered {
		if slices.Contains(grants.Effective, makeModelID(route.Name)) && i.permitsKeyModel(route.Name) {
			items = append(items, map[string]any{"id": route.Name, "object": "model", "created": 0, "owned_by": "yue-workbench"})
		}
	}
	respond(w, 200, map[string]any{"object": "list", "data": items})
}

// estimateDynamicInputTokens sizes pre-admission token holds from actual payload length
// instead of locking the full 128k..2M context ceiling on short turns.
func estimateDynamicInputTokens(raw []byte, inputLimit int64) int64 {
	est := int64(len(raw))/2 + 1024
	if est < 2048 {
		est = 2048
	}
	if inputLimit > 0 && est > inputLimit {
		est = inputLimit
	}
	return est
}

// estimateStreamFallbackUsage provides a conservative character-based token estimate
// when a dynamic BYOK SSE stream finishes without a provider usage chunk.
func estimateStreamFallbackUsage(rawInput []byte, streamedOutputBytes int64) *ledger.Usage {
	inTokens := int64(len(rawInput)) / 4
	if inTokens < 1 {
		inTokens = 1
	}
	var outTokens int64
	if streamedOutputBytes > 0 {
		outTokens = (streamedOutputBytes + 3) / 4
		if outTokens < 1 {
			outTokens = 1
		}
	}
	return &ledger.Usage{Input: inTokens, Output: outTokens}
}

func quoteCandidateCeiling(ctx context.Context, tx *sql.Tx, s *Server, candidates []channelCandidate, rawPayload []byte, requestedOut int64, admittedAt time.Time) (ledger.Price, int64, error) {
	var primaryPrice ledger.Price
	var maxReserved int64
	for idx, cand := range candidates {
		price, err := s.priceForRoute(ctx, tx, cand.Route, admittedAt)
		if err != nil {
			return ledger.Price{}, 0, modelPriceUnavailable
		}
		inTokens := cand.Route.InputLimit
		if cand.Route.Dynamic {
			inTokens = estimateDynamicInputTokens(rawPayload, cand.Route.InputLimit)
		}
		outTokens := requestedOut
		if cand.Route.OutputLimit > 0 && (outTokens <= 0 || outTokens > cand.Route.OutputLimit) {
			outTokens = cand.Route.OutputLimit
		}
		calc, err := price.Charge(ledger.Usage{Input: inTokens, Output: outTokens}, true)
		cacheUpper, cacheErr := price.Charge(ledger.Usage{Input: inTokens, Cached: inTokens, Output: outTokens}, true)
		if err != nil || cacheErr != nil {
			return ledger.Price{}, 0, modelPriceInvalid
		}
		ceiling := max(calc, cacheUpper)
		if idx == 0 {
			primaryPrice = price
		}
		if ceiling > maxReserved {
			maxReserved = ceiling
		}
	}
	return primaryPrice, maxReserved, nil
}

func sanitizeUpstreamClientMessage(raw []byte) string {
	return sanitizeUpstreamClientMessageWithSecrets(raw)
}

func sanitizeUpstreamClientMessageWithSecrets(raw []byte, secrets ...string) string {
	var env struct {
		Error any    `json:"error"`
		Msg   string `json:"message"`
	}
	msg := ""
	if json.Unmarshal(raw, &env) == nil {
		switch x := env.Error.(type) {
		case string:
			msg = x
		case map[string]any:
			if m, ok := x["message"].(string); ok {
				msg = m
			}
		}
		if msg == "" {
			msg = env.Msg
		}
	}
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return "上游模型服务拒绝了本次请求参数"
	}
	msg = scrubUpstreamSecrets(msg, secrets...)
	msg = urlScrubRegex.ReplaceAllString(msg, "[REDACTED_URL]")
	if len(msg) > 200 {
		msg = msg[:200] + "..."
	}
	return msg
}

func writeSanitizedUpstream4xx(w http.ResponseWriter, status int, rawBody []byte, reqID string) {
	switch status {
	case 401, 403:
		gatewayError(w, 502, "UPSTREAM_AUTH_ERROR", "上游模型渠道鉴权失败，请联系管理员检查渠道密钥", reqID, "released")
	case 404:
		gatewayError(w, 502, "UPSTREAM_NOT_FOUND", "上游模型不存在或接口路径不匹配", reqID, "released")
	case 429:
		gatewayError(w, 429, "UPSTREAM_RATE_LIMITED", "上游模型渠道触发限流，请稍后重试", reqID, "released")
	default:
		outStatus := status
		if outStatus < 400 || outStatus >= 500 {
			outStatus = 400
		}
		gatewayError(w, outStatus, "UPSTREAM_BAD_REQUEST", sanitizeUpstreamClientMessage(rawBody), reqID, "released")
	}
}

type gatewayOutcomeMeta struct {
	SkillSlug          string
	SkillVersion       string
	SkillInvocationKey string
	Endpoint           string
	Stream             bool
	StartedAt          time.Time
	TTFTMS             int64
	HTTPStatus         int
	ErrorCode          string
	FailoverAttempts   int64
	FallbackCand       *channelCandidate
}

func settleGatewayOutcome(s *Server, l ledger.Ledger, i Identity, res ledger.Request, winner *channelCandidate, usage *ledger.Usage, releaseHold, pause bool, meta gatewayOutcomeMeta) {
	c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var latencyMS int64
	if !meta.StartedAt.IsZero() {
		latencyMS = time.Since(meta.StartedAt).Milliseconds()
		if latencyMS < 1 {
			latencyMS = 1
		}
	}
	telCand := winner
	if telCand == nil {
		telCand = meta.FallbackCand
	}
	tel := ledger.RequestTelemetry{
		SkillSlug:          meta.SkillSlug,
		SkillVersion:       meta.SkillVersion,
		SkillInvocationKey: meta.SkillInvocationKey,
		Endpoint:           meta.Endpoint,
		Stream:             meta.Stream,
		LatencyMS:          latencyMS,
		TTFTMS:             meta.TTFTMS,
		HTTPStatus:         meta.HTTPStatus,
		ErrorCode:          meta.ErrorCode,
		FailoverAttempts:   int(meta.FailoverAttempts),
	}
	if telCand != nil {
		tel.ChannelID = telCand.ChannelID
		tel.ChannelGroup = telCand.ChannelGroup
		tel.SourceKind = inferSourceKind(telCand.ProviderType, telCand.BaseURL, telCand.SourceKind)
	}

	if releaseHold {
		_ = l.AbortBeforeDispatch(c, res.ID)
		_ = l.RecordTelemetry(c, res.ID, tel)
		return
	}
	if pause {
		if pauseErr := l.PauseUnknown(c, res); pauseErr == nil {
			_ = l.RecordTelemetry(c, res.ID, tel)
			return
		}
		slog.Error("provider route pause did not persist", "request_id", res.ID)
	}
	if usage == nil && winner != nil && winner.Route.Dynamic && isZeroPrice(winner.Route.Price) {
		usage = &ledger.Usage{}
	}
	if usage != nil {
		opts := ledger.FinishOptions{}
		var settledPrice ledger.Price = res.Price
		if winner != nil && winner.Route.Dynamic {
			opts.SkipRoutePause = true
			if winner.Route.Price != (ledger.Price{}) && winner.Route.Price != res.Price {
				p := winner.Route.Price
				opts.OverridePrice = &p
				settledPrice = p
			} else if winner.Route.Price != (ledger.Price{}) {
				settledPrice = winner.Route.Price
			}
		}
		calc, _ := settledPrice.Charge(*usage, false)
		retailMicro := min(calc, res.Reserved)
		tel.StandardMicro = computeStandardMicro(res.Route, *usage, retailMicro)
		if winner != nil && winner.ChannelID != "" {
			wholesalePrice := ledger.Price{
				ID:     "wholesale",
				Input:  microToCNYPer1M(winner.WholesaleInputMicro),
				Cached: microToCNYPer1M(winner.WholesaleCachedMicro),
				Output: microToCNYPer1M(winner.WholesaleOutputMicro),
			}
			tel.WholesaleMicro, _ = wholesalePrice.Charge(*usage, false)
		}
		if tel.HTTPStatus == 0 {
			tel.HTTPStatus = 200
		}
		opts.Telemetry = &tel
		finishErr := l.FinishWithOptions(c, res.ID, usage, opts)
		if finishErr == nil {
			if winner != nil && winner.ChannelID != "" {
				s.recordChannelSuccessWithMeta(c, i.Tenant, *winner, *usage, retailMicro, latencyMS, meta.TTFTMS, i.billingLocation())
			}
			s.CheckAndNotifyQuotaThresholds(c, i.Tenant, i.Member)
			s.recordGatewayGuardTokens(i.Tenant, i.Member, usage.Input+usage.Output)
			return
		}
		if errors.Is(finishErr, ledger.ErrUsageConflict) {
			slog.Warn("terminal usage conflicts with existing settlement", "request_id", res.ID)
			return
		}
	}
	_ = l.Unknown(c, res.ID)
	_ = l.RecordTelemetry(c, res.ID, tel)
}

// buildChatMessagesFromResponses translates OpenAI Responses `instructions` + `input` + `tools`
// into an OpenAI Chat Completions payload so Codex / Responses clients work transparently
// against Chat Completions channels (DeepSeek, Bailian/Qwen, GLM, Doubao, Kimi, Ollama, vLLM).
func responsesToChatPayload(fields map[string]json.RawMessage, upstreamModel string, maxTokens int64, stream bool) ([]byte, error) {
	chatReq := map[string]any{
		"model":      upstreamModel,
		"max_tokens": maxTokens,
		"stream":     stream,
	}
	if stream {
		chatReq["stream_options"] = map[string]any{"include_usage": true}
	}
	for _, passField := range []string{"temperature", "top_p", "parallel_tool_calls"} {
		if raw, ok := fields[passField]; ok && len(raw) > 0 && string(raw) != "null" {
			chatReq[passField] = raw
		}
	}

	var messages []map[string]any
	if rawInst, ok := fields["instructions"]; ok && len(rawInst) > 0 && string(rawInst) != "null" {
		var inst string
		if json.Unmarshal(rawInst, &inst) == nil && strings.TrimSpace(inst) != "" {
			messages = append(messages, map[string]any{"role": "system", "content": inst})
		}
	}

	if rawInput, ok := fields["input"]; ok && len(rawInput) > 0 && string(rawInput) != "null" {
		var plainStr string
		if json.Unmarshal(rawInput, &plainStr) == nil {
			messages = append(messages, map[string]any{"role": "user", "content": plainStr})
		} else {
			var items []map[string]any
			if json.Unmarshal(rawInput, &items) == nil {
				for _, item := range items {
					itemType, _ := item["type"].(string)
					switch itemType {
					case "function_call":
						callID, _ := item["call_id"].(string)
						if callID == "" {
							callID, _ = item["id"].(string)
						}
						if callID == "" {
							callID = "call_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
						}
						name, _ := item["name"].(string)
						argsStr, _ := item["arguments"].(string)
						if argsStr == "" {
							argsStr = "{}"
						}
						tc := map[string]any{
							"id":   callID,
							"type": "function",
							"function": map[string]any{
								"name":      name,
								"arguments": argsStr,
							},
						}
						if len(messages) > 0 && messages[len(messages)-1]["role"] == "assistant" {
							prev := messages[len(messages)-1]
							existing, _ := prev["tool_calls"].([]map[string]any)
							prev["tool_calls"] = append(existing, tc)
						} else {
							messages = append(messages, map[string]any{
								"role":       "assistant",
								"content":    "",
								"tool_calls": []map[string]any{tc},
							})
						}

					case "function_call_output", "custom_tool_call_output":
						callID, _ := item["call_id"].(string)
						outContent := extractResponsesToolOutput(item["output"])
						messages = append(messages, map[string]any{
							"role":         "tool",
							"tool_call_id": callID,
							"content":      outContent,
						})

					case "reasoning":
						// Reasoning trace items from prior Responses turns do not need replay on Chat Completions.

					default: // "message" or untyped role/content message
						role, _ := item["role"].(string)
						if role == "" {
							role = "user"
						}
						if role == "developer" {
							role = "system"
						}
						convertedContent := convertResponsesContentToChat(item["content"])
						messages = append(messages, map[string]any{
							"role":    role,
							"content": convertedContent,
						})
					}
				}
			}
		}
	}
	if len(messages) == 0 {
		messages = append(messages, map[string]any{"role": "user", "content": ""})
	}
	chatReq["messages"] = messages

	if rawTools, ok := fields["tools"]; ok && len(rawTools) > 0 && string(rawTools) != "null" {
		if chatTools := convertResponsesToolsToChat(rawTools); len(chatTools) > 0 {
			chatReq["tools"] = chatTools
		}
	}
	if rawChoice, ok := fields["tool_choice"]; ok && len(rawChoice) > 0 && string(rawChoice) != "null" {
		if choice := convertResponsesToolChoiceToChat(rawChoice); choice != nil {
			chatReq["tool_choice"] = choice
		}
	}

	return json.Marshal(chatReq)
}

func extractResponsesToolOutput(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case nil:
		return ""
	default:
		b, _ := json.Marshal(x)
		return string(b)
	}
}

func convertResponsesContentToChat(raw any) any {
	switch x := raw.(type) {
	case string:
		return x
	case []any:
		var parts []map[string]any
		allText := true
		var textBuilder strings.Builder
		for _, elem := range x {
			partMap, ok := elem.(map[string]any)
			if !ok {
				continue
			}
			ptype, _ := partMap["type"].(string)
			switch ptype {
			case "input_text", "output_text", "text", "":
				t, _ := partMap["text"].(string)
				parts = append(parts, map[string]any{"type": "text", "text": t})
				textBuilder.WriteString(t)
			case "input_image", "image_url":
				allText = false
				var imgURL string
				switch u := partMap["image_url"].(type) {
				case string:
					imgURL = u
				case map[string]any:
					imgURL, _ = u["url"].(string)
				}
				if imgURL == "" {
					imgURL, _ = partMap["url"].(string)
				}
				if imgURL != "" {
					parts = append(parts, map[string]any{
						"type":      "image_url",
						"image_url": map[string]any{"url": imgURL},
					})
				}
			}
		}
		if allText {
			return textBuilder.String()
		}
		if len(parts) > 0 {
			return parts
		}
		return ""
	default:
		return ""
	}
}

func convertResponsesToolsToChat(raw json.RawMessage) []map[string]any {
	var items []map[string]any
	if json.Unmarshal(raw, &items) != nil {
		return nil
	}
	var out []map[string]any
	var walk func(list []map[string]any, ns string)
	walk = func(list []map[string]any, ns string) {
		for _, item := range list {
			typ, _ := item["type"].(string)
			if typ == "namespace" {
				nsName, _ := item["name"].(string)
				var sub []map[string]any
				if b, err := json.Marshal(item["tools"]); err == nil {
					_ = json.Unmarshal(b, &sub)
				}
				walk(sub, nsName)
				continue
			}
			if typ != "function" && typ != "custom" && typ != "" {
				continue
			}
			// Handle both Responses flat tool format and OpenAI Chat nested function format
			if fnObj, ok := item["function"].(map[string]any); ok {
				out = append(out, map[string]any{"type": "function", "function": fnObj})
				continue
			}
			name, _ := item["name"].(string)
			if name == "" {
				continue
			}
			if ns != "" && !strings.HasPrefix(name, ns+"__") {
				name = ns + "__" + name
			}
			desc, _ := item["description"].(string)
			params := item["parameters"]
			if params == nil {
				params = map[string]any{"type": "object", "properties": map[string]any{}}
			}
			out = append(out, map[string]any{
				"type": "function",
				"function": map[string]any{
					"name":        name,
					"description": desc,
					"parameters":  params,
				},
			})
		}
	}
	walk(items, "")
	return out
}

func convertResponsesToolChoiceToChat(raw json.RawMessage) any {
	var str string
	if json.Unmarshal(raw, &str) == nil {
		switch str {
		case "auto", "none", "required":
			return str
		}
		return nil
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) == nil {
		typ, _ := obj["type"].(string)
		if typ == "function" {
			if _, hasFn := obj["function"]; hasFn {
				return obj
			}
			if name, _ := obj["name"].(string); name != "" {
				return map[string]any{"type": "function", "function": map[string]any{"name": name}}
			}
		}
	}
	return nil
}

// writeChatSyncAsResponses converts a non-streaming Chat Completions JSON body
// into an OpenAI Responses JSON payload and extracts token usage.
func writeChatSyncAsResponses(w http.ResponseWriter, chatBody []byte, publicModel string, rawInput []byte) (*ledger.Usage, error) {
	var parsed struct {
		ID      string `json:"id"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Role             string `json:"role"`
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				ToolCalls        []struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage *chatCompletionUsage `json:"usage"`
	}
	if err := json.Unmarshal(chatBody, &parsed); err != nil {
		return nil, err
	}

	respID := "resp_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	var outputItems []any
	var outBytes int64
	if len(parsed.Choices) > 0 {
		msg := parsed.Choices[0].Message
		if msg.Content != "" || len(msg.ToolCalls) == 0 {
			outBytes += int64(len(msg.Content))
			msgID := "msg_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:24]
			outputItems = append(outputItems, map[string]any{
				"type":   "message",
				"id":     msgID,
				"status": "completed",
				"role":   "assistant",
				"content": []any{
					map[string]any{
						"type":        "output_text",
						"text":        msg.Content,
						"annotations": []any{},
					},
				},
			})
		}
		for _, tc := range msg.ToolCalls {
			outBytes += int64(len(tc.Function.Arguments))
			callID := tc.ID
			if callID == "" {
				callID = "call_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
			}
			args := tc.Function.Arguments
			if args == "" {
				args = "{}"
			}
			outputItems = append(outputItems, map[string]any{
				"type":      "function_call",
				"id":        "fc_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20],
				"call_id":   callID,
				"name":      tc.Function.Name,
				"arguments": args,
				"status":    "completed",
			})
		}
	}
	if outputItems == nil {
		outputItems = []any{}
	}

	u := parsed.Usage.toLedger()
	if u == nil {
		u = estimateStreamFallbackUsage(rawInput, outBytes)
	}
	usagePayload := map[string]any{
		"input_tokens":          u.Input,
		"output_tokens":         u.Output,
		"total_tokens":          u.Input + u.Output,
		"input_tokens_details":  map[string]int64{"cached_tokens": u.Cached},
		"output_tokens_details": map[string]int64{"reasoning_tokens": u.Reasoning},
	}
	respPayload := map[string]any{
		"id":                 respID,
		"object":             "response",
		"created_at":         time.Now().Unix(),
		"status":             "completed",
		"model":              publicModel,
		"output":             outputItems,
		"usage":              usagePayload,
		"error":              nil,
		"incomplete_details": nil,
	}
	respond(w, 200, respPayload)
	return u, nil
}

// streamChatSSEAsResponses translates a streaming OpenAI Chat Completions SSE body
// into real-time OpenAI Responses SSE events (`response.created`, `response.output_item.added`,
// `response.output_text.delta`, `response.function_call_arguments.delta`, `response.output_item.done`,
// `response.completed`) and returns settled token usage.
func streamChatSSEAsResponses(w http.ResponseWriter, body io.Reader, publicModel string, rawInput []byte) *ledger.Usage {
	setSSE(w)
	flusher, _ := w.(http.Flusher)
	emit := func(evType string, data map[string]any) {
		data["type"] = evType
		b, _ := json.Marshal(data)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", evType, b)
		if flusher != nil {
			flusher.Flush()
		}
	}

	respID := "resp_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	nowUnix := time.Now().Unix()
	emit("response.created", map[string]any{
		"response": map[string]any{
			"id":         respID,
			"object":     "response",
			"created_at": nowUnix,
			"model":      publicModel,
			"status":     "in_progress",
			"output":     []any{},
		},
	})

	type toolAccum struct {
		fcID      string
		callID    string
		name      string
		outputIdx int
		args      strings.Builder
	}

	var usage *ledger.Usage
	var textBuilder strings.Builder
	var streamedBytes int64
	msgStarted := false
	msgClosed := false
	msgID := "msg_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:24]
	msgOutIdx := 0
	nextOutputIdx := 0
	tools := map[int]*toolAccum{}
	var toolOrder []int

	closeMessageItem := func() {
		if !msgStarted || msgClosed {
			return
		}
		msgClosed = true
		fullText := textBuilder.String()
		emit("response.output_text.done", map[string]any{
			"item_id":       msgID,
			"output_index":  msgOutIdx,
			"content_index": 0,
			"text":          fullText,
		})
		part := map[string]any{"type": "output_text", "text": fullText, "annotations": []any{}}
		emit("response.content_part.done", map[string]any{
			"item_id":       msgID,
			"output_index":  msgOutIdx,
			"content_index": 0,
			"part":          part,
		})
		emit("response.output_item.done", map[string]any{
			"output_index": msgOutIdx,
			"item": map[string]any{
				"type":    "message",
				"id":      msgID,
				"status":  "completed",
				"role":    "assistant",
				"content": []any{part},
			},
		})
	}

	reader := bufio.NewReaderSize(body, 32<<10)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if bytes.HasPrefix(trimmed, []byte("data:")) {
				payload := bytes.TrimSpace(bytes.TrimPrefix(trimmed, []byte("data:")))
				if len(payload) > 0 && !bytes.Equal(payload, []byte("[DONE]")) {
					var chunk struct {
						Choices []struct {
							Delta struct {
								Content          string `json:"content"`
								ReasoningContent string `json:"reasoning_content"`
								ToolCalls        []struct {
									Index    int    `json:"index"`
									ID       string `json:"id"`
									Function struct {
										Name      string `json:"name"`
										Arguments string `json:"arguments"`
									} `json:"function"`
								} `json:"tool_calls"`
							} `json:"delta"`
						} `json:"choices"`
						Usage *chatCompletionUsage `json:"usage"`
					}
					if json.Unmarshal(payload, &chunk) == nil {
						if chunk.Usage != nil {
							if u := chunk.Usage.toLedger(); u != nil {
								usage = u
							}
						}
						for _, ch := range chunk.Choices {
							if ch.Delta.ReasoningContent != "" {
								streamedBytes += int64(len(ch.Delta.ReasoningContent))
							}
							if ch.Delta.Content != "" {
								if !msgStarted {
									msgStarted = true
									msgOutIdx = nextOutputIdx
									nextOutputIdx++
									emit("response.output_item.added", map[string]any{
										"output_index": msgOutIdx,
										"item": map[string]any{
											"type":    "message",
											"id":      msgID,
											"status":  "in_progress",
											"role":    "assistant",
											"content": []any{},
										},
									})
									emit("response.content_part.added", map[string]any{
										"item_id":       msgID,
										"output_index":  msgOutIdx,
										"content_index": 0,
										"part":          map[string]any{"type": "output_text", "text": "", "annotations": []any{}},
									})
								}
								textBuilder.WriteString(ch.Delta.Content)
								streamedBytes += int64(len(ch.Delta.Content))
								emit("response.output_text.delta", map[string]any{
									"item_id":       msgID,
									"output_index":  msgOutIdx,
									"content_index": 0,
									"delta":         ch.Delta.Content,
								})
							}
							for _, tc := range ch.Delta.ToolCalls {
								closeMessageItem()
								acc, exists := tools[tc.Index]
								if !exists {
									callID := tc.ID
									if callID == "" {
										callID = "call_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
									}
									fcID := "fc_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
									outIdx := nextOutputIdx
									nextOutputIdx++
									acc = &toolAccum{fcID: fcID, callID: callID, name: tc.Function.Name, outputIdx: outIdx}
									tools[tc.Index] = acc
									toolOrder = append(toolOrder, tc.Index)
									emit("response.output_item.added", map[string]any{
										"output_index": outIdx,
										"item": map[string]any{
											"type":      "function_call",
											"id":        fcID,
											"call_id":   callID,
											"name":      acc.name,
											"arguments": "",
											"status":    "in_progress",
										},
									})
								} else {
									if tc.ID != "" && strings.HasPrefix(acc.callID, "call_") && acc.args.Len() == 0 {
										acc.callID = tc.ID
									}
									if tc.Function.Name != "" && acc.name == "" {
										acc.name = tc.Function.Name
									}
								}
								if tc.Function.Arguments != "" {
									acc.args.WriteString(tc.Function.Arguments)
									streamedBytes += int64(len(tc.Function.Arguments))
									emit("response.function_call_arguments.delta", map[string]any{
										"item_id":      acc.fcID,
										"output_index": acc.outputIdx,
										"delta":        tc.Function.Arguments,
									})
								}
							}
						}
					}
				}
			}
		}
		if err != nil {
			break
		}
	}

	var finalOutput []any
	if msgStarted {
		closeMessageItem()
		finalOutput = append(finalOutput, map[string]any{
			"type":   "message",
			"id":     msgID,
			"status": "completed",
			"role":   "assistant",
			"content": []any{
				map[string]any{"type": "output_text", "text": textBuilder.String(), "annotations": []any{}},
			},
		})
	}
	for _, idx := range toolOrder {
		acc := tools[idx]
		args := acc.args.String()
		if args == "" {
			args = "{}"
		}
		emit("response.function_call_arguments.done", map[string]any{
			"item_id":      acc.fcID,
			"output_index": acc.outputIdx,
			"arguments":    args,
		})
		completedFC := map[string]any{
			"type":      "function_call",
			"id":        acc.fcID,
			"call_id":   acc.callID,
			"name":      acc.name,
			"arguments": args,
			"status":    "completed",
		}
		emit("response.output_item.done", map[string]any{
			"output_index": acc.outputIdx,
			"item":         completedFC,
		})
		finalOutput = append(finalOutput, completedFC)
	}
	if finalOutput == nil {
		finalOutput = []any{}
	}

	if usage == nil {
		usage = estimateStreamFallbackUsage(rawInput, streamedBytes)
	}
	emit("response.completed", map[string]any{
		"response": map[string]any{
			"id":         respID,
			"object":     "response",
			"created_at": nowUnix,
			"status":     "completed",
			"model":      publicModel,
			"output":     finalOutput,
			"usage": map[string]any{
				"input_tokens":          usage.Input,
				"output_tokens":         usage.Output,
				"total_tokens":          usage.Input + usage.Output,
				"input_tokens_details":  map[string]int64{"cached_tokens": usage.Cached},
				"output_tokens_details": map[string]int64{"reasoning_tokens": usage.Reasoning},
			},
			"error":              nil,
			"incomplete_details": nil,
		},
	})
	return usage
}
