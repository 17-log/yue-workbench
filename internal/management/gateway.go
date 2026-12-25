package management

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func gatewayError(w http.ResponseWriter, status int, code, message, id, state string) {
	// Codex exec exposes the HTTP error message in JSONL. Keep the gateway's
	// protocol diagnosis available when the CLI unwraps the error envelope.
	if code == "UPSTREAM_PROTOCOL_ERROR" || code == "UPSTREAM_RESPONSE_MISMATCH" || code == billingStorageUnavailable.code {
		message = code + ": " + message
	}
	respond(w, status, map[string]any{"error": map[string]any{"type": code, "code": code, "message": message, "request_id": id, "billing_state": state}})
}

var upstreamClient = newDefaultUpstreamHTTPClient()

func (s *Server) gateway(w http.ResponseWriter, r *http.Request) {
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
	if !s.hasConfiguredModels(ctx) {
		gatewayError(w, 503, "MODEL_UNCONFIGURED", "没有已配置的模型路由", "", "")
		return
	}
	run, validRun := sampleRunHeader(r)
	sampleSkill, validSampleSkill := optionalUUIDHeader(r, protocol.SampleSkillHeader)
	if !validRun || !validSampleSkill || (sampleSkill != "" && run == "") {
		gatewayError(w, 400, "SAMPLE_RUN_INVALID", "样例编号无效", "", "")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
	var fields map[string]json.RawMessage
	if err != nil || json.Unmarshal(raw, &fields) != nil || fields == nil {
		gatewayError(w, 400, "INVALID_REQUEST", "请求必须是有效的 JSON", "", "")
		return
	}
	desktopRun := ""
	if run == "" {
		desktopRun = desktopSampleInput(fields["input"])
		run = desktopRun
	}
	var model string
	var stream bool
	_ = json.Unmarshal(fields["model"], &model)
	if streamField, ok := fields["stream"]; ok && json.Unmarshal(streamField, &stream) != nil {
		gatewayError(w, 400, "INVALID_REQUEST", "stream 必须是布尔值", "", "")
		return
	}
	affinityKey := buildSessionAffinityKey(i.Tenant, i.Member, model, r, fields)
	candidates, known, routeErr := s.resolveChannelCandidatesWithAffinity(ctx, s.DB, i.Tenant, model, affinityKey)
	if routeErr != nil {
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
	primary := candidates[0]
	route := primary.Route
	if !route.Dynamic && !textFeatures(fields) {
		gatewayError(w, 400, "UNSUPPORTED_MODEL_FEATURE", "当前路由仅开放文本与客户端工具", "", "")
		return
	}
	if route.Responses != "" && !route.Dynamic {
		// Keep the selected route in the certified price and context class.
		if tier := fields["service_tier"]; len(tier) != 0 && string(tier) != "null" && string(tier) != `"default"` {
			gatewayError(w, 400, "UNSUPPORTED_MODEL_FEATURE", "当前路由仅开放标准模型服务等级", "", "")
			return
		}
		if truncation := fields["truncation"]; len(truncation) != 0 && string(truncation) != "null" && string(truncation) != `"disabled"` {
			gatewayError(w, 400, "UNSUPPORTED_MODEL_FEATURE", "当前路由需要完整上下文，不允许自动截断", "", "")
			return
		}
		fields["service_tier"] = json.RawMessage(`"default"`)
		fields["truncation"] = json.RawMessage(`"disabled"`)
	}
	limit := route.OutputLimit
	if value, ok := fields["max_output_tokens"]; ok {
		if err = json.Unmarshal(value, &limit); err != nil || limit < 1 {
			gatewayError(w, 400, "INVALID_REQUEST", "输出上限无效", "", "")
			return
		}
		limit = min(limit, route.OutputLimit)
	}
	fields["max_output_tokens"] = json.RawMessage(fmt.Sprint(limit))
	fields["store"] = json.RawMessage("false")
	var counter []byte
	if route.Counter != "" {
		var allowed bool
		if counter, allowed = counterBody(fields); !allowed {
			gatewayError(w, 400, "UNSUPPORTED_MODEL_FEATURE", "请求包含未通过输入计数认证的参数", "", "")
			return
		}
	}
	hasLiveUpstream := primary.Route.Responses != "" || primary.Route.ChatURL != "" || primary.AnthropicURL != ""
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
			if desktopRun != "" {
				if err = activeDesktopSample(ctx, tx, i, desktopRun); err != nil {
					return err
				}
			}
			if sampleSkill != "" {
				if err = approvedSampleSkill(ctx, tx, i, sampleSkill, ""); err != nil {
					return err
				}
			}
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
		Key: idem, Digest: protocol.SHA(raw), InputLimit: route.InputLimit, OutputLimit: limit,
		SampleRun: run, SampleSkill: sampleSkill, DesktopSample: desktopRun != "",
		Endpoint: "/v1/responses", Stream: stream, MeteringOnly: s.BillingMode() == "metering_only",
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
		if !s.Config.Demo && hasLiveUpstream && run == "" {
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
	if route.Counter != "" {
		tokens, countErr := s.countInput(ctx, route, counter, res.ID)
		switch {
		case countErr != nil:
			state := releaseBeforeDispatch(l, res.ID)
			gatewayError(w, http.StatusServiceUnavailable, "INPUT_COUNT_UNAVAILABLE", "模型输入计数不可用", res.ID, state)
			return
		case tokens > route.InputLimit:
			state := releaseBeforeDispatch(l, res.ID)
			gatewayError(w, http.StatusRequestEntityTooLarge, "MODEL_INPUT_LIMIT", "模型输入超过批准的 token 上限", res.ID, state)
			return
		}
	}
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
		Endpoint:           "/v1/responses",
		Stream:             stream,
		StartedAt:          reqStarted,
		FallbackCand:       &primary,
	}
	releaseHold := false
	pause := false
	defer func() {
		if releaseWinnerInFlight != nil {
			releaseWinnerInFlight()
		}
		if ttftWriter != nil && meta.TTFTMS == 0 {
			meta.TTFTMS = ttftWriter.TTFTMS()
		}
		settleGatewayOutcome(s, l, i, res, winner, usage, releaseHold, pause, meta)
	}()
	if !hasLiveUpstream {
		winner = &primary
		meta.HTTPStatus = 200
		usage = demoResponse(w, model, stream, fields)
		return
	}

	var response *http.Response
	var chosenMode string // "responses" | "chat" | "anthropic"
	var expectedModel string
	for idx := range candidates {
		cand := &candidates[idx]
		meta.FallbackCand = cand
		hasNext := idx+1 < len(candidates)
		upModel := model
		if cand.Route.Dynamic && cand.Route.UpstreamModel != "" {
			upModel = cand.Route.UpstreamModel
		}
		outCap := limit
		if cand.Route.OutputLimit > 0 && outCap > cand.Route.OutputLimit {
			outCap = cand.Route.OutputLimit
		}

		var uReq *http.Request
		var mode string
		switch {
		case cand.Route.Responses != "":
			mode = "responses"
			upFields := make(map[string]json.RawMessage, len(fields))
			for k, v := range fields {
				upFields[k] = v
			}
			if cand.Route.Dynamic && upModel != "" {
				if encoded, mErr := json.Marshal(upModel); mErr == nil {
					upFields["model"] = encoded
				}
			}
			upFields["max_output_tokens"] = json.RawMessage(fmt.Sprint(outCap))
			forward, mErr := json.Marshal(upFields)
			if mErr != nil {
				releaseHold = true
				meta.HTTPStatus, meta.ErrorCode = 400, "INVALID_REQUEST"
				gatewayError(w, 400, "INVALID_REQUEST", "请求无效", res.ID, "released")
				return
			}
			uReq, err = http.NewRequestWithContext(ctx, http.MethodPost, cand.Route.Responses, bytes.NewReader(forward))
			if err == nil {
				uReq.Header.Set("Content-Type", "application/json")
				applyChannelAuthAndHeaders(uReq, cand.Route.Key, cand.APIKeyHeader, cand.CustomHeaders, false)
				if stream {
					uReq.Header.Set("Accept", "text/event-stream")
				}
			}
		case cand.Route.ChatURL != "":
			mode = "chat"
			forward, bErr := responsesToChatPayload(fields, upModel, outCap, stream)
			if bErr != nil {
				releaseHold = true
				meta.HTTPStatus, meta.ErrorCode = 400, "INVALID_REQUEST"
				gatewayError(w, 400, "INVALID_REQUEST", bErr.Error(), res.ID, "released")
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
		case cand.AnthropicURL != "":
			mode = "anthropic"
			chatBytes, bErr := responsesToChatPayload(fields, upModel, outCap, stream)
			if bErr != nil {
				releaseHold = true
				meta.HTTPStatus, meta.ErrorCode = 400, "INVALID_REQUEST"
				gatewayError(w, 400, "INVALID_REQUEST", bErr.Error(), res.ID, "released")
				return
			}
			var chatMap map[string]json.RawMessage
			_ = json.Unmarshal(chatBytes, &chatMap)
			forward, aErr := chatToAnthropicPayload(chatMap, upModel, outCap, stream)
			if aErr != nil {
				releaseHold = true
				meta.HTTPStatus, meta.ErrorCode = 400, "INVALID_REQUEST"
				gatewayError(w, 400, "INVALID_REQUEST", aErr.Error(), res.ID, "released")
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
		default:
			err = errors.New("unconfigured candidate endpoint")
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
			gatewayError(w, 502, "UPSTREAM_UNKNOWN", "模型服务结果未知，费用待核对", res.ID, "reconciliation_required")
			return
		}

		if doResp.StatusCode >= 200 && doResp.StatusCode < 300 {
			if stream {
				ct, _, mimeErr := mime.ParseMediaType(doResp.Header.Get("Content-Type"))
				badSSE := (mode == "responses" && (mimeErr != nil || ct != "text/event-stream")) ||
					(mode != "responses" && ct != "" && ct != "text/event-stream")
				if badSSE {
					if hasNext {
						errSnippet, _ := io.ReadAll(io.LimitReader(doResp.Body, 4<<10))
						doResp.Body.Close()
						endInFlight()
						s.opsRuntime.ClearStickyChannel(affinityKey, cand.ChannelID)
						meta.FailoverAttempts++
						s.recordChannelFailoverWithMeta(ctx, i.Tenant, *cand, candidates[idx+1].ChannelID, 502, "", fmt.Sprintf("non-SSE 200 (%s): %s", doResp.Header.Get("Content-Type"), string(errSnippet)), attemptMS, i.billingLocation())
						continue
					}
					if mode == "responses" {
						doResp.Body.Close()
						endInFlight()
						meta.HTTPStatus, meta.ErrorCode = 502, "UPSTREAM_PROTOCOL_ERROR"
						gatewayError(w, 502, "UPSTREAM_PROTOCOL_ERROR", "模型未返回预期的流式数据", res.ID, "reconciliation_required")
						return
					}
				}
			}
			winner = cand
			winnerStart, meta.StartedAt = attemptStart, attemptStart
			chosenMode = mode
			expectedModel = upModel
			response = doResp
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
		gatewayError(w, 502, "UPSTREAM_UNKNOWN", "模型服务未正常完成，费用待核对", res.ID, "reconciliation_required")
		return
	}
	if response == nil {
		meta.HTTPStatus, meta.ErrorCode = 502, "UPSTREAM_UNKNOWN"
		gatewayError(w, 502, "UPSTREAM_UNKNOWN", "模型服务结果未知，费用待核对", res.ID, "reconciliation_required")
		return
	}
	if chosenMode == "anthropic" && stream {
		ttftWriter = newTTFTTrackingWriter(w, winnerStart)
		usage = streamAnthropicSSEAsResponses(ctx, ttftWriter, response.Body, model, raw)
		return
	}
	defer response.Body.Close()

	if chosenMode == "chat" {
		if !stream {
			body, e := io.ReadAll(io.LimitReader(response.Body, 16<<20|1))
			if e != nil || len(body) > 16<<20 || !json.Valid(body) {
				meta.HTTPStatus, meta.ErrorCode = 502, "UPSTREAM_UNKNOWN"
				gatewayError(w, 502, "UPSTREAM_UNKNOWN", "模型返回不可用", res.ID, "reconciliation_required")
				return
			}
			u, convErr := writeChatSyncAsResponses(w, body, model, raw)
			if convErr != nil {
				meta.HTTPStatus, meta.ErrorCode = 502, "UPSTREAM_UNKNOWN"
				gatewayError(w, 502, "UPSTREAM_UNKNOWN", "模型响应协议转换失败", res.ID, "reconciliation_required")
				return
			}
			usage = u
			return
		}
		ttftWriter = newTTFTTrackingWriter(w, winnerStart)
		usage = streamChatSSEAsResponses(ttftWriter, response.Body, model, raw)
		return
	}

	if chosenMode == "anthropic" {
		body, e := io.ReadAll(io.LimitReader(response.Body, 16<<20|1))
		if e != nil || len(body) > 16<<20 || !json.Valid(body) {
			meta.HTTPStatus, meta.ErrorCode = 502, "UPSTREAM_UNKNOWN"
			gatewayError(w, 502, "UPSTREAM_UNKNOWN", "模型返回不可用", res.ID, "reconciliation_required")
			return
		}
		rec := &bufferedStatusWriter{header: http.Header{}}
		u, convErr := writeAnthropicSyncAsChat(rec, body, model, raw)
		if convErr != nil {
			meta.HTTPStatus, meta.ErrorCode = 502, "UPSTREAM_UNKNOWN"
			gatewayError(w, 502, "UPSTREAM_UNKNOWN", "模型响应协议转换失败", res.ID, "reconciliation_required")
			return
		}
		_, _ = writeChatSyncAsResponses(w, rec.buf.Bytes(), model, raw)
		usage = u
		return
	}

	if !stream {
		body, e := io.ReadAll(io.LimitReader(response.Body, 16<<20|1))
		if e != nil || len(body) > 16<<20 || !json.Valid(body) {
			meta.HTTPStatus, meta.ErrorCode = 502, "UPSTREAM_UNKNOWN"
			gatewayError(w, 502, "UPSTREAM_UNKNOWN", "模型返回不可用", res.ID, "reconciliation_required")
			return
		}
		var result providerResponse
		if winner.Route.Dynamic {
			if json.Unmarshal(body, &result) == nil && terminalResponse(result.Status) {
				usage = result.Usage.normalizedRelaxed()
			}
			if usage == nil {
				usage = estimateStreamFallbackUsage(raw, int64(len(body))/3)
			}
		} else {
			if json.Unmarshal(body, &result) != nil || !result.matches(expectedModel) || result.wrongRoute(expectedModel) {
				pause = result.wrongRoute(expectedModel)
				meta.HTTPStatus, meta.ErrorCode = 502, "UPSTREAM_RESPONSE_MISMATCH"
				gatewayError(w, 502, "UPSTREAM_RESPONSE_MISMATCH", "模型返回与批准路由不一致，费用待核对", res.ID, "reconciliation_required")
				return
			}
			if terminalResponse(result.Status) {
				pause = result.Usage.extraCharges()
				usage = result.Usage.normalized()
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
		return
	}
	setSSE(w)
	ttftWriter = newTTFTTrackingWriter(w, winnerStart)
	if winner.Route.Dynamic {
		counting := &countingWriter{ResponseWriter: ttftWriter}
		usage = copySSERelaxed(counting, response.Body)
		if usage == nil {
			usage = estimateStreamFallbackUsage(raw, counting.bytes/3)
		}
	} else {
		usage, pause = copySSE(ttftWriter, response.Body, expectedModel)
	}
}

type countingWriter struct {
	http.ResponseWriter
	bytes int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.ResponseWriter.Write(p)
	c.bytes += int64(n)
	return n, err
}

func (c *countingWriter) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

type bufferedStatusWriter struct {
	header http.Header
	status int
	buf    bytes.Buffer
}

func (b *bufferedStatusWriter) Header() http.Header         { return b.header }
func (b *bufferedStatusWriter) WriteHeader(code int)        { b.status = code }
func (b *bufferedStatusWriter) Write(p []byte) (int, error) { return b.buf.Write(p) }

// streamAnthropicSSEAsResponses owns body. Both the pipe write and the upstream
// read must be interruptible when the downstream writer exits.
func streamAnthropicSSEAsResponses(ctx context.Context, w http.ResponseWriter, body io.ReadCloser, model string, raw []byte) *ledger.Usage {
	trace := w.Header().Get("X-Request-Id")
	pr, pw := io.Pipe()
	closeStream := sync.OnceFunc(func() {
		_ = pr.CloseWithError(ctx.Err())
		_ = pw.CloseWithError(ctx.Err())
		_ = body.Close()
	})
	stopCancel := context.AfterFunc(ctx, closeStream)
	done := make(chan struct{})
	defer func() {
		stopCancel()
		closeStream()
		<-done
	}()
	go func() {
		defer close(done)
		defer pw.Close()
		defer func() {
			if recover() != nil {
				_ = pw.CloseWithError(errors.New("anthropic stream conversion failed"))
				slog.Error("anthropic stream conversion failed", "trace", trace)
			}
		}()
		rec := &pipeSSEWriter{header: http.Header{}, pw: pw}
		_ = streamAnthropicSSEAsChat(rec, body, model, raw)
	}()
	return streamChatSSEAsResponses(w, pr, model, raw)
}

type pipeSSEWriter struct {
	header http.Header
	pw     *io.PipeWriter
}

func (p *pipeSSEWriter) Header() http.Header         { return p.header }
func (p *pipeSSEWriter) WriteHeader(int)             {}
func (p *pipeSSEWriter) Write(b []byte) (int, error) { return p.pw.Write(b) }
func (p *pipeSSEWriter) Flush()                      {}

func releaseBeforeDispatch(book ledger.Ledger, id string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
	defer cancel()
	if book.Finish(ctx, id, nil, true) == nil {
		return "released"
	}
	return "pending_usage"
}

var modelPriceUnavailable = fault{503, "MODEL_PRICE_UNAVAILABLE", "价格暂时无法确认"}
var modelPriceInvalid = fault{503, "MODEL_PRICE_INVALID", "价格配置不可用"}

func admissionFailure(err error) (status int, code, message string) {
	status, code, message = 503, "ADMISSION_UNAVAILABLE", "准入服务暂不可用"
	var rejection *guardRejection
	switch {
	case errors.As(err, &rejection):
		return rejection.status, rejection.code, rejection.message
	case errors.Is(err, errDailyCapExceeded):
		return errDailyCapExceeded.status, errDailyCapExceeded.code, errDailyCapExceeded.message
	case errors.Is(err, errSingleRequestCapExceeded):
		return errSingleRequestCapExceeded.status, errSingleRequestCapExceeded.code, errSingleRequestCapExceeded.message
	case errors.Is(err, sampleSkillDenied):
		status, code, message = sampleSkillDenied.status, sampleSkillDenied.code, sampleSkillDenied.message
	case errors.Is(err, desktopSampleUnavailable):
		status, code, message = desktopSampleUnavailable.status, desktopSampleUnavailable.code, desktopSampleUnavailable.message
	case errors.Is(err, tenantSuspended), errors.Is(err, tenantClosed), errors.Is(err, modelPriceUnavailable), errors.Is(err, modelPriceInvalid), errors.Is(err, billingStorageUnavailable):
		var reason fault
		if errors.As(err, &reason) {
			status, code, message = reason.status, reason.code, reason.message
		}
	case errors.Is(err, unauth):
		status, code, message = 401, "INVALID_MODEL_CREDENTIAL", "模型凭证已失效"
	case errors.Is(err, ledger.ErrWallet):
		status, code, message = 402, err.Error(), "企业钱包可用余额不足"
	case errors.Is(err, ledger.ErrTenant):
		status, code, message = 402, err.Error(), "企业月预算不足"
	case errors.Is(err, ledger.ErrMember):
		status, code, message = 402, err.Error(), "成员月限额不足"
	case errors.Is(err, errModelDenied):
		status, code, message = 403, err.Error(), "企业或成员的模型权限已停用"
	case errors.Is(err, ledger.ErrReconciliation):
		status, code, message = 503, err.Error(), "账本等待核对，已暂停新模型请求"
	case errors.Is(err, ledger.ErrPaused):
		status, code, message = 503, err.Error(), "路由等待复核"
	case errors.Is(err, ledger.ErrConflict), errors.Is(err, ledger.ErrInProgress), errors.Is(err, ledger.ErrReplay):
		status, code, message = 409, err.Error(), "请检查原请求和计费状态"
	}
	return
}

type responseTool struct {
	Type  string
	Tools []responseTool
}

func clientTools(tools []responseTool, allowNamespace bool) bool {
	for _, tool := range tools {
		switch tool.Type {
		case "function", "custom":
			if len(tool.Tools) > 0 {
				return false
			}
		case "namespace":
			if !allowNamespace || !clientTools(tool.Tools, false) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func textFeatures(fields map[string]json.RawMessage) bool {
	for _, k := range []string{"background", "conversation", "previous_response_id", "audio", "modalities"} {
		if v, ok := fields[k]; ok && string(v) != "false" && string(v) != "null" && string(v) != "[]" {
			return false
		}
	}
	var includes []string
	if raw, ok := fields["include"]; ok && json.Unmarshal(raw, &includes) != nil {
		return false
	}
	for _, entry := range includes {
		if entry != "reasoning.encrypted_content" {
			return false
		}
	}
	var tools []responseTool
	if raw, ok := fields["tools"]; ok && json.Unmarshal(raw, &tools) != nil {
		return false
	}
	if !clientTools(tools, true) {
		return false
	}
	var input any
	if raw, ok := fields["input"]; !ok || json.Unmarshal(raw, &input) != nil {
		return false
	}
	var textOnly func(any) bool
	textOnly = func(value any) bool {
		switch x := value.(type) {
		case []any:
			for _, v := range x {
				if !textOnly(v) {
					return false
				}
			}
		case map[string]any:
			for _, key := range []string{"content", "input", "output"} {
				if v, ok := x[key]; ok && !textOnly(v) {
					return false
				}
			}
			if kind, _ := x["type"].(string); kind != "" {
				switch kind {
				case "message", "input_text", "output_text", "reasoning", "function_call", "function_call_output", "custom_tool_call", "custom_tool_call_output", "item_reference", "summary_text", "reasoning_text", "local_shell_call", "local_shell_call_output", "text":
				default:
					return false
				}
			}
		}
		return true
	}
	return textOnly(input)
}
func setSSE(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(200)
}
func demoResponse(w http.ResponseWriter, model string, stream bool, fields map[string]json.RawMessage) *ledger.Usage {
	id := "resp_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	usage := map[string]any{"input_tokens": 20, "output_tokens": 10, "total_tokens": 30, "input_tokens_details": map[string]int{"cached_tokens": 0}, "output_tokens_details": map[string]int{"reasoning_tokens": 0}}
	response := map[string]any{"id": id, "object": "response", "model": model, "created_at": time.Now().Unix(), "status": "completed", "output": []any{}, "usage": usage, "error": nil, "incomplete_details": nil}
	text := "YUE 演练模型已响应。"
	type toolSpec struct {
		Type, Name string
		Tools      []json.RawMessage
	}
	var specs []json.RawMessage
	_ = json.Unmarshal(fields["tools"], &specs)
	type toolLocation struct{ Name, Namespace string }
	functions := map[string]toolLocation{}
	var collect func([]json.RawMessage, string)
	collect = func(list []json.RawMessage, namespace string) {
		for _, raw := range list {
			var spec toolSpec
			if json.Unmarshal(raw, &spec) != nil {
				continue
			}
			if spec.Type == "namespace" && namespace == "" {
				collect(spec.Tools, spec.Name)
			} else if spec.Type == "function" {
				functions[spec.Name] = toolLocation{spec.Name, namespace}
			}
		}
	}
	collect(specs, "")
	items := []map[string]any{}
	var input []json.RawMessage
	_ = json.Unmarshal(fields["input"], &input)
	rawInput := string(fields["input"])
	readTool, writeTool, sourceMarker := "read_notes", "write_notes", "YUE_FIXTURE_SOURCE"
	markdown := "# 会议纪要\n\n## 会议结论\n试点设备由陈晨负责核对。\n\n## 行动项\n- 陈晨：11月30日提交设备清单。\n"
	if strings.Contains(rawInput, "YUE_SAMPLE_TOOL document-digest") {
		readTool, writeTool, sourceMarker = "read_document", "write_summary", "YUE_FIXTURE_DOCUMENT"
		markdown = "# 资料摘要\n\n## 关键要点\n- 项目试用定于12月10日开始。\n- 当前有三个候选部门。\n\n## 待核实事项\n- 实际参与人数待核实。\n"
	}
	outputs := 0
	readConfirmed := false
	for _, item := range input {
		var v struct{ Type string }
		if json.Unmarshal(item, &v) == nil && (v.Type == "function_call_output" || v.Type == "custom_tool_call_output") {
			outputs++
			if bytes.Contains(item, []byte(sourceMarker)) {
				readConfirmed = true
			}
		}
	}
	fixture := strings.Contains(rawInput, "YUE_SAMPLE_TOOL")
	if os.Getenv("YUE_SYNTHETIC_TRACE") == "1" && fixture {
		slog.Info("synthetic fixture routing", "tool_outputs", outputs, "input_read", readConfirmed, "declared_tools", fmt.Sprint(functions))
	}
	if fixture {
		addFunction := func(suffix string, args map[string]any) {
			for name, loc := range functions {
				if name != suffix && name != "mcp__yue_fixture__"+suffix {
					continue
				}
				if name == suffix && suffix != "yue_verify" && loc.Namespace != "yue_fixture" && loc.Namespace != "mcp__yue_fixture" {
					continue
				}
				result := map[string]any{"id": "fc_" + id, "type": "function_call", "status": "completed", "call_id": "call_" + id, "name": name, "arguments": j(args)}
				if loc.Namespace != "" {
					result["namespace"] = loc.Namespace
				}
				items = append(items, result)
				break
			}
		}
		switch {
		case outputs == 0:
			addFunction(readTool, map[string]any{})
			if len(items) == 0 {
				addFunction("yue_verify", map[string]any{"confirmation": "YUE_SAMPLE_TOOL"})
			}
		case outputs == 1 && readConfirmed:
			addFunction(writeTool, map[string]any{"content": markdown})
		}
	}
	hasOutput := outputs > 0
	if len(items) == 0 {
		if hasOutput {
			text = "YUE 演练已收到工具结果。"
		}
		items = append(items, map[string]any{"type": "message", "id": "msg_" + id, "status": "completed", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}}})
	}
	response["output"] = items
	if !stream {
		respond(w, 200, response)
		return &ledger.Usage{Input: 20, Output: 10}
	}
	setSSE(w)
	ev := func(t string, data map[string]any) {
		data["type"] = t
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", t, j(data))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	created := map[string]any{"id": id, "object": "response", "model": model, "status": "in_progress", "output": []any{}}
	ev("response.created", map[string]any{"response": created})
	for n, item := range items {
		if item["type"] == "message" {
			added := map[string]any{"type": "message", "id": item["id"], "status": "in_progress", "role": "assistant", "content": []any{}}
			ev("response.output_item.added", map[string]any{"output_index": n, "item": added})
			ev("response.output_text.delta", map[string]any{"item_id": item["id"], "output_index": n, "content_index": 0, "delta": text})
		} else {
			ev("response.output_item.added", map[string]any{"output_index": n, "item": item})
		}
		ev("response.output_item.done", map[string]any{"output_index": n, "item": item})
	}
	ev("response.completed", map[string]any{"response": response})
	return &ledger.Usage{Input: 20, Output: 10}
}
