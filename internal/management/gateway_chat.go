package management

import (
	"bufio"
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

type chatCompletionUsage struct {
	PromptTokens             int64 `json:"prompt_tokens"`
	CompletionTokens         int64 `json:"completion_tokens"`
	TotalTokens              int64 `json:"total_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	PromptTokensDetails      struct {
		CachedTokens        int64 `json:"cached_tokens"`
		CacheCreationTokens int64 `json:"cache_creation_tokens"`
		CacheWriteTokens    int64 `json:"cache_write_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

func (u *chatCompletionUsage) toLedger() *ledger.Usage {
	if u == nil {
		return nil
	}
	if u.PromptTokens < 0 || u.CompletionTokens < 0 {
		return nil
	}
	cached := u.PromptTokensDetails.CachedTokens
	if cached < 0 || cached > u.PromptTokens {
		cached = 0
	}
	cacheCreate := u.CacheCreationInputTokens
	if cacheCreate <= 0 {
		cacheCreate = u.PromptTokensDetails.CacheCreationTokens
	}
	if cacheCreate <= 0 {
		cacheCreate = u.PromptTokensDetails.CacheWriteTokens
	}
	if cacheCreate < 0 {
		cacheCreate = 0
	}
	input := u.PromptTokens
	if cacheCreate > input-cached {
		input += cacheCreate
	}
	reasoning := u.CompletionTokensDetails.ReasoningTokens
	if reasoning < 0 || reasoning > u.CompletionTokens {
		reasoning = 0
	}
	res := &ledger.Usage{
		Input:         input,
		Cached:        cached,
		CacheCreation: cacheCreate,
		Output:        u.CompletionTokens,
		Reasoning:     reasoning,
	}
	if !res.Valid() {
		return nil
	}
	return res
}

func isZeroPrice(p ledger.Price) bool {
	c, err := p.Charge(ledger.Usage{Input: 1_000_000, Output: 1_000_000}, true)
	return err == nil && c == 0
}

// gatewayChatCompletions implements OpenAI-compatible POST /gateway/v1/chat/completions
// and POST /v1/chat/completions with Bearer + x-api-key auth, multi-channel failover,
// bidirectional Anthropic channel translation, smart token reservation, sanitized 4xx
// hold release, stream usage fallback estimation, and micro-CNY ledger + daily margin telemetry.
func (s *Server) gatewayChatCompletions(w http.ResponseWriter, r *http.Request) {
	token := gatewayToken(r)
	if token == "" {
		gatewayError(w, 401, "INVALID_MODEL_CREDENTIAL", "模型凭证无效", "", "")
		return
	}
	ctx := r.Context()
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
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
	var fields map[string]json.RawMessage
	if err != nil || json.Unmarshal(raw, &fields) != nil || fields == nil {
		gatewayError(w, 400, "INVALID_REQUEST", "请求必须是有效的 JSON", "", "")
		return
	}
	var model string
	var stream bool
	_ = json.Unmarshal(fields["model"], &model)
	if streamField, ok := fields["stream"]; ok && json.Unmarshal(streamField, &stream) != nil {
		gatewayError(w, 400, "INVALID_REQUEST", "stream 必须是布尔值", "", "")
		return
	}
	if _, hasMessages := fields["messages"]; !hasMessages {
		gatewayError(w, 400, "INVALID_REQUEST", "缺少 messages 字段", "", "")
		return
	}

	affinityKey := buildSessionAffinityKey(i.Tenant, i.Member, model, r, fields)
	candidates, known, err := s.resolveChannelCandidatesWithAffinity(ctx, s.DB, i.Tenant, model, affinityKey)
	if err != nil {
		gatewayError(w, 503, "AUTH_UNAVAILABLE", "暂时无法加载模型路由", "", "")
		return
	}
	if !known {
		gatewayError(w, 403, "MODEL_NOT_ALLOWED", "当前设备没有该模型权限", "", "")
		return
	}
	if len(candidates) == 0 {
		gatewayError(w, 503, "CHANNEL_DRAINED", "该模型的可用渠道当前均处于维护摘流状态，请稍后再试", "", "")
		return
	}
	// Filter candidates by Chat/Anthropic protocol compatibility BEFORE selecting primary.
	var compat []channelCandidate
	for _, c := range candidates {
		if c.Route.ChatURL != "" || c.AnthropicURL != "" {
			compat = append(compat, c)
		}
	}
	hasLiveUpstream := len(compat) > 0
	if hasLiveUpstream {
		candidates = compat
	} else if !s.Config.Demo {
		gatewayError(w, 400, "UNSUPPORTED_MODEL_PROTOCOL", "该模型路由未启用 Chat Completions 协议，请在管理后台的模型渠道中切换协议为 chat_completions 或 both", "", "")
		return
	}
	primary := candidates[0]

	limit := primary.Route.OutputLimit
	for _, field := range []string{"max_completion_tokens", "max_tokens"} {
		if value, ok := fields[field]; ok && string(value) != "null" {
			var requested int64
			if err = json.Unmarshal(value, &requested); err != nil || requested < 1 {
				gatewayError(w, 400, "INVALID_REQUEST", "输出上限无效", "", "")
				return
			}
			if requested < limit {
				limit = requested
			}
		}
	}

	idem := r.Header.Get("Idempotency-Key")
	if len(idem) > 128 {
		gatewayError(w, 400, "INVALID_REQUEST", "幂等键超出长度", "", "")
		return
	}
	l := s.Ledger()
	authorize := func(tx *sql.Tx) error {
		check, err := authDevice(ctx, tx, "model", token)
		if err == nil && check.TenantStatus != "active" {
			return tenantUnavailable(check.TenantStatus)
		}
		if err == nil && check == i {
			return s.modelGranted(ctx, tx, i, model)
		}
		if errors.Is(err, sql.ErrNoRows) || err == nil {
			return unauth
		}
		return err
	}

	request := ledger.Request{
		Tenant: i.Tenant, Member: i.Member, Device: i.Device, MemberName: i.Name,
		DepartmentID: i.Department, DepartmentName: i.DepartmentName, Route: model,
		Key: idem, Digest: protocol.SHA(raw), InputLimit: primary.Route.InputLimit, OutputLimit: limit,
		Endpoint: "/v1/chat/completions", Stream: stream, MeteringOnly: s.BillingMode() == "metering_only",
	}
	guardCfg, releaseGuard, err := s.beginGatewayGuard(ctx, i, raw)
	if err != nil {
		writeGatewayAdmissionError(w, i, err, "", "")
		return
	}
	defer releaseGuard()
	request.SkillSlug, request.SkillVersion, request.SkillInvocationKey = detectSkillMarker(i.Tenant, i.Member, raw)
	res, err := l.ReserveForAdmission(ctx, request, authorize, func(tx *sql.Tx, request *ledger.Request, admittedAt time.Time) error {
		if err := s.requireBillingStorage(ctx, tx); err != nil {
			return err
		}
		price, reserved, qErr := quoteCandidateCeiling(ctx, tx, s, candidates, raw, limit, admittedAt)
		if qErr != nil {
			return qErr
		}
		if err := s.checkQuotedGuardrailsTx(ctx, tx, i, guardCfg, reserved); err != nil {
			return err
		}
		request.Month = billingMonth(admittedAt, i.billingLocation())
		request.Price, request.Reserved = price, reserved
		if !s.Config.Demo && hasLiveUpstream {
			request.DeploymentUseAt = admittedAt.UnixMicro()
		}
		return nil
	})
	if err != nil {
		writeGatewayAdmissionError(w, i, err, res.ID, res.State)
		return
	}
	w.Header().Set("X-YUE-Request-ID", res.ID)
	w.Header().Set("X-YUE-Provider-Attempt-ID", res.Attempt)

	if err = l.DispatchAuthorized(ctx, res, func(tx *sql.Tx) error {
		if err := authorize(tx); err != nil {
			return err
		}
		return s.requireBillingStorage(ctx, tx)
	}); err != nil {
		state := "pending_usage"
		if !errors.Is(err, billingStorageUnavailable) {
			state = releaseBeforeDispatch(l, res.ID)
		}
		writeGatewayAdmissionError(w, i, err, res.ID, state)
		return
	}

	reqStarted := time.Now()
	winnerStart := reqStarted
	var usage *ledger.Usage
	var winner *channelCandidate
	var releaseWinnerInFlight func()
	var ttftWriter *ttftTrackingWriter
	meta := gatewayOutcomeMeta{
		SkillSlug:          res.SkillSlug,
		SkillVersion:       res.SkillVersion,
		SkillInvocationKey: res.SkillInvocationKey,
		Endpoint:           "/v1/chat/completions",
		Stream:             stream,
		StartedAt:          reqStarted,
		FallbackCand:       &primary,
	}
	releaseHold := false
	defer func() {
		if releaseWinnerInFlight != nil {
			releaseWinnerInFlight()
		}
		if ttftWriter != nil && meta.TTFTMS == 0 {
			meta.TTFTMS = ttftWriter.TTFTMS()
		}
		settleGatewayOutcome(s, l, i, res, winner, usage, releaseHold, false, meta)
	}()

	if !hasLiveUpstream {
		winner = &primary
		meta.HTTPStatus = 200
		usage = demoChatCompletion(w, model, stream)
		return
	}

	var resp *http.Response
	var chosenMode string // "chat" | "anthropic"
	for idx := range candidates {
		cand := &candidates[idx]
		meta.FallbackCand = cand
		hasNext := idx+1 < len(candidates)
		upModel := model
		if cand.Route.UpstreamModel != "" {
			upModel = cand.Route.UpstreamModel
		}
		outCap := limit
		if cand.Route.OutputLimit > 0 && outCap > cand.Route.OutputLimit {
			outCap = cand.Route.OutputLimit
		}

		var uReq *http.Request
		var mode string
		if cand.AnthropicURL != "" && cand.Route.ChatURL == "" {
			mode = "anthropic"
			forward, cErr := chatToAnthropicPayload(fields, upModel, outCap, stream)
			if cErr != nil {
				releaseHold = true
				meta.HTTPStatus, meta.ErrorCode = 400, "INVALID_REQUEST"
				gatewayError(w, 400, "INVALID_REQUEST", cErr.Error(), res.ID, "released")
				return
			}
			uReq, err = http.NewRequestWithContext(ctx, http.MethodPost, cand.AnthropicURL, bytes.NewReader(forward))
			if err == nil {
				uReq.Header.Set("Content-Type", "application/json")
				applyChannelAuthAndHeaders(uReq, cand.Route.Key, cand.APIKeyHeader, cand.CustomHeaders, true)
				uReq.Header.Set("anthropic-version", "2023-06-01")
				if stream {
					uReq.Header.Set("Accept", "text/event-stream")
				}
			}
		} else {
			mode = "chat"
			upFields := make(map[string]json.RawMessage, len(fields)+2)
			for k, v := range fields {
				upFields[k] = v
			}
			for _, field := range []string{"max_completion_tokens", "max_tokens"} {
				if value, ok := upFields[field]; ok && string(value) != "null" {
					var requested int64
					if json.Unmarshal(value, &requested) == nil && requested > 0 {
						upFields[field] = json.RawMessage(fmt.Sprint(min(requested, outCap)))
					}
				}
			}
			if _, hasMax := upFields["max_tokens"]; !hasMax {
				if _, hasMaxComp := upFields["max_completion_tokens"]; !hasMaxComp {
					upFields["max_tokens"] = json.RawMessage(fmt.Sprint(outCap))
				}
			}
			if encoded, mErr := json.Marshal(upModel); mErr == nil {
				upFields["model"] = encoded
			}
			if stream {
				if _, ok := upFields["stream_options"]; !ok {
					upFields["stream_options"] = json.RawMessage(`{"include_usage":true}`)
				}
			}
			forward, mErr := json.Marshal(upFields)
			if mErr != nil {
				releaseHold = true
				meta.HTTPStatus, meta.ErrorCode = 400, "INVALID_REQUEST"
				gatewayError(w, 400, "INVALID_REQUEST", "请求无效", res.ID, "released")
				return
			}
			uReq, err = http.NewRequestWithContext(ctx, http.MethodPost, cand.Route.ChatURL, bytes.NewReader(forward))
			if err == nil {
				uReq.Header.Set("Content-Type", "application/json")
				applyChannelAuthAndHeaders(uReq, cand.Route.Key, cand.APIKeyHeader, cand.CustomHeaders, false)
				if stream {
					uReq.Header.Set("Accept", "text/event-stream")
				}
			}
		}
		if err != nil {
			s.opsRuntime.ClearStickyChannel(affinityKey, cand.ChannelID)
			if hasNext {
				meta.FailoverAttempts++
				s.recordChannelFailoverWithMeta(ctx, i.Tenant, *cand, candidates[idx+1].ChannelID, 0, "", err.Error(), 0, i.billingLocation())
				continue
			}
			releaseHold = true
			meta.HTTPStatus, meta.ErrorCode = 503, "MODEL_UNCONFIGURED"
			gatewayError(w, 503, "MODEL_UNCONFIGURED", "上游地址无效", res.ID, "released")
			return
		}
		uReq.Header.Set("X-YUE-Request-ID", res.ID)
		uReq.Header.Set("X-YUE-Provider-Attempt-ID", res.Attempt)

		endInFlight := s.opsRuntime.StartRequest(cand.ChannelID)
		attemptStart := time.Now()
		doResp, doErr := s.httpClientForChannel(cand).Do(uReq)
		attemptMS := time.Since(attemptStart).Milliseconds()
		if doErr != nil {
			endInFlight()
			s.opsRuntime.ClearStickyChannel(affinityKey, cand.ChannelID)
			nextID := ""
			if hasNext {
				nextID = candidates[idx+1].ChannelID
			}
			s.recordChannelFailoverWithMeta(ctx, i.Tenant, *cand, nextID, 0, "", doErr.Error(), attemptMS, i.billingLocation())
			if hasNext {
				meta.FailoverAttempts++
				continue
			}
			meta.HTTPStatus = 502
			meta.ErrorCode = classifyGatewayErrorCode(doErr, 0)
			if isPreSendNetworkError(doErr) {
				releaseHold = true
				gatewayError(w, 502, meta.ErrorCode, "无法连接上游模型服务，已释放预扣额度", res.ID, "released")
				return
			}
			gatewayError(w, 502, "UPSTREAM_UNAVAILABLE", "上游模型服务暂不可用", res.ID, "reconciliation_required")
			return
		}

		if doResp.StatusCode >= 200 && doResp.StatusCode < 300 {
			if stream {
				ct, _, _ := mime.ParseMediaType(doResp.Header.Get("Content-Type"))
				if ct != "" && ct != "text/event-stream" && hasNext {
					errSnippet, _ := io.ReadAll(io.LimitReader(doResp.Body, 4<<10))
					doResp.Body.Close()
					endInFlight()
					s.opsRuntime.ClearStickyChannel(affinityKey, cand.ChannelID)
					meta.FailoverAttempts++
					s.recordChannelFailoverWithMeta(ctx, i.Tenant, *cand, candidates[idx+1].ChannelID, 502, "", fmt.Sprintf("non-SSE 200 (%s): %s", doResp.Header.Get("Content-Type"), string(errSnippet)), attemptMS, i.billingLocation())
					continue
				}
			}
			winner = cand
			winnerStart, meta.StartedAt = attemptStart, attemptStart
			chosenMode = mode
			resp = doResp
			releaseWinnerInFlight = endInFlight
			meta.HTTPStatus = doResp.StatusCode
			if !stream {
				meta.TTFTMS = max(time.Since(attemptStart).Milliseconds(), 1)
			}
			if cand.ChannelID != "" {
				s.opsRuntime.SetStickyChannel(affinityKey, cand.ChannelID, time.Now().Unix())
			}
			break
		}

		endInFlight()
		errBody, _ := io.ReadAll(io.LimitReader(doResp.Body, 64<<10))
		retryAfter := doResp.Header.Get("Retry-After")
		doResp.Body.Close()
		if isChannelFailoverError(nil, doResp.StatusCode, hasNext) {
			s.opsRuntime.ClearStickyChannel(affinityKey, cand.ChannelID)
			nextID := ""
			if hasNext {
				nextID = candidates[idx+1].ChannelID
			}
			s.recordChannelFailoverWithMeta(ctx, i.Tenant, *cand, nextID, doResp.StatusCode, retryAfter, fmt.Sprintf("HTTP %d: %s", doResp.StatusCode, string(errBody)), attemptMS, i.billingLocation())
			if hasNext {
				meta.FailoverAttempts++
				continue
			}
		}
		meta.HTTPStatus = doResp.StatusCode
		meta.ErrorCode = classifyGatewayErrorCode(nil, doResp.StatusCode)
		if doResp.StatusCode >= 400 && doResp.StatusCode < 500 {
			releaseHold = true
			writeSanitizedUpstream4xx(w, doResp.StatusCode, errBody, res.ID)
			return
		}
		gatewayError(w, 502, "UPSTREAM_UNKNOWN", "上游模型服务未正常完成，费用待核对", res.ID, "reconciliation_required")
		return
	}
	if resp == nil {
		meta.HTTPStatus, meta.ErrorCode = 502, "UPSTREAM_UNAVAILABLE"
		gatewayError(w, 502, "UPSTREAM_UNAVAILABLE", "上游模型服务暂不可用", res.ID, "reconciliation_required")
		return
	}
	defer resp.Body.Close()

	if chosenMode == "anthropic" {
		if !stream {
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, 16<<20|1))
			if readErr != nil || len(body) > 16<<20 || !json.Valid(body) {
				meta.HTTPStatus, meta.ErrorCode = 502, "UPSTREAM_UNKNOWN"
				gatewayError(w, 502, "UPSTREAM_UNKNOWN", "模型返回不可用", res.ID, "reconciliation_required")
				return
			}
			u, convErr := writeAnthropicSyncAsChat(w, body, model, raw)
			if convErr != nil {
				meta.HTTPStatus, meta.ErrorCode = 502, "UPSTREAM_UNKNOWN"
				gatewayError(w, 502, "UPSTREAM_UNKNOWN", "模型响应转换失败", res.ID, "reconciliation_required")
				return
			}
			usage = u
			return
		}
		ttftWriter = newTTFTTrackingWriter(w, winnerStart)
		usage = streamAnthropicSSEAsChat(ttftWriter, resp.Body, model, raw)
		return
	}

	if !stream {
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 16<<20|1))
		if readErr != nil || len(body) > 16<<20 || !json.Valid(body) {
			meta.HTTPStatus, meta.ErrorCode = 502, "UPSTREAM_UNKNOWN"
			gatewayError(w, 502, "UPSTREAM_UNKNOWN", "模型返回不可用", res.ID, "reconciliation_required")
			return
		}
		var parsed struct {
			Choices []struct {
				Message struct {
					Content   string          `json:"content"`
					ToolCalls json.RawMessage `json:"tool_calls"`
				} `json:"message"`
			} `json:"choices"`
			Usage *chatCompletionUsage `json:"usage"`
		}
		if json.Unmarshal(body, &parsed) == nil && parsed.Usage != nil {
			usage = parsed.Usage.toLedger()
		}
		if usage == nil && winner.Route.Dynamic {
			var outBytes int64
			for _, c := range parsed.Choices {
				outBytes += int64(len(c.Message.Content) + len(c.Message.ToolCalls))
			}
			usage = estimateStreamFallbackUsage(raw, outBytes)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
		return
	}

	setSSE(w)
	ttftWriter = newTTFTTrackingWriter(w, winnerStart)
	usage = copyChatSSEWithFallback(ttftWriter, resp.Body, raw, winner.Route.Dynamic)
}

func copyChatSSEWithFallback(w http.ResponseWriter, body io.Reader, rawInput []byte, fallbackEstimate bool) *ledger.Usage {
	flusher, _ := w.(http.Flusher)
	reader := bufio.NewReaderSize(body, 32<<10)
	var usage *ledger.Usage
	var streamedOutputBytes int64
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			_, _ = w.Write(line)
			if flusher != nil {
				flusher.Flush()
			}
			trimmed := bytes.TrimSpace(line)
			if bytes.HasPrefix(trimmed, []byte("data:")) {
				payload := bytes.TrimSpace(bytes.TrimPrefix(trimmed, []byte("data:")))
				if len(payload) > 0 && !bytes.Equal(payload, []byte("[DONE]")) {
					var chunk struct {
						Choices []struct {
							Delta struct {
								Content          string          `json:"content"`
								ReasoningContent string          `json:"reasoning_content"`
								ToolCalls        json.RawMessage `json:"tool_calls"`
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
							streamedOutputBytes += int64(len(ch.Delta.Content) + len(ch.Delta.ReasoningContent) + len(ch.Delta.ToolCalls)/2)
						}
					}
				}
			}
		}
		if err != nil {
			break
		}
	}
	if usage == nil && fallbackEstimate {
		return estimateStreamFallbackUsage(rawInput, streamedOutputBytes)
	}
	return usage
}

func demoChatCompletion(w http.ResponseWriter, model string, stream bool) *ledger.Usage {
	id := "chatcmpl-" + uuid.NewString()
	now := time.Now().Unix()
	content := "这是 YUE 企业 AI 工作台（演练模式）返回的 Chat Completions 测试响应。请在管理后台的「模型权限 → 模型渠道」添加真实模型（如通义千问、DeepSeek、Ollama/vLLM 或 OpenAI）。"
	usage := &ledger.Usage{Input: 24, Output: 48}
	if !stream {
		respond(w, 200, map[string]any{
			"id": id, "object": "chat.completion", "created": now, "model": model,
			"choices": []map[string]any{{
				"index": 0, "finish_reason": "stop",
				"message": map[string]string{"role": "assistant", "content": content},
			}},
			"usage": map[string]int64{"prompt_tokens": usage.Input, "completion_tokens": usage.Output, "total_tokens": usage.Input + usage.Output},
		})
		return usage
	}
	setSSE(w)
	flusher, _ := w.(http.Flusher)
	chunks := []any{
		map[string]any{"id": id, "object": "chat.completion.chunk", "created": now, "model": model,
			"choices": []map[string]any{{"index": 0, "delta": map[string]string{"role": "assistant", "content": content}, "finish_reason": nil}}},
		map[string]any{"id": id, "object": "chat.completion.chunk", "created": now, "model": model,
			"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
			"usage":   map[string]int64{"prompt_tokens": usage.Input, "completion_tokens": usage.Output, "total_tokens": usage.Input + usage.Output}},
	}
	for _, chunk := range chunks {
		b, _ := json.Marshal(chunk)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		if flusher != nil {
			flusher.Flush()
		}
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
	return usage
}
