package management

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const gatewayGuardSchema = `
CREATE TABLE IF NOT EXISTS tenant_guardrails (
  tenant TEXT PRIMARY KEY REFERENCES tenants(id),
  rpm_limit INTEGER NOT NULL DEFAULT 0,
  tpm_limit INTEGER NOT NULL DEFAULT 0,
  daily_spend_micro BIGINT NOT NULL DEFAULT 0,
  max_single_request_micro BIGINT NOT NULL DEFAULT 0,
  max_concurrency INTEGER NOT NULL DEFAULT 0,
  allow_proxy_failover INTEGER NOT NULL DEFAULT 0,
  updated_at BIGINT NOT NULL DEFAULT 0
);`

type tenantGuardrails struct {
	RPMLimit              int64  `json:"rpm_limit"`
	TPMLimit              int64  `json:"tpm_limit"`
	DailySpendMicro       int64  `json:"daily_spend_micro"`
	MaxSingleRequestMicro int64  `json:"max_single_request_micro"`
	MaxConcurrency        int64  `json:"max_concurrency"`
	AllowProxyFailover    bool   `json:"allow_proxy_failover"`
	UpdatedAt             string `json:"updated_at,omitempty"`
}

type tenantGuardrailsInput struct {
	RPMLimit              *int64 `json:"rpm_limit"`
	TPMLimit              *int64 `json:"tpm_limit"`
	DailySpendMicro       *int64 `json:"daily_spend_micro"`
	MaxSingleRequestMicro *int64 `json:"max_single_request_micro"`
	MaxConcurrency        *int64 `json:"max_concurrency"`
	AllowProxyFailover    *bool  `json:"allow_proxy_failover"`
	UpdatedAt             string `json:"updated_at,omitempty"`
}

func (s *Server) readTenantGuardrails(ctx context.Context, db queryer, tenant string) (tenantGuardrails, error) {
	var cfg tenantGuardrails
	var updated int64
	err := db.QueryRowContext(ctx, `SELECT rpm_limit,tpm_limit,daily_spend_micro,max_single_request_micro,max_concurrency,allow_proxy_failover,updated_at
        FROM tenant_guardrails WHERE tenant=$1`, tenant).Scan(&cfg.RPMLimit, &cfg.TPMLimit, &cfg.DailySpendMicro, &cfg.MaxSingleRequestMicro, &cfg.MaxConcurrency, &cfg.AllowProxyFailover, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return tenantGuardrails{}, nil
	}
	if updated > 0 {
		cfg.UpdatedAt = time.Unix(updated, 0).UTC().Format(time.RFC3339)
	}
	return cfg, err
}

func (s *Server) getTenantGuardrails(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Ops() {
		return denied
	}
	cfg, err := s.readTenantGuardrails(r.Context(), s.DB, i.Tenant)
	if err != nil {
		return err
	}
	respond(w, http.StatusOK, cfg)
	return nil
}

func (s *Server) updateTenantGuardrails(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Ops() {
		return denied
	}
	var input *tenantGuardrailsInput
	if decode(w, r, &input) != nil || input == nil {
		return invalid
	}
	input.UpdatedAt = ""
	return s.mutateOptionalIdem(w, r, i, input, http.StatusOK, func(tx *sql.Tx) (any, error) {
		var cfg tenantGuardrails
		if !i.Admin() {
			cur, err := s.readTenantGuardrails(r.Context(), tx, i.Tenant)
			if err != nil {
				return nil, err
			}
			if (input.DailySpendMicro != nil && *input.DailySpendMicro != cur.DailySpendMicro) ||
				(input.AllowProxyFailover != nil && *input.AllowProxyFailover != cur.AllowProxyFailover) ||
				(input.MaxSingleRequestMicro != nil && *input.MaxSingleRequestMicro != cur.MaxSingleRequestMicro) {
				return nil, denied
			}
			cfg = cur
		}
		if input.RPMLimit != nil {
			cfg.RPMLimit = *input.RPMLimit
		}
		if input.TPMLimit != nil {
			cfg.TPMLimit = *input.TPMLimit
		}
		if input.MaxConcurrency != nil {
			cfg.MaxConcurrency = *input.MaxConcurrency
		}
		if input.AllowProxyFailover != nil {
			cfg.AllowProxyFailover = *input.AllowProxyFailover
		}
		if input.DailySpendMicro != nil {
			cfg.DailySpendMicro = *input.DailySpendMicro
		}
		if input.MaxSingleRequestMicro != nil {
			cfg.MaxSingleRequestMicro = *input.MaxSingleRequestMicro
		}
		if cfg.RPMLimit < 0 || cfg.RPMLimit > 100000 || cfg.TPMLimit < 0 || cfg.TPMLimit > 1000000000 ||
			cfg.DailySpendMicro < 0 || cfg.MaxSingleRequestMicro < 0 || cfg.MaxConcurrency < 0 || cfg.MaxConcurrency > 10000 {
			return nil, invalid
		}
		now := time.Now().UTC()
		allow := 0
		if cfg.AllowProxyFailover {
			allow = 1
		}
		// An ops PUT must not overwrite a concurrent admin change.
		adminUpdate := ""
		if i.Admin() {
			adminUpdate = "daily_spend_micro=excluded.daily_spend_micro,max_single_request_micro=excluded.max_single_request_micro,allow_proxy_failover=excluded.allow_proxy_failover,"
		}
		_, err := tx.ExecContext(r.Context(), `INSERT INTO tenant_guardrails(tenant,rpm_limit,tpm_limit,daily_spend_micro,max_single_request_micro,max_concurrency,allow_proxy_failover,updated_at)
            VALUES($1,$2,$3,$4,$5,$6,$7,$8)
            ON CONFLICT(tenant) DO UPDATE SET rpm_limit=excluded.rpm_limit,tpm_limit=excluded.tpm_limit,
            `+adminUpdate+`
            max_concurrency=excluded.max_concurrency,updated_at=excluded.updated_at`,
			i.Tenant, cfg.RPMLimit, cfg.TPMLimit, cfg.DailySpendMicro, cfg.MaxSingleRequestMicro, cfg.MaxConcurrency, allow, now.Unix())
		if err != nil {
			return nil, err
		}
		cfg.UpdatedAt = now.Format(time.RFC3339)
		return cfg, audit(tx, i, "guardrails.update", i.Tenant, j(cfg))
	})
}

var (
	errDailyCapExceeded         = fault{429, "DAILY_CAP_EXCEEDED", "今日消费已达每日限额上限，明日重置或可申请提额"}
	errSingleRequestCapExceeded = fault{429, "SINGLE_REQUEST_CAP_EXCEEDED", "单次请求预估费用超过上限，请缩短输入或降低输出上限"}
)

type guardRejection struct {
	fault
	retryAfterSec int64
}

type guardTokenEvent struct{ ts, tokens int64 }
type guardMemberState struct {
	inFlight       int64
	reqTimes       []int64
	tokenEvents    []guardTokenEvent
	usedTokens     int64
	reservedTokens int64
}

type gatewayGuardTracker struct {
	mu        sync.Mutex
	members   map[[2]string]*guardMemberState
	lastSweep int64
}

// Caller holds mu. Keep the sliding windows bounded even when a limit is disabled.
func (g *gatewayGuardTracker) member(tenant, member string, now int64) *guardMemberState {
	if g.members == nil {
		g.members = make(map[[2]string]*guardMemberState)
	}
	if now-g.lastSweep >= 60 {
		for key, st := range g.members {
			if st.inFlight == 0 && st.reservedTokens == 0 && (len(st.reqTimes) == 0 || st.reqTimes[len(st.reqTimes)-1] <= now-60) &&
				(len(st.tokenEvents) == 0 || st.tokenEvents[len(st.tokenEvents)-1].ts <= now-60) {
				delete(g.members, key)
			}
		}
		g.lastSweep = now
	}
	key := [2]string{tenant, member}
	st := g.members[key]
	if st == nil {
		st = &guardMemberState{}
		g.members[key] = st
	}
	for len(st.reqTimes) > 0 && st.reqTimes[0] <= now-60 {
		st.reqTimes = st.reqTimes[1:]
	}
	for len(st.tokenEvents) > 0 && st.tokenEvents[0].ts <= now-60 {
		st.usedTokens -= st.tokenEvents[0].tokens
		st.tokenEvents = st.tokenEvents[1:]
	}
	return st
}

func secondsUntilTomorrow(zone *time.Location) int64 {
	now := time.Now().In(zone)
	return max(1, time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, zone).Unix()-now.Unix())
}

func guardDailySpend(ctx context.Context, db queryer, i Identity) (int64, error) {
	now := time.Now().In(i.billingLocation())
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).Unix()
	var used int64
	err := db.QueryRowContext(ctx, `SELECT COALESCE(SUM(CASE WHEN state='settled' THEN COALESCE(amount,0)
        WHEN state IN ('reserved','dispatched','reconciliation_required') THEN reserved ELSE 0 END),0)
        FROM usage_requests WHERE tenant=$1 AND member=$2 AND created>=$3`, i.Tenant, i.Member, start).Scan(&used)
	return used, err
}

func (st *guardMemberState) rejection(cfg tenantGuardrails, estimatedInputTokens, now int64) *guardRejection {
	if cfg.MaxConcurrency > 0 && st.inFlight >= cfg.MaxConcurrency {
		return &guardRejection{fault{429, "CONCURRENCY_LIMIT_EXCEEDED", "并发请求数已达上限，请等待当前请求完成后重试"}, 5}
	}
	if cfg.RPMLimit > 0 && int64(len(st.reqTimes)) >= cfg.RPMLimit {
		return &guardRejection{fault{429, "RATE_LIMIT_EXCEEDED", "请求频率已达每分钟上限，请稍后重试"}, max(1, min(60, st.reqTimes[0]+60-now))}
	}
	effectiveTokens := st.usedTokens + st.reservedTokens
	if cfg.TPMLimit > 0 && (effectiveTokens >= cfg.TPMLimit || estimatedInputTokens > cfg.TPMLimit-effectiveTokens) {
		retry := int64(60)
		if len(st.tokenEvents) == 0 && st.reservedTokens > 0 && estimatedInputTokens <= cfg.TPMLimit {
			retry = 5
		}
		if estimatedInputTokens <= cfg.TPMLimit && len(st.tokenEvents) > 0 {
			retry = max(1, min(60, st.tokenEvents[0].ts+60-now))
		}
		return &guardRejection{fault{429, "RATE_LIMIT_EXCEEDED", "Token 速率已达每分钟上限，请稍后重试"}, retry}
	}
	return nil
}

func (s *Server) acquireGatewayGuard(ctx context.Context, i Identity, cfg tenantGuardrails, estimatedInputTokens int64) (func(), *guardRejection) {
	g := s.guard
	if g == nil {
		g = &gatewayGuardTracker{}
	}
	if cfg.DailySpendMicro > 0 {
		// Reject local limits before hitting the ledger. Never hold the shared
		// tracker lock across SQL, and recheck after I/O for concurrent arrivals.
		g.mu.Lock()
		now := time.Now().Unix()
		rejection := g.member(i.Tenant, i.Member, now).rejection(cfg, estimatedInputTokens, now)
		g.mu.Unlock()
		if rejection != nil {
			return nil, rejection
		}
		used, err := guardDailySpend(ctx, s.DB, i)
		if err != nil {
			return nil, &guardRejection{fault{503, "ADMISSION_UNAVAILABLE", "准入服务暂不可用"}, 0}
		}
		if used >= cfg.DailySpendMicro {
			return nil, &guardRejection{errDailyCapExceeded, secondsUntilTomorrow(i.billingLocation())}
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now().Unix()
	st := g.member(i.Tenant, i.Member, now)
	if rejection := st.rejection(cfg, estimatedInputTokens, now); rejection != nil {
		return nil, rejection
	}
	reserve := max(estimatedInputTokens, 0)
	st.reservedTokens += reserve
	st.inFlight++
	st.reqTimes = append(st.reqTimes, now)
	return sync.OnceFunc(func() {
		g.mu.Lock()
		st.inFlight--
		st.reservedTokens = max(st.reservedTokens-reserve, 0)
		g.mu.Unlock()
	}), nil
}

func (s *Server) recordGatewayGuardTokens(tenant, member string, tokens int64) {
	g := s.guard
	if g == nil || tokens <= 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now().Unix()
	st := g.member(tenant, member, now)
	st.tokenEvents = append(st.tokenEvents, guardTokenEvent{now, tokens})
	st.usedTokens += tokens
}

func (s *Server) checkQuotedGuardrailsTx(ctx context.Context, tx *sql.Tx, i Identity, cfg tenantGuardrails, reserved int64) error {
	if cfg.MaxSingleRequestMicro > 0 && reserved > cfg.MaxSingleRequestMicro {
		return errSingleRequestCapExceeded
	}
	if cfg.DailySpendMicro > 0 {
		used, err := guardDailySpend(ctx, tx, i)
		if err != nil {
			return err
		}
		if used >= cfg.DailySpendMicro || reserved > cfg.DailySpendMicro-used {
			return errDailyCapExceeded
		}
	}
	return nil
}

func (s *Server) beginGatewayGuard(ctx context.Context, i Identity, raw []byte) (tenantGuardrails, func(), error) {
	cfg, err := s.readTenantGuardrails(ctx, s.DB, i.Tenant)
	if err != nil {
		return cfg, nil, err
	}
	release, rejection := s.acquireGatewayGuard(ctx, i, cfg, estimateStreamFallbackUsage(raw, 0).Input)
	if rejection != nil {
		return cfg, nil, rejection
	}
	return cfg, release, nil
}

func writeGatewayAdmissionError(w http.ResponseWriter, i Identity, err error, id, state string) {
	writeAdmissionError(w, i, err, id, state, false)
}

func writeAnthropicAdmissionError(w http.ResponseWriter, i Identity, err error, id, state string) {
	writeAdmissionError(w, i, err, id, state, true)
}

func writeAdmissionError(w http.ResponseWriter, i Identity, err error, id, state string, anthropic bool) {
	status, code, message := admissionFailure(err)
	if status != 402 && status != 429 {
		if anthropic {
			anthropicError(w, status, "", code, message, id, state)
		} else {
			gatewayError(w, status, code, message, id, state)
		}
		return
	}
	body := map[string]any{"code": code, "message": message, "portal_url": "/#keys", "can_request_budget": true}
	if status == 402 {
		_, next := billingPeriod(time.Now(), i.billingLocation())
		body["reset_at"] = next.UTC().Format(time.RFC3339)
	} else {
		var retry int64
		var rejection *guardRejection
		if errors.As(err, &rejection) {
			retry = rejection.retryAfterSec
		} else if errors.Is(err, errDailyCapExceeded) {
			retry = secondsUntilTomorrow(i.billingLocation())
		}
		body["retry_after_sec"] = retry
		if retry > 0 {
			w.Header().Set("Retry-After", strconv.FormatInt(retry, 10))
		}
	}
	detail := map[string]any{"type": code, "request_id": id, "billing_state": state}
	for k, v := range body {
		detail[k] = v
	}
	if anthropic {
		body["type"] = "error"
		detail["type"] = "rate_limit_error"
		if status == 402 {
			detail["type"] = "permission_error"
		}
	}
	body["error"] = detail
	respond(w, status, body)
}
