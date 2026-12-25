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
	"mime"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func anthropicError(w http.ResponseWriter, status int, errType, code, message, reqID, billingState string) {
	if errType == "" {
		switch status {
		case 400, 413, 422:
			errType = "invalid_request_error"
		case 401:
			errType = "authentication_error"
		case 402, 403:
			errType = "permission_error"
		case 404:
			errType = "not_found_error"
		case 429:
			errType = "rate_limit_error"
		default:
			errType = "api_error"
		}
	}
	respond(w, status, map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":          errType,
			"code":          code,
			"message":       message,
			"request_id":    reqID,
			"billing_state": billingState,
		},
	})
}

func writeSanitizedAnthropic4xx(w http.ResponseWriter, status int, rawBody []byte, reqID string, secrets ...string) {
	switch status {
	case 401, 403:
		anthropicError(w, 502, "api_error", "UPSTREAM_AUTH_ERROR", "上游模型渠道鉴权失败，请联系管理员检查渠道密钥", reqID, "released")
	case 404:
		anthropicError(w, 502, "not_found_error", "UPSTREAM_NOT_FOUND", "上游模型不存在或接口路径不匹配", reqID, "released")
	case 429:
		anthropicError(w, 429, "rate_limit_error", "UPSTREAM_RATE_LIMITED", "上游模型渠道触发限流，请稍后重试", reqID, "released")
	default:
		outStatus := status
		if outStatus < 400 || outStatus >= 500 {
			outStatus = 400
		}
		anthropicError(w, outStatus, "invalid_request_error", "UPSTREAM_BAD_REQUEST", sanitizeUpstreamClientMessageWithSecrets(rawBody, secrets...), reqID, "released")
	}
}

type anthropicUsagePayload struct {
	InputTokens              int64 `json:"input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
}

func (u *anthropicUsagePayload) toLedger() *ledger.Usage {
	if u == nil {
		return nil
	}
	if u.InputTokens < 0 || u.CacheCreationInputTokens < 0 || u.CacheReadInputTokens < 0 || u.OutputTokens < 0 {
		return nil
	}
	totalInput := u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens
	cached := u.CacheReadInputTokens
	cacheCreate := u.CacheCreationInputTokens
	if cached+cacheCreate > totalInput {
		cached, cacheCreate = 0, 0
	}
	res := &ledger.Usage{
		Input:         totalInput,
		Cached:        cached,
		CacheCreation: cacheCreate,
		Output:        u.OutputTokens,
	}
	if !res.Valid() {
		return nil
	}
	return res
}

// gatewayAnthropicCountTokens implements POST /gateway/v1/messages/count_tokens and POST /v1/messages/count_tokens.
func (s *Server) gatewayAnthropicCountTokens(w http.ResponseWriter, r *http.Request) {
	token := gatewayToken(r)
	if token == "" {
		anthropicError(w, 401, "authentication_error", "INVALID_MODEL_CREDENTIAL", "模型凭证无效", "", "")
		return
	}
	ctx := r.Context()
	i, err := authDevice(ctx, s.DB, "model", token)
	if errors.Is(err, sql.ErrNoRows) {
		anthropicError(w, 401, "authentication_error", "INVALID_MODEL_CREDENTIAL", "模型凭证已失效", "", "")
		return
	}
	if err != nil {
		anthropicError(w, 503, "api_error", "AUTH_UNAVAILABLE", "暂时无法验证模型准入", "", "")
		return
	}
	if i.TenantStatus != "active" {
		reason := tenantUnavailable(i.TenantStatus)
		anthropicError(w, reason.status, "", reason.code, reason.message, "", "")
		return
	}

	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
	var fields map[string]json.RawMessage
	if err != nil || json.Unmarshal(raw, &fields) != nil || fields == nil {
		anthropicError(w, 400, "invalid_request_error", "INVALID_REQUEST", "请求必须是有效的 JSON", "", "")
		return
	}
	var model string
	_ = json.Unmarshal(fields["model"], &model)
	if _, hasMessages := fields["messages"]; !hasMessages {
		anthropicError(w, 400, "invalid_request_error", "INVALID_REQUEST", "缺少 messages 字段", "", "")
		return
	}

	cands, known, err := s.resolveChannelCandidates(ctx, s.DB, i.Tenant, model)
	if err != nil {
		anthropicError(w, 503, "api_error", "AUTH_UNAVAILABLE", "暂时无法加载模型路由", "", "")
		return
	}
	if !known || len(cands) == 0 {
		anthropicError(w, 403, "permission_error", "MODEL_NOT_ALLOWED", "当前凭证没有该模型权限", "", "")
		return
	}
	if err := s.modelGranted(ctx, s.DB, i, model); err != nil {
		anthropicError(w, 403, "permission_error", "MODEL_NOT_ALLOWED", "当前成员没有该模型权限", "", "")
		return
	}

	// If native Anthropic upstream is configured, try upstream /messages/count_tokens first with short timeout.
	if cands[0].AnthropicURL != "" {
		upFields := map[string]json.RawMessage{}
		for k, v := range fields {
			upFields[k] = v
		}
		if cands[0].Route.UpstreamModel != "" {
			if encoded, mErr := json.Marshal(cands[0].Route.UpstreamModel); mErr == nil {
				upFields["model"] = encoded
			}
		}
		if upBody, mErr := json.Marshal(upFields); mErr == nil {
			countCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
			uReq, reqErr := http.NewRequestWithContext(countCtx, http.MethodPost, cands[0].AnthropicURL+"/count_tokens", bytes.NewReader(upBody))
			if reqErr == nil {
				uReq.Header.Set("Content-Type", "application/json")
				applyChannelAuthAndHeaders(uReq, cands[0].Route.Key, cands[0].APIKeyHeader, cands[0].CustomHeaders, true)
				ver := r.Header.Get("anthropic-version")
				if ver == "" {
					ver = "2023-06-01"
				}
				uReq.Header.Set("anthropic-version", ver)
				if resp, doErr := s.httpClientForChannel(&cands[0]).Do(uReq); doErr == nil {
					b, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
					resp.Body.Close()
					var cnt struct {
						InputTokens *int64 `json:"input_tokens"`
					}
					if resp.StatusCode == 200 && json.Unmarshal(b, &cnt) == nil && cnt.InputTokens != nil && *cnt.InputTokens >= 0 {
						cancel()
						respond(w, 200, map[string]int64{"input_tokens": *cnt.InputTokens})
						return
					}
				}
			}
			cancel()
		}
	}

	respond(w, 200, map[string]int64{"input_tokens": estimateAnthropicPayloadTokens(fields)})
}

func estimateAnthropicPayloadTokens(fields map[string]json.RawMessage) int64 {
	var total int64 = 8 // base framing tokens
	countText := func(s string) int64 {
		if s == "" {
			return 0
		}
		var ascii, cjk int64
		for _, r := range s {
			if r < 128 {
				ascii++
			} else {
				cjk++
			}
		}
		return (ascii+3)/4 + (cjk*2+2)/3
	}
	if sys, ok := fields["system"]; ok {
		total += countText(extractAnthropicSystemText(sys))
	}
	var msgs []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(fields["messages"], &msgs) == nil {
		for _, m := range msgs {
			total += 4
			var s string
			if json.Unmarshal(m.Content, &s) == nil {
				total += countText(s)
				continue
			}
			var blocks []map[string]any
			if json.Unmarshal(m.Content, &blocks) == nil {
				for _, b := range blocks {
					typ, _ := b["type"].(string)
					switch typ {
					case "image":
						total += 1024
					case "text":
						t, _ := b["text"].(string)
						total += countText(t)
					case "thinking":
						t, _ := b["thinking"].(string)
						total += countText(t)
					default:
						rawB, _ := json.Marshal(b)
						total += int64(utf8.RuneCount(rawB)+3) / 4
					}
				}
			}
		}
	}
	if tools, ok := fields["tools"]; ok && len(tools) > 2 {
		total += int64(len(tools)+3) / 4
	}
	if total < 1 {
		total = 1
	}
	return total
}

// gatewayAnthropicMessages implements POST /gateway/v1/messages and POST /v1/messages,
// supporting native Anthropic channels AND automatic bidirectional translation with
// OpenAI Chat Completions channels + primary/backup failover + micro-CNY ledger settlement.
func (s *Server) gatewayAnthropicMessages(w http.ResponseWriter, r *http.Request) {
	token := gatewayToken(r)
	if token == "" {
		anthropicError(w, 401, "authentication_error", "INVALID_MODEL_CREDENTIAL", "模型凭证无效", "", "")
		return
	}
	ctx := r.Context()
	i, err := authDevice(ctx, s.DB, "model", token)
	if errors.Is(err, sql.ErrNoRows) {
		anthropicError(w, 401, "authentication_error", "INVALID_MODEL_CREDENTIAL", "模型凭证已失效", "", "")
		return
	}
	if err != nil {
		anthropicError(w, 503, "api_error", "AUTH_UNAVAILABLE", "暂时无法验证模型准入", "", "")
		return
	}
	if i.TenantStatus != "active" {
		reason := tenantUnavailable(i.TenantStatus)
		anthropicError(w, reason.status, "", reason.code, reason.message, "", "")
		return
	}

	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
	var fields map[string]json.RawMessage
	if err != nil || json.Unmarshal(raw, &fields) != nil || fields == nil {
		anthropicError(w, 400, "invalid_request_error", "INVALID_REQUEST", "请求必须是有效的 JSON", "", "")
		return
	}
	var model string
	var stream bool
	_ = json.Unmarshal(fields["model"], &model)
	if streamField, ok := fields["stream"]; ok && json.Unmarshal(streamField, &stream) != nil {
		anthropicError(w, 400, "invalid_request_error", "INVALID_REQUEST", "stream 必须是布尔值", "", "")
		return
	}
	if _, hasMessages := fields["messages"]; !hasMessages {
		anthropicError(w, 400, "invalid_request_error", "INVALID_REQUEST", "缺少 messages 字段", "", "")
		return
	}

	affinityKey := buildSessionAffinityKey(i.Tenant, i.Member, model, r, fields)
	candidates, known, err := s.resolveChannelCandidatesWithAffinity(ctx, s.DB, i.Tenant, model, affinityKey)
	if err != nil {
		anthropicError(w, 503, "api_error", "AUTH_UNAVAILABLE", "暂时无法加载模型路由", "", "")
		return
	}
	if !known {
		anthropicError(w, 403, "permission_error", "MODEL_NOT_ALLOWED", "当前凭证没有该模型权限", "", "")
		return
	}
	if len(candidates) == 0 {
		anthropicError(w, 503, "api_error", "CHANNEL_DRAINED", "该模型的可用渠道当前均处于维护摘流状态，请稍后再试", "", "")
		return
	}
	primary := candidates[0]

	limit := primary.Route.OutputLimit
	if limit <= 0 {
		limit = 8192
	}
	if rawMax, ok := fields["max_tokens"]; ok && string(rawMax) != "null" {
		var requested int64
		if json.Unmarshal(rawMax, &requested) != nil || requested < 1 {
			anthropicError(w, 400, "invalid_request_error", "INVALID_REQUEST", "max_tokens 必须是正整数", "", "")
			return
		}
		if primary.Route.OutputLimit > 0 {
			limit = min(requested, primary.Route.OutputLimit)
		} else {
			limit = requested
		}
	}

	idem := r.Header.Get("Idempotency-Key")
	if len(idem) > 128 {
		anthropicError(w, 400, "invalid_request_error", "INVALID_REQUEST", "幂等键超出长度", "", "")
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

	hasLiveUpstream := primary.AnthropicURL != "" || primary.Route.ChatURL != "" || primary.Route.Responses != ""
	request := ledger.Request{
		Tenant: i.Tenant, Member: i.Member, Device: i.Device, MemberName: i.Name,
		DepartmentID: i.Department, DepartmentName: i.DepartmentName, Route: model,
		Key: idem, Digest: protocol.SHA(raw), InputLimit: primary.Route.InputLimit, OutputLimit: limit,
		Endpoint: "/v1/messages", Stream: stream, MeteringOnly: s.BillingMode() == "metering_only",
	}
	guardCfg, releaseGuard, err := s.beginGatewayGuard(ctx, i, raw)
	if err != nil {
		writeAnthropicAdmissionError(w, i, err, "", "")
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
		writeAnthropicAdmissionError(w, i, err, res.ID, res.State)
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
		writeAnthropicAdmissionError(w, i, err, res.ID, state)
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
		Endpoint:           "/v1/messages",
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

	if !hasLiveUpstream && s.Config.Demo {
		winner = &primary
		meta.HTTPStatus = 200
		usage = demoAnthropicMessage(w, model, stream)
		return
	}

	// Try candidate channels in priority/health order BEFORE writing first byte to client.
	var lastResp *http.Response
	var lastErr error
	var chosenMode string // "anthropic" | "chat"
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
		if cand.AnthropicURL != "" {
			mode = "anthropic"
			upFields := make(map[string]json.RawMessage, len(fields))
			for k, v := range fields {
				upFields[k] = v
			}
			if encoded, mErr := json.Marshal(upModel); mErr == nil {
				upFields["model"] = encoded
			}
			upFields["max_tokens"] = json.RawMessage(fmt.Sprint(outCap))
			forward, mErr := json.Marshal(upFields)
			if mErr != nil {
				releaseHold = true
				meta.HTTPStatus, meta.ErrorCode = 400, "INVALID_REQUEST"
				anthropicError(w, 400, "invalid_request_error", "INVALID_REQUEST", "请求格式无效", res.ID, "released")
				return
			}
			uReq, err = http.NewRequestWithContext(ctx, http.MethodPost, cand.AnthropicURL, bytes.NewReader(forward))
			if err == nil {
				uReq.Header.Set("Content-Type", "application/json")
				applyChannelAuthAndHeaders(uReq, cand.Route.Key, cand.APIKeyHeader, cand.CustomHeaders, true)
				ver := r.Header.Get("anthropic-version")
				if ver == "" {
					ver = "2023-06-01"
				}
				uReq.Header.Set("anthropic-version", ver)
				if beta := r.Header.Get("anthropic-beta"); beta != "" && len(beta) <= 256 {
					uReq.Header.Set("anthropic-beta", beta)
				}
				if stream {
					uReq.Header.Set("Accept", "text/event-stream")
				}
			}
		} else {
			mode = "chat"
			targetURL := cand.Route.ChatURL
			if targetURL == "" && cand.BaseURL != "" {
				targetURL, _ = deriveChannelEndpoints(cand.BaseURL, "chat_completions")
			}
			if targetURL == "" && cand.Route.Responses != "" {
				targetURL = replacePathSuffixPreservingQuery(cand.Route.Responses, "/responses", "/chat/completions")
			}
			forward, cErr := anthropicToChatPayload(fields, upModel, outCap, stream)
			if cErr != nil {
				releaseHold = true
				meta.HTTPStatus, meta.ErrorCode = 400, "INVALID_REQUEST"
				anthropicError(w, 400, "invalid_request_error", "INVALID_REQUEST", cErr.Error(), res.ID, "released")
				return
			}
			uReq, err = http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(forward))
			if err == nil {
				uReq.Header.Set("Content-Type", "application/json")
				applyChannelAuthAndHeaders(uReq, cand.Route.Key, cand.APIKeyHeader, cand.CustomHeaders, false)
				if stream {
					uReq.Header.Set("Accept", "text/event-stream")
				}
			}
		}
		if err != nil {
			lastErr = err
			s.opsRuntime.ClearStickyChannel(affinityKey, cand.ChannelID)
			if hasNext {
				meta.FailoverAttempts++
				s.recordChannelFailoverWithMeta(ctx, i.Tenant, *cand, candidates[idx+1].ChannelID, 0, "", err.Error(), 0, i.billingLocation())
				continue
			}
			break
		}
		uReq.Header.Set("X-YUE-Request-ID", res.ID)
		uReq.Header.Set("X-YUE-Provider-Attempt-ID", res.Attempt)

		endInFlight := s.opsRuntime.StartRequest(cand.ChannelID)
		attemptStart := time.Now()
		resp, doErr := s.httpClientForChannel(cand).Do(uReq)
		attemptMS := time.Since(attemptStart).Milliseconds()
		if doErr != nil {
			endInFlight()
			lastErr = doErr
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
			break
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if stream {
				ct, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
				if ct != "" && ct != "text/event-stream" && hasNext {
					errSnippet, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
					resp.Body.Close()
					endInFlight()
					s.opsRuntime.ClearStickyChannel(affinityKey, cand.ChannelID)
					meta.FailoverAttempts++
					s.recordChannelFailoverWithMeta(ctx, i.Tenant, *cand, candidates[idx+1].ChannelID, 502, "", fmt.Sprintf("non-SSE 200 (%s): %s", resp.Header.Get("Content-Type"), string(errSnippet)), attemptMS, i.billingLocation())
					continue
				}
			}
			winner = cand
			winnerStart, meta.StartedAt = attemptStart, attemptStart
			chosenMode = mode
			lastResp = resp
			releaseWinnerInFlight = endInFlight
			meta.HTTPStatus = resp.StatusCode
			if !stream {
				meta.TTFTMS = max(time.Since(attemptStart).Milliseconds(), 1)
			}
			if cand.ChannelID != "" {
				s.opsRuntime.SetStickyChannel(affinityKey, cand.ChannelID, time.Now().Unix())
			}
			break
		}

		endInFlight()
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		retryAfter := resp.Header.Get("Retry-After")
		resp.Body.Close()
		if isChannelFailoverError(nil, resp.StatusCode, hasNext) {
			s.opsRuntime.ClearStickyChannel(affinityKey, cand.ChannelID)
			nextID := ""
			if hasNext {
				nextID = candidates[idx+1].ChannelID
			}
			s.recordChannelFailoverWithMeta(ctx, i.Tenant, *cand, nextID, resp.StatusCode, retryAfter, fmt.Sprintf("HTTP %d: %s", resp.StatusCode, string(errBody)), attemptMS, i.billingLocation())
			if hasNext {
				meta.FailoverAttempts++
				continue
			}
		}
		meta.HTTPStatus = resp.StatusCode
		meta.ErrorCode = classifyGatewayErrorCode(nil, resp.StatusCode)
		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			releaseHold = true
			writeSanitizedAnthropic4xx(w, resp.StatusCode, errBody, res.ID, collectChannelSecrets(cand.Route.Key, cand.CustomHeaders, cand.ProxyURL)...)
			return
		}
		anthropicError(w, 502, "api_error", "UPSTREAM_UNKNOWN", "上游模型服务未正常完成，费用待核对", res.ID, "reconciliation_required")
		return
	}

	if lastResp == nil {
		meta.HTTPStatus = 502
		meta.ErrorCode = classifyGatewayErrorCode(lastErr, 0)
		if meta.ErrorCode == "" {
			meta.ErrorCode = "UPSTREAM_UNAVAILABLE"
		}
		if isPreSendNetworkError(lastErr) {
			releaseHold = true
			anthropicError(w, 502, "api_error", meta.ErrorCode, "无法连接上游模型服务，已释放预扣额度", res.ID, "released")
			return
		}
		anthropicError(w, 502, "api_error", "UPSTREAM_UNAVAILABLE", "上游模型服务暂不可用", res.ID, "reconciliation_required")
		return
	}
	defer lastResp.Body.Close()

	if chosenMode == "anthropic" {
		if !stream {
			body, readErr := io.ReadAll(io.LimitReader(lastResp.Body, 16<<20|1))
			if readErr != nil || len(body) > 16<<20 || !json.Valid(body) {
				meta.HTTPStatus, meta.ErrorCode = 502, "UPSTREAM_UNKNOWN"
				anthropicError(w, 502, "api_error", "UPSTREAM_UNKNOWN", "模型返回不可用", res.ID, "reconciliation_required")
				return
			}
			var parsed struct {
				Usage *anthropicUsagePayload `json:"usage"`
			}
			if json.Unmarshal(body, &parsed) == nil && parsed.Usage != nil {
				usage = parsed.Usage.toLedger()
			}
			if usage == nil && winner.Route.Dynamic {
				usage = estimateStreamFallbackUsage(raw, int64(len(body))/2)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
			return
		}
		setSSE(w)
		ttftWriter = newTTFTTrackingWriter(w, winnerStart)
		usage = copyNativeAnthropicSSE(ttftWriter, lastResp.Body, raw, winner.Route.Dynamic)
		return
	}

	// Translated mode: OpenAI Chat Completions upstream -> Anthropic Messages response/SSE
	if !stream {
		body, readErr := io.ReadAll(io.LimitReader(lastResp.Body, 16<<20|1))
		if readErr != nil || len(body) > 16<<20 || !json.Valid(body) {
			meta.HTTPStatus, meta.ErrorCode = 502, "UPSTREAM_UNKNOWN"
			anthropicError(w, 502, "api_error", "UPSTREAM_UNKNOWN", "模型返回不可用", res.ID, "reconciliation_required")
			return
		}
		u, convErr := writeChatSyncAsAnthropic(w, body, model, raw)
		if convErr != nil {
			meta.HTTPStatus, meta.ErrorCode = 502, "UPSTREAM_UNKNOWN"
			anthropicError(w, 502, "api_error", "UPSTREAM_UNKNOWN", "模型响应协议转换失败", res.ID, "reconciliation_required")
			return
		}
		usage = u
		return
	}
	ttftWriter = newTTFTTrackingWriter(w, winnerStart)
	usage = streamChatSSEAsAnthropic(ttftWriter, lastResp.Body, model, raw)
}

func extractAnthropicSystemText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		var parts []string
		for _, b := range blocks {
			if (b.Type == "text" || b.Type == "") && b.Text != "" {
				parts = append(parts, b.Text)
			}
		}
		return strings.Join(parts, "\n\n")
	}
	return ""
}

func extractAnthropicToolResultContent(raw any) string {
	switch x := raw.(type) {
	case string:
		return x
	case []any:
		var parts []string
		for _, elem := range x {
			if m, ok := elem.(map[string]any); ok {
				if t, _ := m["text"].(string); t != "" {
					parts = append(parts, t)
				} else {
					b, _ := json.Marshal(m)
					parts = append(parts, string(b))
				}
			}
		}
		return strings.Join(parts, "\n")
	case nil:
		return ""
	default:
		b, _ := json.Marshal(x)
		return string(b)
	}
}

// anthropicToChatPayload translates an Anthropic `/v1/messages` request payload
// into an OpenAI `/v1/chat/completions` payload (handling system arrays, user/assistant
// text, base64/url images, thinking blocks, tool_use, tool_result, tools & tool_choice).
func anthropicToChatPayload(fields map[string]json.RawMessage, upstreamModel string, maxTokens int64, stream bool) ([]byte, error) {
	chatReq := map[string]any{
		"model":      upstreamModel,
		"max_tokens": maxTokens,
		"stream":     stream,
	}
	if stream {
		chatReq["stream_options"] = map[string]any{"include_usage": true}
	}
	for _, passField := range []string{"temperature", "top_p"} {
		if raw, ok := fields[passField]; ok && len(raw) > 0 && string(raw) != "null" {
			chatReq[passField] = raw
		}
	}
	if rawStop, ok := fields["stop_sequences"]; ok && len(rawStop) > 0 && string(rawStop) != "null" {
		var stops []string
		if json.Unmarshal(rawStop, &stops) == nil && len(stops) > 0 {
			chatReq["stop"] = stops
		}
	}

	var outMessages []map[string]any
	if sysText := extractAnthropicSystemText(fields["system"]); strings.TrimSpace(sysText) != "" {
		outMessages = append(outMessages, map[string]any{"role": "system", "content": sysText})
	}

	var inMessages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(fields["messages"], &inMessages); err != nil {
		return nil, errors.New("messages 字段格式无效")
	}

	for _, m := range inMessages {
		role := strings.TrimSpace(m.Role)
		if role != "user" && role != "assistant" {
			role = "user"
		}
		var plain string
		if json.Unmarshal(m.Content, &plain) == nil {
			outMessages = append(outMessages, map[string]any{"role": role, "content": plain})
			continue
		}
		var blocks []map[string]any
		if json.Unmarshal(m.Content, &blocks) != nil {
			continue
		}

		if role == "user" {
			var toolMsgs []map[string]any
			var userParts []map[string]any
			allText := true
			var textBuf strings.Builder

			for _, b := range blocks {
				bType, _ := b["type"].(string)
				switch bType {
				case "tool_result":
					toolID, _ := b["tool_use_id"].(string)
					contentStr := extractAnthropicToolResultContent(b["content"])
					if isErr, _ := b["is_error"].(bool); isErr && !strings.HasPrefix(contentStr, "Error:") {
						contentStr = "Error: " + contentStr
					}
					toolMsgs = append(toolMsgs, map[string]any{
						"role":         "tool",
						"tool_call_id": toolID,
						"content":      contentStr,
					})
				case "image":
					allText = false
					if src, ok := b["source"].(map[string]any); ok {
						srcType, _ := src["type"].(string)
						switch srcType {
						case "base64":
							mediaType, _ := src["media_type"].(string)
							if mediaType == "" {
								mediaType = "image/png"
							}
							dataStr, _ := src["data"].(string)
							if dataStr != "" {
								userParts = append(userParts, map[string]any{
									"type":      "image_url",
									"image_url": map[string]any{"url": "data:" + mediaType + ";base64," + dataStr},
								})
							}
						case "url":
							if u, _ := src["url"].(string); u != "" {
								userParts = append(userParts, map[string]any{
									"type":      "image_url",
									"image_url": map[string]any{"url": u},
								})
							}
						}
					}
				case "text", "":
					t, _ := b["text"].(string)
					if t != "" {
						if textBuf.Len() > 0 {
							textBuf.WriteString("\n")
						}
						textBuf.WriteString(t)
						userParts = append(userParts, map[string]any{"type": "text", "text": t})
					}
				}
			}

			// Emit tool role messages immediately after assistant tool_calls, then any remaining user content.
			outMessages = append(outMessages, toolMsgs...)
			if len(userParts) > 0 {
				if allText {
					outMessages = append(outMessages, map[string]any{"role": "user", "content": textBuf.String()})
				} else {
					outMessages = append(outMessages, map[string]any{"role": "user", "content": userParts})
				}
			} else if len(toolMsgs) == 0 {
				outMessages = append(outMessages, map[string]any{"role": "user", "content": ""})
			}
			continue
		}

		// Assistant role
		var textParts []string
		var toolCalls []map[string]any
		var thinkingParts []string
		for _, b := range blocks {
			bType, _ := b["type"].(string)
			switch bType {
			case "thinking":
				if th, _ := b["thinking"].(string); th != "" {
					thinkingParts = append(thinkingParts, th)
				}
			case "text":
				if t, _ := b["text"].(string); t != "" {
					textParts = append(textParts, t)
				}
			case "tool_use":
				id, _ := b["id"].(string)
				if id == "" {
					id = "toolu_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
				}
				name, _ := b["name"].(string)
				argsBytes := []byte("{}")
				if b["input"] != nil {
					if enc, err := json.Marshal(b["input"]); err == nil && len(enc) > 0 && string(enc) != "null" {
						argsBytes = enc
					}
				}
				toolCalls = append(toolCalls, map[string]any{
					"id":   id,
					"type": "function",
					"function": map[string]any{
						"name":      name,
						"arguments": string(argsBytes),
					},
				})
			}
		}
		assistantMsg := map[string]any{
			"role":    "assistant",
			"content": strings.Join(textParts, "\n"),
		}
		if len(thinkingParts) > 0 {
			assistantMsg["reasoning_content"] = strings.Join(thinkingParts, "\n")
		}
		if len(toolCalls) > 0 {
			assistantMsg["tool_calls"] = toolCalls
		}
		outMessages = append(outMessages, assistantMsg)
	}
	chatReq["messages"] = outMessages

	if rawTools, ok := fields["tools"]; ok && len(rawTools) > 0 && string(rawTools) != "null" {
		var anthTools []struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			InputSchema json.RawMessage `json:"input_schema"`
		}
		if json.Unmarshal(rawTools, &anthTools) == nil && len(anthTools) > 0 {
			openAITools := make([]map[string]any, 0, len(anthTools))
			for _, t := range anthTools {
				if t.Name == "" {
					continue
				}
				schema := any(map[string]any{"type": "object", "properties": map[string]any{}})
				if len(t.InputSchema) > 0 && string(t.InputSchema) != "null" {
					schema = t.InputSchema
				}
				openAITools = append(openAITools, map[string]any{
					"type": "function",
					"function": map[string]any{
						"name":        t.Name,
						"description": t.Description,
						"parameters":  schema,
					},
				})
			}
			if len(openAITools) > 0 {
				chatReq["tools"] = openAITools
			}
		}
	}

	if rawChoice, ok := fields["tool_choice"]; ok && len(rawChoice) > 0 && string(rawChoice) != "null" {
		var tc struct {
			Type string `json:"type"`
			Name string `json:"name"`
		}
		if json.Unmarshal(rawChoice, &tc) == nil {
			switch tc.Type {
			case "auto":
				chatReq["tool_choice"] = "auto"
			case "any":
				chatReq["tool_choice"] = "required"
			case "none":
				chatReq["tool_choice"] = "none"
			case "tool":
				if tc.Name != "" {
					chatReq["tool_choice"] = map[string]any{
						"type":     "function",
						"function": map[string]any{"name": tc.Name},
					}
				}
			}
		}
	}

	return json.Marshal(chatReq)
}

func mapOpenAIFinishToAnthropic(reason string) string {
	switch reason {
	case "tool_calls", "function_call":
		return "tool_use"
	case "length":
		return "max_tokens"
	case "stop_sequence":
		return "stop_sequence"
	default:
		return "end_turn"
	}
}

func writeChatSyncAsAnthropic(w http.ResponseWriter, chatBody []byte, publicModel string, rawInput []byte) (*ledger.Usage, error) {
	var parsed struct {
		ID      string `json:"id"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				Reasoning        string `json:"reasoning"`
				ToolCalls        []struct {
					ID       string `json:"id"`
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

	var contentBlocks []map[string]any
	stopReason := "end_turn"
	var outBytes int64
	if len(parsed.Choices) > 0 {
		ch := parsed.Choices[0]
		stopReason = mapOpenAIFinishToAnthropic(ch.FinishReason)
		thinking := ch.Message.ReasoningContent
		if thinking == "" {
			thinking = ch.Message.Reasoning
		}
		if thinking != "" {
			outBytes += int64(len(thinking))
			contentBlocks = append(contentBlocks, map[string]any{
				"type":      "thinking",
				"thinking":  thinking,
				"signature": "yue-thinking",
			})
		}
		if ch.Message.Content != "" || (len(ch.Message.ToolCalls) == 0 && len(contentBlocks) == 0) {
			outBytes += int64(len(ch.Message.Content))
			contentBlocks = append(contentBlocks, map[string]any{
				"type": "text",
				"text": ch.Message.Content,
			})
		}
		for _, tc := range ch.Message.ToolCalls {
			stopReason = "tool_use"
			outBytes += int64(len(tc.Function.Arguments))
			toolID := tc.ID
			if toolID == "" {
				toolID = "toolu_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
			}
			var inputObj any = map[string]any{}
			if strings.TrimSpace(tc.Function.Arguments) != "" {
				var decoded map[string]any
				if json.Unmarshal([]byte(tc.Function.Arguments), &decoded) == nil && decoded != nil {
					inputObj = decoded
				} else {
					inputObj = map[string]any{"_raw": tc.Function.Arguments}
				}
			}
			contentBlocks = append(contentBlocks, map[string]any{
				"type":  "tool_use",
				"id":    toolID,
				"name":  tc.Function.Name,
				"input": inputObj,
			})
		}
	}
	if contentBlocks == nil {
		contentBlocks = []map[string]any{{"type": "text", "text": ""}}
	}

	u := parsed.Usage.toLedger()
	if u == nil {
		u = estimateStreamFallbackUsage(rawInput, outBytes)
	}
	uncached := u.Input - u.Cached - u.CacheCreation
	if uncached < 0 {
		uncached = u.Input
	}
	msgID := "msg_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:24]
	respond(w, 200, map[string]any{
		"id":            msgID,
		"type":          "message",
		"role":          "assistant",
		"model":         publicModel,
		"content":       contentBlocks,
		"stop_reason":   stopReason,
		"stop_sequence": nil,
		"usage": map[string]int64{
			"input_tokens":                uncached,
			"cache_creation_input_tokens": u.CacheCreation,
			"cache_read_input_tokens":     u.Cached,
			"output_tokens":               u.Output,
		},
	})
	return u, nil
}

// streamChatSSEAsAnthropic converts an OpenAI Chat Completions SSE stream into
// Anthropic Messages SSE (`message_start`, `content_block_start`, `content_block_delta`
// for `thinking_delta`/`text_delta`/`input_json_delta`, `content_block_stop`,
// `message_delta` with usage, `message_stop`).
func streamChatSSEAsAnthropic(w http.ResponseWriter, body io.Reader, publicModel string, rawInput []byte) *ledger.Usage {
	setSSE(w)
	flusher, _ := w.(http.Flusher)
	emit := func(evName string, payload map[string]any) {
		payload["type"] = evName
		b, _ := json.Marshal(payload)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", evName, b)
		if flusher != nil {
			flusher.Flush()
		}
	}

	msgID := "msg_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:24]
	emit("message_start", map[string]any{
		"message": map[string]any{
			"id":            msgID,
			"type":          "message",
			"role":          "assistant",
			"model":         publicModel,
			"content":       []any{},
			"stop_reason":   nil,
			"stop_sequence": nil,
			"usage": map[string]int64{
				"input_tokens":                0,
				"cache_creation_input_tokens": 0,
				"cache_read_input_tokens":     0,
				"output_tokens":               0,
			},
		},
	})

	nextBlockIdx := 0
	activeBlockIdx := -1
	activeBlockKind := "" // "thinking" | "text" | "tool_use"
	toolBlockMap := map[int]int{}
	stopReason := "end_turn"
	hasToolCalls := false
	var usage *ledger.Usage
	var streamedBytes int64

	closeActive := func() {
		if activeBlockIdx >= 0 {
			emit("content_block_stop", map[string]any{"index": activeBlockIdx})
			activeBlockIdx = -1
			activeBlockKind = ""
		}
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
							FinishReason *string `json:"finish_reason"`
							Delta        struct {
								Content          string `json:"content"`
								ReasoningContent string `json:"reasoning_content"`
								Reasoning        string `json:"reasoning"`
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
							if ch.FinishReason != nil && *ch.FinishReason != "" {
								stopReason = mapOpenAIFinishToAnthropic(*ch.FinishReason)
							}
							thinking := ch.Delta.ReasoningContent
							if thinking == "" {
								thinking = ch.Delta.Reasoning
							}
							if thinking != "" {
								if activeBlockKind != "thinking" {
									closeActive()
									activeBlockIdx = nextBlockIdx
									nextBlockIdx++
									activeBlockKind = "thinking"
									emit("content_block_start", map[string]any{
										"index":         activeBlockIdx,
										"content_block": map[string]any{"type": "thinking", "thinking": ""},
									})
								}
								streamedBytes += int64(len(thinking))
								emit("content_block_delta", map[string]any{
									"index": activeBlockIdx,
									"delta": map[string]any{"type": "thinking_delta", "thinking": thinking},
								})
							}
							if ch.Delta.Content != "" {
								if activeBlockKind != "text" {
									closeActive()
									activeBlockIdx = nextBlockIdx
									nextBlockIdx++
									activeBlockKind = "text"
									emit("content_block_start", map[string]any{
										"index":         activeBlockIdx,
										"content_block": map[string]any{"type": "text", "text": ""},
									})
								}
								streamedBytes += int64(len(ch.Delta.Content))
								emit("content_block_delta", map[string]any{
									"index": activeBlockIdx,
									"delta": map[string]any{"type": "text_delta", "text": ch.Delta.Content},
								})
							}
							for _, tc := range ch.Delta.ToolCalls {
								hasToolCalls = true
								bIdx, exists := toolBlockMap[tc.Index]
								if !exists {
									closeActive()
									bIdx = nextBlockIdx
									nextBlockIdx++
									activeBlockIdx = bIdx
									activeBlockKind = "tool_use"
									toolBlockMap[tc.Index] = bIdx
									toolID := tc.ID
									if toolID == "" {
										toolID = "toolu_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
									}
									emit("content_block_start", map[string]any{
										"index": bIdx,
										"content_block": map[string]any{
											"type":  "tool_use",
											"id":    toolID,
											"name":  tc.Function.Name,
											"input": map[string]any{},
										},
									})
								} else if activeBlockIdx != bIdx {
									closeActive()
									activeBlockIdx = bIdx
									activeBlockKind = "tool_use"
								}
								if tc.Function.Arguments != "" {
									streamedBytes += int64(len(tc.Function.Arguments))
									emit("content_block_delta", map[string]any{
										"index": bIdx,
										"delta": map[string]any{"type": "input_json_delta", "partial_json": tc.Function.Arguments},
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

	if nextBlockIdx == 0 {
		emit("content_block_start", map[string]any{
			"index":         0,
			"content_block": map[string]any{"type": "text", "text": ""},
		})
		emit("content_block_stop", map[string]any{"index": 0})
	} else {
		closeActive()
	}
	if hasToolCalls {
		stopReason = "tool_use"
	}
	if usage == nil {
		usage = estimateStreamFallbackUsage(rawInput, streamedBytes)
	}
	uncached := usage.Input - usage.Cached - usage.CacheCreation
	if uncached < 0 {
		uncached = usage.Input
	}
	emit("message_delta", map[string]any{
		"delta": map[string]any{
			"stop_reason":   stopReason,
			"stop_sequence": nil,
		},
		"usage": map[string]int64{
			"input_tokens":                uncached,
			"cache_creation_input_tokens": usage.CacheCreation,
			"cache_read_input_tokens":     usage.Cached,
			"output_tokens":               usage.Output,
		},
	})
	emit("message_stop", map[string]any{})
	return usage
}

func copyNativeAnthropicSSE(w http.ResponseWriter, body io.Reader, rawInput []byte, dynamic bool) *ledger.Usage {
	flusher, _ := w.(http.Flusher)
	reader := bufio.NewReaderSize(body, 32<<10)
	var acc anthropicUsagePayload
	seenUsage := false
	var streamedBytes int64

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
				streamedBytes += int64(len(payload)) / 3
				var ev struct {
					Type    string `json:"type"`
					Message *struct {
						Usage *anthropicUsagePayload `json:"usage"`
					} `json:"message"`
					Usage *anthropicUsagePayload `json:"usage"`
				}
				if json.Unmarshal(payload, &ev) == nil {
					if ev.Message != nil && ev.Message.Usage != nil {
						u := ev.Message.Usage
						acc.InputTokens = u.InputTokens
						acc.CacheCreationInputTokens = u.CacheCreationInputTokens
						acc.CacheReadInputTokens = u.CacheReadInputTokens
						if u.OutputTokens > 0 {
							acc.OutputTokens = u.OutputTokens
						}
						seenUsage = true
					}
					if ev.Usage != nil {
						if ev.Usage.InputTokens > 0 {
							acc.InputTokens = ev.Usage.InputTokens
						}
						if ev.Usage.CacheCreationInputTokens > 0 {
							acc.CacheCreationInputTokens = ev.Usage.CacheCreationInputTokens
						}
						if ev.Usage.CacheReadInputTokens > 0 {
							acc.CacheReadInputTokens = ev.Usage.CacheReadInputTokens
						}
						acc.OutputTokens = ev.Usage.OutputTokens
						seenUsage = true
					}
				}
			}
		}
		if err != nil {
			break
		}
	}
	if seenUsage {
		if u := acc.toLedger(); u != nil {
			return u
		}
	}
	if dynamic {
		return estimateStreamFallbackUsage(rawInput, streamedBytes)
	}
	return nil
}

// chatToAnthropicPayload translates an OpenAI `/v1/chat/completions` request payload
// into a native Anthropic `/v1/messages` request payload (reverse direction of bidirectional bridge).
func chatToAnthropicPayload(fields map[string]json.RawMessage, upstreamModel string, maxTokens int64, stream bool) ([]byte, error) {
	anthReq := map[string]any{
		"model":      upstreamModel,
		"max_tokens": maxTokens,
		"stream":     stream,
	}
	for _, passField := range []string{"temperature", "top_p"} {
		if raw, ok := fields[passField]; ok && len(raw) > 0 && string(raw) != "null" {
			anthReq[passField] = raw
		}
	}
	var inMsgs []struct {
		Role       string          `json:"role"`
		Content    json.RawMessage `json:"content"`
		ToolCallID string          `json:"tool_call_id"`
		ToolCalls  []struct {
			ID       string `json:"id"`
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls"`
	}
	if err := json.Unmarshal(fields["messages"], &inMsgs); err != nil {
		return nil, errors.New("messages 字段无效")
	}

	var sysParts []string
	var outMsgs []map[string]any
	for _, m := range inMsgs {
		switch m.Role {
		case "system", "developer":
			if s := extractChatContentText(m.Content); s != "" {
				sysParts = append(sysParts, s)
			}
		case "tool":
			block := map[string]any{
				"type":        "tool_result",
				"tool_use_id": m.ToolCallID,
				"content":     extractChatContentText(m.Content),
			}
			if len(outMsgs) > 0 && outMsgs[len(outMsgs)-1]["role"] == "user" {
				if prevBlocks, ok := outMsgs[len(outMsgs)-1]["content"].([]map[string]any); ok {
					outMsgs[len(outMsgs)-1]["content"] = append(prevBlocks, block)
					continue
				}
			}
			outMsgs = append(outMsgs, map[string]any{"role": "user", "content": []map[string]any{block}})
		case "assistant":
			var blocks []map[string]any
			if txt := extractChatContentText(m.Content); txt != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": txt})
			}
			for _, tc := range m.ToolCalls {
				var inputObj any = map[string]any{}
				if tc.Function.Arguments != "" {
					_ = json.Unmarshal([]byte(tc.Function.Arguments), &inputObj)
				}
				id := tc.ID
				if id == "" {
					id = "toolu_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:20]
				}
				blocks = append(blocks, map[string]any{
					"type":  "tool_use",
					"id":    id,
					"name":  tc.Function.Name,
					"input": inputObj,
				})
			}
			if len(blocks) == 0 {
				blocks = []map[string]any{{"type": "text", "text": ""}}
			}
			outMsgs = append(outMsgs, map[string]any{"role": "assistant", "content": blocks})
		default: // user
			blocks := convertChatContentToAnthropicBlocks(m.Content)
			outMsgs = append(outMsgs, map[string]any{"role": "user", "content": blocks})
		}
	}
	if len(sysParts) > 0 {
		anthReq["system"] = strings.Join(sysParts, "\n\n")
	}
	if len(outMsgs) == 0 {
		outMsgs = append(outMsgs, map[string]any{"role": "user", "content": ""})
	}
	anthReq["messages"] = outMsgs

	if rawTools, ok := fields["tools"]; ok && len(rawTools) > 0 && string(rawTools) != "null" {
		var oaiTools []struct {
			Type     string `json:"type"`
			Function struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				Parameters  json.RawMessage `json:"parameters"`
			} `json:"function"`
		}
		if json.Unmarshal(rawTools, &oaiTools) == nil && len(oaiTools) > 0 {
			anthTools := make([]map[string]any, 0, len(oaiTools))
			for _, t := range oaiTools {
				if t.Function.Name == "" {
					continue
				}
				schema := any(map[string]any{"type": "object", "properties": map[string]any{}})
				if len(t.Function.Parameters) > 0 && string(t.Function.Parameters) != "null" {
					schema = t.Function.Parameters
				}
				anthTools = append(anthTools, map[string]any{
					"name":         t.Function.Name,
					"description":  t.Function.Description,
					"input_schema": schema,
				})
			}
			if len(anthTools) > 0 {
				anthReq["tools"] = anthTools
			}
		}
	}
	return json.Marshal(anthReq)
}

func extractChatContentText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		var out []string
		for _, p := range parts {
			if p.Text != "" {
				out = append(out, p.Text)
			}
		}
		return strings.Join(out, "\n")
	}
	return ""
}

func convertChatContentToAnthropicBlocks(raw json.RawMessage) []map[string]any {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []map[string]any{{"type": "text", "text": s}}
	}
	var parts []map[string]any
	if json.Unmarshal(raw, &parts) != nil {
		return []map[string]any{{"type": "text", "text": ""}}
	}
	var blocks []map[string]any
	for _, p := range parts {
		typ, _ := p["type"].(string)
		switch typ {
		case "text":
			t, _ := p["text"].(string)
			blocks = append(blocks, map[string]any{"type": "text", "text": t})
		case "image_url":
			var urlStr string
			switch u := p["image_url"].(type) {
			case string:
				urlStr = u
			case map[string]any:
				urlStr, _ = u["url"].(string)
			}
			if rest, ok := strings.CutPrefix(urlStr, "data:"); ok {
				if meta, b64, ok2 := strings.Cut(rest, ";base64,"); ok2 {
					if meta == "" {
						meta = "image/png"
					}
					blocks = append(blocks, map[string]any{
						"type": "image",
						"source": map[string]any{
							"type":       "base64",
							"media_type": meta,
							"data":       b64,
						},
					})
					continue
				}
			}
			if urlStr != "" {
				blocks = append(blocks, map[string]any{
					"type":   "image",
					"source": map[string]any{"type": "url", "url": urlStr},
				})
			}
		}
	}
	if len(blocks) == 0 {
		blocks = []map[string]any{{"type": "text", "text": ""}}
	}
	return blocks
}

func writeAnthropicSyncAsChat(w http.ResponseWriter, anthBody []byte, publicModel string, rawInput []byte) (*ledger.Usage, error) {
	var parsed struct {
		ID         string                 `json:"id"`
		StopReason string                 `json:"stop_reason"`
		Content    []map[string]any       `json:"content"`
		Usage      *anthropicUsagePayload `json:"usage"`
	}
	if err := json.Unmarshal(anthBody, &parsed); err != nil {
		return nil, err
	}
	var textParts []string
	var thinkingParts []string
	var toolCalls []map[string]any
	var outBytes int64
	for _, b := range parsed.Content {
		typ, _ := b["type"].(string)
		switch typ {
		case "thinking":
			if th, _ := b["thinking"].(string); th != "" {
				thinkingParts = append(thinkingParts, th)
				outBytes += int64(len(th))
			}
		case "text":
			if t, _ := b["text"].(string); t != "" {
				textParts = append(textParts, t)
				outBytes += int64(len(t))
			}
		case "tool_use":
			id, _ := b["id"].(string)
			name, _ := b["name"].(string)
			argsB, _ := json.Marshal(b["input"])
			if len(argsB) == 0 || string(argsB) == "null" {
				argsB = []byte("{}")
			}
			outBytes += int64(len(argsB))
			toolCalls = append(toolCalls, map[string]any{
				"id":   id,
				"type": "function",
				"function": map[string]any{
					"name":      name,
					"arguments": string(argsB),
				},
			})
		}
	}
	finishReason := "stop"
	switch parsed.StopReason {
	case "tool_use":
		finishReason = "tool_calls"
	case "max_tokens":
		finishReason = "length"
	}
	msg := map[string]any{
		"role":    "assistant",
		"content": strings.Join(textParts, ""),
	}
	if len(thinkingParts) > 0 {
		msg["reasoning_content"] = strings.Join(thinkingParts, "\n")
	}
	if len(toolCalls) > 0 {
		msg["tool_calls"] = toolCalls
		finishReason = "tool_calls"
	}
	u := parsed.Usage.toLedger()
	if u == nil {
		u = estimateStreamFallbackUsage(rawInput, outBytes)
	}
	respond(w, 200, map[string]any{
		"id":      "chatcmpl-" + strings.ReplaceAll(uuid.NewString(), "-", ""),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   publicModel,
		"choices": []map[string]any{{
			"index":         0,
			"finish_reason": finishReason,
			"message":       msg,
		}},
		"usage": map[string]any{
			"prompt_tokens":         u.Input,
			"completion_tokens":     u.Output,
			"total_tokens":          u.Input + u.Output,
			"prompt_tokens_details": map[string]int64{"cached_tokens": u.Cached},
		},
	})
	return u, nil
}

func streamAnthropicSSEAsChat(w http.ResponseWriter, body io.Reader, publicModel string, rawInput []byte) *ledger.Usage {
	setSSE(w)
	flusher, _ := w.(http.Flusher)
	id := "chatcmpl-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	now := time.Now().Unix()
	writeChunk := func(delta map[string]any, finish any, usageObj any) {
		chunk := map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": now,
			"model":   publicModel,
			"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}},
		}
		if usageObj != nil {
			chunk["usage"] = usageObj
		}
		b, _ := json.Marshal(chunk)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		if flusher != nil {
			flusher.Flush()
		}
	}

	writeChunk(map[string]any{"role": "assistant", "content": ""}, nil, nil)

	var acc anthropicUsagePayload
	seenUsage := false
	var streamedBytes int64
	toolIdxByBlock := map[int]int{}
	nextToolIdx := 0
	finishReason := "stop"

	reader := bufio.NewReaderSize(body, 32<<10)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if bytes.HasPrefix(trimmed, []byte("data:")) {
				payload := bytes.TrimSpace(bytes.TrimPrefix(trimmed, []byte("data:")))
				var ev struct {
					Type         string `json:"type"`
					Index        int    `json:"index"`
					ContentBlock *struct {
						Type string `json:"type"`
						ID   string `json:"id"`
						Name string `json:"name"`
					} `json:"content_block"`
					Delta *struct {
						Type        string `json:"type"`
						Text        string `json:"text"`
						Thinking    string `json:"thinking"`
						PartialJSON string `json:"partial_json"`
						StopReason  string `json:"stop_reason"`
					} `json:"delta"`
					Message *struct {
						Usage *anthropicUsagePayload `json:"usage"`
					} `json:"message"`
					Usage *anthropicUsagePayload `json:"usage"`
				}
				if json.Unmarshal(payload, &ev) == nil {
					if ev.Message != nil && ev.Message.Usage != nil {
						acc.InputTokens = ev.Message.Usage.InputTokens
						acc.CacheCreationInputTokens = ev.Message.Usage.CacheCreationInputTokens
						acc.CacheReadInputTokens = ev.Message.Usage.CacheReadInputTokens
						seenUsage = true
					}
					if ev.Usage != nil {
						if ev.Usage.InputTokens > 0 {
							acc.InputTokens = ev.Usage.InputTokens
						}
						acc.OutputTokens = ev.Usage.OutputTokens
						seenUsage = true
					}
					switch ev.Type {
					case "content_block_start":
						if ev.ContentBlock != nil && ev.ContentBlock.Type == "tool_use" {
							tIdx := nextToolIdx
							nextToolIdx++
							toolIdxByBlock[ev.Index] = tIdx
							finishReason = "tool_calls"
							writeChunk(map[string]any{
								"tool_calls": []map[string]any{{
									"index": tIdx,
									"id":    ev.ContentBlock.ID,
									"type":  "function",
									"function": map[string]any{
										"name":      ev.ContentBlock.Name,
										"arguments": "",
									},
								}},
							}, nil, nil)
						}
					case "content_block_delta":
						if ev.Delta != nil {
							switch ev.Delta.Type {
							case "text_delta":
								streamedBytes += int64(len(ev.Delta.Text))
								writeChunk(map[string]any{"content": ev.Delta.Text}, nil, nil)
							case "thinking_delta":
								streamedBytes += int64(len(ev.Delta.Thinking))
								writeChunk(map[string]any{"reasoning_content": ev.Delta.Thinking}, nil, nil)
							case "input_json_delta":
								streamedBytes += int64(len(ev.Delta.PartialJSON))
								tIdx := toolIdxByBlock[ev.Index]
								writeChunk(map[string]any{
									"tool_calls": []map[string]any{{
										"index":    tIdx,
										"function": map[string]any{"arguments": ev.Delta.PartialJSON},
									}},
								}, nil, nil)
							}
						}
					case "message_delta":
						if ev.Delta != nil {
							switch ev.Delta.StopReason {
							case "tool_use":
								finishReason = "tool_calls"
							case "max_tokens":
								finishReason = "length"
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

	var u *ledger.Usage
	if seenUsage {
		u = acc.toLedger()
	}
	if u == nil {
		u = estimateStreamFallbackUsage(rawInput, streamedBytes)
	}
	writeChunk(map[string]any{}, finishReason, map[string]any{
		"prompt_tokens":         u.Input,
		"completion_tokens":     u.Output,
		"total_tokens":          u.Input + u.Output,
		"prompt_tokens_details": map[string]int64{"cached_tokens": u.Cached},
	})
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if flusher != nil {
		flusher.Flush()
	}
	return u
}

func demoAnthropicMessage(w http.ResponseWriter, model string, stream bool) *ledger.Usage {
	msgID := "msg_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:24]
	content := "这是 YUE 企业 AI 工作台（演练模式）返回的 Anthropic Messages 协议响应，已原生支持 Claude Code。"
	usage := &ledger.Usage{Input: 24, Output: 32}
	if !stream {
		respond(w, 200, map[string]any{
			"id":            msgID,
			"type":          "message",
			"role":          "assistant",
			"model":         model,
			"content":       []map[string]any{{"type": "text", "text": content}},
			"stop_reason":   "end_turn",
			"stop_sequence": nil,
			"usage": map[string]int64{
				"input_tokens":                usage.Input,
				"cache_creation_input_tokens": 0,
				"cache_read_input_tokens":     0,
				"output_tokens":               usage.Output,
			},
		})
		return usage
	}
	setSSE(w)
	flusher, _ := w.(http.Flusher)
	emit := func(ev string, data map[string]any) {
		data["type"] = ev
		b, _ := json.Marshal(data)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev, b)
		if flusher != nil {
			flusher.Flush()
		}
	}
	emit("message_start", map[string]any{
		"message": map[string]any{
			"id": model, "type": "message", "role": "assistant", "model": model,
			"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]int64{"input_tokens": usage.Input, "output_tokens": 0},
		},
	})
	emit("content_block_start", map[string]any{"index": 0, "content_block": map[string]any{"type": "text", "text": ""}})
	emit("content_block_delta", map[string]any{"index": 0, "delta": map[string]any{"type": "text_delta", "text": content}})
	emit("content_block_stop", map[string]any{"index": 0})
	emit("message_delta", map[string]any{
		"delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil},
		"usage": map[string]int64{"input_tokens": usage.Input, "output_tokens": usage.Output},
	})
	emit("message_stop", map[string]any{})
	return usage
}
