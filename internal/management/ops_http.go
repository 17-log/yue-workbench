package management

import (
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
)

type opsChannelStatusItem struct {
	ID                  string              `json:"id"`
	PublicName          string              `json:"public_name"`
	DisplayName         string              `json:"display_name"`
	ProviderID          string              `json:"provider_id,omitempty"`
	ProviderName        string              `json:"provider_name,omitempty"`
	ProviderType        string              `json:"provider_type"`
	ChannelGroup        string              `json:"channel_group,omitempty"`
	SourceKind          string              `json:"source_kind"`
	SourceLabel         string              `json:"source_label"`
	Protocol            string              `json:"protocol"`
	UpstreamBaseURL     string              `json:"upstream_base_url"`
	UpstreamModel       string              `json:"upstream_model"`
	Priority            int64               `json:"priority"`
	Weight              int64               `json:"weight"`
	Enabled             bool                `json:"enabled"`
	Drained             bool                `json:"drained"`
	Healthy             bool                `json:"healthy"`
	CircuitState        string              `json:"circuit_state"`
	CooldownUntil       int64               `json:"cooldown_until"`
	CooldownRemaining   int64               `json:"cooldown_remaining_sec"`
	ConsecutiveFailures int64               `json:"consecutive_failures"`
	Failovers24h        int64               `json:"failovers_24h"`
	FailoverCount       int64               `json:"failover_count"`
	LastError           string              `json:"last_error"`
	LastProbeAt         string              `json:"last_probe_at,omitempty"`
	LastProbeOK         bool                `json:"last_probe_ok"`
	LastProbeLatencyMS  int64               `json:"last_probe_latency_ms"`
	InFlight            int64               `json:"in_flight"`
	RPM1m               float64             `json:"rpm_1m"`
	RPM5m               float64             `json:"rpm_5m"`
	RPM1h               float64             `json:"rpm_1h"`
	TPM1m               float64             `json:"tpm_1m"`
	TPM1h               float64             `json:"tpm_1h"`
	Requests1h          int64               `json:"requests_1h"`
	Errors1h            int64               `json:"errors_1h"`
	ErrorRate1h         float64             `json:"error_rate_1h"`
	AvgLatencyMS        int64               `json:"avg_latency_ms"`
	P50LatencyMS        int64               `json:"p50_latency_ms"`
	P95LatencyMS        int64               `json:"p95_latency_ms"`
	AvgTTFTMS           int64               `json:"avg_ttft_ms"`
	Uptime24h           []hourlyUptimeStrip `json:"uptime_24h"`
}

type opsChannelGroupSummary struct {
	PublicName  string                 `json:"public_name"`
	Total       int                    `json:"total"`
	Healthy     int                    `json:"healthy"`
	OpenCircuit int                    `json:"open_circuit"`
	Draining    int                    `json:"draining"`
	Channels    []opsChannelStatusItem `json:"channels"`
}

type opsChannelsSummary struct {
	Failovers24h        int64   `json:"failovers_24h"`
	TotalChannels       int     `json:"total_channels"`
	HealthyChannels     int     `json:"healthy_channels"`
	OpenCircuitChannels int     `json:"open_circuit_channels"`
	HalfOpenChannels    int     `json:"half_open_channels"`
	DrainingChannels    int     `json:"draining_channels"`
	DisabledChannels    int     `json:"disabled_channels"`
	TotalInFlight       int64   `json:"total_in_flight"`
	TotalRPM1h          float64 `json:"total_rpm_1h"`
	TotalTPM1h          float64 `json:"total_tpm_1h"`
	AvgLatencyMS        int64   `json:"avg_latency_ms"`
	ErrorRate1h         float64 `json:"error_rate_1h"`
}

// opsChannelsStatus implements GET /api/v1/ops/channels/status.
func (s *Server) opsChannelsStatus(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Ops() {
		return denied
	}
	ctx := r.Context()
	db := s.readDB()
	if err := s.ensureChannelHAMigrated(ctx); err != nil {
		return err
	}
	now := time.Now()
	nowUnix := now.Unix()
	zone := i.billingLocation()

	// Load provider names for enrichment.
	providerNames := map[string]string{}
	pRows, err := db.QueryContext(ctx, "SELECT id, name FROM model_providers WHERE tenant=$1", i.Tenant)
	if err != nil {
		return err
	}
	for pRows.Next() {
		var pid, pname string
		if err := pRows.Scan(&pid, &pname); err != nil {
			pRows.Close()
			return err
		}
		providerNames[pid] = pname
	}
	pRows.Close()
	if err := pRows.Err(); err != nil {
		return err
	}

	// Load DB-backed 24h hourly stats per channel so restarts retain historical uptime strips.
	type dbHourStat struct {
		reqs int64
		errs int64
	}
	dbHourly := map[string]map[int64]dbHourStat{}
	curHour := nowUnix / 3600
	since24h := (curHour - 23) * 3600
	hRows, err := db.QueryContext(ctx, `
		SELECT channel_id, (created / 3600) AS h,
		       COUNT(CASE WHEN state='settled' THEN 1 END) AS ok_cnt,
		       COUNT(CASE WHEN state='reconciliation_required' OR (state='released' AND (http_status>=400 OR error_code<>'')) THEN 1 END) AS err_cnt
		FROM usage_requests
		WHERE tenant=$1 AND channel_id<>'' AND created>=$2
		GROUP BY channel_id, (created / 3600)`, i.Tenant, since24h)
	if err != nil {
		return err
	}
	for hRows.Next() {
		var cid string
		var h, okCnt, errCnt int64
		if err := hRows.Scan(&cid, &h, &okCnt, &errCnt); err != nil {
			hRows.Close()
			return err
		}
		if dbHourly[cid] == nil {
			dbHourly[cid] = map[int64]dbHourStat{}
		}
		dbHourly[cid][h] = dbHourStat{reqs: okCnt + errCnt, errs: errCnt}
	}
	hRows.Close()
	if err := hRows.Err(); err != nil {
		return err
	}

	failovers := map[string]int64{}
	events, err := db.QueryContext(ctx, `SELECT channel_id,COUNT(*) FROM channel_events
        WHERE tenant=$1 AND event_type IN ('failover','circuit_open','circuit_trip') AND created>=$2 GROUP BY channel_id`, i.Tenant, nowUnix-86400)
	if err != nil {
		return err
	}
	for events.Next() {
		var id string
		var n int64
		if err := events.Scan(&id, &n); err != nil {
			events.Close()
			return err
		}
		failovers[id] = n
	}
	events.Close()
	if err := events.Err(); err != nil {
		return err
	}

	// Failovers are distinct attempts. Circuit and probe events can describe
	// the same terminal failures already recorded on the usage rows.
	eRows, err := db.QueryContext(ctx, `
		SELECT channel_id, (created / 3600) AS h,
               COUNT(CASE WHEN event_type='failover' THEN 1 END),
               COUNT(CASE WHEN event_type<>'failover' THEN 1 END)
		FROM channel_events
		WHERE tenant=$1 AND channel_id<>'' AND event_type IN ('failover','circuit_trip','circuit_open','probe_failed') AND created>=$2
		GROUP BY channel_id, (created / 3600)`, i.Tenant, since24h)
	if err != nil {
		return err
	}
	for eRows.Next() {
		var cid string
		var h, moved, terminal int64
		if err := eRows.Scan(&cid, &h, &moved, &terminal); err != nil {
			eRows.Close()
			return err
		}
		if dbHourly[cid] == nil {
			dbHourly[cid] = map[int64]dbHourStat{}
		}
		st := dbHourly[cid][h]
		okCnt := st.reqs - st.errs
		st.errs = max(st.errs, terminal) + moved
		st.reqs = okCnt + st.errs
		dbHourly[cid][h] = st
	}
	eRows.Close()
	if err := eRows.Err(); err != nil {
		return err
	}

	// Warm 1h DB fallback metrics per channel when process restarted recently.
	type db1hStat struct {
		reqs, errs, tokens, avgLat, avgTTFT int64
	}
	db1h := map[string]db1hStat{}
	r1h, err := db.QueryContext(ctx, `
		SELECT channel_id,
		       COUNT(CASE WHEN state='settled' THEN 1 END),
		       COUNT(CASE WHEN state='reconciliation_required' OR (state='released' AND (http_status>=400 OR error_code<>'')) THEN 1 END),
		       COALESCE(SUM(CASE WHEN state='settled' THEN COALESCE(input_tokens,0)+COALESCE(output_tokens,0) ELSE 0 END), 0),
		       CAST(COALESCE(AVG(CASE WHEN state='settled' AND latency_ms>0 THEN latency_ms END), 0) AS BIGINT),
		       CAST(COALESCE(AVG(CASE WHEN state='settled' AND ttft_ms>0 THEN ttft_ms END), 0) AS BIGINT)
		FROM usage_requests
		WHERE tenant=$1 AND channel_id<>'' AND created>=$2
		GROUP BY channel_id`, i.Tenant, nowUnix-3600)
	if err != nil {
		return err
	}
	for r1h.Next() {
		var cid string
		var st db1hStat
		if err := r1h.Scan(&cid, &st.reqs, &st.errs, &st.tokens, &st.avgLat, &st.avgTTFT); err != nil {
			r1h.Close()
			return err
		}
		st.reqs += st.errs
		db1h[cid] = st
	}
	r1h.Close()
	if err := r1h.Err(); err != nil {
		return err
	}

	rows, err := db.QueryContext(ctx, `
		SELECT id, public_name, display_name, provider_id, provider_type, channel_group, source_kind,
		       protocol, upstream_base_url, upstream_model, priority, weight, enabled, drained,
		       cooldown_until, consecutive_failures, failover_count, last_error,
		       last_probe_at, last_probe_ok, last_probe_latency_ms
		FROM dynamic_model_channels
		WHERE tenant=$1
		ORDER BY public_name ASC, priority ASC, created_at ASC`, i.Tenant)
	if err != nil {
		return err
	}
	defer rows.Close()

	items := make([]opsChannelStatusItem, 0)
	summary := opsChannelsSummary{}
	var sumLat, latCount, totalReq1h, totalErr1h, totalTok1h int64

	for rows.Next() {
		var it opsChannelStatusItem
		var enabledInt, drainedInt, lastProbeOKInt int
		var lastProbeAt int64
		if err := rows.Scan(
			&it.ID, &it.PublicName, &it.DisplayName, &it.ProviderID, &it.ProviderType, &it.ChannelGroup, &it.SourceKind,
			&it.Protocol, &it.UpstreamBaseURL, &it.UpstreamModel, &it.Priority, &it.Weight, &enabledInt, &drainedInt,
			&it.CooldownUntil, &it.ConsecutiveFailures, &it.FailoverCount, &it.LastError,
			&lastProbeAt, &lastProbeOKInt, &it.LastProbeLatencyMS,
		); err != nil {
			return err
		}
		it.Enabled = enabledInt != 0
		it.Drained = drainedInt != 0
		it.LastProbeOK = lastProbeOKInt != 0
		if lastProbeAt > 0 {
			it.LastProbeAt = at(lastProbeAt)
		}
		it.ProviderName = providerNames[it.ProviderID]
		it.SourceKind = inferSourceKind(it.ProviderType, it.UpstreamBaseURL, it.SourceKind)
		it.SourceLabel = sourceKindDisplayLabel(it.ProviderType, it.SourceKind)
		it.CircuitState = channelCircuitState(it.Enabled, it.Drained, it.CooldownUntil, it.ConsecutiveFailures, nowUnix)
		it.Healthy = it.CircuitState == "closed"
		if it.CooldownUntil > nowUnix {
			it.CooldownRemaining = it.CooldownUntil - nowUnix
		}

		snap := s.opsRuntime.Snapshot(it.ID, now)
		it.Failovers24h = failovers[it.ID]
		it.InFlight = snap.InFlight
		it.RPM1m = snap.RPM1m
		it.RPM5m = snap.RPM5m
		it.RPM1h = snap.RPM1h
		it.TPM1m = snap.TPM1m
		it.TPM1h = snap.TPM1h
		it.Requests1h = snap.Requests1h
		it.Errors1h = snap.Errors1h
		it.ErrorRate1h = snap.ErrorRate1h
		it.AvgLatencyMS = snap.AvgLatencyMS
		it.P50LatencyMS = snap.P50LatencyMS
		it.P95LatencyMS = snap.P95LatencyMS
		it.AvgTTFTMS = snap.AvgTTFTMS

		// Warm-restart fallback from DB if in-memory counters are empty.
		if it.Requests1h == 0 {
			if st, ok := db1h[it.ID]; ok && st.reqs > 0 {
				it.Requests1h = st.reqs
				it.Errors1h = st.errs
				it.RPM1h = round1(float64(st.reqs) / 60.0)
				it.TPM1h = round1(float64(st.tokens) / 60.0)
				it.ErrorRate1h = round2(float64(st.errs) * 100.0 / float64(st.reqs))
				it.AvgLatencyMS = st.avgLat
				snap.Tokens1h = st.tokens
				it.AvgTTFTMS = st.avgTTFT
			}
		}

		// Merge in-memory and DB 24h uptime strips and localize hour labels to tenant timezone.
		strips := make([]hourlyUptimeStrip, 24)
		chDBHours := dbHourly[it.ID]
		for idx := 0; idx < 24; idx++ {
			h := curHour - int64(23-idx)
			reqs := snap.Uptime24h[idx].Requests
			errs := snap.Uptime24h[idx].Errors
			if st, ok := chDBHours[h]; ok {
				if st.reqs > reqs {
					reqs = st.reqs
				}
				if st.errs > errs {
					errs = st.errs
				}
			}
			strips[idx] = hourlyUptimeStrip{
				Hour:     time.Unix(h*3600, 0).In(zone).Format("15:00"),
				Requests: reqs,
				Errors:   errs,
				Status:   classifyHourStatus(reqs, errs),
			}
		}
		it.Uptime24h = strips

		summary.TotalChannels++
		summary.TotalInFlight += it.InFlight
		summary.Failovers24h += it.Failovers24h
		totalTok1h += snap.Tokens1h
		totalReq1h += it.Requests1h
		totalErr1h += it.Errors1h
		if it.Healthy && it.CircuitState == "closed" && it.AvgLatencyMS > 0 {
			sumLat += it.AvgLatencyMS
			latCount++
		}
		switch it.CircuitState {
		case "closed":
			summary.HealthyChannels++
		case "open":
			summary.OpenCircuitChannels++
		case "half_open":
			summary.HalfOpenChannels++
		case "draining":
			summary.DrainingChannels++
		case "disabled":
			summary.DisabledChannels++
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return err
	}

	summary.TotalRPM1h = round1(float64(totalReq1h) / 60.0)
	summary.TotalTPM1h = round1(float64(totalTok1h) / 60.0)
	if latCount > 0 {
		summary.AvgLatencyMS = sumLat / latCount
	}
	if totalReq1h > 0 {
		summary.ErrorRate1h = round2(float64(totalErr1h) * 100.0 / float64(totalReq1h))
	}

	// Group channels by public_name for model-route failover inspection.
	groupMap := map[string]*opsChannelGroupSummary{}
	var groupNames []string
	for _, it := range items {
		g, exists := groupMap[it.PublicName]
		if !exists {
			g = &opsChannelGroupSummary{PublicName: it.PublicName}
			groupMap[it.PublicName] = g
			groupNames = append(groupNames, it.PublicName)
		}
		g.Total++
		if it.Healthy {
			g.Healthy++
		}
		if it.CircuitState == "open" {
			g.OpenCircuit++
		}
		if it.CircuitState == "draining" {
			g.Draining++
		}
		g.Channels = append(g.Channels, it)
	}
	slices.Sort(groupNames)
	groups := make([]opsChannelGroupSummary, 0, len(groupNames))
	for _, name := range groupNames {
		groups = append(groups, *groupMap[name])
	}

	respond(w, http.StatusOK, map[string]any{
		"generated_at": at(nowUnix),
		"summary":      summary,
		"items":        items,
		"groups":       groups,
	})
	return nil
}

type opsChannelEventView struct {
	ID             string `json:"id"`
	ChannelID      string `json:"channel_id"`
	ChannelName    string `json:"channel_name,omitempty"`
	FailoverToName string `json:"failover_to_name,omitempty"`
	PublicName     string `json:"public_name"`
	EventType      string `json:"event_type"`
	HTTPStatus     int    `json:"http_status"`
	ErrorCode      string `json:"error_code,omitempty"`
	Detail         string `json:"detail"`
	FailoverTo     string `json:"failover_to,omitempty"`
	LatencyMS      int64  `json:"latency_ms"`
	CreatedAt      string `json:"created_at"`
	Created        int64  `json:"created"`
}

// opsEvents implements GET /api/v1/ops/events.
func (s *Server) opsEvents(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Ops() {
		return denied
	}
	q := r.URL.Query()
	channelID := strings.TrimSpace(q.Get("channel_id"))
	publicName := strings.TrimSpace(q.Get("public_name"))
	eventType := strings.TrimSpace(q.Get("event_type"))
	limit := 50
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 200 {
			return invalid
		}
		limit = n
	}
	var before int64
	if raw := strings.TrimSpace(q.Get("before")); raw != "" {
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n < 1 {
			return invalid
		}
		before = n
	}

	rows, err := s.readDB().QueryContext(r.Context(), `
		SELECT e.id, e.channel_id, e.public_name, e.event_type, e.http_status, e.error_code, e.detail, e.failover_to, e.latency_ms, e.created,
            COALESCE(NULLIF(ch.display_name,''),ch.public_name,''),COALESCE(NULLIF(dest.display_name,''),dest.public_name,'')
        FROM channel_events e
        LEFT JOIN dynamic_model_channels ch ON ch.tenant=e.tenant AND ch.id=e.channel_id
        LEFT JOIN dynamic_model_channels dest ON dest.tenant=e.tenant AND dest.id=e.failover_to
        WHERE e.tenant=$1
          AND ($2='' OR e.channel_id=$2)
          AND ($3='' OR e.public_name=$3)
          AND ($4='' OR e.event_type=$4)
          AND ($5=0 OR e.created<$5)
        ORDER BY e.created DESC, e.id DESC
		LIMIT $6`, i.Tenant, channelID, publicName, eventType, before, limit+1)
	if err != nil {
		return err
	}
	defer rows.Close()

	items := make([]opsChannelEventView, 0, limit)
	for rows.Next() {
		var ev opsChannelEventView
		if err := rows.Scan(&ev.ID, &ev.ChannelID, &ev.PublicName, &ev.EventType, &ev.HTTPStatus,
			&ev.ErrorCode, &ev.Detail, &ev.FailoverTo, &ev.LatencyMS, &ev.Created, &ev.ChannelName, &ev.FailoverToName); err != nil {
			return err
		}
		ev.CreatedAt = at(ev.Created)
		items = append(items, ev)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	hasMore := false
	var nextBefore int64
	if len(items) > limit {
		hasMore = true
		items = items[:limit]
		nextBefore = items[len(items)-1].Created
	}
	respond(w, http.StatusOK, map[string]any{
		"items":       items,
		"has_more":    hasMore,
		"next_before": nextBefore,
	})
	return nil
}

// opsResetCooldown implements POST /api/v1/ops/channels/{id}/reset-cooldown.
func (s *Server) opsResetCooldown(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Ops() {
		return denied
	}
	ctx := r.Context()
	if err := s.ensureChannelHAMigrated(ctx); err != nil {
		return err
	}
	id := r.PathValue("id")
	if !validUUID(id) {
		return notFound
	}
	return s.mutateOptionalIdem(w, r, i, map[string]string{"id": id, "action": "reset_cooldown"}, http.StatusOK, func(tx *sql.Tx) (any, error) {
		var pubName string
		var enabledInt, drainedInt int
		err := tx.QueryRowContext(ctx, `SELECT public_name, enabled, drained FROM dynamic_model_channels WHERE id=$1 AND tenant=$2`, id, i.Tenant).
			Scan(&pubName, &enabledInt, &drainedInt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, notFound
		}
		if err != nil {
			return nil, err
		}
		now := time.Now().Unix()
		if _, err := tx.ExecContext(ctx, `UPDATE dynamic_model_channels
			SET cooldown_until=0, consecutive_failures=0, last_error='', updated_at=$1
			WHERE id=$2 AND tenant=$3`, now, id, i.Tenant); err != nil {
			return nil, err
		}
		_ = ledger.ClearTenantRoutePause(ctx, tx, i.Tenant, pubName)
		if err := auditMutation(tx, w, i, "ops.channel.reset_cooldown", "model_channel", id, pubName); err != nil {
			return nil, err
		}
		// Record event outside or inside tx: insert directly inside tx so it's immediately visible!
		_, _ = tx.ExecContext(ctx, `INSERT INTO channel_events(id,tenant,channel_id,public_name,event_type,http_status,error_code,detail,failover_to,latency_ms,created)
			VALUES($1,$2,$3,$4,'manual_reset',0,'','运维手动解除熔断冷却','',0,$5)`,
			newUUIDString(), i.Tenant, id, pubName, now)
		enabled := enabledInt != 0
		drained := drainedInt != 0
		circuitState := channelCircuitState(enabled, drained, 0, 0, now)
		return map[string]any{
			"id":                     id,
			"public_name":            pubName,
			"cooldown_until":         0,
			"cooldown_remaining_sec": 0,
			"consecutive_failures":   0,
			"circuit_state":          circuitState,
			"healthy":                circuitState == "closed",
		}, nil
	})
}

// opsDrainChannel implements POST /api/v1/ops/channels/{id}/drain.
func (s *Server) opsDrainChannel(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Ops() {
		return denied
	}
	ctx := r.Context()
	if err := s.ensureChannelHAMigrated(ctx); err != nil {
		return err
	}
	id := r.PathValue("id")
	if !validUUID(id) {
		return notFound
	}
	var req struct {
		Drained bool `json:"drained"`
	}
	if err := decode(w, r, &req); err != nil {
		return err
	}
	return s.mutateOptionalIdem(w, r, i, map[string]any{"id": id, "drained": req.Drained}, http.StatusOK, func(tx *sql.Tx) (any, error) {
		var pubName string
		var enabledInt int
		var cooldownUntil, consecFail int64
		err := tx.QueryRowContext(ctx, `SELECT public_name, enabled, cooldown_until, consecutive_failures FROM dynamic_model_channels WHERE id=$1 AND tenant=$2`, id, i.Tenant).
			Scan(&pubName, &enabledInt, &cooldownUntil, &consecFail)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, notFound
		}
		if err != nil {
			return nil, err
		}
		drainedInt := 0
		evType := "undrain"
		detail := "运维恢复渠道流量接入"
		if req.Drained {
			drainedInt = 1
			evType = "drain"
			detail = "运维开启渠道维护摘流"
		}
		now := time.Now().Unix()
		if _, err := tx.ExecContext(ctx, `UPDATE dynamic_model_channels SET drained=$1, updated_at=$2 WHERE id=$3 AND tenant=$4`,
			drainedInt, now, id, i.Tenant); err != nil {
			return nil, err
		}
		if err := auditMutation(tx, w, i, "ops.channel.drain", "model_channel", id, pubName,
			auditBool("drained", !req.Drained, req.Drained)); err != nil {
			return nil, err
		}
		_, _ = tx.ExecContext(ctx, `INSERT INTO channel_events(id,tenant,channel_id,public_name,event_type,http_status,error_code,detail,failover_to,latency_ms,created)
			VALUES($1,$2,$3,$4,$5,0,'',$6,'',0,$7)`,
			newUUIDString(), i.Tenant, id, pubName, evType, detail, now)
		enabled := enabledInt != 0
		circuitState := channelCircuitState(enabled, req.Drained, cooldownUntil, consecFail, now)
		return map[string]any{
			"id":            id,
			"public_name":   pubName,
			"drained":       req.Drained,
			"circuit_state": circuitState,
			"healthy":       circuitState == "closed",
		}, nil
	})
}
