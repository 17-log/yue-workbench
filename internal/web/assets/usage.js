"use strict";

/*
 * YUE AI Workbench — Sub2API-Parity Usage Analytics + Video-Aligned Inline Member Quota Slider
 * Backed by:
 *   GET   /api/v1/tenant/usage/analytics?range=...&granularity=...
 *   GET   /api/v1/usage/analytics?range=...&granularity=...   (personal self-analytics for #keys)
 *   PATCH /api/v1/tenant/members/{id}/budget                   (inline quota slider)
 * Strict CSP compliant: ZERO inline styles or inline event handlers.
 */

const USAGE_RANGE_OPTIONS = [
  ["1h", "usage.range.1h", "5m"],
  ["6h", "usage.range.6h", "5m"],
  ["24h", "usage.range.24h", "hour"],
  ["7d", "usage.range.7d", "day"],
  ["30d", "usage.range.30d", "day"]
];

const USAGE_GRAN_OPTIONS = [
  ["5m", "usage.gran.5m"],
  ["hour", "usage.gran.hour"],
  ["day", "usage.gran.day"]
];

const TREND_SERIES_META = [
  {key: "input", get label() { return L("输入", "Input"); }, dotClass: "dot-input"},
  {key: "output", get label() { return L("输出", "Output"); }, dotClass: "dot-output"},
  {key: "cache_creation", get label() { return L("缓存写入", "Cache Creation"); }, dotClass: "dot-cache-create"},
  {key: "cache_read", get label() { return L("缓存读取", "Cache Read"); }, dotClass: "dot-cache-read"},
  {key: "cache_hit_rate", get label() { return L("缓存命中率", "Cache Hit Rate"); }, dotClass: "dot-hit-rate"}
];

const WEBHOOK_PRESET_HINTS = {
  dingtalk: {provider: "dingtalk", url: "https://oapi.dingtalk.com/robot/send?access_token=..."},
  wecom: {provider: "wecom", url: "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=..."},
  feishu: {provider: "feishu", url: "https://open.feishu.cn/open-apis/bot/v2/hook/..."},
  slack: {provider: "generic", url: "https://hooks.slack.com/services/T00000/B00000/XXXXXX"},
  discord: {provider: "generic", url: "https://discord.com/api/webhooks/..."},
  generic: {provider: "generic", url: "https://your-service.example.com/webhooks/yue-alerts"}
};

function usageAnalyticsState() {
  const view = consoleState();
  view.usageTab ||= "overview";
  view.usageRange ||= "24h";
  view.usageGranularity ||= "hour";
  view.donutMode ||= {model: "tokens", group: "tokens", endpoint: "tokens"};
  view.trendVisible ||= new Set(["input", "output", "cache_creation", "cache_read", "cache_hit_rate"]);
  view.selectedQuotaMemberId ||= "";
  view.finopsDays ||= 30;
  view.finopsBreakdown ||= "by_department";
  return view;
}

function personalAnalyticsState() {
  if (!state.personalAnalytics || state.personalAnalytics.member !== state.me?.member_id) {
    state.personalAnalytics = {
      member: state.me?.member_id,
      range: "24h",
      granularity: "hour",
      donutMode: "tokens",
      trendVisible: new Set(["input", "output", "cache_creation", "cache_read", "cache_hit_rate"]),
      data: null
    };
  }
  return state.personalAnalytics;
}

function usageWallet() {
  return ["admin", "finance"].includes(currentRole()) ? api("/api/v1/tenant/wallet").catch(() => ({})) : {};
}

function hasFiniteAmount(v) {
  return v !== undefined && v !== null && v !== "" && Number.isFinite(Number(v));
}

function isWholesaleVisible(analytics) {
  if (!analytics || analytics.wholesale_visible === false) return false;
  if (analytics.totals && (!hasFiniteAmount(analytics.totals.wholesale_micro) || !hasFiniteAmount(analytics.totals.margin_micro))) return false;
  return true;
}

function buildFallbackSub2Analytics(wallet, range, granularity) {
  const wholesaleVisible = ["admin", "finance"].includes(currentRole());
  const retail = Number(wallet?.settled_micro_cny || 0);
  const totalMembers = Math.max(1, Number(state.lastMemberTotal || 1));
  const seatBenchmark = 198_000_000;
  const estSaas = totalMembers * seatBenchmark;
  return {
    wholesale_visible: wholesaleVisible,
    range,
    granularity,
    period_days: range === "7d" ? 7 : range === "30d" ? 30 : 1,
    totals: {
      retail_micro: retail, actual_micro: retail, standard_micro: retail,
      ...(wholesaleVisible ? {wholesale_micro: 0, margin_micro: 0} : {}),
      requests: 0, failed_requests: 0, error_rate: 0,
      total_tokens: 0, uncached_input_tokens: 0, input_tokens: 0, cached_tokens: 0,
      cache_read_tokens: 0, cache_creation_tokens: 0, cache_hit_rate: 0, output_tokens: 0,
      avg_latency_ms: 0, avg_ttft_ms: 0,
      active_members: retail > 0 ? 1 : 0, total_members: totalMembers,
      saas_benchmark_seat_micro: seatBenchmark, estimated_saas_micro: estSaas,
      estimated_savings_micro: Math.max(0, estSaas - retail),
      pending_budget_requests: Number(wallet?.pending_budget_requests || state.pendingBudgetRequests || 0)
    },
    time_series: [], daily_series: [], by_model: [], by_group: [], by_endpoint: [],
    by_department: [], by_member: [], by_channel: [],
    pool_summary: {tenant_cap_micro: Number(wallet?.limit_micro_cny || 0), allocated_micro: 0, unallocated_micro: 0, actual_spent_micro: retail, reserved_micro: Number(wallet?.reserved_micro_cny || 0)}
  };
}

function renderSub2KPICards(totals) {
  const reqs = Number(totals.requests || 0);
  const errRate = Number(totals.error_rate || 0);
  const totalTok = Number(totals.total_tokens || (Number(totals.input_tokens || 0) + Number(totals.output_tokens || 0)));
  const uncachedIn = Number(totals.uncached_input_tokens ?? Math.max(0, Number(totals.input_tokens || 0) - Number(totals.cache_read_tokens || totals.cached_tokens || 0)));
  const outTok = Number(totals.output_tokens || 0);
  const cacheTok = Number(totals.cache_read_tokens || totals.cached_tokens || 0) + Number(totals.cache_creation_tokens || 0);
  const actualMicro = Number(totals.actual_micro ?? totals.retail_micro ?? 0);
  const stdMicro = Number(totals.standard_micro ?? actualMicro);
  const hitRate = Number(totals.cache_hit_rate || 0);

  return `<section class="kpi-grid sub2-kpi-grid" aria-label="${e(L("核心用量指标", "Usage metrics"))}">
    <article class="kpi-card sub2-kpi">
      <div class="sub2-kpi-row">
        <span class="kpi-icon kpi-icon-blue" aria-hidden="true">▤</span>
        <div class="sub2-kpi-main">
          <div class="kpi-head">
            <span class="muted">${e(t("usage.kpi.requests"))}</span>
            ${errRate > 1 ? `<span class="status bad">${e(L("错误", "Errors"))} ${e(fmtPct(errRate))}</span>` : ""}
          </div>
          <strong class="kpi-val">${e(adminNumber(reqs))}</strong>
          <small class="kpi-sub">${e(t("usage.inRange"))}${totals.failed_requests ? ` ${e(L("· 失败", "· Failed"))} ${adminNumber(totals.failed_requests)}` : ""}</small>
        </div>
      </div>
    </article>

    <article class="kpi-card sub2-kpi">
      <div class="sub2-kpi-row">
        <span class="kpi-icon kpi-icon-amber" aria-hidden="true">⬡</span>
        <div class="sub2-kpi-main">
          <div class="kpi-head">
            <span class="muted">${e(t("usage.kpi.tokens"))}</span>
            ${hitRate > 0 ? `<span class="status good">${e(L("缓存命中", "Cache hits"))} ${e(fmtPct(hitRate))}</span>` : ""}
          </div>
          <strong class="kpi-val">${e(fmtCompactTokens(totalTok))}</strong>
          <small class="kpi-sub" title="${e(L("输入", "Input"))} ${e(adminNumber(uncachedIn))} ${e(L("/ 输出", "/ Out"))} ${e(adminNumber(outTok))} ${e(L("/ 缓存读", "/ Cache Read"))} ${e(adminNumber(totals.cache_read_tokens || totals.cached_tokens || 0))} ${e(L("/ 缓存写", "/ Cache Creation"))} ${e(adminNumber(totals.cache_creation_tokens || 0))}">${e(L("输入:", "In"))} ${e(fmtCompactTokens(uncachedIn))} ${e(L("/ 输出:", "/ Out"))} ${e(fmtCompactTokens(outTok))} ${e(L("/ 缓存:", "/ Cache"))} ${e(fmtCompactTokens(cacheTok))}</small>
        </div>
      </div>
    </article>

    <article class="kpi-card sub2-kpi">
      <div class="sub2-kpi-row">
        <span class="kpi-icon kpi-icon-green" aria-hidden="true">${e(currencySymbol())}</span>
        <div class="sub2-kpi-main">
          <div class="kpi-head">
            <span class="muted">${e(t("usage.kpi.cost"))}</span>
          </div>
          <strong class="kpi-val money-val">${e(fmtMoney(actualMicro))}</strong>
          <small class="kpi-sub">${e(t("usage.standard"))} ${e(fmtMoney(stdMicro))}</small>
        </div>
      </div>
    </article>

    <article class="kpi-card sub2-kpi">
      <div class="sub2-kpi-row">
        <span class="kpi-icon kpi-icon-purple" aria-hidden="true">◷</span>
        <div class="sub2-kpi-main">
          <div class="kpi-head">
            <span class="muted">${e(t("usage.kpi.latency"))}</span>
          </div>
          <strong class="kpi-val">${e(fmtLatency(totals.avg_latency_ms))}</strong>
          <small class="kpi-sub">${totals.avg_ttft_ms ? `${e(simpleTerm("speed", L("首字 TTFT", "TTFT")))} ${e(fmtLatency(totals.avg_ttft_ms))}` : e(t("usage.inRange"))}</small>
        </div>
      </div>
    </article>
  </section>`;
}

function renderDonutBreakdownCard(id, title, colLabel, rows, mode, scope = "admin") {
  const list = Array.isArray(rows) ? rows : [];
  const topRows = list.slice(0, 6);
  const toggleAction = scope === "personal" ? "personal-donut-mode" : "usage-donut-mode";

  const tableRowsHTML = topRows.length
    ? `<div class="donut-table-wrap"><table class="mini-table">
        <thead><tr>
          <th>${e(colLabel)}</th>
          <th class="num-col">${e(t("usage.col.requests"))}</th>
          <th class="num-col">${e(t("usage.col.tokens"))}</th>
          <th class="num-col">${e(t("usage.col.actual"))}</th>
          <th class="num-col">${e(t("usage.col.standard"))}</th>
        </tr></thead>
        <tbody>
          ${topRows.map((r, idx) => `<tr>
            <td class="donut-name-cell"><i class="slice-dot slice-${e(idx % 8)}" aria-hidden="true"></i><span class="mono" title="${e(r.label)}">${e(r.label)}</span></td>
            <td class="num-col num-cell">${e(adminNumber(r.requests))}</td>
            <td class="num-col num-cell">${e(fmtCompactTokens(r.tokens))}</td>
            <td class="num-col num-cell money-cell">${e(fmtMoney(r.actual_micro))}</td>
            <td class="num-col num-cell muted">${e(fmtMoney(r.standard_micro))}</td>
          </tr>`).join("")}
        </tbody>
      </table></div>`
    : `<div class="donut-empty muted">${e(t("usage.noData"))}</div>`;

  return `<article class="analytics-card">
    <header class="analytics-card-head">
      <h3>${e(title)}</h3>
      <div class="pill-group" role="group" aria-label="${e(L("排序口径切换", "Sort by"))}">
        <button type="button" class="pill-btn${mode === "tokens" ? " active" : ""}" data-action="${e(toggleAction)}" data-value="${e(id)}|tokens">${e(t("usage.byToken"))}</button>
        <button type="button" class="pill-btn${mode === "cost" ? " active" : ""}" data-action="${e(toggleAction)}" data-value="${e(id)}|cost">${e(t("usage.byCost"))}</button>
      </div>
    </header>
    <div class="donut-card-body">
      <div class="donut-canvas-wrap">
        <canvas class="donut-canvas" data-donut-id="${e(scope)}-${e(id)}" height="152" aria-label="${e(title)}"></canvas>
      </div>
      ${tableRowsHTML}
    </div>
  </article>`;
}

function renderTokenTrendCard(visibleSet, scope = "admin", spanFull = false) {
  const toggleAction = scope === "personal" ? "personal-trend-toggle" : "usage-trend-toggle";
  const legendHTML = TREND_SERIES_META.map(s => {
    const active = visibleSet.has(s.key);
    return `<button type="button" class="trend-legend-btn${active ? " active" : " is-off"}" data-action="${e(toggleAction)}" data-value="${e(s.key)}" aria-pressed="${e(active)}">
      <i class="trend-dot ${e(s.dotClass)}" aria-hidden="true"></i><span>${e(s.label)}</span>
    </button>`;
  }).join("");

  return `<article class="analytics-card${spanFull ? " analytics-card-span-full" : ""}">
    <header class="analytics-card-head">
      <h3>${e(t("usage.card.trend"))}</h3>
    </header>
    <div class="trend-legend-bar" role="group" aria-label="${e(L("切换趋势指标", "Toggle trend metrics"))}">${legendHTML}</div>
    <div class="trend-canvas-wrap">
      <canvas class="trend-canvas" data-trend-id="${e(scope)}-trend" height="224" aria-label="${e(t("usage.card.trend"))}"></canvas>
    </div>
  </article>`;
}

function normalizeModelRows(byModel) {
  return (byModel || []).map(m => ({
    label: m.model || "—",
    requests: Number(m.requests || 0),
    tokens: Number(m.tokens || (Number(m.input_tokens || 0) + Number(m.output_tokens || 0))),
    actual_micro: Number(m.actual_micro ?? m.retail_micro ?? 0),
    standard_micro: Number(m.standard_micro ?? m.actual_micro ?? m.retail_micro ?? 0)
  }));
}

function normalizeGroupRows(byGroup) {
  return (byGroup || []).map(g => ({
    label: (!g.group_name && !g.group_id) || g.group_name === "默认分组" ? L("默认分组", "Default group") : g.group_name || g.group_id,
    requests: Number(g.requests || 0),
    tokens: Number(g.tokens || 0),
    actual_micro: Number(g.actual_micro ?? 0),
    standard_micro: Number(g.standard_micro ?? g.actual_micro ?? 0)
  }));
}

function normalizeEndpointRows(byEndpoint) {
  return (byEndpoint || []).map(ep => ({
    label: ep.endpoint || "/v1/chat/completions",
    requests: Number(ep.requests || 0),
    tokens: Number(ep.tokens || 0),
    actual_micro: Number(ep.actual_micro ?? 0),
    standard_micro: Number(ep.standard_micro ?? ep.actual_micro ?? 0)
  }));
}

function renderSub2FilterBar(range, granularity, endAt, scope = "admin") {
  const rangeId = scope === "personal" ? "personal-usage-range" : "admin-usage-range";
  const granId = scope === "personal" ? "personal-usage-gran" : "admin-usage-gran";
  const timeStamp = endAt ? billDate(endAt).slice(-5) : new Date().toTimeString().slice(0, 5);
  return `<section class="sub2-filter-bar">
    <div class="inline">
      <label class="inline filter-label">
        <span class="muted">${e(t("usage.range"))}:</span>
        <select id="${e(rangeId)}" class="compact-select">
          ${USAGE_RANGE_OPTIONS.map(([val, key]) => `<option value="${e(val)}" ${range === val ? "selected" : ""}>${e(t(key))}</option>`).join("")}
        </select>
      </label>
      <span class="freshness-pill"><i class="live-dot" aria-hidden="true"></i>${e(t("usage.updatedAt"))} ${e(timeStamp)}</span>
    </div>
    <div class="inline">
      <label class="inline filter-label">
        <span class="muted">${e(t("usage.granularity"))}:</span>
        <select id="${e(granId)}" class="compact-select">
          ${USAGE_GRAN_OPTIONS.map(([val, key]) => `<option value="${e(val)}" ${granularity === val ? "selected" : ""}>${e(t(key))}</option>`).join("")}
        </select>
      </label>
    </div>
  </section>`;
}

/* --------------------------------------------------------------------------
 * Video-Aligned Member Quota & Inline Slider View (frame_21 - frame_23)
 * -------------------------------------------------------------------------- */
function quotaMetrics(m) {
  const limit = Number(m.limit_micro || 0);
  const used = Number(m.monthly_spent_micro ?? m.actual_micro ?? m.retail_micro ?? 0);
  const reqs = Number(m.monthly_requests ?? m.requests ?? 0);
  const toks = Number(m.monthly_tokens ?? m.tokens ?? 0);
  const pct = m.monthly_usage_pct != null ? Number(m.monthly_usage_pct) : (limit > 0 ? (used / limit) * 100 : 0);
  return {limit, used, reqs, toks, pct};
}

function sourcePill(value, withName = true) {
  const raw = String(value || "").trim();
  const kind = /proxy|中转|代理|openrouter|sub2api|newapi|litellm/i.test(raw) ? "proxy"
    : /local|本地|ollama|vllm|sglang/i.test(raw) ? "local" : "official";
  const suffix = {proxy: L("中转渠道", "Proxy"), local: L("本地部署", "Local"), official: L("官方渠道", "Official")}[kind];
  const provider = raw.replace(/(?:^|\s*·\s*|\s+)(官方渠道|本地部署|中转渠道|official|proxy|local)$/i, "").trim();
  const names = {"通义千问": "Qwen", "智谱 GLM": "Zhipu GLM", "豆包": "Doubao", "自定义渠道": "Custom"};
  const name = L(provider, Object.hasOwn(names, provider) ? names[provider] : provider);
  return `<span class="source-pill ${e(kind)}">${e(withName && name && (isTech() || !/anthropic|chat_completions|both/i.test(name)) ? name + " · " + suffix : suffix)}</span>`;
}

function memberQuotaStatusLabel(m) {
  const {limit, reqs, pct} = quotaMetrics(m);
  if (limit <= 0) {
    return reqs === 0
      ? {text: L("按岗位需要分配", "Allocate as needed"), cls: ""}
      : {text: L("不限额 · 按量计费", "Unlimited · metered"), cls: "good"};
  }
  if (pct >= 100) return {text: L("已达上限 · 建议调高", "Limit reached"), cls: "bad"};
  if (pct >= 80) return {text: L("按需要增加额度", "Near limit"), cls: "warn"};
  if (reqs === 0) return {text: L("按岗位需要分配", "Allocate as needed"), cls: ""};
  if (pct < 25) return {text: L("日常轻度使用", "Light usage"), cls: "good"};
  return {text: L("额度充足", "Within budget"), cls: "good"};
}

function renderMemberQuotaRow(m, selectedId) {
  const isSelected = m.member_id === selectedId;
  const {used, limit, reqs, toks, pct} = quotaMetrics(m);
  const progress = Math.min(100, Math.max(0, Math.round(pct)));
  const bucket = Math.round(progress / 5) * 5;
  const st = memberQuotaStatusLabel(m);
  const dept = m.department_name && m.department_name !== "未分配部门" ? m.department_name : roleLabel(m.role);
  const raw = m.channel_sources?.length ? m.channel_sources : m.models_used;
  const sources = Array.from(new Set((Array.isArray(raw) ? raw : []).filter(Boolean).map(v => sourcePill(v))));

  const channelCell = sources.length
    ? `<div class="stack-tight">${sources.slice(0, 3).join("")}${sources.length > 3 ? `<span class="file-chip">+${e(sources.length - 3)}</span>` : ""}</div>`
    : `<span class="muted">${e(L("尚未使用", "No activity"))}</span>`;

  return `<tr class="quota-member-row${isSelected ? " is-selected" : ""}" data-action="quota-select-member" data-value="${e(m.member_id)}">
    <td>
      <div class="member-label">
        <span class="member-avatar" aria-hidden="true">${e(Array.from(m.name || "?")[0])}</span>
        <div>
          <strong>${e(m.name || m.member_id)}</strong>
          ${dept ? `<small class="muted"> · ${e(dept)}</small>` : ""}
          <div class="muted small-line">${e(adminNumber(reqs))} ${e(L("次调用 ·", "requests ·"))} ${e(fmtCompactTokens(toks))} Token</div>
        </div>
      </div>
    </td>
    <td>
      <div class="quota-bar-cell">
        <div class="row">
          <span class="num-cell"><strong>${e(fmtMoney(used))}</strong> <span class="muted">/ ${e(limit > 0 ? fmtMoney(limit) : t("memberQuota.unlimited"))}</span></span>
          <span class="status ${e(st.cls)}">${e(st.text)}</span>
        </div>
        <div class="quota-progress" role="progressbar" aria-valuenow="${e(progress)}" aria-valuemin="0" aria-valuemax="100">
          <div class="quota-progress-fill w-${e(bucket)}${pct >= 100 ? " danger" : pct >= 80 ? " warn" : ""}"></div>
        </div>
      </div>
    </td>
    <td>${channelCell}</td>
  </tr>`;
}

function renderInlineQuotaSliderBar(member, savedFlash = false) {
  if (!member) return "";
  const limitCNY = member.limit_micro > 0 ? Math.round(Number(member.limit_micro) / 1e6) : 0;
  const sliderMax = Math.max(1000, Math.ceil(limitCNY / 500) * 500 + 500);
  const canEdit = canManageQuotas();

  return `<section class="inline-quota-bar" id="inline-quota-bar" data-member-id="${e(member.member_id)}" data-budget-version="${e(member.budget_version || 1)}">
    <div class="inline-quota-left">
      <strong>${e(L("调整", "Adjust"))} ${e(member.name)} ${e(L("额度", "budget"))}</strong>
      <span class="inline-quota-val num-cell" id="inline-quota-val">${limitCNY > 0 ? e(fmtMoney(limitCNY * 1e6)) : e(t("memberQuota.unlimited"))}</span>
    </div>
    <div class="inline-quota-slider-wrap">
      <input type="range" id="inline-quota-range" min="0" max="${e(sliderMax)}" step="10" value="${e(limitCNY)}" ${canEdit ? "" : "disabled"} aria-label="${e(L("调整成员月度额度", "Adjust monthly member limit"))}">
      <div class="inline-quota-presets">
        ${[50, 100, 200, 500, 1000, 0].map(v => `<button type="button" class="btn sm${limitCNY === v ? " primary" : ""}" data-action="quota-slider-preset" data-value="${e(v)}" ${canEdit ? "" : "disabled"}>${e(v === 0 ? L("不限", "Unlimited") : fmtMoney(v * 1e6))}</button>`).join("")}
      </div>
    </div>
    <div class="actions">
      <button type="button" id="inline-quota-save-btn" class="btn ${savedFlash ? "good-btn" : "primary"}" data-action="quota-slider-save" data-value="${e(member.member_id)}" ${canEdit ? "" : "disabled"}>${savedFlash ? e(t("memberQuota.saved")) : e(t("memberQuota.save"))}</button>
    </div>
  </section>`;
}

function canManageQuotas() {
  return ["admin", "finance", "dept_admin"].includes(currentRole());
}

function renderChargebackExport() {
  if (!canManageQuotas()) return "";
  const current = billMonthAt(Date.now());
  const month = consoleState().exportMonth || current;
  const [year, number] = current.split("-").map(Number);
  const formatter = new Intl.DateTimeFormat(getLang(), {year: "numeric", month: "long"});
  const months = Array.from({length: 24}, (_, i) => {
    const d = new Date(year, number - 1 - i, 1);
    const value = `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, "0")}`;
    return billOption(value, formatter.format(d), month);
  });
  return `<form id="chargeback-export" class="actions">
    <label class="field">${e(L("计费月份", "Billing month"))}<select required name="month">${months.join("")}</select></label>
    <button class="btn sm" type="submit">${e(L("导出月度分摊账单 CSV", "Export Monthly Chargeback CSV"))}</button>
  </form>`;
}

function exportChargeback(form) {
  if (!canManageQuotas()) return;
  const month = form.elements.month.value;
  if (!/^\d{4}-(0[1-9]|1[0-2])$/.test(month)) throw new Error(L("请选择计费月份", "Select a billing month"));
  const view = consoleState();
  view.exportMonth = month;
  const params = new URLSearchParams({month, currency: getCurrency()});
  const department = document.querySelector("#usage-search [name=department_id]")?.value;
  if (!isDeptAdmin() && view.usageTab === "billing" && department) params.set("department_id", department);
  const link = document.createElement("a");
  link.href = "/api/v1/tenant/usage/export.csv?" + params;
  link.download = `chargeback-${month}.csv`;
  link.click();
}

function renderMemberQuotaPoolStrip(analytics, wallet) {
  const members = analytics.by_member || [];
  const pool = analytics.pool_summary || {};
  const isAdmin = state.me?.role === "admin";
  const isMeteringOnly = currentBillingMode() === "metering_only";

  const active = members.filter(m => quotaMetrics(m).reqs > 0).length;
  const count = `${active} / ${members.length}`;
  const [label, amount, subtitle] = isDeptAdmin() ? [
    L("本月部门活跃成员", "Active department members this month"), count, L("活跃人数 / 部门人数", "Active / Total members")
  ] : [
    L("组织月度总预算", "Monthly workspace budget"),
    pool.tenant_cap_micro > 0 ? fmtMoney(pool.tenant_cap_micro) : t("memberQuota.unlimited"),
    L("活跃成员", "Active members") + " " + count
  ];
  return `<section class="kpi-grid" aria-label="${e(L("企业额度池概况", "Budget summary"))}">
    <div class="kpi-card">
      <div class="kpi-head"><span class="muted">${e(label)}</span><span class="status">${e(isMeteringOnly ? L("计量模式", "Metered") : L("余额池", "Wallet"))}</span></div>
      <strong class="kpi-val">${e(amount)}</strong>
      <small class="kpi-sub">${e(subtitle)}</small>
    </div>
    <div class="kpi-card">
      <div class="kpi-head"><span class="muted">${e(L("已分配成员额度", "Allocated member limits"))}</span></div>
      <strong class="kpi-val">${e(fmtMoney(pool.allocated_micro || 0))}</strong>
      <small class="kpi-sub">${pool.tenant_cap_micro > 0 ? `${e(L("未分配", "Unassigned"))} ${e(fmtMoney(Math.max(0, Number(pool.unallocated_micro || 0))))}` : L("按需分配给各岗位", "Allocate by role")}</small>
    </div>
    <div class="kpi-card">
      <div class="kpi-head"><span class="muted">${e(L("本月实际已消耗", "Spent this month"))}</span></div>
      <strong class="kpi-val money-val">${e(fmtMoney(pool.actual_spent_micro ?? members.reduce((sum, m) => sum + quotaMetrics(m).used, 0)))}</strong>
      <small class="kpi-sub">${e(L("在途预扣", "Reserved"))} ${e(fmtMoney(pool.reserved_micro || 0))}</small>
    </div>
    ${isAdmin ? `<div class="kpi-card">
      <div class="kpi-head"><span class="muted">${e(L("快捷预算管理", "Budget controls"))}</span></div>
      <div class="actions actions-wrap">
        ${isAdmin ? button(L("设置总预算", "Set budget"), "budget-cap", "tenant|" + (wallet?.version || 1), "sm") : ""}
        ${isAdmin && !isMeteringOnly ? (isSelfHosted() ? button(L("调整余额池", "Adjust balance"), "self-hosted-credit", "", "sm") : button(L("提交充值", "Top up"), "topup", "", "sm")) : ""}
        ${isAdmin ? button(L("闲置调配", "Reallocate"), "budget-reallocate", "", "sm") : ""}
      </div>
    </div>` : ""}
  </section>`;

}

function renderMemberQuotaTab(analytics, wallet) {
  const view = usageAnalyticsState();
  view.lastWallet = wallet;
  const members = Array.isArray(analytics.by_member) ? analytics.by_member : [];
  if (!view.selectedQuotaMemberId || !members.some(m => m.member_id === view.selectedQuotaMemberId)) {
    view.selectedQuotaMemberId = members[0]?.member_id || "";
  }
  const selected = members.find(m => m.member_id === view.selectedQuotaMemberId) || null;
  const tableHTML = members.length
    ? `<div class="table-wrap"><table class="quota-table">
        <thead><tr>
          <th>${e(t("memberQuota.col.member"))}</th>
          <th>${e(t("memberQuota.col.usage"))}</th>
          <th>${e(t("memberQuota.col.channel"))}</th>
        </tr></thead>
        <tbody id="member-quota-tbody">${members.map(m => renderMemberQuotaRow(m, view.selectedQuotaMemberId)).join("")}</tbody>
      </table></div>`
    : empty(L("当前工作区暂无活跃成员。", "No active members in this workspace."));

  return `<div class="row"><h2>${e(t("memberQuota.month"))} · ${e(billMonthAt(Date.now()))}</h2>${renderChargebackExport()}</div>
    <div id="member-quota-pool-strip">${renderMemberQuotaPoolStrip(analytics, wallet)}</div><section class="panel">
    <div class="row console-section">
      <div>
        <h2>${e(isDeptAdmin() ? L("部门 AI 用量与额度管理", "Department usage and quotas") : t("memberQuota.title"))}</h2>
        <small class="muted">${e(canManageQuotas() ? t("memberQuota.sub") : L("查看各成员本月用量与模型来源。", "View monthly member usage and model sources."))}</small>
      </div>
      <span class="status good">${e(currentBrandName())}</span>
    </div>
    ${tableHTML}
    <div id="inline-quota-host">${renderInlineQuotaSliderBar(selected, false)}</div>
  </section>`;
}

async function saveInlineMemberQuota(memberId) {
  if (!canManageQuotas()) return;
  const view = usageAnalyticsState();
  const analytics = view.lastAnalytics;
  const bar = document.getElementById("inline-quota-bar");
  const rangeEl = document.getElementById("inline-quota-range");
  const saveBtn = document.getElementById("inline-quota-save-btn");
  if (!bar || !rangeEl) return;
  const cny = Number(rangeEl.value || 0);
  const limitMicro = cny > 0 ? Math.round(cny * 1_000_000) : null;
  const ver = bar.dataset.budgetVersion;
  const headers = ver && Number(ver) > 0 ? {"If-Match": `"${ver}"`} : {};

  if (saveBtn) saveBtn.disabled = true;
  try {
    const res = await api(memberBudgetPath(memberId), {
      method: "PATCH",
      headers,
      data: {
        limit_micro: limitMicro,
        applies_to: "current_period",
        reason: L("管理员滑块调整月度额度", "Monthly limit changed via slider")
      }
    });
    if (view.lastAnalytics !== analytics) return;
    const member = analytics?.by_member?.find(m => m.member_id === memberId);
    if (member) {
      member.limit_micro = Number(res.limit_micro ?? limitMicro ?? 0);
      member.budget_version = Number(res?.version || (Number(member.budget_version || 1) + 1));
      if (res?.remaining_micro != null) member.remaining_micro = Number(res.remaining_micro);
      const {used, limit} = quotaMetrics(member);
      member.monthly_usage_pct = limit > 0 ? used / limit * 100 : 0;
      member.usage_pct = member.monthly_usage_pct;
    }
    if (analytics) {
      const pool = analytics.pool_summary = {...analytics.pool_summary, ...res.pool_summary};
      if (res.pool_summary?.allocated_micro == null) {
        pool.allocated_micro = analytics.by_member.reduce((sum, m) => sum + Number(m.limit_micro || 0), 0);
        pool.unallocated_micro = Math.max(0, Number(pool.tenant_cap_micro || 0) - pool.allocated_micro);
      }
      const strip = document.getElementById("member-quota-pool-strip");
      if (strip) strip.innerHTML = renderMemberQuotaPoolStrip(analytics, view.lastWallet);
    }
    const tbodyMember = view.selectedQuotaMemberId;
    const tbody = document.getElementById("member-quota-tbody");
    if (tbody && analytics?.by_member) {
      tbody.innerHTML = analytics.by_member.map(m => renderMemberQuotaRow(m, tbodyMember)).join("");
    }
    const host = document.getElementById("inline-quota-host");
    if (host && member && memberId === tbodyMember) {
      host.innerHTML = renderInlineQuotaSliderBar(member, true);
    }
    message(`${L("已保存", "Saved")} ${member?.name || L("成员", "Member")} ${L("月度额度：", "monthly limit · ")}${limitMicro ? fmtMoney(limitMicro) : L("不限额", "Unlimited")}`);
  } finally {
    const btnNow = document.getElementById("inline-quota-save-btn");
    if (btnNow) btnNow.disabled = false;
  }
}

/* --------------------------------------------------------------------------
 * FinOps ROI Tab (Optional / Enterprise — kept clean & backward compatible)
 * -------------------------------------------------------------------------- */
function renderDailyTrendSVG(series, hasWholesale) {
  const items = Array.isArray(series) ? series.slice(-31) : [];
  const showWs = Boolean(hasWholesale) && items.some(d => hasFiniteAmount(d.wholesale_micro));
  const costOf = d => showWs && hasFiniteAmount(d.wholesale_micro) ? Number(d.wholesale_micro) : null;
  const maxVal = items.reduce((m, d) => Math.max(m, Number(d.retail_micro || 0), costOf(d) ?? 0), 0);
  if (!items.length || maxVal <= 0) {
    return empty(L("所选周期内暂无已结算调用，发起模型请求后自动生成每日消耗趋势。", "No settled requests for this period. The daily chart will appear after your first request."));
  }
  const W = 780, H = 196, padL = 62, padR = 16, padT = 16, padB = 34;
  const plotW = W - padL - padR, plotH = H - padT - padB;
  const step = plotW / items.length;
  const barW = Math.max(5, Math.min(22, Math.floor(step * 0.64)));
  const yOf = val => padT + plotH - Math.round((Math.max(0, Number(val || 0)) / maxVal) * plotH);

  const gridLines = [0, 0.5, 1].map(r => {
    const val = Math.round(maxVal * r);
    const y = padT + plotH - Math.round(r * plotH);
    return `<line x1="${e(padL)}" y1="${e(y)}" x2="${e(W - padR)}" y2="${e(y)}" class="chart-grid-line"></line>
      <text x="${e(padL - 8)}" y="${e(y + 4)}" text-anchor="end" class="chart-axis-text">${e(val === 0 ? currencySymbol() + "0" : fmtMoney(val))}</text>`;
  }).join("");

  const labelEvery = items.length > 16 ? 4 : items.length > 9 ? 2 : 1;
  const bars = items.map((d, idx) => {
    const x = Math.round(padL + idx * step + (step - barW) / 2);
    const retail = Number(d.retail_micro || 0);
    const wholesale = costOf(d);
    const yR = yOf(retail);
    const hR = Math.max(retail > 0 ? 2 : 0, padT + plotH - yR);
    const dayShort = String(d.day || "").slice(5) || String(idx + 1);
    const tip = `${d.day || dayShort} ${L("· 结算", "· Settled")} ${fmtMoney(retail)}${wholesale !== null ? ` ${L("· 采购", "· Wholesale")} ${fmtMoney(wholesale)}` : ""} · ${Number(d.requests || 0)} ${L("次", "reqs")}`;
    let wsRect = "";
    if (wholesale !== null && wholesale > 0) {
      const yW = yOf(wholesale);
      const hW = Math.max(2, padT + plotH - yW);
      wsRect = `<rect x="${e(x + Math.floor(barW * 0.2))}" y="${e(yW)}" width="${e(Math.max(3, Math.ceil(barW * 0.6)))}" height="${e(hW)}" rx="2" class="chart-bar-wholesale"><title>${e(tip)}</title></rect>`;
    }
    const xLabel = ((idx % labelEvery === 0 && items.length - 1 - idx >= Math.ceil(labelEvery / 2)) || idx === items.length - 1)
      ? `<text x="${e(x + Math.floor(barW / 2))}" y="${e(H - 10)}" text-anchor="middle" class="chart-axis-text">${e(dayShort)}</text>` : "";
    return `<g><rect x="${e(x)}" y="${e(yR)}" width="${e(barW)}" height="${e(hR)}" rx="3" class="chart-bar-retail"><title>${e(tip)}</title></rect>${wsRect}${xLabel}</g>`;
  }).join("");

  return `<div class="finops-chart-wrap">
    <div class="finops-chart-legend">
      <span><i class="legend-dot retail"></i>${e(L("结算消耗", "Settled spend"))}</span>
      ${showWs ? `<span><i class="legend-dot wholesale"></i>${e(L("上游采购成本", "Upstream cost"))}</span>` : ""}
      <small class="muted">${e(L("悬停柱体查看当日精确金额", "Hover over a bar for the daily amount"))}</small>
    </div>
    <svg viewBox="0 0 ${e(W)} ${e(H)}" role="img" aria-label="${e(L("每日消耗趋势", "Daily spend"))}" class="finops-chart-svg">${gridLines}${bars}</svg>
  </div>`;
}

function renderFinOpsBreakdown(analytics, activeTab) {
  const totals = analytics.totals || {};
  const totalRetail = Math.max(1, Number(totals.retail_micro || 0));
  const tabs = consoleTabs([
    ["by_department", L("按部门", "Department")],
    ["by_member", L("按成员", "Member")],
    ["by_model", L("按模型", "Model")],
    ["by_channel", L("按渠道与容灾", "Channel and failover")]
  ], activeTab, "finops-breakdown-tab");

  if (activeTab === "by_department") {
    const rows = (analytics.by_department || []).map(d => {
      const members = Number(d.members || 0), retail = Number(d.retail_micro || 0);
      const pct = totals.retail_micro > 0 ? ((retail / totalRetail) * 100).toFixed(1) + "%" : "0.0%";
      return [
        `<strong>${e(departmentName(d.department_name))}</strong>`,
        `${adminNumber(members)} ${e(L("人", "members"))}`,
        `${adminNumber(d.requests || 0)} ${e(L("次", "reqs"))}`,
        `<div class="num-cell"><strong>${e(fmtMoney(retail))}</strong> <small class="muted">(${e(pct)})</small>${shareBarHTML(retail, totalRetail)}</div>`,
        `<span class="num-cell">${e(fmtMoney(members > 0 ? Math.round(retail / members) : 0))}</span>`
      ];
    });
    return tabs + table([L("部门", "Department"), L("人数", "Members"), L("请求次数", "Requests"), L("消耗与占比", "Spend and share"), L("人均消耗", "Spend per member")], rows, L("暂无部门维度消耗记录。", "No department spend yet."));
  }

  if (activeTab === "by_member") {
    const rows = (analytics.by_member || []).map(m => {
      const retail = Number(m.retail_micro || 0);
      const {limit, used, pct} = quotaMetrics(m);
      const high = Boolean(limit && pct >= 80);
      return [
        `<strong>${e(m.name || m.member_id)}</strong>`,
        e(departmentName(m.department_name)),
        `${adminNumber(m.requests || 0)} ${e(L("次", "reqs"))}`,
        e(fmtMoney(retail)),
        `<div class="num-cell"><strong>${e(fmtMoney(used))}</strong> / ${e(limit ? fmtMoney(limit) : L("不限额", "Unlimited"))}${limit ? shareBarHTML(used, limit, high) : ""}</div>`,
        limit ? status(pct >= 100 ? "failed" : high ? "reconciliation_required" : "passed", `${pct.toFixed(1)}%`) : `<span class="muted">${e(L("不限额", "Unlimited"))}</span>`,
        `<div class="actions">${m.member_id && state.me?.role === "admin" ? button(L("调额", "Adjust"), "budget-cap", m.member_id + "|1", "sm") + button(L("调配", "Transfer"), "budget-reallocate-to", m.member_id, "sm") : "—"}</div>`
      ];
    });
    return tabs + table([L("成员", "Member"), L("部门", "Department"), L("请求次数", "Requests"), L("周期消耗", "Period spend"), L("本月已用 / 月限额", "This month / Monthly cap"), L("本月使用率", "Monthly usage"), L("操作", "Actions")], rows, L("暂无成员维度消耗记录。", "No member spend yet."));
  }

  if (activeTab === "by_model") {
    const models = analytics.by_model || [];
    const showModelWs = isWholesaleVisible(analytics) && (!models.length || models.some(m => hasFiniteAmount(m.wholesale_micro)));
    const rows = models.map(m => {
      const retail = Number(m.retail_micro || 0);
      const ws = showModelWs && hasFiniteAmount(m.wholesale_micro) ? Number(m.wholesale_micro) : null;
      return [
        `<strong class="mono">${e(m.model || "—")}</strong>`,
        `${adminNumber(m.requests || 0)} ${e(L("次", "reqs"))}`,
        `${fmtCompactTokens(m.input_tokens)} / ${fmtCompactTokens(m.output_tokens)}`,
        `<div class="num-cell"><strong>${e(fmtMoney(retail))}</strong>${shareBarHTML(retail, totalRetail)}</div>`,
        ...(showModelWs ? [ws !== null ? `<span class="num-cell">${e(fmtMoney(ws))} / <strong>${e(fmtMoney(hasFiniteAmount(m.margin_micro) ? Number(m.margin_micro) : retail - ws))}</strong></span>` : "—"] : [])
      ];
    });
    return tabs + table([L("模型", "Model"), L("请求次数", "Requests"), L("输入 / 输出 Token", "Input / Output tokens"), L("结算消耗", "Settled spend"), ...(showModelWs ? [L("采购成本 / 毛利", "Wholesale / Margin")] : [])], rows, L("暂无模型维度消耗记录。", "No model spend yet."));
  }

  const channels = analytics.by_channel || [];
  const showChannelWs = isWholesaleVisible(analytics) && (!channels.length || channels.some(c => hasFiniteAmount(c.wholesale_micro)));
  const rows = channels.map(c => {
    const retail = Number(c.retail_micro || 0), failovers = Number(c.failovers || 0);
    const title = c.display_name ? `${c.display_name} (${c.public_name || c.channel_id})` : (c.public_name || c.channel_id || L("默认渠道", "Default channel"));
    return [
      `<strong>${e(title)}</strong>${c.source_label ? sourcePill(c.source_label) : ""}`,
      `${adminNumber(c.requests || 0)} ${e(L("次", "reqs"))}`,
      failovers > 0 ? status("reconciliation_required", `${e(L("自动切备", "Automatic failover"))} ${failovers} ${e(L("次", "reqs"))}`) : status("passed", L("0 次切备", "0 failovers")),
      `<span class="num-cell"><strong>${e(fmtMoney(retail))}</strong></span>`,
      ...(showChannelWs ? [hasFiniteAmount(c.wholesale_micro) ? `<span class="num-cell">${e(fmtMoney(Number(c.wholesale_micro)))}</span>` : "—"] : [])
    ];
  });
  return tabs + table([L("渠道线路", "Channel"), L("请求次数", "Requests"), L("主备容灾", "Failover"), L("结算消耗", "Settled spend"), ...(showChannelWs ? [L("采购成本", "Wholesale cost")] : [])], rows, L("暂无渠道消耗记录。", "No channel spend yet."));
}

async function skillLeaderboard(compact = false) {
  const data = await api("/api/v1/tenant/skills/roi?days=30").catch(() => null);
  const items = [...(data?.items || [])].sort((a, b) => b.invocations - a.invocations);
  const title = compact ? L("最常用技能 Top 5", "Top 5 skills") : L("技能真实使用排行", "Skill usage ranking");
  const columns = [L("名称", "Name"), L("使用次数", "Invocations"), L("使用人数", "People"), L("费用", "Cost")];
  if (!compact) columns.push(L("最近使用", "Last used"));
  if (isTech()) columns.push(L("英文标识 (slug)", "Slug"), L("Token 数", "Tokens"), L("请求数", "Requests"));
  const rows = (compact ? items.slice(0, 5) : items).map(s => [
    e(s.display_name || L("未命名技能", "Unnamed skill")), e(adminNumber(s.invocations)),
    e(adminNumber(s.unique_users)), e(fmtMoneyPrecise(s.actual_micro)),
    ...(!compact ? [e(date(s.last_used_at))] : []),
    ...(isTech() ? [e(s.slug), e(adminNumber(s.total_tokens)), e(adminNumber(s.requests))] : [])
  ]);
  return panel(title, `<small class="muted">${e(L("近 30 天", "Last 30 days"))}</small>` +
    table(columns, rows, L("还没有技能使用记录，员工在 AI 客户端里用技能后会自动出现在这里", "Skills will appear here once your team uses them in an AI client.")));
}

async function renderFinOpsROITab(view) {
  const days = view.finopsDays || 30;
  const [wallet, rawAnalytics] = await Promise.all([
    usageWallet(),
    api(`/api/v1/tenant/usage/analytics?days=${encodeURIComponent(days)}`).catch(() => null)
  ]);
  const analytics = rawAnalytics && rawAnalytics.totals ? rawAnalytics : buildFallbackSub2Analytics(wallet, "30d", "day");
  const tData = analytics.totals;
  const retailMicro = Number(tData.retail_micro ?? wallet.settled_micro_cny ?? 0);
  const wholesaleVisible = isWholesaleVisible(analytics);
  const wholesaleMicro = wholesaleVisible ? Number(tData.wholesale_micro) : null;
  const marginMicro = wholesaleVisible ? Number(tData.margin_micro) : null;
  const hasWholesale = wholesaleVisible && (wholesaleMicro > 0 || (analytics.by_channel || []).some(c =>
    hasFiniteAmount(c.wholesale_micro) && Number(c.wholesale_micro) > 0));
  const seatBenchmark = Number(tData.saas_benchmark_seat_micro || 198_000_000);
  const totalMembers = Math.max(0, Number(tData.total_members || 0));
  const activeMembers = Math.max(0, Number(tData.active_members || 0));
  const estSaasMicro = Number(tData.estimated_saas_micro ?? (totalMembers * seatBenchmark));
  const estSavingsMicro = Number(tData.estimated_savings_micro ?? Math.max(0, estSaasMicro - retailMicro));
  const savingsPct = estSaasMicro > 0 ? Math.max(0, Math.round((estSavingsMicro / estSaasMicro) * 1000) / 10) : 0;
  const marginPct = retailMicro > 0 && hasWholesale ? Math.round((marginMicro / retailMicro) * 1000) / 10 : 0;
  const adoptionPct = totalMembers > 0 ? Math.min(100, Math.round((activeMembers / totalMembers) * 100)) : 0;
  const holdAmt = Number(wallet.reserved_micro_cny || 0);
  const isAdmin = state.me?.role === "admin";

  const toolbar = `<div class="finops-toolbar">
    <div class="pill-group" role="group" aria-label="${e(L("统计周期", "Period"))}">
      ${[7, 30, 90].map(d => `<button type="button" class="pill-btn${days === d ? " active" : ""}" data-action="finops-days" data-value="${e(d)}">${e(L("近", "Last"))} ${e(d)} ${e(L("天", "days"))}</button>`).join("")}
    </div>
    ${isAdmin ? `<div class="actions">
      ${isSelfHosted() ? button(L("调整额度池", "Adjust balance"), "self-hosted-credit", "", "primary sm") : button(L("提交充值申请", "Request a top-up"), "topup", "", "primary sm")}
      ${button(L("设置月预算", "Set monthly budget"), "budget-cap", "tenant|" + (wallet.version || 1), "sm")}
      ${button(L("闲置额度调配", "Reallocate"), "budget-reallocate", "", "sm")}
      ${button(holdAmt > 0 ? `${L("释放挂起预扣 (", "Release holds (")}${fmtMoney(holdAmt)})` : L("释放挂起预扣", "Release holds"), "release-all-holds", "", holdAmt > 0 ? "warn-btn sm" : "sm")}
    </div>` : ""}
  </div>`;

  const marginCard = hasWholesale
    ? `<div class="kpi-card">
        <div class="kpi-head"><span class="muted">${e(L("零售与采购毛利", "Gross profit"))}</span><span class="status good">${e(L("毛利率", "Margin"))} ${e(marginPct)}%</span></div>
        <strong class="kpi-val">${e(fmtMoney(marginMicro))}</strong>
        <small class="kpi-sub">${e(L("采购成本", "Wholesale cost"))} ${e(fmtMoney(wholesaleMicro))} ${e(L("· 零售结算", "· Retail"))} ${e(fmtMoney(retailMicro))}</small>
      </div>`
    : wallet.available_micro_cny == null ? `<div class="kpi-card">
        <div class="kpi-head"><span class="muted">${e(L("平均每次调用消耗", "Average request cost"))}</span></div>
        <strong class="kpi-val">${e(tData.requests ? fmtMoney(retailMicro / tData.requests) : "—")}</strong>
        <small class="kpi-sub">${e(L("统计周期内的总消耗 / 请求次数", "Period spend / Requests"))}</small>
      </div>`
    : `<div class="kpi-card">
        <div class="kpi-head"><span class="muted">${e(L("额度池可用余额", "Available balance"))}</span><span class="status">${e(L("月限额", "Monthly cap"))} ${e(fmtMoney(wallet.limit_micro_cny))}</span></div>
        <strong class="kpi-val">${e(fmtMoney(wallet.available_micro_cny))}</strong>
        <small class="kpi-sub">${e(L("在途预扣", "Reserved"))} ${e(fmtMoney(holdAmt))} ${wholesaleVisible ? e(L("· 配置渠道采购价即可自动核算毛利", "· Add wholesale prices to calculate margin")) : ""}</small>
      </div>`;

  const heroKPIs = `<section class="kpi-grid" aria-label="${e(L("FinOps 核心指标", "FinOps metrics"))}">
    <div class="kpi-card">
      <div class="kpi-head"><span class="muted">${e(L("周期总消耗", "Total spend"))}</span><span class="status">${e(adminNumber(tData.requests || 0))} ${e(L("次调用", "requests"))}</span></div>
      <strong class="kpi-val">${e(fmtMoney(retailMicro))}</strong>
      <small class="kpi-sub">${e(L("输入", "Input"))} ${e(fmtCompactTokens(tData.input_tokens))} ${e(L("· 缓存", "· Cache"))} ${e(fmtCompactTokens(tData.cached_tokens))} ${e(L("· 输出", "· Out"))} ${e(fmtCompactTokens(tData.output_tokens))}</small>
    </div>
    <div class="kpi-card accent">
      <div class="kpi-head"><span class="muted">${e(L("对比按席位订阅预计节省", "Estimated savings vs. seats"))}</span>${estSaasMicro > 0 && retailMicro <= estSaasMicro ? `<span class="status good">${e(L("省", "Saved"))} ${e(savingsPct)}%</span>` : `<span class="status">${e(L("按量计费", "Metered"))}</span>`}</div>
      <strong class="kpi-val">${e(fmtMoney(estSavingsMicro))}</strong>
      <small class="kpi-sub">${e(L("传统席位估算", "Seat estimate"))} ${e(fmtMoney(estSaasMicro))} (${e(adminNumber(totalMembers))} ${e(L("人", "members"))})</small>
    </div>
    ${marginCard}
    <div class="kpi-card">
      <div class="kpi-head"><span class="muted">${e(L("活跃使用成员", "Active members"))}</span><span class="status">${e(adoptionPct)}${e(L("% 渗透率", "% adoption"))}</span></div>
      <strong class="kpi-val">${e(adminNumber(activeMembers))} <span class="kpi-denom">/ ${e(adminNumber(totalMembers))} ${e(L("人", "members"))}</span></strong>
      <small class="kpi-sub">${e(L("人均消耗", "Spend per member"))} ${e(fmtMoney(activeMembers > 0 ? Math.round(retailMicro / activeMembers) : 0))}</small>
      ${shareBarHTML(activeMembers, Math.max(1, totalMembers))}
    </div>
  </section>`;

  return toolbar + heroKPIs + `<section class="panel"><div class="finops-overview-stack">
    <div><h3 class="section-subhead">${e(L("近", "Last"))} ${e(days)} ${e(L("天每日消耗趋势", "days of daily spend"))}</h3>${renderDailyTrendSVG(analytics.daily_series, hasWholesale)}</div>
    <div><h3 class="section-subhead">${e(L("四维穿透成本明细", "Cost breakdown"))}</h3>${renderFinOpsBreakdown(analytics, view.finopsBreakdown)}</div>
  </div></section>`;
}

/* --------------------------------------------------------------------------
 * Alerts & Audit Combined Sub-Tab (Community-friendly + Enterprise IM)
 * -------------------------------------------------------------------------- */
async function renderAlertsAndAuditTab() {
  const isAdmin = state.me?.role === "admin";
  if (!isAdmin) {
    return panel(L("告警与审计", "Alerts & Audit"), empty(L("仅管理员可配置 Webhook 告警与查看完整审计日志。", "Only admins can configure webhook alerts or view the complete audit log.")));
  }
  const [notif, auditSection] = await Promise.all([
    api("/api/v1/tenant/notifications").catch(() => null),
    auditHTML().catch(() => empty(L("暂无审计日志", "No audit events")))
  ]);
  const defProvider = state.me?.capabilities?.default_webhook_provider || (isCommunityEdition() ? "generic" : "dingtalk");
  const n = notif || {
    webhook_provider: defProvider, webhook_url: "",
    notify_quota_80: true, notify_quota_100: true,
    notify_budget_request: true, notify_channel_failover: true
  };

  const alertsPanel = panel(L("Webhook 实时告警通知", "Webhook alerts"), `
    <form id="org-notifications-form" class="stack">
      <p class="muted">${e(L("当成员额度达 80%/100%、发起提额申请或模型主渠道自动容灾切备时，实时推送告警至团队群或自建系统。", "Notify your team about budget thresholds, increase requests and channel failovers."))}</p>
      <div class="actions actions-wrap preset-bar">
        <small class="muted">${e(L("快捷模板：", "Presets"))}</small>
        ${button(L("钉钉机器人", "DingTalk bot"), "webhook-preset", "dingtalk", "sm")}
        ${button(L("企业微信", "WeCom"), "webhook-preset", "wecom", "sm")}
        ${button(L("飞书机器人", "Feishu bot"), "webhook-preset", "feishu", "sm")}
        ${button("Slack Webhook", "webhook-preset", "slack", "sm")}
        ${button("Discord Webhook", "webhook-preset", "discord", "sm")}
        ${button(L("通用 JSON", "Generic JSON"), "webhook-preset", "generic", "sm")}
      </div>
      <div class="grid2">
        <label class="field">${e(L("通知渠道协议", "Delivery protocol"))}<select name="webhook_provider" id="webhook-provider-select">
          ${[
            ["generic", L("通用 JSON Webhook（兼容 Slack / Discord / 自建服务）", "JSON webhook (Slack, Discord or custom)")],
            ["dingtalk", L("钉钉群自定义机器人", "DingTalk group bot")],
            ["wecom", L("企业微信群机器人", "WeCom group bot")],
            ["feishu", L("飞书群自定义机器人", "Feishu group bot")]
          ].map(([v, l]) => `<option value="${e(v)}" ${n.webhook_provider === v ? "selected" : ""}>${e(l)}</option>`).join("")}
        </select></label>
        <label class="field">${e(L("加签密钥 / Secret（选填，留空保持不变）", "Signing key (optional, leave blank to keep)"))}<input name="webhook_secret" type="password" autocomplete="new-password" placeholder="${e(n.has_secret || n.webhook_secret ? L("已配置加签密钥", "Signing key configured") : L("SEC... 或 HMAC Secret", "SEC… or HMAC secret"))}"></label>
      </div>
      <label class="field">Webhook URL<input name="webhook_url" id="webhook-url-input" maxlength="600" value="${e(n.webhook_url || "")}" placeholder="${e(WEBHOOK_PRESET_HINTS[n.webhook_provider]?.url || "https://...")}"></label>
      <div class="grid2 checkbox-grid">
        <label class="inline"><input type="checkbox" name="notify_quota_80" ${n.notify_quota_80 !== false ? "checked" : ""}> ${e(L("月度额度达 80% 提前预警", "Monthly usage reaches 80%"))}</label>
        <label class="inline"><input type="checkbox" name="notify_quota_100" ${n.notify_quota_100 !== false ? "checked" : ""}> ${e(L("月度额度耗尽 (100%) 告警", "Monthly budget exhausted (100%)"))}</label>
        <label class="inline"><input type="checkbox" name="notify_budget_request" ${n.notify_budget_request !== false ? "checked" : ""}> ${e(L("成员提额申请与审批通知", "Budget requests and decisions"))}</label>
        <label class="inline"><input type="checkbox" name="notify_channel_failover" ${n.notify_channel_failover !== false ? "checked" : ""}> ${e(isTech() ? L("模型主渠道熔断切备告警", "Primary circuit opens or fails over") : L("主线路暂停或切换备用线路时提醒", "Alert when the main line pauses or switches to backup"))}</label>
      </div>
      <div class="actions">
        <button type="submit" class="btn primary">${e(L("保存通知设置", "Save notifications"))}</button>
        ${button(L("发送测试通知", "Send test"), "test-webhook-notification")}
      </div>
    </form>`);

  return alertsPanel + auditSection;
}

/* --------------------------------------------------------------------------
 * Main #admin-usage Page Renderer
 * -------------------------------------------------------------------------- */
async function renderAdminUsagePage() {
  const view = usageAnalyticsState();
  const tabDefs = [
    ["overview", t("usage.tab.overview")],
    ["members", t("usage.tab.members")],
    ["billing", t("usage.tab.billing")]
  ];
  tabDefs.push(["roi", t("usage.tab.roi")]);
  if (!isDeptAdmin()) tabDefs.push(["alerts", t("usage.tab.alerts")]);

  const topTabs = consoleTabs(tabDefs, view.usageTab, "admin-usage-tab");

  if (view.usageTab === "billing") {
    const [wallet, billingHTML] = await Promise.all([
      usageWallet(),
      usageHTML()
    ]);
    const holdAmt = Number(wallet.reserved_micro_cny || 0);
    const holdBar = state.me?.role === "admin" ? `<section class="panel"><div class="row">
      <div><strong>${e(L("在途预扣资金：", "Reserved funds: "))}${e(fmtMoney(holdAmt))}</strong><small class="muted">${e(L("若上游中断导致异常挂起预扣，可一键结案释放恢复可用额度。", "Release outstanding holds from interrupted requests to restore the available balance."))}</small></div>
      <div class="actions">
        ${button(holdAmt > 0 ? `${L("释放挂起预扣 (", "Release holds (")}${fmtMoney(holdAmt)})` : L("释放挂起预扣", "Release holds"), "release-all-holds", "", holdAmt > 0 ? "warn-btn" : "")}
      </div>
    </div></section>` : "";
    return topTabs + holdBar + renderChargebackExport() + billingHTML;
  }

  if (view.usageTab === "roi") {
    const [ranking, costs] = await Promise.all([skillLeaderboard(), renderFinOpsROITab(view)]);
    return topTabs + ranking + costs;
  }

  if (view.usageTab === "alerts") {
    return topTabs + await renderAlertsAndAuditTab();
  }

  const range = view.usageRange || "24h";
  const gran = view.usageGranularity || "hour";
  const [wallet, rawAnalytics] = await Promise.all([
    usageWallet(),
    api(`/api/v1/tenant/usage/analytics?range=${encodeURIComponent(range)}&granularity=${encodeURIComponent(gran)}`).catch(() => null)
  ]);
  const analytics = rawAnalytics && rawAnalytics.totals ? rawAnalytics : buildFallbackSub2Analytics(wallet, range, gran);
  view.lastAnalytics = analytics;
  if (analytics.totals?.pending_budget_requests !== undefined) {
    state.pendingBudgetRequests = Number(analytics.totals.pending_budget_requests || 0);
  }

  if (view.usageTab === "members") {
    return topTabs + renderMemberQuotaTab(analytics, wallet);
  }

  // Default Tab: Sub2API-Parity Usage Overview
  const modes = view.donutMode || {model: "tokens", group: "tokens", endpoint: "tokens"};
  const modelRows = normalizeModelRows(analytics.by_model);
  const groupRows = normalizeGroupRows(analytics.by_group);
  const endpointRows = normalizeEndpointRows(analytics.by_endpoint);

  return `${topTabs}
    ${renderSub2KPICards(analytics.totals || {})}
    ${renderSub2FilterBar(range, gran, analytics.end_at, "admin")}
    <section class="analytics-grid-2x2" aria-label="${e(L("多维分布与趋势分析", "Breakdowns and trends"))}">
      ${renderDonutBreakdownCard("model", t("usage.card.model"), t("usage.col.model"), modelRows, modes.model || "tokens", "admin")}
      ${renderDonutBreakdownCard("group", t("usage.card.group"), t("usage.col.group"), groupRows, modes.group || "tokens", "admin")}
      ${isTech() ? renderDonutBreakdownCard("endpoint", t("usage.card.endpoint"), t("usage.col.endpoint"), endpointRows, modes.endpoint || "tokens", "admin") : ""}
      ${renderTokenTrendCard(view.trendVisible, "admin", !isTech())}
    </section>`;
}

/* --------------------------------------------------------------------------
 * Personal Self-Analytics Block for Employee #keys Page
 * -------------------------------------------------------------------------- */
async function renderPersonalUsageAnalytics() {
  const ps = personalAnalyticsState();
  const data = await api(`/api/v1/usage/analytics?range=${encodeURIComponent(ps.range)}&granularity=${encodeURIComponent(ps.granularity)}`).catch(() => null);
  ps.data = data || buildFallbackSub2Analytics(null, ps.range, ps.granularity);
  const modelRows = normalizeModelRows(ps.data.by_model);

  return `<section class="personal-analytics-wrap" aria-label="${e(L("个人用量统计", "Personal usage"))}">
    ${renderSub2KPICards(ps.data.totals || {})}
    ${renderSub2FilterBar(ps.range, ps.granularity, ps.data.end_at, "personal")}
    <div class="analytics-grid-2x2">
      ${renderDonutBreakdownCard("model", t("usage.card.model"), t("usage.col.model"), modelRows, ps.donutMode || "tokens", "personal")}
      ${renderTokenTrendCard(ps.trendVisible, "personal")}
    </div>
  </section>`;
}

/* --------------------------------------------------------------------------
 * Mount Canvas Charts after DOM Render
 * -------------------------------------------------------------------------- */
function mountDonut(canvas, rows, mode) {
  if (!canvas || !globalThis.YUECharts) return;
  const isCost = mode === "cost";
  const segments = rows.map(r => ({
    label: r.label,
    value: isCost ? Number(r.actual_micro || 0) : Number(r.tokens || 0),
    sub: `${adminNumber(r.requests)} ${e(L("次 ·", "reqs ·"))} ${isCost ? fmtCompactTokens(r.tokens) + " tok" : fmtMoney(r.actual_micro)}`
  }));
  const total = segments.reduce((acc, s) => acc + s.value, 0);
  globalThis.YUECharts.renderDonutChart(canvas, segments, {
    centerValue: isCost ? fmtMoney(total) : fmtCompactTokens(total),
    centerSub: isCost ? t("usage.col.actual") : "Tokens",
    emptyLabel: L("暂无", "None"),
    formatValue: v => isCost ? fmtMoney(v) : fmtCompactTokens(v) + " tok"
  });
}

function mountUsageCharts() {
  if (!globalThis.YUECharts) return;
  if (state.page === "admin-usage") {
    const view = usageAnalyticsState();
    const analytics = view.lastAnalytics;
    if (!analytics || view.usageTab !== "overview") return;
    const modes = view.donutMode || {model: "tokens", group: "tokens", endpoint: "tokens"};
    mountDonut(document.querySelector('canvas[data-donut-id="admin-model"]'), normalizeModelRows(analytics.by_model), modes.model || "tokens");
    mountDonut(document.querySelector('canvas[data-donut-id="admin-group"]'), normalizeGroupRows(analytics.by_group), modes.group || "tokens");
    mountDonut(document.querySelector('canvas[data-donut-id="admin-endpoint"]'), normalizeEndpointRows(analytics.by_endpoint), modes.endpoint || "tokens");
    const trendCanvas = document.querySelector('canvas[data-trend-id="admin-trend"]');
    if (trendCanvas) {
      globalThis.YUECharts.renderDualAxisTrendChart(trendCanvas, analytics.time_series || [], view.trendVisible, {emptyLabel: t("usage.noData")});
    }
  } else if (state.page === "keys") {
    const ps = personalAnalyticsState();
    if (!ps.data) return;
    mountDonut(document.querySelector('canvas[data-donut-id="personal-model"]'), normalizeModelRows(ps.data.by_model), ps.donutMode || "tokens");
    const trendCanvas = document.querySelector('canvas[data-trend-id="personal-trend"]');
    if (trendCanvas) {
      globalThis.YUECharts.renderDualAxisTrendChart(trendCanvas, ps.data.time_series || [], ps.trendVisible, {emptyLabel: t("usage.noData")});
    }
  }
}

function wireUsageInteractiveControls() {
  document.addEventListener("input", ev => {
    if (ev.target.id === "inline-quota-range") {
      const valEl = document.getElementById("inline-quota-val");
      const v = Number(ev.target.value || 0);
      if (valEl) valEl.textContent = v > 0 ? fmtMoney(v * 1e6) : t("memberQuota.unlimited");
      const saveBtn = document.getElementById("inline-quota-save-btn");
      if (saveBtn) {
        saveBtn.textContent = t("memberQuota.save");
        saveBtn.classList.remove("good-btn");
        saveBtn.classList.add("primary");
      }
    } else if (ev.target.id === "ops-search-input") {
      opsState().search = ev.target.value;
      // Debounced filter without losing input focus
      clearTimeout(state._opsSearchTimer);
      state._opsSearchTimer = setTimeout(() => {
        const pos = ev.target.selectionStart;
        render().then(() => {
          const inp = document.getElementById("ops-search-input");
          if (inp) { inp.focus(); try { inp.setSelectionRange(pos, pos); } catch {} }
        });
      }, 220);
    }
  });

  document.addEventListener("change", async ev => {
    const id = ev.target.id;
    if (id === "admin-usage-range") {
      const v = ev.target.value;
      const view = usageAnalyticsState();
      view.usageRange = v;
      const defGran = USAGE_RANGE_OPTIONS.find(o => o[0] === v)?.[2];
      if (defGran) view.usageGranularity = defGran;
      await render();
    } else if (id === "admin-usage-gran") {
      usageAnalyticsState().usageGranularity = ev.target.value;
      await render();
    } else if (id === "personal-usage-range") {
      const v = ev.target.value;
      const ps = personalAnalyticsState();
      ps.range = v;
      const defGran = USAGE_RANGE_OPTIONS.find(o => o[0] === v)?.[2];
      if (defGran) ps.granularity = defGran;
      await render();
    } else if (id === "personal-usage-gran") {
      personalAnalyticsState().granularity = ev.target.value;
      await render();
    }
  });
}

wireUsageInteractiveControls();
