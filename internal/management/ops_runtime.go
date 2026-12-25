package management

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/google/uuid"
)

const gatewayOpsSchema = `
ALTER TABLE usage_requests ADD COLUMN channel_id TEXT NOT NULL DEFAULT '';
ALTER TABLE usage_requests ADD COLUMN channel_group TEXT NOT NULL DEFAULT '';
ALTER TABLE usage_requests ADD COLUMN source_kind TEXT NOT NULL DEFAULT '';
ALTER TABLE usage_requests ADD COLUMN endpoint TEXT NOT NULL DEFAULT '';
ALTER TABLE usage_requests ADD COLUMN stream INTEGER NOT NULL DEFAULT 0;
ALTER TABLE usage_requests ADD COLUMN cache_creation_tokens INTEGER NOT NULL DEFAULT 0;
ALTER TABLE usage_requests ADD COLUMN standard_micro INTEGER NOT NULL DEFAULT 0;
ALTER TABLE usage_requests ADD COLUMN wholesale_micro INTEGER NOT NULL DEFAULT 0;
ALTER TABLE usage_requests ADD COLUMN latency_ms INTEGER NOT NULL DEFAULT 0;
ALTER TABLE usage_requests ADD COLUMN ttft_ms INTEGER NOT NULL DEFAULT 0;
ALTER TABLE usage_requests ADD COLUMN http_status INTEGER NOT NULL DEFAULT 0;
ALTER TABLE usage_requests ADD COLUMN error_code TEXT NOT NULL DEFAULT '';
ALTER TABLE usage_requests ADD COLUMN failover_attempts INTEGER NOT NULL DEFAULT 0;
CREATE INDEX IF NOT EXISTS usage_tenant_created_state ON usage_requests(tenant, created, state);
CREATE INDEX IF NOT EXISTS usage_tenant_member_created ON usage_requests(tenant, member, created);

CREATE TABLE IF NOT EXISTS channel_events (
	id TEXT PRIMARY KEY,
	tenant TEXT NOT NULL REFERENCES tenants(id),
	channel_id TEXT NOT NULL DEFAULT '',
	public_name TEXT NOT NULL DEFAULT '',
	event_type TEXT NOT NULL,
	http_status INTEGER NOT NULL DEFAULT 0,
	error_code TEXT NOT NULL DEFAULT '',
	detail TEXT NOT NULL DEFAULT '',
	failover_to TEXT NOT NULL DEFAULT '',
	latency_ms INTEGER NOT NULL DEFAULT 0,
	created INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS channel_events_tenant_created ON channel_events(tenant, created DESC, id DESC);
CREATE INDEX IF NOT EXISTS channel_events_channel ON channel_events(tenant, channel_id, created DESC);

CREATE TABLE IF NOT EXISTS model_providers (
	id TEXT PRIMARY KEY,
	tenant TEXT NOT NULL REFERENCES tenants(id),
	name TEXT NOT NULL,
	provider_type TEXT NOT NULL DEFAULT 'openai_compatible',
	base_url TEXT NOT NULL,
	api_key_enc TEXT NOT NULL DEFAULT '',
	api_key_hint TEXT NOT NULL DEFAULT '',
	auth_mode TEXT NOT NULL DEFAULT 'bearer',
	custom_headers_enc TEXT NOT NULL DEFAULT '',
	proxy_url TEXT NOT NULL DEFAULT '',
	timeout_ms INTEGER NOT NULL DEFAULT 30000,
	source_kind TEXT NOT NULL DEFAULT '',
	enabled INTEGER NOT NULL DEFAULT 1,
	created INTEGER NOT NULL,
	updated INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS model_providers_tenant ON model_providers(tenant, enabled, name);

ALTER TABLE enterprise_connectors ADD COLUMN kind TEXT NOT NULL DEFAULT 'mcp';
ALTER TABLE enterprise_connectors ADD COLUMN preset TEXT NOT NULL DEFAULT '';
ALTER TABLE enterprise_connectors ADD COLUMN auth_mode TEXT NOT NULL DEFAULT 'shared';

CREATE TABLE IF NOT EXISTS member_connector_status (
	tenant TEXT NOT NULL REFERENCES tenants(id),
	member_id TEXT NOT NULL REFERENCES members(id),
	connector_id TEXT NOT NULL REFERENCES enterprise_connectors(id) ON DELETE CASCADE,
	status TEXT NOT NULL DEFAULT 'unknown',
	detail TEXT NOT NULL DEFAULT '',
	updated INTEGER NOT NULL,
	PRIMARY KEY(tenant, member_id, connector_id)
);
`

const (
	defaultChannelTimeoutMS int64 = 30000
	stickySessionTTLSeconds int64 = 600 // 10 minutes prompt-cache affinity
	maxStickyEntries              = 10000
	maxLatencyReservoir           = 512
)

type minuteTelemetryBucket struct {
	minute   int64
	requests int64
	errors   int64
	tokens   int64
}

type hourUptimeBucket struct {
	hour     int64
	requests int64
	errors   int64
}

type latencySample struct {
	ts        int64
	latencyMS int64
	ttftMS    int64
}

type channelRuntimeState struct {
	inFlight atomic.Int64

	mu        sync.Mutex
	minutes   [60]minuteTelemetryBucket
	hours     [24]hourUptimeBucket
	samples   []latencySample
	samplePos int
}

type stickyEntry struct {
	channelID string
	expiresAt int64
}

type channelRuntimeTracker struct {
	mu       sync.RWMutex
	channels map[string]*channelRuntimeState

	stickyMu sync.RWMutex
	sticky   map[string]stickyEntry

	clientMu sync.RWMutex
	clients  map[string]*http.Client
}

func newChannelRuntimeTracker() *channelRuntimeTracker {
	return &channelRuntimeTracker{
		channels: make(map[string]*channelRuntimeState),
		sticky:   make(map[string]stickyEntry),
		clients:  make(map[string]*http.Client),
	}
}

func (t *channelRuntimeTracker) getOrCreate(channelID string) *channelRuntimeState {
	if t == nil || channelID == "" {
		return nil
	}
	t.mu.RLock()
	st := t.channels[channelID]
	t.mu.RUnlock()
	if st != nil {
		return st
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if st = t.channels[channelID]; st == nil {
		st = &channelRuntimeState{}
		t.channels[channelID] = st
	}
	return st
}

func (t *channelRuntimeTracker) StartRequest(channelID string) func() {
	st := t.getOrCreate(channelID)
	if st == nil {
		return func() {}
	}
	st.inFlight.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() {
			st.inFlight.Add(-1)
		})
	}
}

func (t *channelRuntimeTracker) RecordSuccess(channelID string, totalTokens, latencyMS, ttftMS int64) {
	st := t.getOrCreate(channelID)
	if st == nil {
		return
	}
	now := time.Now().Unix()
	minKey := now / 60
	hourKey := now / 3600

	st.mu.Lock()
	defer st.mu.Unlock()
	mIdx := int(minKey % 60)
	if st.minutes[mIdx].minute != minKey {
		st.minutes[mIdx] = minuteTelemetryBucket{minute: minKey}
	}
	st.minutes[mIdx].requests++
	st.minutes[mIdx].tokens += max(totalTokens, 0)

	hIdx := int(hourKey % 24)
	if st.hours[hIdx].hour != hourKey {
		st.hours[hIdx] = hourUptimeBucket{hour: hourKey}
	}
	st.hours[hIdx].requests++

	s := latencySample{ts: now, latencyMS: max(latencyMS, 0), ttftMS: max(ttftMS, 0)}
	if len(st.samples) < maxLatencyReservoir {
		st.samples = append(st.samples, s)
	} else {
		st.samples[st.samplePos] = s
		st.samplePos = (st.samplePos + 1) % maxLatencyReservoir
	}
}

func (t *channelRuntimeTracker) RecordFailure(channelID string, statusCode int, errorCode string, latencyMS int64) {
	st := t.getOrCreate(channelID)
	if st == nil {
		return
	}
	_ = statusCode
	_ = errorCode
	now := time.Now().Unix()
	minKey := now / 60
	hourKey := now / 3600

	st.mu.Lock()
	defer st.mu.Unlock()
	mIdx := int(minKey % 60)
	if st.minutes[mIdx].minute != minKey {
		st.minutes[mIdx] = minuteTelemetryBucket{minute: minKey}
	}
	st.minutes[mIdx].requests++
	st.minutes[mIdx].errors++

	hIdx := int(hourKey % 24)
	if st.hours[hIdx].hour != hourKey {
		st.hours[hIdx] = hourUptimeBucket{hour: hourKey}
	}
	st.hours[hIdx].requests++
	st.hours[hIdx].errors++
}

type hourlyUptimeStrip struct {
	Hour     string `json:"hour"`
	Requests int64  `json:"requests"`
	Errors   int64  `json:"errors"`
	Status   string `json:"status"` // ok | degraded | down | idle
}

type channelRuntimeSnapshot struct {
	InFlight     int64               `json:"in_flight"`
	RPM1m        float64             `json:"rpm_1m"`
	RPM5m        float64             `json:"rpm_5m"`
	RPM1h        float64             `json:"rpm_1h"`
	TPM1m        float64             `json:"tpm_1m"`
	TPM1h        float64             `json:"tpm_1h"`
	Tokens1h     int64               `json:"tokens_1h,omitempty"`
	Requests1h   int64               `json:"requests_1h"`
	Errors1h     int64               `json:"errors_1h"`
	ErrorRate1h  float64             `json:"error_rate_1h"`
	AvgLatencyMS int64               `json:"avg_latency_ms"`
	P50LatencyMS int64               `json:"p50_latency_ms"`
	P95LatencyMS int64               `json:"p95_latency_ms"`
	AvgTTFTMS    int64               `json:"avg_ttft_ms"`
	Uptime24h    []hourlyUptimeStrip `json:"uptime_24h"`
}

func classifyHourStatus(reqs, errs int64) string {
	if reqs == 0 && errs == 0 {
		return "idle"
	}
	if reqs == 0 && errs > 0 {
		return "down"
	}
	rate := float64(errs) / float64(reqs)
	switch {
	case rate >= 0.5:
		return "down"
	case rate >= 0.05 || errs > 0:
		return "degraded"
	default:
		return "ok"
	}
}

func (t *channelRuntimeTracker) Snapshot(channelID string, now time.Time) channelRuntimeSnapshot {
	nowUnix := now.Unix()
	curMin := nowUnix / 60
	curHour := nowUnix / 3600

	strips := make([]hourlyUptimeStrip, 24)
	for i := 0; i < 24; i++ {
		h := curHour - int64(23-i)
		strips[i] = hourlyUptimeStrip{
			Hour:   time.Unix(h*3600, 0).UTC().Format("15:00"),
			Status: "idle",
		}
	}

	snap := channelRuntimeSnapshot{Uptime24h: strips}
	if t == nil || channelID == "" {
		return snap
	}
	t.mu.RLock()
	st := t.channels[channelID]
	t.mu.RUnlock()
	if st == nil {
		return snap
	}

	snap.InFlight = st.inFlight.Load()

	st.mu.Lock()
	defer st.mu.Unlock()

	var req1m, req5m, req1h, err1h, tok1m, tok1h int64
	for _, b := range st.minutes {
		if b.minute == 0 {
			continue
		}
		age := curMin - b.minute
		if age < 0 || age >= 60 {
			continue
		}
		req1h += b.requests
		err1h += b.errors
		tok1h += b.tokens
		if age < 5 {
			req5m += b.requests
		}
		if age == 0 {
			req1m += b.requests
			tok1m += b.tokens
		}
	}
	snap.Requests1h = req1h
	snap.Tokens1h = tok1h
	snap.Errors1h = err1h
	snap.RPM1m = float64(req1m)
	snap.RPM5m = round1(float64(req5m) / 5.0)
	snap.RPM1h = round1(float64(req1h) / 60.0)
	snap.TPM1m = float64(tok1m)
	snap.TPM1h = round1(float64(tok1h) / 60.0)
	if req1h > 0 {
		snap.ErrorRate1h = round2(float64(err1h) * 100.0 / float64(req1h))
	}

	var latList []int64
	var latSum, ttftSum, ttftCount int64
	cutoff := nowUnix - 3600
	for _, s := range st.samples {
		if s.ts < cutoff {
			continue
		}
		if s.latencyMS > 0 {
			latList = append(latList, s.latencyMS)
			latSum += s.latencyMS
		}
		if s.ttftMS > 0 {
			ttftSum += s.ttftMS
			ttftCount++
		}
	}
	if len(latList) > 0 {
		slices.Sort(latList)
		snap.AvgLatencyMS = latSum / int64(len(latList))
		snap.P50LatencyMS = percentileInt64(latList, 0.50)
		snap.P95LatencyMS = percentileInt64(latList, 0.95)
	}
	if ttftCount > 0 {
		snap.AvgTTFTMS = ttftSum / ttftCount
	}

	for _, hb := range st.hours {
		if hb.hour == 0 {
			continue
		}
		offset := hb.hour - (curHour - 23)
		if offset >= 0 && offset < 24 {
			snap.Uptime24h[offset].Requests = hb.requests
			snap.Uptime24h[offset].Errors = hb.errors
			snap.Uptime24h[offset].Status = classifyHourStatus(hb.requests, hb.errors)
		}
	}
	return snap
}

func percentileInt64(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(p*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func round1(v float64) float64 {
	return float64(int64(v*10+0.5)) / 10
}

func round2(v float64) float64 {
	return float64(int64(v*100+0.5)) / 100
}

func (t *channelRuntimeTracker) GetStickyChannel(key string, nowUnix int64) string {
	if t == nil || key == "" {
		return ""
	}
	t.stickyMu.RLock()
	entry, ok := t.sticky[key]
	t.stickyMu.RUnlock()
	if !ok || entry.expiresAt <= nowUnix {
		return ""
	}
	return entry.channelID
}

func (t *channelRuntimeTracker) SetStickyChannel(key, channelID string, nowUnix int64) {
	if t == nil || key == "" || channelID == "" {
		return
	}
	t.stickyMu.Lock()
	defer t.stickyMu.Unlock()
	if len(t.sticky) >= maxStickyEntries {
		for k, v := range t.sticky {
			if v.expiresAt <= nowUnix {
				delete(t.sticky, k)
			}
		}
		if len(t.sticky) >= maxStickyEntries {
			// Evict an arbitrary batch to stay bounded.
			removed := 0
			for k := range t.sticky {
				delete(t.sticky, k)
				removed++
				if removed >= 1000 {
					break
				}
			}
		}
	}
	t.sticky[key] = stickyEntry{channelID: channelID, expiresAt: nowUnix + stickySessionTTLSeconds}
}

func (t *channelRuntimeTracker) ClearStickyChannel(key, failedChannelID string) {
	if t == nil || key == "" {
		return
	}
	t.stickyMu.Lock()
	defer t.stickyMu.Unlock()
	if cur, ok := t.sticky[key]; ok && (failedChannelID == "" || cur.channelID == failedChannelID) {
		delete(t.sticky, key)
	}
}

func buildSessionAffinityKey(tenant, member, model string, r *http.Request, fields map[string]json.RawMessage) string {
	if tenant == "" || model == "" {
		return ""
	}
	sessionPart := member
	if r != nil {
		if sid := strings.TrimSpace(r.Header.Get("X-Session-Id")); sid != "" && len(sid) <= 128 {
			sessionPart = sid
		}
	}
	if fields != nil {
		if rawKey, ok := fields["prompt_cache_key"]; ok && len(rawKey) > 2 && len(rawKey) <= 140 {
			sessionPart = string(rawKey)
		}
	}
	return tenant + "\x00" + sessionPart + "\x00" + model
}

// computeAdaptiveCooldownSeconds returns the circuit-breaker cooldown duration in seconds:
// - Honors Retry-After header (seconds or HTTP-date) clamped to [5, 600]
// - 401/403 authentication/authorization failures cool down for 600s
// - 429/5xx/network errors use exponential backoff: 15s -> 30s -> 60s -> 300s
func computeAdaptiveCooldownSeconds(statusCode int, retryAfterHeader string, consecutiveFailures int64) int64 {
	if ra := strings.TrimSpace(retryAfterHeader); ra != "" {
		if secs, err := strconv.ParseInt(ra, 10, 64); err == nil && secs > 0 {
			if secs < 5 {
				secs = 5
			}
			if secs > 600 {
				secs = 600
			}
			return secs
		}
		if when, err := http.ParseTime(ra); err == nil {
			secs := int64(time.Until(when).Seconds())
			if secs < 5 {
				secs = 5
			}
			if secs > 600 {
				secs = 600
			}
			return secs
		}
	}
	if statusCode == 401 || statusCode == 403 {
		return 600
	}
	switch {
	case consecutiveFailures <= 1:
		return 15
	case consecutiveFailures == 2:
		return 30
	case consecutiveFailures == 3:
		return 60
	default:
		return 300
	}
}

func newDefaultUpstreamHTTPClient() *http.Client {
	return newUpstreamHTTPClient(false, nil, defaultChannelTimeoutMS)
}

func newUpstreamHTTPClient(allowLAN bool, proxy *url.URL, timeoutMS int64) *http.Client {
	tr := NewSafeTransport(allowLAN, proxy)
	tr.ForceAttemptHTTP2 = true
	tr.MaxIdleConns = 200
	tr.MaxIdleConnsPerHost = 32
	tr.IdleConnTimeout = 90 * time.Second
	tr.ResponseHeaderTimeout = time.Duration(timeoutMS) * time.Millisecond
	tr.ExpectContinueTimeout = time.Second
	return &http.Client{
		Transport: tr,
		Timeout:   15 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

type blockedProxyTransport struct{}

func (blockedProxyTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("invalid channel proxy: %w", errSSRFBlocked)
}

func (s *Server) httpClientForChannel(cand *channelCandidate) *http.Client {
	allowLAN := s.Config.SelfHosted || s.Config.AllowLANHTTP
	proxyRaw := ""
	timeoutMS := defaultChannelTimeoutMS
	if cand != nil {
		proxyRaw = strings.TrimSpace(cand.ProxyURL)
		if cand.TimeoutMS > 0 {
			timeoutMS = max(1000, min(cand.TimeoutMS, 600000))
		}
	}
	var proxy *url.URL
	if proxyRaw != "" {
		if _, err := validateProxyURL(proxyRaw, allowLAN); err != nil {
			return &http.Client{Transport: blockedProxyTransport{}}
		}
		proxy, _ = url.Parse(proxyRaw)
	}
	if base := s.upstreamHTTP; base != nil && base != upstreamClient {
		if proxy == nil && timeoutMS == defaultChannelTimeoutMS {
			return base
		}
		client := *base
		if tr, ok := base.Transport.(*http.Transport); ok {
			clone := tr.Clone()
			clone.ResponseHeaderTimeout = time.Duration(timeoutMS) * time.Millisecond
			if proxy != nil {
				safe := NewSafeTransport(allowLAN, proxy)
				clone.Proxy, clone.DialContext = safe.Proxy, safe.DialContext
			}
			client.Transport = clone
		}
		return &client
	}
	cacheKey := fmt.Sprintf("safe|%t|%s|%d", allowLAN, proxyRaw, timeoutMS)
	if s.opsRuntime != nil {
		s.opsRuntime.clientMu.RLock()
		cached := s.opsRuntime.clients[cacheKey]
		s.opsRuntime.clientMu.RUnlock()
		if cached != nil {
			return cached
		}
	}
	client := newUpstreamHTTPClient(allowLAN, proxy, timeoutMS)
	if s.opsRuntime != nil {
		s.opsRuntime.clientMu.Lock()
		if s.opsRuntime.clients == nil || len(s.opsRuntime.clients) > 128 {
			s.opsRuntime.clients = make(map[string]*http.Client)
		}
		s.opsRuntime.clients[cacheKey] = client
		s.opsRuntime.clientMu.Unlock()
	}
	return client
}

// isPreSendNetworkError identifies network/dial/DNS/TLS errors that guarantee
// the upstream never executed paid inference, so reserved wallet holds can be released.
func isPreSendNetworkError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errSSRFBlocked) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && (opErr.Op == "dial" || opErr.Op == "connect") {
		return true
	}
	if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH) {
		return true
	}
	var tlsRecordErr tls.RecordHeaderError
	if errors.As(err, &tlsRecordErr) {
		return true
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "tls:") || strings.Contains(msg, "x509:") ||
		strings.Contains(msg, "connection refused") || strings.Contains(msg, "no such host") ||
		strings.Contains(msg, "dial tcp") || strings.Contains(msg, "proxyconnect") {
		return true
	}
	return false
}

func classifyGatewayErrorCode(err error, statusCode int) string {
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return "UPSTREAM_TIMEOUT"
		}
		if errors.Is(err, context.Canceled) {
			return "CLIENT_CANCELED"
		}
		if isPreSendNetworkError(err) {
			return "UPSTREAM_CONNECT_ERROR"
		}
		return "UPSTREAM_NETWORK_ERROR"
	}
	switch statusCode {
	case 401, 403:
		return "UPSTREAM_AUTH_ERROR"
	case 404:
		return "UPSTREAM_NOT_FOUND"
	case 408, 504:
		return "UPSTREAM_TIMEOUT"
	case 429:
		return "UPSTREAM_RATE_LIMITED"
	default:
		if statusCode >= 500 {
			return "UPSTREAM_5XX"
		}
		if statusCode >= 400 {
			return "UPSTREAM_4XX"
		}
		return ""
	}
}

func inferSourceKind(providerType, baseURL, explicit string) string {
	exp := strings.ToLower(strings.TrimSpace(explicit))
	switch exp {
	case "official", "proxy", "local":
		return exp
	}
	prov := strings.ToLower(strings.TrimSpace(providerType))
	switch prov {
	case "ollama", "vllm", "sglang", "local", "lmstudio":
		return "local"
	case "sub2api", "newapi", "oneapi", "litellm", "openrouter", "siliconflow", "proxy", "aggregator":
		return "proxy"
	}
	if u, err := url.Parse(strings.TrimSpace(baseURL)); err == nil {
		host := strings.ToLower(u.Hostname())
		if host == "localhost" || host == "127.0.0.1" || host == "::1" || host == "host.docker.internal" ||
			strings.HasPrefix(host, "10.") || strings.HasPrefix(host, "192.168.") || strings.HasPrefix(host, "172.16.") {
			return "local"
		}
		switch {
		case strings.HasSuffix(host, "openai.com"),
			strings.HasSuffix(host, "anthropic.com"),
			strings.HasSuffix(host, "deepseek.com"),
			strings.HasSuffix(host, "aliyuncs.com"),
			strings.HasSuffix(host, "bigmodel.cn"),
			strings.HasSuffix(host, "volces.com"),
			strings.HasSuffix(host, "moonshot.cn"),
			strings.HasSuffix(host, "googleapis.com"),
			strings.HasSuffix(host, "openai.azure.com"):
			return "official"
		}
	}
	switch prov {
	case "openai", "anthropic", "claude", "deepseek", "dashscope", "qwen", "zhipu", "doubao", "moonshot", "gemini", "google", "azure":
		return "official"
	default:
		return "proxy"
	}
}

func providerDisplayLabel(providerType string) string {
	switch strings.ToLower(strings.TrimSpace(providerType)) {
	case "deepseek":
		return "DeepSeek"
	case "openai":
		return "OpenAI"
	case "anthropic", "claude":
		return "Anthropic"
	case "dashscope", "qwen":
		return "通义千问"
	case "gemini", "google":
		return "Gemini"
	case "azure":
		return "Azure OpenAI"
	case "zhipu":
		return "智谱 GLM"
	case "doubao":
		return "豆包"
	case "moonshot":
		return "Moonshot"
	case "sub2api":
		return "Sub2API"
	case "newapi":
		return "NewAPI"
	case "openrouter":
		return "OpenRouter"
	case "litellm":
		return "LiteLLM"
	case "ollama":
		return "Ollama"
	case "vllm":
		return "vLLM"
	default:
		if strings.TrimSpace(providerType) == "" {
			return "自定义渠道"
		}
		return providerType
	}
}

func sourceKindDisplayLabel(providerType, sourceKind string) string {
	prov := providerDisplayLabel(providerType)
	switch strings.ToLower(strings.TrimSpace(sourceKind)) {
	case "official":
		return prov + " · 官方渠道"
	case "local":
		return prov + " · 本地部署"
	case "proxy":
		return prov + " · 中转渠道"
	default:
		return prov
	}
}

func computeStandardMicro(model string, u ledger.Usage, fallbackRetail int64) int64 {
	preset, ok := matchCatalogModel(model)
	if !ok || (preset.OfficialInputCNY1M <= 0 && preset.OfficialOutputCNY1M <= 0) {
		return fallbackRetail
	}
	cacheCreateRate := fmt.Sprintf("%.4f", preset.OfficialInputCNY1M)
	if preset.Provider == "anthropic" {
		cacheCreateRate = fmt.Sprintf("%.4f", preset.OfficialInputCNY1M*1.25)
	}
	p := ledger.Price{
		ID:            "catalog-standard",
		Input:         fmt.Sprintf("%.4f", preset.OfficialInputCNY1M),
		Cached:        fmt.Sprintf("%.4f", preset.OfficialCachedCNY1M),
		Output:        fmt.Sprintf("%.4f", preset.OfficialOutputCNY1M),
		CacheCreation: cacheCreateRate,
	}
	cost, err := p.Charge(u, false)
	if err != nil {
		return fallbackRetail
	}
	return cost
}

func (s *Server) recordChannelEvent(ctx context.Context, tenant, channelID, publicName, eventType string, httpStatus int, errorCode, detail, failoverTo string, latencyMS int64) {
	if s == nil || s.DB == nil || tenant == "" || eventType == "" {
		return
	}
	cleanDetail := sanitizeUpstreamDiagnostic(detail)
	_, _ = s.DB.ExecContext(ctx, `INSERT INTO channel_events
		(id, tenant, channel_id, public_name, event_type, http_status, error_code, detail, failover_to, latency_ms, created)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		uuid.NewString(), tenant, channelID, publicName, eventType, httpStatus, errorCode, cleanDetail, failoverTo, latencyMS, time.Now().Unix())
}

// ttftTrackingWriter wraps an http.ResponseWriter to measure time-to-first-byte
// on streaming responses while preserving http.Flusher.
type ttftTrackingWriter struct {
	http.ResponseWriter
	started   time.Time
	firstByte atomic.Int64
}

func newTTFTTrackingWriter(w http.ResponseWriter, started time.Time) *ttftTrackingWriter {
	return &ttftTrackingWriter{ResponseWriter: w, started: started}
}

func (w *ttftTrackingWriter) Write(p []byte) (int, error) {
	if len(p) > 0 && w.firstByte.Load() == 0 {
		ms := time.Since(w.started).Milliseconds()
		if ms < 1 {
			ms = 1
		}
		w.firstByte.CompareAndSwap(0, ms)
	}
	return w.ResponseWriter.Write(p)
}

func (w *ttftTrackingWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *ttftTrackingWriter) TTFTMS() int64 {
	return w.firstByte.Load()
}
