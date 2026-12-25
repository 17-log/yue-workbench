"use strict";

/*
 * YUE AI Workbench — Real-Time Ops Channel Status & Routing Monitor (#admin-ops)
 * Backed by:
 *   GET  /api/v1/ops/channels/status
 *   GET  /api/v1/ops/events
 *   POST /api/v1/ops/channels/{id}/reset-cooldown
 *   POST /api/v1/ops/channels/{id}/drain
 *   POST /api/v1/tenant/model-channels/{id}/test
 * Strict CSP compliant: ZERO inline styles or inline event handlers.
 */

function opsState() {
  if (!state.ops || state.ops.member !== state.me?.member_id) {
    state.ops = {
      member: state.me?.member_id,
      statusData: null,
      eventsData: null,
      eventType: "",
      search: "",
      onlyUnhealthy: false
    };
  }
  return state.ops;
}

function opsCircuitBadge(ch) {
  const cs = ch.circuit_state || (ch.enabled ? (ch.healthy ? "closed" : "open") : "disabled");
  if (cs === "open") {
    const rem = Number(ch.cooldown_remaining_sec || 0);
    return `<span class="status bad"><i class="status-dot bad" aria-hidden="true"></i>${e(simpleTerm("paused", L("熔断冷却", "Cooling down")))}${rem > 0 ? " " + rem + "s" : ""}</span>`;
  }
  if (cs === "half_open") {
    return `<span class="status warn"><i class="status-dot warn" aria-hidden="true"></i>${e(simpleTerm("recovering", L("半开恢复中", "Half-open")))}</span>`;
  }
  if (cs === "draining" || ch.drained) {
    return `<span class="status warn"><i class="status-dot warn" aria-hidden="true"></i>${e(simpleTerm("drain", L("已排空 (Draining)", "Draining")))}</span>`;
  }
  if (cs === "disabled" || !ch.enabled) {
    return `<span class="status"><i class="status-dot idle" aria-hidden="true"></i>${e(L("已停用", "Disabled"))}</span>`;
  }
  return `<span class="status good"><i class="status-dot good" aria-hidden="true"></i>${e(L("健康在线", "Healthy"))}</span>`;
}

function opsEventTypeMeta(evType) {
  const map = {
    failover: {label: L("自动切备", "Automatic failover"), cls: "warn"},
    circuit_trip: {label: simpleTerm("paused", L("触发熔断", "Circuit opened")), cls: "bad"},
    circuit_open: {label: simpleTerm("paused", L("触发熔断", "Circuit opened")), cls: "bad"},
    recovered: {label: L("恢复正常", "Recovered"), cls: "good"},
    probe_ok: {label: L("探测通过", "Probe passed"), cls: "good"},
    probe_failed: {label: L("探测失败", "Probe failed"), cls: "bad"},
    manual_reset: {label: L("手动复位", "Manual reset"), cls: "info"},
    drain: {label: simpleTerm("drain", L("手动排空", "Manual drain")), cls: "warn"},
    undrain: {label: L("恢复接流", "Resume traffic"), cls: "good"}
  };
  return map[evType] || {label: isTech() && evType || L("事件", "Event"), cls: ""};
}

function opsSourceBadge(ch) {
  return sourcePill(ch.source_label || [ch.provider_name || ch.provider_type, ch.source_kind].filter(Boolean).join(" · "));
}

function upstreamDetails(value, seen) {
  if (!value || !isTech()) return "";
  const raw = typeof value === "string" ? value.trim() : JSON.stringify(value);
  const body = raw.match(/(?:\{[\s\S]*\}|\[[\s\S]*\])/)?.[0];
  let key = body || raw;
  try { key = JSON.stringify(JSON.parse(key)); } catch {}
  if (seen.has(key)) return "";
  seen.add(key);
  return `<details class="ops-last-err"><summary>${e(L("查看原始返回", "View original response"))}</summary><pre>${e(raw)}</pre></details>`;
}

function lineLabel(ch) {
  const role = simpleTerm(ch.priority <= 1 ? "primary" : "fallback");
  return `${role} · ${simpleTerm("weight")} ${ch.weight ?? "—"}`;
}

function renderOpsChannelRow(ch, seen = new Set()) {
  const prioClass = ch.priority <= 1 ? "status good" : "status";
  const prioLabel = ch.priority <= 1 ? `${L("主线路 P", "Primary P")}${ch.priority}` : `${L("备用 P", "Backup P")}${ch.priority}`;
  const errClass = Number(ch.error_rate_1h || 0) >= 5 ? "metric-bad" : Number(ch.error_rate_1h || 0) > 1 ? "metric-warn" : "";
  const probeText = ch.last_probe_at
    ? `${ch.last_probe_ok ? "✓" : "✕"} ${fmtLatency(ch.last_probe_latency_ms)} · ${billDate(ch.last_probe_at)}`
    : L("尚未探测", "No probes yet");
  const needsReset = ch.circuit_state === "open" || ch.circuit_state === "half_open" || Number(ch.consecutive_failures || 0) > 0;

  return `<article class="ops-ch-row${ch.circuit_state === "open" ? " is-alert" : ch.drained || !ch.enabled ? " is-muted" : ""}">
    <div class="ops-ch-head">
      <div class="ops-ch-id">
        <div class="stack-tight">
          <strong>${e(ch.display_name || ch.public_name)}</strong>
          ${opsCircuitBadge(ch)}
          <span class="${e(prioClass)}">${isTech() ? e(prioLabel) + " · W" + e(ch.weight) : e(lineLabel(ch))}</span>
          ${opsSourceBadge(ch)}
          ${ch.channel_group ? `<span class="file-chip">${e(ch.channel_group)}</span>` : ""}
        </div>
      ${isTech() ? `<small class="mono muted">${e(ch.upstream_base_url)}${ch.upstream_model && ch.upstream_model !== ch.public_name ? " → " + e(ch.upstream_model) : ""}</small>` : ""}
      </div>
      <div class="actions">
        ${button(L("测连通", "Test"), "ops-probe-one", ch.id, "sm")}
        ${needsReset ? button(isTech() ? L("复位熔断", "Reset circuit") : L("重试连接", "Retry connection"), "ops-reset-cooldown", ch.id, "warn-btn sm") : ""}
        ${button(ch.drained ? L("恢复接流", "Resume traffic") : simpleTerm("drain", L("排空", "Drain")), "ops-toggle-drain", `${ch.id}|${ch.drained ? "0" : "1"}`, "sm")}
        ${button(ch.enabled ? L("停用", "Disable") : L("启用", "Enable"), "channel-toggle", ch.id, "sm")}
      </div>
    </div>

    <div class="ops-ch-body">
      <div class="ops-ch-metrics">
        <div class="ops-mini-stat">
          <span class="muted">1h RPM / TPM</span>
          <strong class="num-cell">${e(Number(ch.rpm_1h || 0).toFixed(1))} / ${e(fmtCompactTokens(ch.tpm_1h || 0))}</strong>
        </div>
        <div class="ops-mini-stat">
          <span class="muted">${e(L("1h 错误率", "1h error rate"))}</span>
          <strong class="num-cell ${e(errClass)}">${e(fmtPct(ch.error_rate_1h))} <small class="muted">(${e(ch.errors_1h || 0)}/${e(ch.requests_1h || 0)})</small></strong>
        </div>
        <div class="ops-mini-stat">
          <span class="muted">${e(L("平均", "Avg"))} / P50 / P95 / ${e(simpleTerm("speed", "TTFT"))}</span>
          <strong class="num-cell">${e(fmtLatency(ch.avg_latency_ms))} / ${e(fmtLatency(ch.p50_latency_ms))} / ${e(fmtLatency(ch.p95_latency_ms))} / ${e(fmtLatency(ch.avg_ttft_ms))}</strong>
        </div>
        <div class="ops-mini-stat">
          <span class="muted">${e(L("实时并发 / 切备", "Concurrency / Failovers"))}</span>
          <strong class="num-cell">${e(ch.in_flight || 0)} ${e(L("在途 ·", "in flight ·"))} ${e(ch.failovers_24h ?? ch.failover_count ?? 0)} ${e(L("次切备", "failovers"))}</strong>
        </div>
      </div>

      <div class="ops-uptime-col">
        <div class="ops-uptime-head">
          <span class="muted">${e(L("24 小时可用率条", "24h uptime"))}</span>
          <small class="muted">${e(L("最近探测：", "Last probe: "))}${e(probeText)}</small>
        </div>
        <canvas class="uptime-canvas" data-uptime-channel="${e(ch.id)}" height="32" aria-label="${e(L("24 小时渠道可用率", "24h channel uptime"))}"></canvas>
      </div>
    </div>
    ${isTech() && ch.protocol ? status("info", ch.protocol) : ""}
    ${upstreamDetails(ch.last_error, seen)}
  </article>`;
}

function renderOpsTimelineHTML(eventsData, activeFilter, seen = new Set()) {
  const filters = [
    ["", L("全部事件", "All events")],
    ["failover", L("自动切备", "Automatic failover")],
    ["circuit_trip", simpleTerm("paused", L("触发熔断", "Circuit opened"))],
    ["recovered", L("自动恢复", "Recovered")],
    ["probe_failed", L("探测失败", "Probe failed")],
    ["manual_reset", L("手动复位", "Manual reset")]
  ];
  const filterBar = `<div class="pill-group" role="group" aria-label="${e(L("事件类型筛选", "Filter events"))}">
    ${filters.map(([val, lbl]) => `<button type="button" class="pill-btn${activeFilter === val ? " active" : ""}" data-action="ops-event-filter" data-value="${e(val)}">${e(lbl)}</button>`).join("")}
  </div>`;

  const eventDetails = {
    "运维手动解除熔断冷却": "Operator reset the circuit breaker",
    "运维恢复渠道流量接入": "Operator resumed channel traffic",
    "运维开启渠道维护摘流": "Operator drained the channel for maintenance"
  };
  const items = eventsData?.items || [];
  const rows = items.map(ev => {
    const meta = opsEventTypeMeta(ev.event_type);
    const destination = ev.failover_to_name?.trim() || ev.failover_to?.slice(0, 8);
    const detail = [
      isTech() && ev.http_status ? `HTTP ${ev.http_status}` : "",
      isTech() && ev.error_code || "",
      ev.channel_name?.trim() || ev.channel_id?.slice(0, 8),
      destination ? `${L("切备 →", "Failover →")} ${destination}` : "",
      ev.latency_ms ? fmtLatency(ev.latency_ms) : "",
      isTech() && Object.hasOwn(eventDetails, ev.detail) ? L(ev.detail, eventDetails[ev.detail]) : ""
    ].filter(Boolean).join(" · ");
    return [
      `<span class="num-cell muted ops-ev-time">${e(billDate(ev.created_at))}</span>`,
      `<span class="status ${e(meta.cls)}">${e(meta.label)}</span>`,
      `<strong class="mono ops-ev-model">${e(ev.public_name || "—")}</strong>`,
      `<span class="ops-ev-detail">${e(detail || "—")}</span>${Object.hasOwn(eventDetails, ev.detail) ? "" : upstreamDetails(ev.detail, seen)}`
    ];
  });

  return `<section class="panel">
    <div class="row console-section">
      <h2>${e(t("ops.timeline"))}</h2>
      ${filterBar}
    </div>
    ${table([L("时间", "Time"), L("事件", "Event"), L("模型路由", "Model route"), L("详情", "Details")], rows, L("暂无调度与容灾事件记录。系统运行平稳。", "No routing or failover events yet."))}
  </section>`;
}

async function renderAdminOpsPage() {
  const st = opsState();
  const evParams = new URLSearchParams({limit: "40"});
  if (st.eventType) evParams.set("event_type", st.eventType);

  const [statusData, eventsData, guardrails] = await Promise.all([
    api("/api/v1/ops/channels/status"),
    api("/api/v1/ops/events?" + evParams).catch(() => ({items: []})),
    api("/api/v1/tenant/guardrails").catch(() => null)
  ]);
  st.statusData = statusData;
  st.eventsData = eventsData;
  state.modelChannels = (statusData.items || []).map(ch => (typeof channelNormalized === "function" ? channelNormalized(ch) : ch));

  const sum = statusData.summary || {};
  const total = Number(sum.total_channels || 0);
  const healthy = Number(sum.healthy_channels || 0);
  const openCnt = Number(sum.open_circuit_channels || 0);
  const halfCnt = Number(sum.half_open_channels || 0);
  const drainCnt = Number(sum.draining_channels || 0);
  const degradedCnt = openCnt + halfCnt;
  const totalFailovers = sum.failovers_24h ?? (statusData.items || []).reduce((acc, c) => acc + Number(c.failovers_24h ?? c.failover_count ?? 0), 0);
  const maxP95 = (statusData.items || []).reduce((acc, c) => Math.max(acc, Number(c.p95_latency_ms || 0)), 0);

  const attentionBanner = degradedCnt > 0 ? `<section class="callout danger-callout ops-attention" role="alert">
    <div class="row">
      <div>
        <strong>${e(L("⚠ 当前有", "⚠"))} ${e(degradedCnt)} ${e(t("ops.attention"))}</strong>
        <small>${e(simpleTerm("paused", L("熔断中", "Open")))} ${e(openCnt)} ${e(isTech() ? L("条 · 半开恢复", "· Half-open") : " · " + simpleTerm("recovering"))} ${e(halfCnt)} ${e(isTech() ? L("条 · 排空中", "· Draining") : " · " + simpleTerm("drain"))} ${e(drainCnt)} ${e(L("条。流量已自动切往健康备用线路。", ". Traffic uses healthy backups when available."))}</small>
      </div>
      <div class="actions">
        ${button(t("ops.probeUnhealthy"), "ops-probe-unhealthy", "", "sm")}
        ${button(t("ops.resetAll"), "ops-reset-all-circuits", "", "warn-btn sm")}
      </div>
    </div>
  </section>` : "";

  const errRateVal = Number(sum.error_rate_1h || 0);
  const kpiStrip = `<section class="kpi-grid" aria-label="${e(L("运维核心指标", "Ops metrics"))}">
    <div class="kpi-card">
      <div class="kpi-head">
        <span class="kpi-icon kpi-icon-green" aria-hidden="true">●</span>
        <span class="muted">${e(t("ops.kpi.healthy"))}</span>
        ${degradedCnt > 0 ? `<span class="status bad">${e(degradedCnt)} ${e(L("异常", "unhealthy"))}</span>` : `<span class="status good">${e(L("全部正常", "Healthy"))}</span>`}
      </div>
      <strong class="kpi-val">${e(healthy)} <span class="kpi-denom">/ ${e(total)}</span></strong>
      <small class="kpi-sub">${e(L("在途并发", "In flight"))} ${e(sum.total_in_flight || 0)} ${e(isTech() ? L("· 排空", "· Draining") : " · " + simpleTerm("drain"))} ${e(drainCnt)} ${e(L("· 停用", "· Disabled"))} ${e(sum.disabled_channels || 0)}</small>
    </div>

    <div class="kpi-card">
      <div class="kpi-head">
        <span class="kpi-icon ${errRateVal > 2 ? "kpi-icon-bad" : "kpi-icon-blue"}" aria-hidden="true">!</span>
        <span class="muted">${e(t("ops.kpi.errorRate"))}</span>
        <span class="status">${e(Number(sum.total_rpm_1h || 0).toFixed(1))} RPM</span>
      </div>
      <strong class="kpi-val ${errRateVal > 2 ? "metric-bad" : ""}">${e(fmtPct(errRateVal))}</strong>
      <small class="kpi-sub">${e(L("1 小时吞吐", "1h throughput"))} ${e(fmtCompactTokens(sum.total_tpm_1h || 0))} TPM</small>
    </div>

    <div class="kpi-card">
      <div class="kpi-head">
        <span class="kpi-icon kpi-icon-purple" aria-hidden="true">◷</span>
        <span class="muted">${e(t("ops.kpi.latency"))}</span>
        <span class="status">P95 ${e(fmtLatency(maxP95))}</span>
      </div>
      <strong class="kpi-val">${e(fmtLatency(sum.avg_latency_ms))}</strong>
      <small class="kpi-sub">${e(L("健康线路平均响应耗时", "Average response time on healthy routes"))}</small>
    </div>

    <div class="kpi-card">
      <div class="kpi-head">
        <span class="kpi-icon kpi-icon-amber" aria-hidden="true">⇄</span>
        <span class="muted">${e(t("ops.kpi.failovers"))}</span>
        <span class="status">${e(statusData.groups?.length || 0)} ${e(L("个模型路由", "model routes"))}</span>
      </div>
      <strong class="kpi-val">${e(adminNumber(totalFailovers))}</strong>
      <small class="kpi-sub">${e(L("数据截至", "As of"))} ${e(billDate(statusData.generated_at))}</small>
    </div>
  </section>`;

  const q = (st.search || "").trim().toLowerCase();
  const groups = (statusData.groups || []).map(g => {
    const channels = (g.channels || []).filter(ch => {
      if (st.onlyUnhealthy && ch.circuit_state === "closed" && ch.enabled && !ch.drained) return false;
      if (!q) return true;
      return (ch.public_name || "").toLowerCase().includes(q)
        || (ch.display_name || "").toLowerCase().includes(q)
        || (ch.provider_name || "").toLowerCase().includes(q)
        || (ch.source_label || "").toLowerCase().includes(q)
        || (ch.upstream_base_url || "").toLowerCase().includes(q);
    });
    return {...g, channels};
  }).filter(g => g.channels.length > 0);

  const boardToolbar = `<div class="finops-toolbar">
    <div class="inline">
      <h2>${e(t("ops.board"))}</h2>
      <span class="freshness-pill"><i class="live-dot" aria-hidden="true"></i>${e(t("usage.updatedAt"))} ${e(billDate(statusData.generated_at).slice(-5))}</span>
    </div>
    <div class="actions">
      <input type="search" id="ops-search-input" class="compact-search" placeholder="${e(L("搜索模型、渠道或地址…", "Search models, channels or URLs…"))}" value="${e(st.search || "")}">
      <button type="button" class="btn sm${st.onlyUnhealthy ? " warn-btn" : ""}" data-action="ops-toggle-unhealthy">${e(st.onlyUnhealthy ? L("仅看异常 ✓", "Unhealthy only ✓") : L("仅看异常", "Unhealthy only"))}</button>
      ${isTech() ? `<button type="button" class="btn sm" data-action="ops-open-metrics">${e(L("Prometheus 指标", "Prometheus Metrics"))}</button>` : ""}
      <a class="btn primary sm" href="#admin-channels">${e(L("+ 管理模型渠道", "+ Manage channels"))}</a>
    </div>
  </div>`;

  const seen = new Set();
  const groupsHTML = total === 0
    ? empty(t("ops.noChannels"))
    : !groups.length
      ? empty(L("没有符合筛选条件的渠道线路。", "No routes match the filters."))
      : `<div class="ops-groups">${groups.map(g => `<section class="ops-route-group">
          <header class="ops-route-head">
            <div class="inline">
              <strong class="mono ops-route-name">${e(g.public_name)}</strong>
              <span class="status ${g.healthy === 0 ? "bad" : (g.open_circuit > 0 || g.healthy < g.total ? "warn" : "good")}">${e(g.healthy)} / ${e(g.total)} ${e(L("健康", "healthy"))}</span>
              ${g.draining > 0 ? `<span class="status">${e(g.draining)} ${e(simpleTerm("drain", L("排空", "Drain")))}</span>` : ""}
            </div>
            <small class="muted">${e(isTech() ? L("按优先级 P1 → P2 自动故障切换", "Failover by priority P1 → P2") : L("主线路异常时自动切换到备用线路", "Switch to backup if the main line fails"))}</small>
          </header>
          <div class="ops-route-list">${g.channels.map(ch => renderOpsChannelRow(ch, seen)).join("")}</div>
        </section>`).join("")}</div>`;

  return attentionBanner + kpiStrip + `<section class="panel">${boardToolbar}${groupsHTML}</section>` + renderOpsTimelineHTML(eventsData, st.eventType, seen) + renderGuardrails(guardrails);
}

async function openOpsMetrics() {
  if (!isTech()) return;
  const path = "/api/v1/ops/metrics";
  const res = await fetch(path, {headers: {Accept: "text/plain"}});
  if (!res.ok) throw Object.assign(new Error(L("指标读取失败", "Could not load metrics")), {status: res.status, payload: await res.text()});
  const raw = await res.text();
  showDialog(L("Prometheus 指标", "Prometheus Metrics"), `<div class="dialog-wide-form stack">
    <a href="/api/v1/ops/metrics" rel="noopener" target="_blank">${e(location.origin + path)} ↗</a>
    ${renderCodeCard(L("采集结果", "Scrape output"), raw)}
  </div>`);
}

function renderGuardrails(cfg) {
  opsState().guardrails = cfg;
  const canEditSpend = currentRole() === "admin";
  const spendHint = canEditSpend ? "" : `<small class="muted">${e(L("仅管理员可修改", "Admin only"))}</small>`;
  const title = L("网关防失控限流与密级护栏", "Gateway Guardrails & Data-Classification Policy");
  if (!cfg) return panel(title, empty(L("读取失败，请刷新后重试", "Could not load settings. Refresh to retry.")));
  const count = (name, label, max) => `<label class="field">${e(label)}
    <input name="${e(name)}" type="number" required min="0" step="1" max="${e(max)}" value="${e(cfg[name] ?? 0)}"></label>`;
  return panel(title, `<form id="ops-guardrails-form" class="stack">
    <small class="muted">${e(canEditSpend ? L("限额按成员计算。填 0 或留空金额表示不限。", "Limits apply per member. Use 0 or leave amounts blank for unlimited.") : L("限额按成员计算。消费上限由管理员设置。", "Limits apply per member. Admins set spending limits."))}</small>
    <div class="guardrails-grid">
      ${count("rpm_limit", L("每分钟请求数 (RPM)", "Requests per minute (RPM)"), 100000)}
      ${count("tpm_limit", L("每分钟 Token 数 (TPM)", "Tokens per minute (TPM)"), 1000000000)}
      ${count("max_concurrency", L("最大并发请求数", "Max concurrent requests"), 10000)}
      <label class="field">${e(L("每日消费上限 (CNY)", "Daily spending limit (CNY)"))}<input name="daily_spend_cny" inputmode="decimal" value="${e(capInputValue(cfg.daily_spend_micro))}" ${canEditSpend ? "" : "disabled"}>${spendHint}</label>
      <label class="field">${e(L("单次请求预估费用上限 (CNY)", "Max estimated cost per request (CNY)"))}<input name="max_single_request_cny" inputmode="decimal" value="${e(capInputValue(cfg.max_single_request_micro))}" ${canEditSpend ? "" : "disabled"}>${spendHint}</label>
    </div>
    <div class="callout warn">
      <label class="inline"><input type="checkbox" name="allow_proxy_failover" ${cfg.allow_proxy_failover === true ? "checked" : ""} ${canEditSpend ? "" : "disabled"}>
        ${e(L("允许官方/本地主渠道故障时切备至中转代理渠道", "Allow failover from official or local routes to proxies"))}${spendHint}</label>
      <small>${e(L("默认严格隔离。未勾选时，官方和本地渠道的请求不会切换到中转代理。", "Strict isolation is the default. When unchecked, official and local requests never fail over to proxies."))}</small>
    </div>
    <div class="row"><small class="muted">${cfg.updated_at ? e(L("更新于 ", "Updated ") + billDate(cfg.updated_at)) : ""}</small>
      <button type="submit" class="btn primary">${e(L("保存护栏设置", "Save guardrails"))}</button></div>
  </form>`);
}

async function saveGuardrails(form) {
  const fields = Object.fromEntries(new FormData(form));
  const valid = (v, max = Number.MAX_SAFE_INTEGER) => {
    const n = Number(v);
    if (!Number.isSafeInteger(n) || n < 0 || n > max) throw new Error(L("请输入有效的非负限额", "Enter a valid non-negative limit"));
    return n;
  };
  const canEditSpend = currentRole() === "admin";
  const loaded = opsState().guardrails;
  if (!canEditSpend && !loaded) throw new Error(L("请刷新后重试", "Refresh and try again."));
  const cfg = await send("/api/v1/tenant/guardrails", {
    rpm_limit: valid(fields.rpm_limit, 100000), tpm_limit: valid(fields.tpm_limit, 1000000000),
    max_concurrency: valid(fields.max_concurrency, 10000),
    daily_spend_micro: canEditSpend ? valid(micro(fields.daily_spend_cny)) : loaded.daily_spend_micro,
    max_single_request_micro: canEditSpend ? valid(micro(fields.max_single_request_cny)) : loaded.max_single_request_micro,
    allow_proxy_failover: canEditSpend ? fields.allow_proxy_failover === "on" : Boolean(loaded.allow_proxy_failover)
  }, "PUT");
  form.closest(".panel").outerHTML = renderGuardrails(cfg);
  message(L("护栏设置已保存", "Guardrails saved"));
}

function mountOpsCharts() {
  if (state.page !== "admin-ops") return;
  const items = opsState().statusData?.items || [];
  const byId = new Map(items.map(it => [it.id, it]));
  document.querySelectorAll("canvas[data-uptime-channel]").forEach(canvas => {
    const ch = byId.get(canvas.dataset.uptimeChannel);
    if (ch && globalThis.YUECharts) {
      globalThis.YUECharts.renderUptimeStrip(canvas, ch.uptime_24h || []);
    }
  });
}

async function opsResetCooldown(channelId) {
  await send(`/api/v1/ops/channels/${encodeURIComponent(channelId)}/reset-cooldown`, {});
  message(isTech() ? L("已复位渠道熔断并恢复健康探测", "Circuit reset. Health checks resumed.") : L("已恢复线路检查", "Line checks resumed"));
  await render();
}

async function opsToggleDrain(value) {
  const [channelId, flag] = String(value || "").split("|");
  const drained = flag === "1";
  await send(`/api/v1/ops/channels/${encodeURIComponent(channelId)}/drain`, {drained});
  message(drained ? simpleTerm("drain", L("渠道已排空（不再接收新流量）", "Channel drained. No new traffic.")) : L("渠道已恢复接流", "Channel accepting traffic"));
  await render();
}

function reportProbeResult(res) {
  if (res.ok) {
    message(`${L("✓ 探测通过", "✓ Probe passed")} (${fmtLatency(res.latency_ms)}${isTech() && res.model_echo ? " · " + res.model_echo : ""})`);
  } else {
    message(Object.assign(new Error(L("线路连接失败，请检查服务状态", "Line connection failed. Check service health.")),
      {status: res.http_status, code: res.error_code, traceId: res.trace_id, payload: res}), true);
  }
}

async function opsProbeOne(channelId) {
  message(L("正在实时探测渠道连通性…", "Probing channel…"));
  const res = await send(`/api/v1/tenant/model-channels/${encodeURIComponent(channelId)}/test`, {});
  reportProbeResult(res);
  await render();
}

async function opsProbeUnhealthy() {
  const items = (opsState().statusData?.items || []).filter(c => c.enabled && !c.drained && c.circuit_state !== "closed");
  if (!items.length) return message(L("当前没有异常渠道", "All channels are healthy"));
  message(`${L("正在并发探测", "Probing")} ${items.length} ${L("条异常渠道…", "unhealthy channels…")}`);
  let okCnt = 0;
  await Promise.all(items.map(async c => {
    const res = await send(`/api/v1/tenant/model-channels/${encodeURIComponent(c.id)}/test`, {}).catch(() => ({ok: false}));
    if (res?.ok) okCnt++;
  }));
  message(`${L("探测完成：", "Probes complete: ")}${okCnt}/${items.length} ${L("条已响应正常", "responding normally")}`, okCnt === 0);
  await render();
}

async function opsResetAllCircuits() {
  const items = (opsState().statusData?.items || []).filter(c => c.circuit_state === "open" || c.circuit_state === "half_open");
  if (!items.length) return message(isTech() ? L("当前没有处于熔断状态的渠道", "No open circuits") : L("没有暂停的线路", "No paused lines"));
  await Promise.all(items.map(c => send(`/api/v1/ops/channels/${encodeURIComponent(c.id)}/reset-cooldown`, {}).catch(() => null)));
  message(`${L("已批量复位", "Reset")} ${items.length} ${isTech() ? L("条熔断渠道", "circuits") : L("条线路", "lines")}`);
  await render();
}
