package management

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

// An authenticated browser stays tenant scoped even if it also sends a bearer.
func (s *Server) metricsTenant(r *http.Request) (string, error) {
	if cookie, err := r.Cookie("yue_session"); err == nil {
		method := s.authMethod()
		// Gateway-only servers share the session table without starting OIDC.
		if s.Config.Mode == "gateway" && s.Config.OIDC != nil {
			method = "oidc"
		}
		i, err := authPortal(r.Context(), s.readDB(), cookie.Value, method)
		if err == nil {
			if !i.Ops() || i.TenantStatus != "active" {
				return "", denied
			}
			return i.Tenant, nil
		}
		if !errors.Is(err, unauth) {
			return "", err
		}
	}
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	secret := os.Getenv("YUE_METRICS_TOKEN")
	if ok && strings.EqualFold(scheme, "Bearer") && secret != "" && subtle.ConstantTimeCompare([]byte(token), []byte(secret)) == 1 {
		return "", nil
	}
	return "", unauth
}

var prometheusEscape = strings.NewReplacer("\\", "\\\\", "\n", "\\n", "\"", "\\\"")

func metricLabel(value string) string { return `"` + prometheusEscape.Replace(value) + `"` }

func (s *Server) prometheusMetrics(w http.ResponseWriter, r *http.Request) error {
	tenant, err := s.metricsTenant(r)
	if err != nil {
		return err
	}
	var out strings.Builder
	if err := s.writeUsageMetrics(r.Context(), tenant, &out); err != nil {
		return err
	}
	if err := s.writeChannelMetrics(r.Context(), tenant, &out); err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = w.Write([]byte(out.String()))
	return nil
}

type usageMetricsCacheEntry struct {
	updated          time.Time
	requests, tokens map[string]string
}

func (s *Server) writeUsageMetrics(ctx context.Context, tenant string, out *strings.Builder) error {
	entry, err := s.usageMetrics(ctx, tenant)
	if err != nil {
		return err
	}
	// Tenant visibility can change independently of the cached counters.
	rows, err := s.readDB().QueryContext(ctx, `SELECT id FROM tenants WHERE active=1 AND status='active' AND ($1='' OR id=$1) ORDER BY id`, tenant)
	if err != nil {
		return err
	}
	defer rows.Close()
	out.WriteString("# HELP yue_gateway_requests_total Gateway requests by outcome.\n# TYPE yue_gateway_requests_total counter\n")
	var tokens strings.Builder
	tokens.WriteString("# HELP yue_gateway_tokens_total Settled gateway tokens by type.\n# TYPE yue_gateway_tokens_total counter\n")
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		out.WriteString(entry.requests[id])
		tokens.WriteString(entry.tokens[id])
	}
	if err := rows.Err(); err != nil {
		return err
	}
	out.WriteString(tokens.String())
	return nil
}

func (s *Server) usageMetrics(ctx context.Context, tenant string) (usageMetricsCacheEntry, error) {
	if s.serverState == nil {
		return s.loadUsageMetrics(ctx, tenant)
	}
	s.metricsMu.Lock()
	entry, ok := s.metricsCache[tenant]
	s.metricsMu.Unlock()
	if ok && time.Since(entry.updated) < s.metricsCacheTTL {
		return entry, nil
	}

	entry, err := s.loadUsageMetrics(ctx, tenant)
	if err != nil {
		return usageMetricsCacheEntry{}, err
	}
	entry.updated = time.Now()
	s.metricsMu.Lock()
	s.metricsCache[tenant] = entry
	s.metricsMu.Unlock()
	return entry, nil
}

func (s *Server) loadUsageMetrics(ctx context.Context, tenant string) (usageMetricsCacheEntry, error) {
	entry := usageMetricsCacheEntry{requests: make(map[string]string), tokens: make(map[string]string)}
	rows, err := s.readDB().QueryContext(ctx, `SELECT u.tenant,u.route,COALESCE(NULLIF(ch.display_name,''),ch.public_name,u.channel_id),
        COUNT(CASE WHEN u.state='settled' THEN 1 END),COUNT(CASE WHEN u.state<>'settled' THEN 1 END),
        SUM(CASE WHEN u.state='settled' THEN COALESCE(u.input_tokens,0) ELSE 0 END),
        SUM(CASE WHEN u.state='settled' THEN COALESCE(u.cached_tokens,0) ELSE 0 END),
        SUM(CASE WHEN u.state='settled' THEN u.cache_creation_tokens ELSE 0 END),
        SUM(CASE WHEN u.state='settled' THEN COALESCE(u.output_tokens,0) ELSE 0 END)
        FROM usage_requests u JOIN tenants t ON t.id=u.tenant
        LEFT JOIN dynamic_model_channels ch ON ch.tenant=u.tenant AND ch.id=u.channel_id
        WHERE t.active=1 AND t.status='active' AND ($1='' OR u.tenant=$1)
          AND (u.state IN ('settled','reconciliation_required') OR (u.state='released' AND (u.http_status>=400 OR u.error_code<>'')))
        GROUP BY 1,2,3 ORDER BY 1,2,3`, tenant)
	if err != nil {
		return usageMetricsCacheEntry{}, err
	}
	defer rows.Close()
	var requests, tokens strings.Builder
	var currentTenant string
	flushTenant := func() {
		if currentTenant != "" {
			entry.requests[currentTenant] = requests.String()
			entry.tokens[currentTenant] = tokens.String()
			requests.Reset()
			tokens.Reset()
		}
	}
	var previous string
	var sums [4]int64
	flush := func() {
		if previous == "" {
			return
		}
		for k, typ := range []string{"input", "cached", "cache_creation", "output"} {
			fmt.Fprintf(&tokens, "yue_gateway_tokens_total{%s,type=\"%s\"} %d\n", previous, typ, sums[k])
		}
	}
	for rows.Next() {
		var tid, model, channel string
		var settled, failed int64
		var counts [4]int64
		if err := rows.Scan(&tid, &model, &channel, &settled, &failed, &counts[0], &counts[1], &counts[2], &counts[3]); err != nil {
			return usageMetricsCacheEntry{}, err
		}
		labels := "tenant=" + metricLabel(tid) + ",model=" + metricLabel(model)
		if labels != previous {
			flush()
			if tid != currentTenant {
				flushTenant()
				currentTenant = tid
			}
			previous = labels
			sums = [4]int64{}
		}
		for k, n := range counts {
			sums[k] += n
		}
		labels += ",channel=" + metricLabel(channel)
		fmt.Fprintf(&requests, "yue_gateway_requests_total{%s,status=\"settled\"} %d\n", labels, settled)
		fmt.Fprintf(&requests, "yue_gateway_requests_total{%s,status=\"failed\"} %d\n", labels, failed)
	}
	if err := rows.Err(); err != nil {
		return usageMetricsCacheEntry{}, err
	}
	flush()
	flushTenant()
	return entry, nil
}

func (s *Server) writeChannelMetrics(ctx context.Context, tenant string, out *strings.Builder) error {
	rows, err := s.readDB().QueryContext(ctx, `SELECT c.tenant,c.id,COALESCE(NULLIF(c.display_name,''),c.public_name,''),c.public_name,
        c.enabled,c.drained,c.cooldown_until,c.consecutive_failures
        FROM dynamic_model_channels c JOIN tenants t ON t.id=c.tenant
        WHERE t.active=1 AND t.status='active' AND ($1='' OR c.tenant=$1) ORDER BY c.tenant,c.id`, tenant)
	if err != nil {
		return err
	}
	defer rows.Close()
	var inflight, latency, rate strings.Builder
	out.WriteString("# HELP yue_channel_circuit_state Circuit state (0 closed, 1 half_open, 2 open, 3 draining, 4 disabled).\n# TYPE yue_channel_circuit_state gauge\n")
	inflight.WriteString("# HELP yue_channel_inflight Active upstream requests.\n# TYPE yue_channel_inflight gauge\n")
	latency.WriteString("# HELP yue_channel_latency_p95_ms Successful response latency at the 95th percentile in milliseconds.\n# TYPE yue_channel_latency_p95_ms gauge\n")
	rate.WriteString("# HELP yue_channel_error_rate Fraction of upstream requests that failed in the past hour.\n# TYPE yue_channel_error_rate gauge\n")
	states := map[string]int{"closed": 0, "half_open": 1, "open": 2, "draining": 3, "disabled": 4}
	now := time.Now()
	for rows.Next() {
		var tid, id, name, model string
		var enabled, drained bool
		var cooldown, failures int64
		if err := rows.Scan(&tid, &id, &name, &model, &enabled, &drained, &cooldown, &failures); err != nil {
			return err
		}
		state := channelCircuitState(enabled, drained, cooldown, failures, now.Unix())
		snap := s.opsRuntime.Snapshot(id, now)
		labels := "tenant=" + metricLabel(tid) + ",channel_id=" + metricLabel(id) + ",channel=" + metricLabel(name) + ",model=" + metricLabel(model)
		fmt.Fprintf(out, "yue_channel_circuit_state{%s,state=\"%s\"} %d\n", labels, state, states[state])
		fmt.Fprintf(&inflight, "yue_channel_inflight{%s} %d\n", labels, snap.InFlight)
		fmt.Fprintf(&latency, "yue_channel_latency_p95_ms{%s} %d\n", labels, snap.P95LatencyMS)
		fmt.Fprintf(&rate, "yue_channel_error_rate{%s} %g\n", labels, snap.ErrorRate1h/100)
	}
	out.WriteString(inflight.String())
	out.WriteString(latency.String())
	out.WriteString(rate.String())
	return rows.Err()
}
