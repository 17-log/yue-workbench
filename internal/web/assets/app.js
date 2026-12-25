"use strict";

/*
 * YUE AI Workbench v1.0 — Role-Aware 4+5 App Shell, Router, Auth & Event Wiring
 * Employee Workbench (4): #home, #skills, #playground, #keys
 * Admin & Ops Console (5): #admin-ops, #admin-usage, #admin-channels, #admin-skills, #admin-members
 * Strict CSP compliant: ZERO inline event handlers, ZERO inline style attributes, 100% HTML-escaped output.
 */

const app = document.querySelector("#app");
const dialog = document.querySelector("#dialog");
const notice = document.querySelector("#notice");

const state = (globalThis.state = {
  auth: null,
  me: null,
  skills: [],
  homeSkills: [],
  adminSkills: [],
  installedSkills: [],
  departments: [],
  modelProviders: [],
  modelChannels: [],
  connectors: [],
  employeeConnectors: [],
  localBridge: null,
  page: "home",
  heroViewMode: "agent",
  heroClient: "codex",
  heroSubTab: "commands",
  heroModel: "",
  showKeyPaste: false,
  skillStoreTab: "skills",
  skillUploadMode: "simple",
  channelSearch: "",
  channelHealthFilter: "all",
  pendingBudgetRequests: 0
});

const EMPLOYEE_PAGES = [
  ["home", "⚡", "nav.home", "nav.home.sub"],
  ["skills", "◈", "nav.skills", "nav.skills.sub"],
  ["playground", "✦", "nav.playground", "nav.playground.sub"],
  ["keys", "⚿", "nav.keys", "nav.keys.sub"]
];

const ADMIN_PAGES = [
  ["admin-ops", "◉", "nav.adminOps", "nav.adminOps.sub", ["admin", "ops"]],
  ["admin-usage", "▥", "nav.adminUsage", "nav.adminUsage.sub", ["admin", "ops", "finance", "dept_admin"]],
  ["admin-channels", "❖", "nav.adminChannels", "nav.adminChannels.sub", ["admin", "ops"]],
  ["admin-skills", "▦", "nav.adminSkills", "nav.adminSkills.sub", ["admin", "reviewer", "dept_admin"]],
  ["admin-members", "◎", "nav.adminMembers", "nav.adminMembers.sub", ["admin", "dept_admin"]]
];

const ALL_PAGES = [...EMPLOYEE_PAGES, ...ADMIN_PAGES];
const ADMIN_PAGE_IDS = new Set(ADMIN_PAGES.map(([id]) => id));

const statusNames = {
  get online() { return L("在线", "Online"); }, get offline() { return L("已停用", "Disabled"); }, get revoked() { return L("已撤销", "Revoked"); },
  get draft() { return L("草稿", "Draft"); }, get submitted() { return L("待审核", "In review"); }, get approved() { return L("已批准", "Approved"); }, get rejected() { return L("已拒绝", "Rejected"); }, get published() { return L("已发布", "Published"); },
  get pending() { return L("待处理", "Pending"); }, get reserved() { return L("已预留", "Reserved"); }, get dispatched() { return L("已发送", "Dispatched"); }, get pending_usage() { return L("待计量", "Awaiting usage"); },
  get settled() { return L("已结算", "Settled"); }, get released() { return L("已释放", "Released"); }, get reconciliation_required() { return L("待核对", "Needs review"); },
  get passed() { return L("已通过", "Passed"); }, get failed() { return L("失败", "Failed"); }, get unknown() { return simpleTerm("offline"); }, get waiting_user() { return L("待处理", "Pending"); },
  get dept_admin() { return L("部门管理员", "Dept Admin"); }, get admin() { return L("管理员", "Admin"); }, get ops() { return L("运维", "Ops"); }, get reviewer() { return L("审核员", "Reviewer"); }, get member() { return L("成员", "Member"); }, get finance() { return L("财务运营", "Finance"); }
};

const skillDirectoryHeaders = {"Accept": "application/vnd.yue.skill-directory+json"};
const usagePath = "/api/v1/tenant/usage";
const usageDetailsHeaders = {"Accept": "application/vnd.yue.usage-statement+json"};
const usageStates = ["reserved", "dispatched", "pending_usage", "settled", "released", "reconciliation_required"];
const budgetApplicationsPath = "/api/v1/budget-requests";
const budgetDefaultPath = "/api/v1/tenant/member-default-budget";
const budgetListHeaders = {"Accept": "application/vnd.yue.budget-legacy+json"};
const budgetScopes = {get current_period() { return L("本月", "This month"); }, get next_period_default() { return L("下月起默认", "Default from next month"); }};
const memberBudgetPath = id => "/api/v1/tenant/members/" + encodeURIComponent(id) + "/budget";
const projectedBudget = (path, applies) => path + "?" + new URLSearchParams({applies_to: applies});
const directoryPath = "/api/v1/tenant/member-directory";
const orgPath = "/api/v1/tenant/organization";
const auditRoot = "/api/v1/tenant/audit-events";
const tenantModelGrant = "/api/v1/tenant/model-grants";
const tenantModelOptions = "/api/v1/tenant/model-catalog?limit=100";
const memberModelGrant = id => "/api/v1/tenant/members/" + encodeURIComponent(id) + "/model-grants";
const modelChannelsPath = "/api/v1/tenant/model-channels";
const connectorsPath = "/api/v1/tenant/connectors";

/* ============================================================================
 * Core UI & Formatting Helpers
 * ============================================================================ */

const esc = value => String(value ?? "").replace(/[&<>"']/g, c => ({"&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;"})[c]);
const e = esc;

const status = (value, label = statusNames[value] ?? value) => {
  const theme = ["online", "succeeded", "published", "settled", "passed", "approved"].includes(value) ? "good"
    : ["failed", "revoked", "rejected"].includes(value) ? "bad"
    : ["pending", "waiting_user", "reconciliation_required", "warn"].includes(value) ? "warn" : value === "info" ? "info" : "";
  return `<span class="status ${e(theme)}">${e(label)}</span>`;
};

const button = (label, actionName, value = "", kind = "") =>
  `<button type="button" class="btn ${e(kind)}" data-action="${e(actionName)}" data-value="${e(value)}">${e(label)}</button>`;

const empty = value => `<div class="empty">${e(value)}</div>`;
const panel = (title, body) => `<section class="panel"><h2>${e(title)}</h2>${body}</section>`;
const metric = (label, value) => `<div class="metric"><span class="muted">${e(label)}</span><strong>${e(value)}</strong></div>`;

const adminNumber = n => Number(n || 0).toLocaleString(getLang());

const money = (value, emptyText = L("不限额", "Unlimited")) => fmtMoney(value, emptyText);

function micro(value) {
  const trimmed = String(value || "").trim();
  if (!trimmed) return null;
  if (!/^\d+(\.\d{1,6})?$/.test(trimmed)) throw new Error(L("请输入非负金额，最多六位小数", "Enter a non-negative amount with up to six decimal places"));
  const [integer, fractional = ""] = trimmed.split(".");
  return String(BigInt(integer) * 1_000_000n + BigInt(fractional.padEnd(6, "0")));
}

function date(value) {
  return value ? new Date(value).toLocaleString(getLang(), {hour12: false}) : L("暂无", "None");
}

function table(headers, rows, blank) {
  if (!rows.length) return empty(blank);
  return `<div class="table-wrap"><table><thead><tr>${headers.map(x => `<th scope="col">${e(x)}</th>`).join("")}</tr></thead>
    <tbody>${rows.map(row => `<tr>${row.map(cellHTML => `<td>${cellHTML}</td>`).join("")}</tr>`).join("")}</tbody></table></div>`;
}

async function api(path, options = {}) {
  const method = options.method || "GET";
  const headers = {"Accept": "application/json", ...options.headers};
  const req = {method, headers};
  if (method !== "GET") {
    if (state.me?.csrf_token) headers["X-CSRF-Token"] = state.me.csrf_token;
    headers["Idempotency-Key"] = globalThis.crypto?.randomUUID?.() ?? (String(Date.now()) + Math.random());
  }
  if (options.data !== undefined) {
    headers["Content-Type"] = "application/json";
    req.body = JSON.stringify(options.data);
  }
  let response;
  try {
    response = await fetch(path, req);
  } catch (cause) {
    throw Object.assign(new Error(cause.message), {code: "NETWORK"});
  }
  const raw = response.ok ? null : response.clone?.();
  const data = await response.json().catch(async () => raw ? {message: await raw.text()} : ({})) || {};
  if (!response.ok) {
    const code = data.code || data.error?.code;
    const err = new Error(portalErrorMessage(data.message || data.error?.message, code, response.status));
    err.status = response.status;
    err.code = code;
    err.details = data.details || data.error?.details;
    err.canRequestBudget = [402, 429].includes(response.status) || data.can_request_budget === true;
    err.retryAfter = data.retry_after_sec || response.headers.get("Retry-After");
    err.traceId = data.trace_id || data.error?.trace_id || response.headers.get("X-Trace-Id");
    err.payload = data;
    err.hint = data.hint || errorAdvice(err)[1];
    throw err;
  }
  if (["/auth/config", "/api/v1/me", "/api/v1/tenant/usage/analytics", "/api/v1/usage/analytics",
    "/api/v1/tenant/model-channels/catalog"].includes(path.split("?")[0])) syncFxRate(data);
  return data;
}

const send = (path, data = {}, method = "POST") => api(path, {method, data});

let noticeTimer;
let activeError;

function dismissToast() {
  clearTimeout(noticeTimer);
  activeError = null;
  try { notice.hidePopover?.(); } catch {}
  notice.replaceChildren();
  document.body.classList.remove("has-toast");
}

function errorDetails(err) {
  if (!isTech()) return "";
  const meta = [err.code, err.status && "HTTP " + err.status, err.traceId && "Trace " + err.traceId].filter(Boolean);
  const raw = JSON.stringify(err.payload ?? err.details ?? err.raw ?? err.message, (key, value) =>
    /^(?:api_key|token|authorization|password|secret)$/i.test(key) ? "•••" :
    typeof value === "string" ? value.replace(/yue_sk_[\w-]+/g, "•••") : value, 2);
  return `<details class="tech-only"><summary>${e(L("查看技术详情", "Technical details"))}</summary>
    <div>${e(meta.join(" · "))}</div><pre>${e(raw)}</pre></details>`;
}

function message(text, error = false) {
  clearTimeout(noticeTimer);
  const err = text instanceof Error || (error && text && typeof text === "object") ? text :
    error ? new Error(String(text)) : null;
  activeError = err;
  notice.className = err ? "error" : "";
  if (err) {
    const [title, hint] = errorAdvice(err);
    notice.innerHTML = `<button class="toast-close" type="button" data-action="dismiss-toast" aria-label="${e(L("关闭", "Close"))}">✕</button>
      <strong>${e(title)}</strong><div>${e(L("怎么办：", "Next step: ") + (err.cleanupHint || hint))}</div>${errorDetails(err)}`;
  } else {
    notice.innerHTML = `<div>${e(text)}</div>`;
  }
  document.body.classList.add("has-toast");
  try { notice.showPopover?.(); } catch {}
  if (!err) noticeTimer = setTimeout(dismissToast, 3000);
}

async function copyTextToClipboard(text, okMsg = L("已复制到剪贴板", "Copied to clipboard")) {
  try {
    await navigator.clipboard.writeText(String(text || ""));
    message(okMsg);
  } catch {
    showDialog(L("手动复制内容", "Copy manually"), `<label class="field">${e(L("请选中复制", "Select and copy"))}<textarea class="mono" rows="6" readonly>${e(text)}</textarea></label>`);
  }
}

/* ============================================================================
 * Billing, Directory, Tabs & Dialog Primitives
 * ============================================================================ */

const billingZone = () => state.me?.tenant_timezone || "Asia/Shanghai";
const billingFormatters = new Map();
function billFormatter(zone) {
  const key = getLang() + zone;
  if (!billingFormatters.has(key)) {
    const time = new Intl.DateTimeFormat(getLang(), {timeZone: zone, year: "numeric", month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit", hourCycle: "h23"});
    const month = new Intl.DateTimeFormat("en", {timeZone: zone, year: "numeric", month: "2-digit"});
    billingFormatters.set(key, {time, month});
  }
  return billingFormatters.get(key);
}
const billDate = value => value ? billFormatter(billingZone()).time.format(new Date(value)) : "—";
const billAmount = value => value == null ? "—" : fmtMoneyPrecise(value);
const billOption = (value, label, selected) => `<option value="${e(value)}" ${value === (selected || "") ? "selected" : ""}>${e(label)}</option>`;
const capInputValue = value => {
  if (value == null) return "";
  const whole = BigInt(value) / 1_000_000n;
  const frac = String(BigInt(value) % 1_000_000n).padStart(6, "0").replace(/0+$/, "");
  return frac ? `${whole}.${frac}` : String(whole);
};
const budgetAmountField = value => `<label class="field">${e(L("金额（人民币元 ¥）", "Amount (CNY ¥)"))}<input name="limit" inputmode="decimal" value="${e(capInputValue(value))}" placeholder="${e(L("留空表示不限额，填 0 表示暂停消费", "Leave blank for unlimited, or enter 0 to pause spending"))}"></label>`;
const budgetScopeLabel = s => budgetScopes[s] || s;
const budgetTerm = record => `${budgetScopeLabel(record.applies_to)} · ${record.effective_month}`;

function billMonthAt(value) {
  const values = Object.fromEntries(billFormatter(billingZone()).month.formatToParts(new Date(value)).map(p => [p.type, p.value]));
  return values.year + "-" + values.month;
}

function consoleTabs(options, selected, actionName) {
  return `<div class="console-tabs" role="group" aria-label="${e(L("视图切换", "Switch view"))}">${options.map(([id, label, count]) =>
    `<button type="button" aria-pressed="${e(id === selected)}" data-action="${e(actionName)}" data-value="${e(id)}">${e(label)}${count > 0 ? ` <span class="badge-danger">${e(adminNumber(count))}</span>` : ""}</button>`).join("")}</div>`;
}

function consoleState() {
  if (state.console?.member !== state.me?.member_id) {
    state.console = {
      member: state.me?.member_id,
      membersTab: "members",
      adminSkillsTab: "skills",
      usageTab: "overview",
      usageRange: "24h",
      usageGranularity: "hour",
      donutMode: {model: "tokens", group: "tokens", endpoint: "tokens"},
      trendVisible: new Set(["input", "output", "cache_creation", "cache_read", "cache_hit_rate"]),
      selectedQuotaMemberId: "",
      finopsDays: 30,
      finopsBreakdown: "by_department",
      members: {query: {}, page: 1}
    };
  }
  return state.console;
}

function staffSkillView() {
  if (state.skillView?.member !== state.me?.member_id) {
    state.skillView = {member: state.me?.member_id, query: "", department: "", category: "", tags: "", sort: "default", risk_level: "", cursors: [""]};
  }
  return state.skillView;
}

function pageControls(view, next, actionName) {
  if (view.cursors.length < 2 && !next) return "";
  return `<div class="actions console-section">
    ${view.cursors.length > 1 ? button(L("上一页", "Previous"), actionName + "-back", "", "sm") : ""}
    ${next ? button(L("下一页", "Next"), actionName + "-next", next, "sm") : ""}
  </div>`;
}

function directoryFilters(view, prefix) {
  const opt = (val, label, field) => `<option value="${e(val)}" ${view.query[field] === val ? "selected" : ""}>${e(label)}</option>`;
  return `<form id="${e(prefix)}-filter" class="directory-filter">
    <label class="field">${e(L("姓名或邮箱", "Name or email"))}<input name="q" type="search" placeholder="${e(L("搜索成员…", "Search members…"))}" maxlength="80" value="${e(view.query.q || "")}"></label>
    <label class="field">${e(L("角色", "Role"))}<select name="role">${opt("", L("全部角色", "All roles"), "role")}${["admin", "ops", "reviewer", "dept_admin", "member"].map(k => opt(k, roleLabel(k), "role")).join("")}</select></label>
    ${isDeptAdmin() ? "" : `<label class="field">${e(L("部门", "Department"))}<select name="department">${opt("", L("全部部门", "All departments"), "department")}${opt("unassigned", L("未分配", "Unassigned"), "department")}${state.departments.map(d => opt(d.id, d.name, "department")).join("")}</select></label>`}
    <label class="field">${e(L("状态", "Status"))}<select name="status">${opt("", L("全部状态", "All statuses"), "status")}${opt("active", L("已启用", "Enabled"), "status")}${opt("inactive", L("已停用", "Disabled"), "status")}</select></label>
    <div class="actions"><button type="submit" class="btn sm">${e(L("筛选", "Filter"))}</button>${Object.values(view.query).some(Boolean) ? button(L("重置", "Reset"), "directory-reset", prefix, "sm") : ""}</div>
  </form>`;
}

function directory(view) {
  return api(directoryPath + "?" + new URLSearchParams({...view.query, page: view.page}));
}

function modelLabel(model) {
  return `<strong>${e(model.display_name)}</strong>${model.public_name === model.display_name ? "" : `<br><small class="mono">${e(model.public_name)}</small>`}`;
}

function modelsTable(items, effective, emptyText) {
  const rows = items.map(model => {
    const active = effective.includes(model.id);
    const mark = model.certification_state === "paused" ? status("waiting_user", L("计量暂停", "Metering paused")) : status(active ? "online" : "offline", active ? L("可用", "Available") : L("未授权", "Unauthorized"));
    const p = model.current_price || {};
    const price = value => e(value == null || value === "" ? "—" : fmtMoney(Number(value) * 1e6));
    return [modelLabel(model), mark, price(p.input_uncached), price(p.input_cached), price(p.output_total)];
  });
  return table([L("模型", "Model"), L("状态", "Status"), L("输入 / 百万 Token", "Input / 1M tokens"), L("缓存输入 / 百万 Token", "Cached input / 1M tokens"), L("输出 / 百万 Token", "Output / 1M tokens")], rows, emptyText);
}

function showDialog(title, body) {
  if (dialog.open) dialog.close();
  dialog.innerHTML = `<div class="row"><h2 id="dialog-title">${e(title)}</h2>${button(L("关闭", "Close"), "close", "", "sm")}</div>${body}`;
  dialog.setAttribute("aria-labelledby", "dialog-title");
  dialog.showModal();
}

function formDialog(title, fields, submitLabel, handler) {
  showDialog(title, `<form class="stack">${fields}<div class="actions dialog-footer-actions"><button type="submit" class="btn primary">${e(submitLabel)}</button></div></form>`);
  const form = dialog.querySelector("form");
  form.addEventListener("submit", async event => {
    event.preventDefault();
    dismissToast();
    const submitBtn = event.submitter || form.querySelector('button[type="submit"]');
    submitBtn.disabled = true;
    try { await handler(Object.fromEntries(new FormData(form))); }
    catch (error) { message(error, true); }
    finally { submitBtn.disabled = false; }
  });
}

function reasonInput(initial = "", required = false) {
  return `<label class="field">${e(L("说明 / 原因", "Reason"))}${required ? "" : L("（选填）", " (optional)")}<input name="reason" ${required ? "required" : ""} maxlength="500" value="${e(initial)}"></label>`;
}

function departmentsSelect(selected = "") {
  return `<label class="field">${e(L("所属部门", "Department"))}<select name="department_id"><option value="">${e(L("未分配", "Unassigned"))}</option>
    ${state.departments.map(d => `<option value="${e(d.id)}" ${selected === d.id ? "selected" : ""}>${e(d.name)}</option>`).join("")}</select></label>`;
}

function approveDialog(title, path, data = {}, method = "POST") {
  formDialog(title, reasonInput(title, true), L("确认", "Confirm"), async values => {
    await send(path, {...data, reason: values.reason}, method);
    await done();
  });
}

async function done(text = L("操作完成", "Done")) {
  if (dialog.open) dialog.close();
  dismissToast();
  message(text);
  await initialize();
}

/* ============================================================================
 * Shared Admin / Ops / Employee Sub-Views & Dialogs
 * ============================================================================ */

async function budgetEditDialog(path, ask) {
  const [current, next] = await Promise.all([api(path), api(projectedBudget(path, "next_period_default"))]);
  const periods = {current_period: current, next_period_default: next};
  const options = Object.entries(budgetScopes).map(([val, label]) => `<option value="${e(val)}">${e(label)} · ${e(billMonthAt(periods[val].start_at))}</option>`).join("");
  const desc = ask ? "" : `<p class="muted">${e(L("本月调整在月末自动结束；下月起默认限额将持续生效。", "This month's change ends at month-end. A new default applies from next month onward."))}</p>`;
  formDialog(ask ? L("申请提升月度额度", "Request a monthly budget increase") : L("设置月度额度", "Set monthly budget"), `${desc}<label class="field">${e(L("生效范围", "Effective period"))}<select name="applies_to">${options}</select></label>
    ${budgetAmountField(ask ? null : current.limit_micro)}${reasonInput(ask ? "" : L("调整月度额度", "Change monthly budget"), ask || !isSelfHosted())}`, ask ? L("提交申请", "Submit request") : L("保存", "Save"), async values => {
      const data = {applies_to: values.applies_to, reason: values.reason || L("调整月度额度", "Change monthly budget")};
      const period = periods[values.applies_to];
      const limit = micro(values.limit);
      if (ask) await api(budgetApplicationsPath, {method: "POST", headers: {"X-YUE-Budget-Period": period.period_id}, data: {...data, target_limit_micro: limit}});
      else await api(path, {method: "PATCH", headers: {"If-Match": `"${period.version}"`, "X-YUE-Budget-Period": period.period_id}, data: {...data, limit_micro: limit}});
      await done(ask ? L("提额申请已提交", "Budget request submitted") : L("月度额度已更新", "Monthly budget updated"));
    });
  if (!ask) {
    const els = dialog.querySelector("form").elements;
    els.applies_to.addEventListener("change", () => { els.limit.value = capInputValue(periods[els.applies_to.value].limit_micro); });
  }
}

function canReviewBudgetRequest(b) {
  if (b.member_id !== state.me.member_id) return isDeptAdmin() || currentRole() === "admin";
  return currentRole() === "admin" && isSelfHosted() && !state.me?.capabilities?.separated_operators;
}

async function reviewBudgetDialog(value) {
  const [id, decision] = value.split("|");
  const request = consoleState().applications?.find(b => b.request_id === id);
  if (!request || !canReviewBudgetRequest(request)) throw new Error(L("请刷新提额申请列表", "Refresh the budget request list"));
  const approve = decision === "approved";
  const budget = approve ? await api(projectedBudget(memberBudgetPath(request.member_id), request.applies_to)) : null;
  if (approve && billMonthAt(budget.start_at) !== request.effective_month) throw new Error(L("申请所属月份已结束，请刷新列表", "The requested month has ended. Refresh the list."));
  const title = approve ? L("批准提额申请", "Approve budget request") : L("拒绝提额申请", "Reject budget request");
  formDialog(title, `<p><strong>${e(request.name)}</strong> · ${e(budgetTerm(request))} ${e(L("· 申请", "· Requested"))} ${e(fmtMoney(request.requested_micro_cny))}</p>
    <p class="muted">${e(request.reason)}</p>${approve ? budgetAmountField(request.requested_micro_cny) : ""}${reasonInput(title, true)}`, approve ? L("确认批准", "Approve") : L("确认拒绝", "Reject"), async values => {
      const update = approve ? {approved_limit_micro: micro(values.limit), budget_if_match: `"${budget.version}"`} : {};
      await api(`${budgetApplicationsPath}/${encodeURIComponent(id)}/review`, {
        method: "POST",
        headers: {"If-Match": `"${request.version}"`},
        data: {decision, reason: values.reason, ...update}
      });
      await done(approve ? L("提额申请已批准", "Budget request approved") : L("提额申请已拒绝", "Budget request rejected"));
    });
}

async function editMemberBudgetDefault() {
  const setting = await api(budgetDefaultPath);
  formDialog(L("设置新成员默认月限额", "Set default monthly limit for new members"), `<p class="muted">${e(L("适用于新邀请和 CSV 批量导入的成员；已有成员额度不变。", "Applies to new invitations and CSV imports. Existing budgets stay the same."))}</p>${budgetAmountField(setting.limit_micro)}${reasonInput(L("调整新成员默认限额", "Change the default for new members"), false)}`,
    L("保存", "Save"), async values => {
      await api(budgetDefaultPath, {method: "PATCH", headers: {"If-Match": `"${setting.version}"`}, data: {limit_micro: micro(values.limit), reason: values.reason || L("调整默认限额", "Change default limit")}});
      await done(L("新成员默认限额已更新", "Default limit updated"));
    });
}

function departmentFilter(id, selected) {
  return `<label class="field">${e(L("部门", "Department"))}<select id="${e(id)}" name="department_id">
    ${billOption("", L("全部部门", "All departments"), selected)}${billOption("unassigned", L("未分配部门", "Unassigned"), selected)}
    ${(state.usageDepartments || state.departments).map(d => billOption(d.id, d.name, selected)).join("")}
  </select></label>`;
}

function httpBadge(u) {
  const code = Number(u.http_status);
  const badge = code ? status(code >= 400 ? "failed" : "passed", "HTTP " + code) : "";
  return [badge, u.error_code && status("failed", u.error_code)].filter(Boolean).join(" ") || "—";
}

function traceSkill(u) {
  return u.skill_slug ? [u.skill_slug, u.skill_version].filter(Boolean).join("@") : "—";
}

function requestTraceTable(items, personal = false) {
  if (personal && !isTech()) return "";
  if (!isTech()) {
    return table([L("成员", "Member"), L("模型", "Model"), L("使用时间", "Time"), L("状态", "Status"), L("费用", "Cost"), L("操作", "Actions")],
      items.map(u => [e(u.member_name || u.member_id), e(u.model_name), e(billDate(u.admitted_at)), status(u.state),
        e(billAmount(u.net_charge_micro ?? u.settled_micro)), button(L("查看明细", "View details"), "usage-detail", u.request_id, "sm")]),
      L("暂无使用记录", "No usage yet"));
  }
  return table([...(personal ? [] : [L("成员", "Member")]), L("模型", "Model"), L("上游渠道", "Upstream channel"), L("技能", "Skill"), L("调用时间", "Request time"), L("状态", "Status"), "HTTP", L("耗时", "Latency"), L("净扣费", "Net charge"), L("操作", "Actions")],
    items.map(u => [
      ...(personal ? [] : [e(u.member_name || u.member_id)]),
      `<strong class="mono">${e(u.model_name)}</strong>`, e(u.channel_name || u.channel_id || "—"), e(traceSkill(u)),
      e(billDate(u.admitted_at)), status(u.state), httpBadge(u), e(fmtLatency(u.latency_ms)),
      `<strong class="num-cell">${e(fmtMoney(u.net_charge_micro ?? u.settled_micro, "—"))}</strong>`,
      button(L("追踪详情", "Trace"), "usage-detail", u.request_id, "sm")
    ]), L("暂无符合条件的调用账单记录。", "No requests match your filters."));
}

async function usageHTML() {
  const scope = [state.me.tenant_id, state.me.member_id, currentRole()].join("/");
  if (state.usageTenant !== scope) {
    state.usageTenant = scope;
    state.usageFilters = {};
    state.usagePages = [""];
  }
  const filters = state.usageFilters;
  const params = new URLSearchParams({limit: "20"});
  for (const key of ["member_id", "department_id", "model_id", "state"]) {
    if (key === "department_id" && isDeptAdmin()) continue;
    if (filters[key]) params.set(key, filters[key]);
  }
  if (filters.start) params.set("start_date", filters.start);
  if (filters.end) params.set("end_date", filters.end);
  const cursor = state.usagePages.at(-1);
  if (cursor) params.set("cursor", cursor);

  const [choices, result, departmentMembers] = await Promise.all([
    api(usagePath + "/options"),
    api(usagePath + "?" + params, {headers: usageDetailsHeaders}),
    isDeptAdmin() ? api("/api/v1/tenant/usage/analytics?range=24h") : null
  ]);

  if (departmentMembers) {
    choices.members = (departmentMembers.by_member || []).map(m => ({member_id: m.member_id, display_name: m.name}));
  }
  const form = `<form id="usage-search" class="billing-filters">
    ${isDeptAdmin() ? "" : departmentFilter("usage-department", filters.department_id)}
    <label class="field">${e(L("成员", "Member"))}<select name="member_id">${billOption("", L("全部成员", "All members"), filters.member_id)}${(choices.members || []).map(m => billOption(m.member_id, m.display_name, filters.member_id)).join("")}</select></label>
    <label class="field">${e(L("模型", "Model"))}<select name="model_id">${billOption("", L("全部模型", "All models"), filters.model_id)}${(choices.models || []).map(m => billOption(m.model_id, m.model_name, filters.model_id)).join("")}</select></label>
    <label class="field">${e(L("状态", "Status"))}<select name="state">${billOption("", L("全部状态", "All statuses"), filters.state)}${usageStates.map(s => billOption(s, statusNames[s], filters.state)).join("")}</select></label>
    <label class="field">${e(L("开始日期", "Start date"))}<input name="start" type="date" value="${e(filters.start)}"></label>
    <label class="field">${e(L("截止日期", "End date"))}<input name="end" type="date" value="${e(filters.end)}"></label>
    <div class="actions"><button type="submit" class="btn primary sm">${e(L("筛选", "Filter"))}</button>${button(L("清除", "Clear"), "usage-clear", "", "sm")}</div>
  </form>`;

  const listing = requestTraceTable(result.items || []);
  return panel(isDeptAdmin() ? L("部门调用明细", "Department requests") : L("全员调用明细", "All requests"), form + listing + `<div class="actions console-section">
    ${state.usagePages.length > 1 ? button(L("上一页", "Previous"), "usage-previous", "", "sm") : ""}
    ${result.next_cursor ? button(L("下一页", "Next"), "usage-next", result.next_cursor, "sm") : ""}
  </div>`);
}

async function showUsageDetail(id) {
  if (!isTech() && !canAccessConsole()) return;
  const u = await api(`${usagePath}/${encodeURIComponent(id)}`);
  const stream = u.stream ? L("流式 SSE", "Streaming SSE") : L("非流式", "Non-streaming");
  const attempts = Number(u.failover_attempts || 0);
  const group = (label, fields) => `<section class="trace-section"><h3>${e(label)}</h3><dl>
    ${fields.map(([k, v]) => `<div><dt>${e(k)}</dt><dd>${e(v ?? "—")}</dd></div>`).join("")}
  </dl></section>`;
  if (!isTech()) {
    return showDialog(L("使用明细", "Usage details"), group(u.model_name, [
      [L("成员", "Member"), u.member_name], [L("使用时间", "Time"), billDate(u.admitted_at)],
      [L("状态", "Status"), statusNames[u.state]], [L("线路", "Line"), u.channel_name],
      [L("用时", "Duration"), fmtLatency(u.latency_ms)], [simpleTerm("speed"), fmtLatency(u.ttft_ms)],
      [L("费用", "Cost"), billAmount(u.net_charge_micro ?? u.settled_micro)]
    ]));
  }
  const tok = v => v == null ? "—" : adminNumber(v);
  const hasWholesale = u.wholesale_visible !== false && hasFiniteAmount(u.wholesale_micro);
  const wholesale = hasWholesale && (["ops", "admin", "finance"].includes(currentRole()) || Number(u.wholesale_micro) > 0);
  const detailJSON = JSON.stringify(u, (key, value) =>
    !wholesale && /^(wholesale|margin)_/.test(key) ? undefined : value, 2);
  const corrections = u.corrections?.length ? `<h3>${e(L("费用更正", "Corrections"))}</h3>` +
    table([L("时间", "Time"), L("金额", "Amount"), L("更正号", "Adjustment ID"), L("原因", "Reason")], u.corrections.map(c => [
      e(billDate(c.created_at)), e(billAmount(c.signed_amount_micro)), e(c.adjustment_id), e(c.reason || "—")
    ]), "") : "";
  showDialog(L("请求追踪详情", "Request trace"), `<div class="dialog-wide-form stack">
    <div class="actions"><strong class="mono">${e(u.model_name)}</strong>${status(u.state)}${httpBadge(u)}
      ${status("info", stream)}${attempts > 0 ? status("warn", L("切备次数", "Failovers") + " " + attempts) : ""}
    </div>
    <div class="trace-grid">
      <div>${u.source_kind ? sourcePill(u.source_kind, false) : ""}
        ${group(L("路由与上游", "Routing & Upstream"), [
          [L("上游渠道", "Upstream channel"), u.channel_name || u.channel_id], [L("路由分组", "Route Group"), u.channel_group || "—"],
          [L("技能", "Skill"), traceSkill(u)], [L("端点", "Endpoint"), u.endpoint], [L("传输方式", "Mode"), stream], [L("切备次数", "Failovers"), attempts]
        ])}</div>
      ${group(L("性能与状态", "Performance & Status"), [
        ["HTTP", u.http_status || "—"], [L("错误码", "Error code"), u.error_code || "—"],
        [L("总耗时", "Latency"), fmtLatency(u.latency_ms)], [L("首个 Token 耗时", "Time to first token"), fmtLatency(u.ttft_ms)]
      ])}
      ${group("Tokens", [
        [L("输入", "Input"), tok(u.input_tokens_total)], [L("缓存读取", "Cache Read"), tok(u.input_cached_tokens)],
        [L("缓存写入", "Cache Creation"), tok(u.cache_creation_tokens)], [L("输出", "Output"), tok(u.output_tokens_total)],
        [L("其中推理", "Reasoning subset"), tok(u.output_reasoning_tokens_subset)]
      ])}
      ${group(L("计费与成本", "Billing & Cost"), [
        [L("实际扣费", "Actual charge"), billAmount(u.net_charge_micro ?? u.settled_micro)], [L("标准费用", "Standard cost"), billAmount(u.standard_micro)],
        ...(wholesale ? [[L("采购成本", "Wholesale cost"), billAmount(u.wholesale_micro)]] : []),
        [L("原预扣", "Reserved"), billAmount(u.reserved_micro)], [L("结算扣费", "Settled"), billAmount(u.settled_micro)],
        [L("调账", "Adjustment"), billAmount(u.adjustment_micro)], [L("价格版本", "Price version"), u.price_version || u.price_version_id]
      ])}
    </div>
    ${group(L("账单记录", "Billing record"), [
      [L("请求编号", "Request ID"), u.request_id], [L("成员", "Member"), u.member_name || u.member_id],
      [L("部门", "Department"), departmentName(u.department_name)],
      [L("计费月份", "Billing month"), u.month], [L("准入时间", "Admitted"), billDate(u.admitted_at)], [L("结算时间", "Settled at"), billDate(u.settled_at)]
    ])}
    ${corrections}<details><summary>${e(L("全部字段", "All fields"))}</summary><pre>${e(detailJSON)}</pre></details></div>`);
}

const auditActions = {
  get "member_api_key.device_login"() { return L("浏览器授权客户端登录", "Browser-approved client sign-in"); },
  get "member_api_key.client_login"() { return L("客户端密码登录", "Client password sign-in"); },
  get "member_api_key.client_logout"() { return L("客户端退出并吊销密钥", "Client sign-out and key revocation"); },
  get "permission.denied"() { return L("拦截越权请求", "Access denied"); }, get "budget.tenant"() { return L("调整组织预算", "Change workspace budget"); }, get "budget.member"() { return L("调整成员限额", "Change member limit"); },
  get "budget.review"() { return L("审批提额申请", "Review budget request"); }, get "budget.request"() { return L("提交提额申请", "Request a budget increase"); }, get "budget.member_default"() { return L("调整默认限额", "Change default limit"); },
  get "organization.update"() { return L("更新组织信息", "Update organization"); }, get "model.grant"() { return L("变更模型权限", "Change model access"); }, get "member.update"() { return L("变更成员状态/角色", "Update member status or role"); },
  get "member_api_key.create"() { return L("签发个人 API Key", "Issue personal API key"); }, get "member_api_key.revoke"() { return L("吊销个人 API Key", "Revoke personal API key"); },
  get "model_provider.create"() { return L("新增模型供应方", "Add model provider"); }, get "model_provider.update"() { return L("更新模型供应方", "Update model provider"); }, get "model_provider.sync_models"() { return simpleTerm("sync", L("同步供应方模型", "Sync provider models")); },
  get "connector.create"() { return L("创建连接器", "Create connector"); }, get "connector.update"() { return L("更新连接器", "Update connector"); }, get "connector.delete"() { return L("删除连接器", "Delete connector"); },
  get "skill.draft"() { return L("创建技能版本", "Create skill version"); }, get "skill.submit"() { return L("提交技能审核", "Submit skill for review"); }, get "skill.review"() { return L("审核技能", "Review skill"); },
  get "skill.publish"() { return L("发布技能", "Publish skill"); }, get "skill.revoke"() { return L("下架技能", "Unpublish skill"); }
};

const auditFields = {
  get scopes() { return L("权限范围", "Permissions"); }, get scope_mode() { return L("授权模式", "Permission mode"); },
  get limit_micro_cny() { return L("限额", "Limit"); }, get allowed() { return L("允许访问", "Access allowed"); }, get active() { return L("成员状态", "Member status"); }, get department_id() { return L("部门", "Department"); }, get role() { return L("角色", "Role"); },
  get name() { return L("名称", "Name"); }, get contact_email() { return L("联系邮箱", "Contact email"); }, get effective_month() { return L("生效月份", "Effective month"); }, get applies_to() { return L("生效范围", "Effective period"); },
  get allowed_model_ids() { return L("授权模型", "Allowed models"); }, get status() { return L("状态", "Status"); }, get enabled() { return L("启用状态", "Enabled"); }, get token_hint() { return L("密钥前缀", "Key prefix"); }
};

const auditActionLabel = a => auditActions[a] || a;
const auditFieldLabel = f => auditFields[f] || f;

function auditTable(items, actors = {}) {
  const fmtVal = (field, v) => {
    if (v === null || v === undefined) return "—";
    if (field === "limit_micro_cny" || field === "signed_amount_micro_cny") return fmtMoney(v);
    if (field === "applies_to") return budgetScopeLabel(v);
    if (v === "true" || v === "false") return v === "true" ? L("是", "Yes") : L("否", "No");
    if (!isTech() && (typeof v === "object" || /[{}]|\/tmp\/|[A-Z]+_[A-Z_]+|chat_completions|anthropic|\bboth\b/.test(v))) return L("已更新", "Updated");
    return statusNames[v] || v;
  };
  return table([L("时间", "Time"), L("操作人", "Actor"), L("操作与对象", "Action and target"), L("变更明细", "Changes"), L("说明", "Notes")], items.map(ev => [
    e(date(ev.occurred_at)),
    `<span title="${e(ev.actor_id)}">${e(actors[ev.actor_id] || ev.actor_id.slice(0, 8))}</span>`,
    `${e(auditActionLabel(ev.action))}<br><small class="mono">${e(ev.object_id.slice(0, 8))}</small>`,
    (ev.changes || []).filter(c => isTech() || !["token_hint", "protocol", "slug"].includes(c.field)).map(({field, before, after}) => `${e(auditFieldLabel(field))}: ${e(fmtVal(field, before))} → ${e(fmtVal(field, after))}`).join("<br>") || "—",
    e(!isTech() && /[{}]|\/tmp\/|[A-Z]+_[A-Z_]+|熔断|排空|半开/.test(ev.reason) ? "—" : ev.reason || "—")
  ]), L("暂无审计日志记录。", "No audit events yet."));
}

async function auditHTML() {
  state.auditPages ||= [""];
  const filter = new URLSearchParams({limit: "20", cursor: state.auditPages.at(-1)});
  const [members, audits] = await Promise.all([api("/api/v1/tenant/members"), api(auditRoot + "?" + filter)]);
  const actorMap = Object.fromEntries((members.items || []).map(m => [m.member_id, m.display_name]));
  return panel(L("操作审计日志", "Audit log"), auditTable(audits.items || [], actorMap) + `<div class="actions console-section">
    ${state.auditPages.length > 1 ? button(L("上一页", "Previous"), "audit-back", "", "sm") : ""}
    ${audits.next_cursor ? button(L("下一页", "Next"), "audit-next", audits.next_cursor, "sm") : ""}
  </div>`);
}

function connectorDialog(existing = null, presetKey = "") {
  const pre = presetKey && OFFICE_CONNECTOR_PRESETS[presetKey] ? OFFICE_CONNECTOR_PRESETS[presetKey] : null;
  const c = existing || pre || {
    slug: "", name: "", summary: "", kind: "mcp", preset: "custom", auth_mode: "shared",
    transport: "streamable_http", endpoint_url: "", command: "", args: [], env_keys: [], department_id: "", enabled: true
  };
  formDialog(existing ? L("编辑办公连接器 / MCP", "Edit office tool or MCP") : L("新增办公连接器 / MCP", "Add office tool or MCP"), `
    <div class="grid2">
      <label class="field">${e(L("连接器名称", "Connector name"))}<input name="name" required maxlength="128" value="${e(c.name)}" placeholder="${e(L("例如：钉钉办公 CLI (dws)", "e.g. DingTalk CLI (dws)"))}"></label>
      <label class="field">${e(isTech() ? L("英文标识 (slug)", "Slug") : L("英文简称", "Short name in English"))}<input name="slug" required maxlength="64" value="${e(c.slug)}" placeholder="dingtalk-cli"></label>
    </div>
    <div class="grid3">
      <label class="field">${e(L("连接器类型", "Connector type"))}<select name="kind">
        <option value="cli_tool" ${c.kind === "cli_tool" ? "selected" : ""}>${e(L("办公 CLI 工具 (cli_tool)", "Office CLI"))}</option>
        <option value="mcp" ${c.kind !== "cli_tool" ? "selected" : ""}>${e(L("MCP 服务 (mcp)", "MCP server"))}</option>
      </select></label>
      <label class="field">${e(L("授权方式", "Authorization"))}<select name="auth_mode">
        <option value="per_user" ${c.auth_mode === "per_user" ? "selected" : ""}>${e(L("员工个人授权 (per_user)", "Per user"))}</option>
        <option value="shared" ${c.auth_mode !== "per_user" ? "selected" : ""}>${e(L("团队共享凭证 (shared)", "Shared credentials"))}</option>
      </select></label>
      <label class="field">${e(L("预设模板", "Preset"))}<select name="preset">
        ${[
          ["custom", L("自定义", "Custom")], ["dingtalk_cli", L("钉钉 CLI", "DingTalk CLI")], ["feishu_cli", L("飞书 CLI", "Feishu CLI")],
          ["wecom_cli", L("企微 CLI", "WeCom CLI")], ["github_mcp", "GitHub MCP"]
        ].map(([v, l]) => `<option value="${e(v)}" ${(c.preset || "custom") === v ? "selected" : ""}>${e(l)}</option>`).join("")}
      </select></label>
    </div>
    <label class="field">${e(L("用途说明", "Description"))}<input name="summary" maxlength="500" value="${e(c.summary || "")}" placeholder="${e(L("说明可按授权访问的办公文档、表格或系统范围", "Describe which documents, spreadsheets or systems this tool can access"))}"></label>
    <div class="grid2">
      <label class="field">${e(L("传输协议", "Transport"))}<select name="transport">${[
        ["streamable_http", L("Streamable HTTP（推荐远程 MCP）", "Streamable HTTP (recommended for remote MCP)")],
        ["sse", L("SSE 远程 MCP", "Remote MCP via SSE")],
        ["stdio", L("本地命令行 stdio / CLI", "Local command (stdio or CLI)")]
      ].map(([v, l]) => `<option value="${e(v)}" ${c.transport === v ? "selected" : ""}>${e(l)}</option>`).join("")}</select></label>
      <label class="field">${e(L("可见范围", "Visibility"))}<select name="department_id"><option value="">${e(L("全团队可见", "Entire team"))}</option>${state.departments.map(d => `<option value="${e(d.id)}" ${c.department_id === d.id ? "selected" : ""}>${e(d.name)}</option>`).join("")}</select></label>
    </div>
    <label class="field">${e(L("远程 MCP 地址（HTTP / SSE 必填）", "Remote MCP URL (required for HTTP or SSE)"))}<input name="endpoint_url" maxlength="500" value="${e(c.endpoint_url || "")}" placeholder="https://mcp.example.com/mcp"></label>
    <div class="grid2">
      ${isTech() || !existing && !pre ? `<label class="field">${e(L("本地命令（仅 stdio / CLI，如 dws、lark-cli、wecom-cli、npx）", "Local command (stdio or CLI only, e.g. dws, lark-cli, wecom-cli, npx)"))}<input name="command" maxlength="256" value="${e(c.command || "")}"></label>` : ""}
      ${isTech() || !existing && !pre ? `<label class="field">${e(L("命令参数（逗号分隔，仅 stdio）", "Arguments (comma-separated, stdio only)"))}<input name="args_csv" maxlength="1000" value="${e((c.args || []).join(", "))}" placeholder="-y, @company/mcp-server"></label>` : ""}
    </div>
    ${isTech() ? `<label class="field">${e(L("环境变量名称（逗号分隔）", "Environment variable names (comma-separated)"))}<input name="env_keys_csv" maxlength="1000" value="${e((c.env_keys || []).join(", "))}" placeholder="GITHUB_TOKEN, DINGTALK_TOKEN"></label>` : ""}
    ${isTech() ? `<label class="field">${e(L("授权请求头 JSON（选填，留空保持原加密配置）", "Authorization headers as JSON (optional, leave blank to keep encrypted settings)"))}<input name="headers_json" type="password" autocomplete="new-password" placeholder="${e(c.has_headers ? L("已配置加密请求头", "Encrypted headers configured") : '{"Authorization":"Bearer ..."}')}"></label>` : ""}
    <label class="inline"><input type="checkbox" name="enabled" ${c.enabled !== false ? "checked" : ""}> ${e(L("启用此连接器", "Enable this connector"))}</label>`,
    existing ? L("保存修改", "Save changes") : L("创建连接器", "Create connector"), async fields => {
      const payload = {
        slug: fields.slug.trim(),
        name: fields.name.trim(),
        summary: fields.summary.trim(),
        kind: fields.kind || "mcp",
        preset: fields.preset || "custom",
        auth_mode: fields.auth_mode || "shared",
        transport: fields.transport,
        endpoint_url: fields.endpoint_url.trim(),
        command: (fields.command ?? c.command ?? "").trim(),
        args: fields.args_csv == null ? c.args || [] : fields.args_csv ? fields.args_csv.split(/[,，]/).map(x => x.trim()).filter(Boolean) : [],
        env_keys: fields.env_keys_csv == null ? c.env_keys || [] : fields.env_keys_csv ? fields.env_keys_csv.split(/[,，]/).map(x => x.trim()).filter(Boolean) : [],
        department_id: fields.department_id || "",
        enabled: Boolean(dialog.querySelector('input[name="enabled"]')?.checked)
      };
      if (fields.headers_json && fields.headers_json.trim()) payload.headers = JSON.parse(fields.headers_json);
      if (existing) await send(`${connectorsPath}/${encodeURIComponent(existing.id)}`, payload, "PATCH");
      else await send(connectorsPath, payload, "POST");
      await done(existing ? L("连接器已更新", "Connector updated") : L("连接器已创建", "Connector created"));
    });
}

async function editModelGrant(path, optionsPath, title, scope) {
  const [grant, {items}] = await Promise.all([api(path), api(optionsPath)]);
  if (!items.length) {
    showDialog(title, empty(L("暂无可授权的模型。", "No models available to grant.")));
    return;
  }
  const labels = items.map(model => `<label class="model-choice"><input type="checkbox" name="model" value="${e(model.id)}"
    ${grant.allowed_model_ids.includes(model.id) ? "checked" : ""}><span>${modelLabel(model)}
    <small>${e(model.certification_state === "paused" ? L("计量暂停", "Metering paused") : (scope === "member" || scope === "department") && !model.enabled ? L("全局未勾选", "Disabled globally") : L("可用", "Available"))}</small></span></label>`).join("");
  formDialog(title, `<fieldset class="model-checklist"><legend>${e(L("允许使用的模型", "Allowed models"))}</legend>${labels}</fieldset>${reasonInput(L("调整模型授权", "Change model permissions"), false)}`,
    L("保存授权", "Save access"), async () => {
      const fd = new FormData(dialog.querySelector("form"));
      await api(path, {method: "PATCH", headers: {"If-Match": `"${grant.version || 1}"`}, data: {allowed_model_ids: fd.getAll("model"), reason: fd.get("reason") || L("调整模型授权", "Change model permissions")}});
      await done(L("模型权限已更新", "Model access updated"));
    });
}

async function testModelChannelAction(id) {
  message(L("正在测试模型渠道连通性…", "Testing channel connection…"));
  const res = await send(`${modelChannelsPath}/${encodeURIComponent(id)}/test`, {});
  reportProbeResult(res);
}

async function showInviteLink(id) {
  const invite = await api(`/api/v1/tenant/members/invitations/${encodeURIComponent(id)}/link`);
  showDialog(L("成员专属邀请链接", "Personal invitation link"), `<p>${e(L("请将下方一次性链接发给受邀成员（7 天有效），成员设置登录口令即可启用账号。", "Send this single-use link to the new member. They have seven days to set a password and activate their account."))}</p>
    <label class="field">${e(L("邀请链接", "Invitation link"))}<textarea id="member-invitation-link" class="mono" readonly rows="2">${e(invite.invitation_url)}</textarea></label>
    <div class="actions console-section">${button(L("复制邀请链接", "Copy invitation link"), "copy-invite", "", "primary")}</div>`);
}

function showMemberImportPreview(preview) {
  const labels = {valid: L("可导入", "Ready to import"), already_exists: L("已有成员", "Existing member"), invalid: L("无效", "Invalid")};
  const errMsgs = {
    INVALID_EMAIL: L("邮箱格式无效", "Invalid email address"), INVALID_DISPLAY_NAME: L("姓名缺失或过长", "Missing or overly long name"), INVALID_ROLES: L("角色无效", "Invalid role"),
    INVALID_DEPARTMENT: L("部门无效", "Invalid department"), DEPARTMENT_NOT_FOUND: L("部门不存在", "Unknown department"),
    DUPLICATE_IMPORT_EMAIL: L("名单中有重复邮箱", "Duplicate email in file"), MEMBER_ALREADY_EXISTS: L("工作区已有该邮箱", "Email already in workspace")
  };
  const rows = preview.rows.map(row => [e(row.row), e(row.email), e(labels[row.result] || row.result), e(errMsgs[row.error_code] || "—")]);
  const body = `<p>${e(L("校验完成：可导入", "Ready to import"))} <strong>${e(preview.valid_count)}</strong> ${e(L("人，冲突或无效", " valid, conflicting or invalid"))} <strong>${e(preview.conflict_count)}</strong> ${e(L("人。", " rows."))}</p>
    ${table([L("行号", "Row"), L("邮箱", "Email"), L("结果", "Result"), L("说明", "Notes")], rows, L("名单为空", "Empty file"))}`;
  if (!preview.valid_count) {
    showDialog(L("成员名单导入预览", "Preview member import"), body);
    return;
  }
  formDialog(L("成员名单导入预览", "Preview member import"), body + (preview.conflict_count
    ? `<label class="inline"><input type="checkbox" name="skip" required> ${e(L("跳过冲突与无效记录", "Skip conflicts and invalid entries"))}</label>` : ""), L("确认批量导入", "Import members"), async values => {
      const result = await send("/api/v1/tenant/members/imports", {preview_id: preview.id, skip_conflicts: values.skip === "on"});
      await done(`${e(L("已创建", "Created"))} ${result.created} ${e(L("条待激活邀请（跳过", " pending invitations (skipped"))} ${result.skipped} ${e(L("行）。", " rows)."))}`);
    });
}

function switchMembership() {
  const options = state.me.other_memberships || [];
  formDialog(L("切换工作区", "Switch workspace"), `<label class="field">${e(L("选择工作区", "Choose workspace"))}<select name="tenant_id" required>${options.map(item =>
    `<option value="${e(item.tenant_id)}">${e(item.tenant_name)} · ${e(statusNames[item.role] || item.role)}</option>`).join("")}</select></label>`,
    L("切换", "Switch"), async values => {
      await send("/api/v1/me/switch-tenant", values);
      state.page = "home";
      history.replaceState(null, "", location.pathname + "#home");
      await done(L("已切换工作区", "Workspace switched"));
    });
}

/* ============================================================================
 * Authentication & Login Flow
 * ============================================================================ */

function inviteCode() { return new URLSearchParams(location.hash.slice(1)).get("invite"); }
function authorizeID() {
  const id = new URLSearchParams(location.search).get("authorize");
  return /^[a-f0-9]{8}-(?:[a-f0-9]{4}-){3}[a-f0-9]{12}$/.test(id || "") ? id : "";
}

function authorizationCard(request) {
  const labels = {
    "profile:read": L("查看本人身份", "View my profile"),
    "skills:read": L("搜索与安装技能", "Search and install skills"),
    "skills:write": L("上传技能", "Upload skills"),
    "budget:read": L("查看预算", "View budget"),
    "usage:read": L("查看用量", "View usage"),
    "connectors:read": L("查看办公工具", "View work tools"),
    "gateway:invoke": L("调用模型与 MCP", "Use models and MCP"),
    "ops:read": L("查看运维状态", "View operations status")
  };
  const scopes = request.scopes?.length ? request.scopes.map(s => labels[s] || s)
    : [L("当前角色的全部权限", "Full access for your role")];
  const blocked = request.scopes_allowed === false;
  return `<form id="authorize-client" class="stack" data-id="${e(request.authorization_id)}">
    <div><strong>${e(request.client_name || request.device_alias)}</strong> · ${e(request.os)} / ${e(request.arch)}</div>
    <div class="muted">${e(state.me.tenant_name)} · ${e(state.me.display_name)}</div>
    <div>${e(L("请求的权限", "Requested permissions"))}<ul>${scopes.map(s => `<li>${e(s)}</li>`).join("")}</ul></div>
    ${blocked ? `<div class="callout warn" role="alert">${e(L("请求的权限超出当前角色，请联系企业管理员。", "These permissions exceed your role. Contact your administrator."))}</div>` : ""}
    <div class="muted">${e(L("有效期至 ", "Expires "))}<time datetime="${e(request.expires_at)}">${e(date(request.expires_at))}</time></div>
    <label class="field">${e(L("请输入客户端显示的 8 位验证码", "Enter the 8-character code shown in your client"))}
      <input name="user_code" required minlength="8" maxlength="8" autocapitalize="characters" autocomplete="off" spellcheck="false"></label>
    <div class="row"><button type="submit" class="btn primary" value="approve"${blocked ? " disabled" : ""}>${e(L("授权", "Approve"))}</button>
      <button type="submit" class="btn" value="deny">${e(L("拒绝", "Deny"))}</button></div>
    <a href="/#home">${e(L("返回工作台", "Back to workbench"))}</a>
  </form>`;
}

async function renderAuthorization(id, run) {
  const title = L("确认客户端登录", "Confirm client sign-in");
  try {
    const request = await api("/api/v1/device-authorizations/" + encodeURIComponent(id));
    if (revision === run) loginShell(title, authorizationCard(request));
  } catch (error) {
    if (revision !== run) return;
    if (error.status === 401) {
      state.me = null;
      return renderLogin();
    }
    loginShell(title, `<p>${e(error.status === 404 ? L("申请已失效，请从客户端重新登录。", "Request expired. Sign in again from the client.") : errorAdvice(error)[0])}</p>
      <a href="/#home">${e(L("返回工作台", "Back to workbench"))}</a>`);
  }
}
const oidcReturnKey = "yue-oidc-return";
const loginIssues = () => new Map([
  ["invite-account", L("此账号与邀请不匹配，请使用受邀邮箱对应的账号。", "Sign in using the email address that received this invitation.")],
  ["invite-unavailable", L("邀请已过期或已使用。若已加入工作区可直接登录。", "This invitation has expired or was used. Sign in if you already joined.")],
  ["verified-email", L("身份服务未返回已验证邮箱，请联系管理员。", "No verified email from your identity provider. Contact your admin.")],
  ["account", L("此账号暂无访问权限，请联系管理员。", "This account has no access. Contact your admin.")],
  ["rate-limit", L("登录过于频繁，请稍后重试。", "Too many sign-in attempts. Try again later.")],
  ["retry", L("本次登录未完成，请重新尝试。", "Sign-in failed. Try again.")]
]);

function recoverOIDCReturn() {
  const url = new URL(location.href);
  const issue = url.searchParams.get("login-error");
  let pending;
  try {
    const saved = sessionStorage.getItem(oidcReturnKey);
    sessionStorage.removeItem(oidcReturnKey);
    pending = JSON.parse(saved);
  } catch {}
  if (!loginIssues().has(issue)) return;
  const code = url.searchParams.get("login-code");
  const trace = url.searchParams.get("login-trace");
  state.loginIssue = {
    kind: issue,
    code: /^[A-Z0-9_]{1,64}$/.test(code || "") ? code : "",
    trace: /^[a-f0-9-]{36}$/.test(trace || "") ? trace : ""
  };
  for (const k of ["login-error", "login-code", "login-trace"]) url.searchParams.delete(k);
  if (pending?.expires > Date.now() && pending.invite && issue !== "invite-unavailable") {
    url.hash = "invite=" + encodeURIComponent(pending.invite);
  }
  history.replaceState(null, "", url.pathname + url.search + url.hash);
}

async function beginOIDC(invite = "") {
  const result = await send("/auth/oidc/start", {invite, authorization_id: authorizeID() || "", select_account: Boolean(state.loginIssue)});
  if (new URL(result.authorization_url).protocol !== "https:") throw new Error(L("身份服务地址无效", "Invalid identity provider URL"));
  try { sessionStorage.setItem(oidcReturnKey, JSON.stringify({invite, expires: Date.now() + 10 * 60 * 1000})); } catch {}
  location.assign(result.authorization_url);
}

function branding() {
  const brand = currentBrandName();
  const sub = isCommunityEdition() ? "OPEN AI GATEWAY" : "YUE WORKBENCH";
  return `<a class="brand" href="#home"><img src="/mark.svg" alt=""><span>${e(brand)}<span class="brand-sub">${e(sub)}</span></span></a>`;
}

function loginShell(title, body) {
  document.title = currentBrandName();
  app.innerHTML = `<div class="login">
    <section class="login-brand">
      ${branding()}
      <div>
        <h1>${e(L("统一 AI 模型网关与团队技能工作台", "One AI gateway for your team's models and skills"))}</h1>
        <p>${e(L("自由接入多模型源、透明计量 Token 与缓存命中率、六大 AI 客户端一键配置与共享技能中心。", "Connect providers, track token usage and cache hits, and share workflows across six AI clients."))}</p>
        <div class="login-highlights">
          <div class="login-highlight"><span>⚡</span><span>${e(L("30 秒一键配置 Codex / Claude Code / Cursor / Cherry Studio", "Set up Codex, Claude Code, Cursor or Cherry Studio in 30 seconds"))}</span></div>
          <div class="login-highlight"><span>◈</span><span>${e(L("中文零门槛上传与共享技能，1 秒安装直达 Codex", "Share a workflow and install it in Codex in one click"))}</span></div>
          <div class="login-highlight"><span>◉</span><span>${e(L("实时查看线路健康、自动切换记录与用量趋势", "Monitor lines, automatic failover and usage in real time"))}</span></div>
        </div>
      </div>
      <small>${e(portalSubBrandText())}</small>
    </section>
    <main class="login-box"><section class="panel"><div class="row"><h2>${e(title)}</h2>${button(L("EN", "中文"), "toggle-lang", "", "sm login-lang-btn")}</div>${body}</section></main>
  </div>`;
}

function renderLogin() {
  ++revision;
  if (dialog.open) dialog.close();
  state.auditPages = [""];
  const invite = inviteCode();
  const {kind, code, trace} = state.loginIssue || {};
  const issue = kind === "invite-account" && !invite
    ? L("请重新打开管理员发来的邀请链接，再使用受邀邮箱登录。", "Reopen your invitation and sign in with the invited email.")
    : loginIssues().get(kind);
  const title = invite || kind === "invite-account" || kind === "invite-unavailable" ? L("激活工作台账号", "Activate account") : L("登录工作台", "Sign in");
  const back = invite || issue ? button(L("返回登录", "Back to sign-in"), "login-cancel") : "";

  if (state.auth?.oidc) {
    const ref = [code, trace && L("追踪号 ", "Trace ") + trace].filter(Boolean).join(" · ");
    loginShell(title, `${issue ? `<div class="callout warn" role="alert"><span>${e(issue)}</span>${isTech() && ref ? `<small>${e(ref)}</small>` : ""}</div>`
      : `<p class="muted">${e(invite ? L("请使用受邀账号完成激活。", "Use the invited account to activate access.") : L("使用单点登录进入工作台。", "Sign in with single sign-on."))}</p>`}
      <div class="stack">${button(L("使用单点登录", "Single sign-on"), "oidc-start", "", "primary")}${back}</div>`);
    return;
  }

  const minLen = Number(state.auth?.min_code_length || (isSelfHosted() ? 8 : 18));
  const fields = invite
    ? `${isSelfHosted() ? `<label class="field">${e(L("简短账号 / 用户名（选填，如 alice）", "Username (optional, e.g. alice)"))}<input type="text" name="username" autocomplete="username" maxlength="64" placeholder="${e(L("例如 alice", "e.g. alice"))}"></label>` : ""}
       <label class="field">${e(L("设置登录密码（至少", "Set a password (at least"))} ${e(minLen)} ${e(L("位）", "characters)"))}<input type="password" id="login-code-input" name="code" autocomplete="new-password" required minlength="${e(minLen)}" maxlength="256"></label>
       ${isSelfHosted() ? button(L("生成随机安全密码并复制", "Generate and copy password"), "generate-invite-passcode") : ""}`
    : `<label class="field">${e(L("账号 / 用户名 / 邮箱", "Account, username or email"))}<input type="text" name="account" autocomplete="username" maxlength="254" placeholder="${e(L("例如 admin、alice 或 name@example.com", "e.g. admin, alice or name@example.com"))}"></label>
       <label class="field">${e(L("密码 / 登录码", "Password or sign-in code"))}<input type="password" id="login-code-input" name="code" autocomplete="current-password" required minlength="${e(minLen)}" maxlength="256"></label>`;

  loginShell(title, `<p class="muted">${invite ? `${e(L("设置至少", "Choose a password of at least"))} ${minLen} ${e(L("位登录密码以激活账号（链接仅限一次使用）。", "characters to activate your account. This link works once."))}` : L("输入账号与密码进入工作台。", "Enter your account and password.")}</p>
    <form id="login" class="stack">${fields}<button type="submit" class="btn primary">${e(title)}</button>${back}</form>`);

  document.querySelector("#login").addEventListener("submit", async event => {
    event.preventDefault();
    dismissToast();
    const submitBtn = event.currentTarget.querySelector('button[type="submit"]');
    submitBtn.disabled = true;
    try {
      const fd = new FormData(event.currentTarget);
      const pass = fd.get("code");
      if (invite) await submitAcceptInvite(invite, pass, fd.get("username") || "");
      else await submitPortalLogin(fd.get("account") || "", pass);
      if (invite) history.replaceState(null, "", location.pathname + location.search + "#home");
      dismissToast();
      await initialize();
    } catch (error) {
      message(error, true);
    } finally {
      submitBtn.disabled = false;
    }
  });
}

async function tenantChoice() {
  try {
    const data = await api("/auth/oidc/tenants");
    if (!data.items.length) throw new Error(L("没有可用的工作区成员关系，请重新登录", "No active workspace memberships. Sign in again."));
    loginShell(L("选择工作区", "Choose workspace"), `<form id="tenant-choice" class="stack"><label class="field">${e(L("当前工作区", "Current workspace"))}<select name="tenant_id" required>${data.items.map(item =>
      `<option value="${e(item.tenant_id)}">${e(item.tenant_name)} · ${e(statusNames[item.role] || item.role)}</option>`).join("")}</select></label>
      <button type="submit" class="btn primary">${e(L("进入工作台", "Open workbench"))}</button></form>`);
    document.querySelector("#tenant-choice").addEventListener("submit", async event => {
      event.preventDefault();
      dismissToast();
      const btn = event.submitter;
      btn.disabled = true;
      try {
        const result = await send("/auth/oidc/tenants", {tenant_id: new FormData(event.currentTarget).get("tenant_id")});
        location.replace(result.return_to);
      } catch (err) { message(err, true); }
      finally { btn.disabled = false; }
    });
  } catch (err) {
    history.replaceState(null, "", location.pathname);
    renderLogin();
    message(err, true);
  }
}

/* ============================================================================
 * Role-Aware 4+5 App Shell & Router
 * ============================================================================ */

function allowedAdminPagesForRole() {
  const role = currentRole();
  return ADMIN_PAGES.filter(([, , , , roles]) => roles.includes(role));
}

function defaultAdminPageForRole() {
  const allowed = allowedAdminPagesForRole();
  return allowed[0]?.[0] || "home";
}

function renderPairHelper() {
  if (state.paired) {
    const account = [state.paired.user_name, state.paired.tenant_name].filter(Boolean).join(" · ");
    return panel(L("已连接 ✓ 可以回到本地助手了", "Connected ✓ Return to the helper"),
      account ? `<small class="muted">${e(L("已登录：", "Signed in as ") + account)}</small>` : "");
  }
  return panel(L("把这台电脑上的本地助手连接到你的账号？", "Connect the helper on this computer to your account?"),
    `<div class="actions">${button(L("确认连接", "Confirm connection"), "confirm-pair-helper", "", "primary")}
    <a href="#home" class="btn">${e(L("取消", "Cancel"))}</a></div>`);
}

async function confirmPairHelper() {
  const route = location.hash;
  const code = new URLSearchParams(route.slice(route.indexOf("?") + 1)).get("code");
  if (state.pairing || state.page !== "pair-helper") return;
  if (!/^[A-Z2-9]{8}$/.test(code || "")) throw Object.assign(new Error(), {code: "PAIR_EXPIRED"});
  state.pairing = true;
  try {
    const now = new Date();
    const day = [now.getFullYear(), String(now.getMonth() + 1).padStart(2, "0"), String(now.getDate()).padStart(2, "0")].join("-");
    const key = await send("/api/v1/me/api-keys", {
      name: L("本地助手 · ", "Local helper · ") + day, expires_in_days: 90, allowed_models: []
    });
    let paired;
    try {
      if (!key.token || !key.id || location.hash !== route) throw Object.assign(new Error(), {code: "INVALID_REQUEST"});
      const {res, data} = await fetchBridgeJSON("/bridge/pair", {
        method: "POST", headers: {"Content-Type": "application/json"},
        body: JSON.stringify({code, api_key: key.token})
      }, 10000);
      if (!res.ok || !data?.ok) {
        throw Object.assign(new Error(), {code: data?.code || "PAIR_CONNECT_FAILED", status: res.status});
      }
      paired = {user_name: data.user_name, tenant_name: data.tenant_name};
    } catch (err) {
      err.bridge = "pair";
      try {
        if (key.id) await send("/api/v1/me/api-keys/" + encodeURIComponent(key.id), {}, "DELETE");
      } catch {
        err.cleanupHint = L("请到密钥与用量吊销刚创建的本地助手密钥，再重试。", "Revoke the new helper key in Keys & Usage before retrying.");
      }
      throw err;
    }
    if (location.hash === route) {
      dismissToast();
      history.replaceState(null, "", "#pair-helper");
      state.paired = paired;
      await render();
    }
  } finally {
    state.pairing = false;
  }
}

function resolvePageFromHash() {
  const [raw, ...parts] = location.hash.slice(1).split("?");
  const query = parts.join("?");
  const params = new URLSearchParams(query);
  const tab = params.get("tab");
  state.installSlug = raw === "skills" ? params.get("install") : null;
  if (raw !== "pair-helper" || query) state.paired = false;
  if (raw === "pair-helper") return raw;
  state.pendingHashAction = raw === "keys" && params.get("action") === "request-budget" ? "request-budget" : "";
  const allowedAdmin = new Set(allowedAdminPagesForRole().map(([id]) => id));
  const aliases = {
    "ops": () => "admin-ops",
    "model-access": () => "admin-channels",
    "connectors": () => { if (allowedAdmin.has("admin-skills")) { consoleState().adminSkillsTab = "mcp"; return "admin-skills"; } state.skillStoreTab = "mcp"; return "skills"; },
    "admin": () => { consoleState().membersTab = "members"; return "admin-members"; },
    "org": () => { consoleState().membersTab = "departments"; return "admin-members"; },
    "admin-billing": () => { consoleState().usageTab = "overview"; return "admin-usage"; },
    "audit": () => { consoleState().usageTab = "alerts"; return "admin-usage"; },
    "usage": () => allowedAdmin.has("admin-usage") ? (consoleState().usageTab = "billing", "admin-usage") : "keys",
    "budget": () => "keys",
    "models": () => "home",
    "help": () => "home"
  };
  let target = Object.hasOwn(aliases, raw) ? aliases[raw]() : raw;
  if (!ALL_PAGES.some(([id]) => id === target)) target = "home";
  if (ADMIN_PAGE_IDS.has(target) && !allowedAdmin.has(target)) {
    target = allowedAdmin.size > 0 ? defaultAdminPageForRole() : "home";
  }
  const view = consoleState();
  if (target === raw && tab) {
    if (target === "admin-members" && ["requests", "onboarding", "members", "departments", "invites"].includes(tab)) view.membersTab = tab;
    if (target === "admin-usage" && ["members", "overview", "billing", "roi", "alerts"].includes(tab)) view.usageTab = tab;
    if (target === "admin-skills" && ["skills", "mcp"].includes(tab)) view.adminSkillsTab = tab;
    if (target === "skills" && ["skills", "upload", "downloads", "mcp"].includes(tab)) state.skillStoreTab = tab;
  }
  if (state.installSlug !== null) state.skillStoreTab = "skills";
  if (isDeptAdmin()) {
    if (["departments", "invites"].includes(view.membersTab)) view.membersTab = "members";
    if (view.usageTab === "alerts") view.usageTab = "overview";
    view.adminSkillsTab = "skills";
  }
  return target;
}

function switchPortalTab(tab) {
  dismissToast();
  history.replaceState(history.state, "", `#${state.page}?tab=${encodeURIComponent(tab)}`);
  return render();
}

function renderNavLinks(items) {
  return items.map(([id, icon, labelKey]) => {
    const badge = id === "admin-members" && Number(state.pendingBudgetRequests || 0) > 0
      ? `<span class="nav-badge-danger" title="${e(L("待审批提额申请", "Pending budget requests"))}">${e(adminNumber(state.pendingBudgetRequests))}</span>`
      : "";
    return `<a href="#${e(id)}" ${state.page === id ? 'aria-current="page"' : ""}><span aria-hidden="true" class="icon">${e(icon)}</span><span>${e(t(labelKey))}</span>${badge}</a>`;
  }).join("");
}

function shell(body, heading, subtitle, actions = "") {
  const allowedAdmin = allowedAdminPagesForRole();
  const hasConsole = allowedAdmin.length > 0;
  const inAdminMode = hasConsole && ADMIN_PAGE_IDS.has(state.page);
  const navItems = inAdminMode ? allowedAdmin : EMPLOYEE_PAGES;
  const navHTML = renderNavLinks(navItems);
  const entryAdminHash = defaultAdminPageForRole();

  document.title = `${heading} · ${currentBrandName()}`;

  // ONE clean mode switcher in sidebar footer (eliminates 3x duplication)
  const modeSwitchSidebar = hasConsole
    ? (inAdminMode
      ? `<a class="nav-switch" href="#home">${e(t("app.switchToUser"))}</a>`
      : `<a class="nav-switch" href="#${e(entryAdminHash)}">${e(t("app.switchToAdmin"))}</a>`)
    : "";

  const isDark = getTheme() === "dark";
  const langLabel = L("中文", "EN");
  const curLabel = getCurrency() === "USD" ? "$ USD" : "¥ CNY";
  const edBadge = isCommunityEdition() ? t("app.edition.community") : t("app.edition.enterprise");

  const topPrefs = `<div class="top-prefs">
    <button type="button" class="pref-btn" data-action="toggle-view-mode" title="${e(isTech() ? L("切换到简洁模式，只看日常操作", "Switch to Simple for everyday tasks") : L("切换到技术排查，查看配置和错误详情", "Switch to Diagnostics for settings and error details"))}">${e(isTech() ? L("技术排查", "Diagnostics") : L("简洁模式", "Simple"))}</button>
    <button type="button" class="pref-btn" data-action="toggle-theme" title="${e(t("app.themeTitle"))}" aria-label="${e(t("app.themeTitle"))}">${isDark ? "☀" : "☾"} <span>${isDark ? e(t("app.themeLight")) : e(t("app.themeDark"))}</span></button>
    <button type="button" class="pref-btn" data-action="toggle-lang" title="${e(t("app.langTitle"))}">${e(langLabel)}</button>
    <button type="button" class="pref-btn" data-action="toggle-currency" title="${e(t("app.currencyTitle"))}">${e(curLabel)}</button>
  </div>`;

  const initialChar = Array.from(state.me?.display_name || "Y")[0];
  const account = `<details class="account">
    <summary aria-label="${e(state.me.display_name)}${e(L("的账户菜单", " account menu"))}">
      <span class="avatar" aria-hidden="true">${e(initialChar)}</span>
      <span class="account-name">${e(state.me.display_name)}</span>
    </summary>
    <div class="account-menu">
      <div class="account-role"><strong>${e(state.me.display_name)}</strong><br>${e(roleLabel(state.me.role))}</div>
      ${state.me.other_memberships?.length ? button(t("app.switchTenant"), "switch-tenant") : ""}
      ${button(t("app.logout"), "logout")}
    </div>
  </details>`;

  app.innerHTML = `<div class="shell">
    <a class="skip-link" href="#main" data-action="skip-main">${e(L("跳到主要内容", "Skip to content"))}</a>
    <aside class="side">
      ${branding()}
      <div class="mode-pill"><span><i class="mode-pill-dot" aria-hidden="true"></i>${inAdminMode ? e(t("app.console")) : e(t("app.workspace"))}</span></div>
      <nav class="nav" aria-label="${e(inAdminMode ? L("管理与运维导航", "Administration navigation") : L("工作台导航", "Workspace navigation"))}">${navHTML}</nav>
      <div class="side-foot">
        ${modeSwitchSidebar}
        <div class="side-meta">${e(state.me.tenant_name)}</div>
      </div>
    </aside>
    <div class="workspace">
      <header class="top">
        <details class="mobile-nav">
          <summary aria-label="${e(L("打开导航菜单", "Open menu"))}">☰</summary>
          <nav class="nav" aria-label="${e(L("移动导航", "Mobile navigation"))}">${navHTML}${modeSwitchSidebar}</nav>
        </details>
        <div class="top-context">
          <strong>${e(state.me.tenant_name)}</strong>
          <span class="context-badge${inAdminMode ? " admin" : ""}">${inAdminMode ? e(t("app.console")) : e(t("app.workspace"))}</span>
          <span class="edition-badge${isCommunityEdition() ? " community" : ""}">${e(edBadge)}</span>
        </div>
        <div class="top-actions">${topPrefs}${account}</div>
      </header>
      <main id="main" tabindex="-1" class="main">
        <header class="hero">
          <div><h1>${e(heading)}</h1><p>${e(subtitle)}</p></div>
          <div class="hero-actions">${actions}</div>
        </header>
        ${body}
      </main>
    </div>
  </div>`;
}

let revision = 0;
let helperCheck;

function waitForHelper(run) {
  const skills = state.page === "skills" && state.skillStoreTab !== "upload";
  if ((!skills && state.page !== "home") || (state.localBridge && !state.localBridge.pair_pending && state.localBridge.logged_in !== false)) return;
  helperCheck = setTimeout(async () => {
    if (run !== revision || !state.me) return;
    if (document.hidden || dialog.open || document.querySelector(".skill-filters[open], #main form:focus-within")) {
      waitForHelper(run);
      return;
    }
    const previous = state.localBridge;
    const current = await probeLocalAgentBridge();
    if (revision !== run) return;
    if (current && (!previous || current.logged_in !== previous.logged_in || current.pair_pending !== previous.pair_pending)) {
      await render();
    } else waitForHelper(run);
  }, 8000);
}

async function render() {
  clearTimeout(helperCheck);
  const run = ++revision;
  const authorization = authorizeID();
  if (state.me && authorization) return renderAuthorization(authorization, run);
  state.page = resolvePageFromHash();
  const pageDef = ALL_PAGES.find(([id]) => id === state.page) || EMPLOYEE_PAGES[0];
  const pairing = state.page === "pair-helper";
  const heading = pairing ? L("连接本地助手", "Connect local helper") : t(pageDef[2]);
  const subtitle = pairing ? state.me.display_name : t(pageDef[3]);
  const busy = setTimeout(() => {
    if (revision === run) shell(empty(L("正在加载…", "Loading…")), heading, subtitle);
  }, 180);

  try {
    const views = {
      "pair-helper": renderPairHelper,
      "home": renderQuickStartHome,
      "skills": renderSkillStorePage,
      "playground": playgroundHTML,
      "keys": renderKeysAndUsagePage,
      "admin-ops": renderAdminOpsPage,
      "admin-usage": renderAdminUsagePage,
      "admin-channels": renderAdminChannelsPage,
      "admin-skills": renderAdminSkillsMCPPage,
      "admin-members": renderAdminMembersPage
    };
    if (["home", "skills"].includes(state.page) || !state.bridgeChecked) {
      await probeLocalAgentBridge();
      if (revision !== run) return;
    }
    const body = await views[state.page]();
    if (revision === run) {
      clearTimeout(busy);
      shell(body, heading, pairing ? subtitle : t(pageDef[3]), button(t("app.refresh"), "refresh", "", "sm"));
      waitForHelper(run);
      requestAnimationFrame(() => {
        if (typeof mountOpsCharts === "function") mountOpsCharts();
        if (typeof mountUsageCharts === "function") mountUsageCharts();
      });
      if (state.installSlug !== null) {
        const slug = state.installSlug;
        history.replaceState(history.state, "", "#skills?tab=skills");
        state.installSlug = null;
        await openSkillInstallLink(slug, run);
      }
      if (state.page === "keys" && state.pendingHashAction === "request-budget") {
        state.pendingHashAction = "";
        history.replaceState(history.state, "", "#keys");
        clearTimeout(busy);
        await budgetEditDialog("/api/v1/me/budget", true).catch(err => message(err, true));
      }
    }
  } catch (error) {
    if (revision !== run) return;
    if (error.status === 401) {
      message(error, true);
      state.me = null;
      return renderLogin();
    }
    message(error, true);
    shell(empty(errorAdvice(error)[0]), heading, subtitle, button(t("app.retry"), "refresh", "", "primary sm"));
  } finally {
    clearTimeout(busy);
  }
}

const loginRouteKey = "yue.loginRoute";

async function initialize() {
  try {
    if (/^#(?:pair-helper|skills)\?/.test(location.hash)) sessionStorage.setItem(loginRouteKey, location.hash);
  } catch {}
  if (!state.auth) {
    try { state.auth = await api("/auth/config"); }
    catch (error) { message(error, true); return; }
    if (state.auth.oidc) recoverOIDCReturn();
  }
  if (state.auth.oidc && new URLSearchParams(location.search).has("choose-tenant")) {
    await tenantChoice();
    return;
  }
  if (inviteCode() || state.loginIssue) {
    renderLogin();
    return;
  }
  try {
    state.me = await api("/api/v1/me");
    try {
      const route = sessionStorage.getItem(loginRouteKey);
      sessionStorage.removeItem(loginRouteKey);
      if (!authorizeID() && route && /^#(?:pair-helper|skills)\?/.test(route) && (!location.hash || location.hash === "#home")) {
        history.replaceState(null, "", route);
      }
    } catch {}
    state.bridgeChecked = false;
  } catch (error) {
    if (error.status !== 401) message(error, true);
    state.me = null;
    renderLogin();
    return;
  }

  try {
    if (authorizeID()) return await render();
    const opsAccess = isOpsOrAdmin();
    const usageAccess = opsAccess || isDeptAdmin() || currentRole() === "finance";
    const [departments, channels, analytics] = await Promise.all([
      api("/api/v1/tenant/departments").catch(() => ({items: []})),
      opsAccess ? api(modelChannelsPath).catch(() => ({items: []})) : Promise.resolve({items: []}),
      usageAccess ? api("/api/v1/tenant/usage/analytics?range=24h").catch(() => null) : Promise.resolve(null)
    ]);
    state.departments = (departments.items || []).map(d => ({...d, department_id: d.id}));
    // The directory only returns the operator's own department for Ops and Finance.
    const departmentsById = new Map(state.departments.map(d => [d.id, d]));
    for (const d of [...(analytics?.by_department || []), ...(analytics?.by_member || [])]) {
      if (d.department_id && d.department_id !== "unassigned" && !departmentsById.has(d.department_id)) {
        departmentsById.set(d.department_id, {id: d.department_id, name: d.department_name});
      }
    }
    state.usageDepartments = Array.from(departmentsById.values());
    if (opsAccess) {
      state.modelChannels = (channels.items || []).map(channelNormalized);
      state.adminChannelCount = state.modelChannels.length;
    }
    state.pendingBudgetRequests = 0;
    if (analytics?.totals?.pending_budget_requests !== undefined) {
      state.pendingBudgetRequests = Number(analytics.totals.pending_budget_requests || 0);
    }
  } catch (error) {
    message(error, true);
  }

  if (inviteCode() || state.loginIssue) return renderLogin();
  await render();
}

/* ============================================================================
 * Unified Action Dispatcher & Event Listeners (Strict CSP — ZERO inline JS)
 * ============================================================================ */

async function action(name, value) {
  if (currentRole() !== "admin" && [
    "provider-wizard-open", "provider-edit", "provider-sync-open", "provider-sync-submit", "provider-delete",
    "channel-quick-sub2api", "channel-new", "channel-add-backup", "channel-delete", "channel-discover-wizard",
    "discover-fetch", "discover-import-submit", "tenant-model-settings"
  ].includes(name)) return;
  if (["member-role", "member-dept", "member-model", "member-state", "invite", "directory-manage"].includes(name)
      && state.me?.role !== "admin" && !(name === "directory-manage" && isDeptAdmin())) return;
  switch (name) {
    case "skip-main": document.getElementById("main")?.focus(); break;
    case "close": dialog.close(); break;
    case "refresh": await initialize(); break;
    case "toggle-view-mode":
      setViewMode(isTech() ? "simple" : "tech");
      if (!dialog.open) dialog.replaceChildren();
      if (activeError) message(activeError, true);
      else dismissToast();
      await render();
      break;
    case "confirm-pair-helper": await confirmPairHelper(); break;
    case "dismiss-toast": dismissToast(); break;
    case "copy-member-reminder": await copyTextToClipboard(value); break;
    case "toggle-theme": toggleTheme(); await render(); break;
    case "toggle-lang": {
      const pg = state.playground;
      const useDefault = pg && !pg.activeSkillName && pg.systemPrompt === playgroundDefaultPrompt();
      toggleLang();
      if (activeError) message(activeError, true);
      if (useDefault) pg.systemPrompt = playgroundDefaultPrompt();
      if (state.me) await render();
      else if (state.auth?.oidc && document.getElementById("tenant-choice")) await tenantChoice();
      else if (state.auth) renderLogin();
      else await initialize();
      break;
    }
    case "toggle-currency": toggleCurrency(); await render(); break;
    case "logout":
      await send("/preview/logout");
      dismissToast();
      state.me = null;
      state.lastMintedToken = "";
      renderLogin();
      break;
    case "oidc-start": await beginOIDC(inviteCode() || ""); break;
    case "login-cancel":
      state.loginIssue = null;
      history.replaceState(null, "", location.pathname + "#home");
      await initialize();
      break;
    case "switch-tenant": switchMembership(); break;
    case "generate-invite-passcode": {
      const pass = generateRandomPasscode(14);
      const input = document.getElementById("login-code-input");
      if (input) { input.type = "text"; input.value = pass; }
      await copyTextToClipboard(pass, L("已生成安全密码并复制到剪贴板，请妥善保存", "Password generated and copied. Store it securely."));
      break;
    }

    // Clipboard
    case "copy-text": await copyTextToClipboard(value); break;
    case "copy-code-idx": {
      const snippet = copyCodeBank[Number(value)];
      if (snippet !== undefined) await copyTextToClipboard(snippet, L("配置已复制到剪贴板", "Configuration copied"));
      break;
    }
    case "copy-invite": {
      const link = document.getElementById("member-invitation-link");
      if (link) await copyTextToClipboard(link.value, L("邀请链接已复制", "Invitation link copied"));
      break;
    }

    // Home Client Setup
    case "hero-view-mode":
      state.heroViewMode = value || "agent";
      await refreshHeroClientSetup(state.heroModel);
      break;
    case "hero-client":
      state.heroClient = value || "codex";
      await refreshHeroClientSetup(state.heroModel);
      break;
    case "hero-subtab":
      state.heroSubTab = value || "commands";
      await refreshHeroClientSetup(state.heroModel);
      break;
    case "toggle-key-paste":
      state.showKeyPaste = !state.showKeyPaste;
      await refreshHeroClientSetup(state.heroModel);
      break;
    case "hero-mint-key": {
      const clientLabel = HERO_CLIENTS.find(c => c.id === state.heroClient)?.label || L("AI 客户端", "AI client");
      const created = await send("/api/v1/me/api-keys", {
        name: `${L("快速接入 (", "Quick setup (")}${clientLabel})`, expires_in_days: 90, allowed_models: []
      });
      if (created?.token) {
        state.lastMintedToken = created.token;
        savePersonalKeyLocal(created.token);
        state.showKeyPaste = false;
      }
      message(L("已生成专属 API Key 并自动填入配置！", "Personal API key generated and added to the configuration."));
      await refreshHeroClientSetup(value || state.heroModel);
      break;
    }

    // Skill Center & Office Connectors
    case "skill-store-tab": await switchPortalTab(value); break;
    case "skill-upload-mode": state.skillUploadMode = value || "simple"; await render(); break;
    case "skill-search-reset": Object.assign(staffSkillView(), {query: "", department: "", category: "", tags: "", sort: "default", risk_level: "", cursors: [""]}); await render(); break;
    case "skill-directory-next": staffSkillView().cursors.push(value); await render(); break;
    case "skill-directory-back": staffSkillView().cursors.pop(); await render(); break;
    case "open-helper-download":
      showDialog(L("打开或下载本地助手", "Open or download the helper"), helperDownload());
      location.href = "yue://open?tab=skills";
      break;
    case "skill-bridge-install": await installSkillViaBridge(value); break;
    case "skill-try-playground": {
      const all = [...(state.skills || []), ...(state.homeSkills || []), ...(state.installedSkills || []), ...(state.adminSkills || [])];
      const sk = all.find(s => s.skill_version_id === value || s.latest_version_id === value || s.slug === value);
      const readme = await api(`/api/v1/skills/${encodeURIComponent(value)}/readme`).catch(() => null);
      launchSkillInPlayground({...sk, ...readme, skill_version_id: value}, readme?.skill_md || readme?.skill_markdown || "");
      break;
    }
    case "skill-fork": await forkSkill(value); break;
    case "skill-import-git":
      if (state.page === "skills") {
        state.skillUploadMode = "git";
        await switchPortalTab("upload");
      } else showDialog(L("从 Git 仓库导入", "Import from Git"), gitImportForm());
      break;
    case "mcp-preview-all": showDialog("MCP JSON", renderCodeCard("MCP JSON", copyCodeBank[Number(value)])); break;
    case "skill-doc": await openSkillDocModal(value); break;
    case "mcp-preview-one": {
      const c = (state.employeeConnectors || []).find(x => (x.id || x.connector_id) === value);
      if (c) {
        const snippet = c.snippet || formatSingleMCPConnectorJSON(c);
        showDialog(`${L("连接器配置片段 ·", "Connector snippet ·")} ${connectorLabel(c.slug, c.name)}`, renderCodeCard(L("粘贴到 ~/.cursor/mcp.json 或客户端 MCP 导入", "Paste into ~/.cursor/mcp.json or import into your MCP client"), snippet, L("复制 JSON", "Copy JSON")));
      }
      break;
    }
    case "open-publish-skill": openPublishSkillModal(null); break;
    case "add-skill-script-row": appendSkillScriptRow(); break;
    case "admin-skills-tab": await switchPortalTab(value); break;
    case "admin-skill-new-version": await openSkillNewVersionModal(value); break;
    case "admin-skill-archive": {
      const [sid, vid] = value.split("|");
      await archiveAdminSkill(sid, vid);
      break;
    }
    case "toggle-skill-policy":
      await send("/api/v1/tenant/skill-policy", {
        allow_member_direct_publish: value === "1",
        reason: value === "1" ? L("管理员开启同事直发策略", "Enable direct member publishing") : L("管理员切换为管理员审核模式", "Require admin review")
      }, "PATCH");
      await done(value === "1" ? L("已开启同事直发策略", "Direct publishing enabled") : L("已切换为管理员审核模式", "Admin review required"));
      break;
    case "toggle-default-skill": {
      const [slug, enable] = value.split("|");
      if (enable === "1") await send(`/api/v1/tenant/default-skills/${encodeURIComponent(slug)}`, {is_default: true}, "PUT");
      else await send(`/api/v1/tenant/default-skills/${encodeURIComponent(slug)}`, {}, "DELETE");
      await done(enable === "1" ? L("已设为团队默认推荐技能", "Recommended for new members") : L("已取消默认推荐", "Default recommendation removed"));
      break;
    }
    case "admin-draft-publish": {
      const draft = state.skillDrafts?.find(d => d.skill_version_id === value);
      if (!draft || !canApproveSkillDraft(draft)) throw new Error(L("请刷新技能审核列表", "Refresh the skills awaiting review."));
      const path = `/api/v1/skill-versions/${encodeURIComponent(value)}`;
      if (draft.state === "draft") {
        await send(path + "/submit", {reason: L("管理员上架", "Admin publish")});
        draft.state = "submitted";
      }
      if (draft.state === "submitted") {
        await send(path + "/review", {decision: "approved", reason: L("管理员通过", "Admin approved")});
        draft.state = "approved";
      }
      if (draft.state !== "approved") throw new Error(L("该版本尚未通过审核", "This version has not been approved."));
      await send(path + "/publish", {reason: L("管理员上架", "Admin publish")});
      await done(L("技能已上架到团队技能中心", "Skill published to the team"));
      break;
    }
    case "skill-action": {
      const [id, step, decision] = value.split("|");
      approveDialog({submit: L("提交审核", "Submit for review"), review: L("审核技能", "Review skill"), publish: L("发布技能", "Publish skill"), revoke: L("下架技能", "Unpublish skill")}[step] || L("技能操作", "Skill action"),
        `/api/v1/skill-versions/${encodeURIComponent(id)}/${step}`, {decision: decision || ""});
      break;
    }

    // Personal Keys & Analytics
    case "open-create-api-key": await openCreateAPIKeyModal(); break;
    case "revoke-api-key":
      formDialog(L("吊销个人 API Key", "Revoke personal API key"), `<p>${e(L("吊销后使用该密钥的客户端将立即失去访问权限，无法恢复。", "Clients using this key will lose access immediately. Revocation is permanent."))}</p>`, L("确认吊销", "Revoke key"), async () => {
        await send("/api/v1/me/api-keys/" + encodeURIComponent(value), {}, "DELETE");
        if (state.lastMintedToken && getSavedPersonalKey() === state.lastMintedToken) savePersonalKeyLocal("");
        state.lastMintedToken = "";
        await done(L("该个人 API Key 已吊销", "Personal API key revoked"));
      });
      break;
    case "dismiss-minted-token":
      state.lastMintedToken = "";
      await render();
      break;
    case "clear-saved-personal-key":
      savePersonalKeyLocal("");
      state.lastMintedToken = "";
      message(L("已清除浏览器缓存的密钥", "Saved key removed from browser"));
      await render();
      break;
    case "my-usage-next": state.myUsagePages.push(value); await render(); break;
    case "my-usage-prev": state.myUsagePages.pop(); await render(); break;
    case "personal-donut-mode": {
      const [, mode] = String(value || "").split("|");
      personalAnalyticsState().donutMode = mode || "tokens";
      await render();
      break;
    }
    case "personal-trend-toggle": {
      const vis = personalAnalyticsState().trendVisible;
      if (vis.has(value) && vis.size > 1) vis.delete(value);
      else vis.add(value);
      await render();
      break;
    }

    // Playground
    case "playground-starter": {
      const item = getPlaygroundStarters()[Number(value)];
      const input = document.getElementById("playground-input");
      if (item && input) { input.value = item.prompt; input.focus(); }
      break;
    }
    case "playground-install-codex": await installSkillViaBridge(value, ["codex"]); break;
    case "playground-stop": playgroundAbortController?.abort(); break;
    case "playground-clear": {
      const pg = getPlaygroundSession();
      pg.messages = [];
      pg.totalCostMicro = 0;
      pg.totalInputTokens = 0;
      pg.totalOutputTokens = 0;
      persistPlaygroundSession();
      refreshPlaygroundDOM();
      break;
    }
    case "playground-clear-skill": {
      const pg = getPlaygroundSession();
      pg.activeSkillName = "";
      pg.activeSkillVersionId = "";
      pg.activeSkillSlug = "";
      pg.activeSkillConnectors = [];
      pg.activeSkillNeedsTools = false;
      pg.systemPrompt = playgroundDefaultPrompt();
      persistPlaygroundSession();
      await render();
      break;
    }
    case "playground-copy-code": {
      const snippet = playgroundCodeSnippets[Number(value)];
      if (snippet !== undefined) await copyTextToClipboard(snippet, L("代码已复制", "Code copied"));
      break;
    }

    // Ops Monitor (#admin-ops)
    case "ops-open-metrics": await openOpsMetrics(); break;
    case "ops-probe-one": await opsProbeOne(value); break;
    case "ops-reset-cooldown": await opsResetCooldown(value); break;
    case "ops-toggle-drain": await opsToggleDrain(value); break;
    case "ops-probe-unhealthy": await opsProbeUnhealthy(); break;
    case "ops-reset-all-circuits": await opsResetAllCircuits(); break;
    case "ops-event-filter": opsState().eventType = value || ""; await render(); break;
    case "ops-toggle-unhealthy": opsState().onlyUnhealthy = !opsState().onlyUnhealthy; await render(); break;

    // Usage Analytics & Member Inline Quota (#admin-usage)
    case "admin-usage-tab": await switchPortalTab(value); break;
    case "usage-donut-mode": {
      const [id, mode] = String(value || "").split("|");
      usageAnalyticsState().donutMode[id] = mode || "tokens";
      await render();
      break;
    }
    case "usage-trend-toggle": {
      const vis = usageAnalyticsState().trendVisible;
      if (vis.has(value) && vis.size > 1) vis.delete(value);
      else vis.add(value);
      await render();
      break;
    }
    case "quota-select-member": {
      const view = usageAnalyticsState();
      view.selectedQuotaMemberId = value;
      const members = view.lastAnalytics?.by_member || [];
      const member = members.find(m => m.member_id === value);
      const tbody = document.getElementById("member-quota-tbody");
      if (tbody) tbody.innerHTML = members.map(m => renderMemberQuotaRow(m, value)).join("");
      const host = document.getElementById("inline-quota-host");
      if (host && member) host.innerHTML = renderInlineQuotaSliderBar(member, false);
      break;
    }
    case "quota-slider-preset": {
      const v = Number(value || 0);
      const rangeEl = document.getElementById("inline-quota-range");
      if (rangeEl) {
        if (v > Number(rangeEl.max)) rangeEl.max = String(v);
        rangeEl.value = String(v);
        rangeEl.dispatchEvent(new Event("input", {bubbles: true}));
      }
      break;
    }
    case "quota-slider-save": await saveInlineMemberQuota(value); break;
    case "finops-days": usageAnalyticsState().finopsDays = Number(value); await render(); break;
    case "finops-breakdown-tab": usageAnalyticsState().finopsBreakdown = value; await render(); break;
    case "self-hosted-credit": openSelfHostedCreditDialog(); break;
    case "credit-preset": {
      const el = dialog.querySelector('[name="amount_cny"]');
      if (el) el.value = value;
      break;
    }
    case "topup":
      formDialog(L("提交充值申请", "Request a top-up"), `<label class="field">${e(L("金额（人民币元 ¥）", "Amount (CNY ¥)"))}<input name="amount" inputmode="decimal" required></label>
        <label class="field">${e(L("到账摘要", "Payment reference"))}<input name="reference" maxlength="120" required></label>`, L("提交", "Submit"), async fields => {
          await send("/api/v1/tenant/topups", {amount_micro_cny: micro(fields.amount), reference: fields.reference});
          await done(L("充值申请已提交", "Top-up requested"));
        });
      break;
    case "release-all-holds": openReleaseAllHoldsDialog(); break;
    case "usage-detail": await showUsageDetail(value); break;
    case "usage-clear": state.usageFilters = {}; state.usagePages = [""]; await render(); break;
    case "usage-next": state.usagePages.push(value); await render(); break;
    case "usage-previous": state.usagePages.pop(); await render(); break;
    case "audit-next": state.auditPages.push(value); await render(); break;
    case "audit-back": state.auditPages.pop(); await render(); break;
    case "webhook-preset": {
      const hint = WEBHOOK_PRESET_HINTS[value];
      const sel = document.getElementById("webhook-provider-select");
      const inp = document.getElementById("webhook-url-input");
      if (hint && sel) sel.value = hint.provider;
      if (hint && inp) { inp.placeholder = hint.url; inp.focus(); }
      break;
    }
    case "test-webhook-notification": await testOrgWebhookNotification(); break;

    // Providers & Model Channels (#admin-channels)
    case "provider-wizard-open": openProviderWizardModal(value || "", null); break;
    case "provider-wizard-preset": {
      const preset = UNIFIED_PROVIDER_PRESETS.find(p => p.id === value);
      const f = dialog.querySelector("#provider-step1-form");
      if (preset && f) {
        f.elements.name.value = preset.label;
        f.elements.provider_type.value = preset.id;
        f.elements.base_url.value = preset.base;
        f.elements.auth_mode.value = preset.auth;
        f.elements.source_kind.value = preset.source;
        dialog.querySelectorAll('[data-action="provider-wizard-preset"]').forEach(b => {
          b.classList.toggle("primary", b.dataset.value === value);
        });
      }
      break;
    }
    case "provider-edit": {
      const p = (state.modelProviders || []).find(x => x.id === value);
      if (p) openProviderWizardModal(p.provider_type, p);
      break;
    }
    case "provider-sync-open": await openProviderSyncModal(value); break;
    case "psync-select-mode":
      for (const m of (state.providerSyncModels || [])) {
        m._checked = value === "all" ? true : value === "matched" ? Boolean(m.matched_catalog) : false;
      }
      paintProviderSyncModelRows();
      break;
    case "provider-sync-submit": await submitProviderSyncModels(value); break;
    case "provider-delete":
      formDialog(L("删除模型供应方", "Delete model provider"), `
        <p>${e(L("删除此供应方凭证。是否同时移除其下所有绑定的模型渠道？", "Delete these credentials and optionally remove all linked channels."))}</p>
        <label class="inline"><input type="checkbox" name="delete_channels"> ${e(L("同时删除绑定的全部模型渠道", "Delete all linked model channels"))}</label>`,
        L("确认删除", "Confirm deletion"), async () => {
          const delCh = Boolean(dialog.querySelector('input[name="delete_channels"]')?.checked);
          await send(`/api/v1/tenant/model-providers/${encodeURIComponent(value)}?delete_channels=${delCh ? "true" : "false"}`, {}, "DELETE");
          await done(L("模型供应方已删除", "Model provider deleted"));
        });
      break;
    case "channel-health-filter": state.channelHealthFilter = value || "all"; await render(); break;
    case "channel-quick-sub2api": await openModelChannelDialogV080(null, null, "sub2api"); break;
    case "channel-new": await openModelChannelDialogV080(null); break;
    case "channel-edit": {
      const ch = (state.modelChannels || []).find(x => x.id === value);
      if (ch) await openModelChannelDialogV080(ch);
      break;
    }
    case "channel-add-backup": {
      const ch = (state.modelChannels || []).find(x => x.id === value);
      if (ch) await openModelChannelDialogV080(null, ch);
      break;
    }
    case "channel-toggle": await toggleModelChannelEnabled(value); break;
    case "channel-test": await testModelChannelAction(value); break;
    case "channel-probe": await runChannelPreSaveProbe(value); break;
    case "channel-delete":
      formDialog(L("删除模型渠道", "Delete channel"), `<p>${e(L("删除后该线路将立即从可用模型路由中移除。", "This route will be removed from the model pool immediately."))}</p>`, L("确认删除", "Confirm deletion"), async () => {
        await send(`${modelChannelsPath}/${encodeURIComponent(value)}`, {}, "DELETE");
        await done(L("模型渠道已删除", "Channel deleted"));
      });
      break;
    case "channel-preset": {
      const p = UNIFIED_PROVIDER_PRESETS.find(x => x.id === value);
      const f = dialog.querySelector("form");
      if (p && f) {
        f.querySelector('[name="provider_type"]').value = p.id;
        f.querySelector('[name="public_name"]').value = p.model;
        f.querySelector('[name="display_name"]').value = p.display;
        f.querySelector('[name="protocol"]').value = p.proto;
        f.querySelector('[name="upstream_base_url"]').value = p.base;
        f.querySelector('[name="upstream_model"]').value = p.upstream_model || p.model;
        f.querySelector('[name="source_kind"]').value = p.source;
        f.querySelector('[name="input_cny_per_million"]').value = p.ip;
        f.querySelector('[name="cached_input_cny_per_million"]').value = p.cp;
        f.querySelector('[name="output_cny_per_million"]').value = p.op;
        const inLim = f.querySelector('[name="input_limit"]');
        const outLim = f.querySelector('[name="output_limit"]');
        if (p.input_limit && inLim) inLim.value = p.input_limit;
        if (p.output_limit && outLim) outLim.value = p.output_limit;
        f.dataset.offIn = p.ip;
        f.dataset.offCache = p.cp;
        f.dataset.offOut = p.op;
        const bench = f.querySelector("#channel-official-bench");
        const listed = (state.pricingCatalogCache || FALLBACK_MODEL_CATALOG).some(c => c.model === p.model);
        if (bench) bench.textContent = `${listed ? L("官方基准价：输入 ¥", "List price · Input ¥") : L("当前费率基准：输入 ¥", "Current rate · Input ¥")}${p.ip} ${L("· 缓存 ¥", "· Cache ¥")}${p.cp} ${L("· 输出 ¥", "· Output ¥")}${p.op} / 1M`;
      }
      break;
    }
    case "discount-quick": {
      const [ws, rt] = value.split("|");
      const wsEl = dialog.querySelector("#calc-ws-pct");
      const rtEl = dialog.querySelector("#calc-rt-pct");
      if (wsEl && rtEl) {
        wsEl.value = ws; rtEl.value = rt;
        wsEl.dispatchEvent(new Event("input", {bubbles: true}));
      }
      break;
    }
    case "channel-discover-wizard": openChannelDiscoverWizard(); break;
    case "discover-preset": {
      const prov = dialog.querySelector("#disc-provider");
      if (prov) {
        prov.value = value;
        prov.dispatchEvent(new Event("change"));
      }
      break;
    }
    case "discover-fetch": await fetchDiscoverModelsAction(); break;
    case "discover-select-mode":
      for (const m of (state.discoveredModels || [])) {
        m._checked = value === "all" ? true : value === "matched" ? Boolean(m.matched_catalog) : false;
      }
      renderDiscoveredModelsList();
      break;
    case "discover-import-submit": await submitBatchImportModels(); break;
    case "tenant-model-settings": await editModelGrant(tenantModelGrant, tenantModelOptions, L("设置全局可用模型", "Set workspace models"), "tenant"); break;

    // Admin Connectors
    case "connector-new": connectorDialog(null); break;
    case "connector-preset-new": connectorDialog(null, value); break;
    case "connector-edit": {
      const c = (state.connectors || []).find(x => x.id === value);
      if (c) connectorDialog(c);
      break;
    }
    case "connector-test": await testConnectorAction(value); break;
    case "connector-toggle": await toggleConnectorEnabled(value); break;
    case "connector-delete":
      formDialog(L("删除连接器", "Delete connector"), `<p>${e(L("删除后客户端将不再同步该连接器。", "Clients will stop syncing this connector."))}</p>`, L("确认删除", "Confirm deletion"), async () => {
        await send(`${connectorsPath}/${encodeURIComponent(value)}`, {}, "DELETE");
        await done(L("连接器已删除", "Connector deleted"));
      });
      break;

    // Admin Members & Quotas (#admin-members)
    case "onboarding-stage": consoleState().onboardingStage = value; await render(); break;
    case "members-tab": await switchPortalTab(value); break;
    case "directory-page": {
      const [prefix, page] = value.split("|");
      consoleState()[prefix].page = Number(page);
      await render();
      break;
    }
    case "directory-reset": consoleState()[value] = {query: {}, page: 1}; await render(); break;
    case "directory-manage": {
      if (isDeptAdmin()) return budgetEditDialog(memberBudgetPath(value), false);
      const path = "/api/v1/tenant/members/" + encodeURIComponent(value);
      const [member, budget] = await Promise.all([api(path), api(path + "/budget")]);
      const stLabel = {active: L("已启用", "Enabled"), invited: L("待激活邀请", "Pending invitations"), disabled: L("已停用", "Disabled")}[member.status] || member.status;
      const curRole = member.role || "member";
      showDialog(member.display_name, `<p>${e(member.email || L("未登记邮箱", "No email"))} · ${status(member.status === "active" ? "online" : "offline", stLabel)} ${e(L("· 角色", "· Role"))} <strong>${e(statusNames[curRole] || curRole)}</strong></p>
        <p class="muted">${e(L("当前月限额：", "Monthly limit: "))}<strong>${e(fmtMoney(budget.limit_micro))}</strong></p>
        <div class="actions actions-wrap">
          ${button(L("设置月限额", "Set monthly limit"), "budget-cap", `${member.id}|${budget.version}`, "primary")}
          ${member.id !== state.me.member_id ? button(L("调整角色 (含运维)", "Change role"), "member-role", `${member.id}|${curRole}`) : ""}
          ${button(L("调整部门", "Change department"), "member-dept", `${member.id}|${member.department_id || ""}`)}
          ${button(L("模型权限", "Model access"), "member-model", member.id)}
          ${member.id !== state.me.member_id && member.status !== "invited"
            ? button(member.status === "active" ? L("停用成员", "Disable member") : L("启用成员", "Enable member"), "member-state", `${member.id}|${member.status !== "active"}`, member.status === "active" ? "danger" : "")
            : ""}
        </div>`);
      break;
    }
    case "member-role": {
      const [member, curRole] = value.split("|");
      formDialog(L("调整成员角色", "Change member role"), `
        <p class="muted">${e(L("运维可监控渠道、排空或恢复流量、重置冷却、探测连通性、调整路由并查看用量。运维无权修改定价、凭证、供应方、消费上限、成员或组织钱包。", "Ops can monitor channels, drain or resume traffic, reset cooldowns, run probes, adjust routing and view usage. They cannot change pricing, credentials, providers, spend caps, members or the workspace wallet."))}</p>
        <label class="field">${e(L("角色", "Role"))}<select name="role">
          ${[["member", L("成员 (member)", "Member")], ["dept_admin", roleLabel("dept_admin")], ["ops", L("运维 (ops · 渠道与监控)", "Ops (channels and monitoring)")], ["reviewer", L("技能审核员 (reviewer)", "Skill reviewer")], ["admin", L("管理员 (admin)", "Admin")]]
            .map(([v, l]) => `<option value="${e(v)}" ${curRole === v ? "selected" : ""}>${e(l)}</option>`).join("")}
        </select></label>
        ${reasonInput(L("调整成员角色", "Change member role"), false)}`, L("保存角色", "Save role"), async fields => {
          await send(`/api/v1/tenant/members/${encodeURIComponent(member)}`, {role: fields.role, reason: fields.reason || L("调整成员角色", "Change member role")}, "PATCH");
          await done(L("成员角色已更新", "Role updated"));
        });
      break;
    }
    case "member-dept": {
      const [member, selected] = value.split("|");
      formDialog(L("调整成员部门", "Change member department"), `${departmentsSelect(selected)}${reasonInput(L("部门调整", "Move member"), false)}`, L("保存", "Save"), async fields => {
        await send(`/api/v1/tenant/members/${encodeURIComponent(member)}`, fields, "PATCH");
        await done(L("成员部门已更新", "Department updated"));
      });
      break;
    }
    case "member-model": await editModelGrant(memberModelGrant(value), tenantModelOptions, L("设置成员可用模型", "Set member models"), "member"); break;
    case "member-state": {
      const [member, active] = value.split("|");
      approveDialog(active === "true" ? L("启用成员", "Enable member") : L("停用成员", "Disable member"), `/api/v1/tenant/members/${encodeURIComponent(member)}`, {active: active === "true"}, "PATCH");
      break;
    }
    case "invite":
      formDialog(L("邀请成员", "Invite member"), `<label class="field">${e(L("邮箱", "Email"))}<input name="email" type="email" required maxlength="254"></label>
        <label class="field">${e(L("姓名", "Name"))}<input name="display_name" required maxlength="120"></label>
        <label class="field">${e(L("角色", "Role"))}<select name="role">
          <option value="member">${e(L("成员", "Member"))}</option>
          <option value="dept_admin">${e(roleLabel("dept_admin"))}</option>
          <option value="ops">${e(L("运维 (ops · 渠道与监控)", "Ops (channels and monitoring)"))}</option>
          <option value="skill_reviewer">${e(L("技能审核员", "Skill reviewer"))}</option>
          <option value="tenant_admin">${e(L("管理员", "Admin"))}</option>
        </select></label>
        ${departmentsSelect()}`, L("生成邀请链接", "Generate invitation link"), async fields => {
          const result = await send("/api/v1/tenant/members/invitations", {
            email: fields.email.trim(), display_name: fields.display_name.trim(),
            department_id: fields.department_id || null, roles: [fields.role]
          });
          await showInviteLink(result.id);
          await render();
        });
      break;
    case "invite-link": await showInviteLink(value); break;
    case "member-import": openMemberImportModalV080(); break;
    case "budget-cap": {
      const [subject] = value.split("|");
      await budgetEditDialog(subject === "tenant" ? "/api/v1/tenant/budget" : memberBudgetPath(subject), false);
      break;
    }
    case "budget-ask": await budgetEditDialog("/api/v1/me/budget", true); break;
    case "budget-review": await reviewBudgetDialog(value); break;
    case "budget-member-default": await editMemberBudgetDefault(); break;
    case "budget-reallocate": await openBudgetReallocateDialog(""); break;
    case "budget-reallocate-to": await openBudgetReallocateDialog(value); break;
    case "department":
      formDialog(L("新增部门", "Add department"), `<label class="field">${e(L("部门名称", "Department name"))}<input name="name" required maxlength="60"></label>
        <label class="field">${e(L("部门默认月限额（人民币元 ¥，选填）", "Default monthly limit (CNY ¥, optional)"))}<input name="limit_cny" inputmode="decimal" placeholder="${e(L("例如 300", "e.g. 300"))}"></label>`,
        L("创建部门", "Create department"), async fields => {
          const payload = {name: fields.name.trim()};
          if (fields.limit_cny && fields.limit_cny.trim()) payload.default_limit_micro = Number(micro(fields.limit_cny));
          await send("/api/v1/tenant/departments", payload);
          await done(L("部门已创建", "Department created"));
        });
      break;
    case "dept-budget": openDeptBudgetDialog(value); break;
    case "dept-models": await openDeptModelsDialog(value); break;
    case "rename-department":
    case "delete-department": {
      const dept = state.departments.find(d => d.id === value);
      if (!dept) throw new Error(L("部门信息已变更，请刷新重试", "Department changed. Refresh to retry."));
      const path = `/api/v1/tenant/departments/${encodeURIComponent(dept.id)}`;
      const headers = {"If-Match": `"${dept.version}"`};
      if (name === "rename-department") {
        formDialog(L("重命名部门", "Rename department"), `<label class="field">${e(L("部门名称", "Department name"))}<input name="name" value="${e(dept.name)}" required maxlength="80"></label>`, L("保存", "Save"), async fields => {
          await api(path, {method: "PATCH", headers, data: fields});
          await done(L("部门名称已更新", "Department renamed"));
        });
      } else {
        formDialog(L("删除空部门", "Delete empty department"), `<p>${e(L("确认删除「", "Delete “"))}${e(dept.name)}${e(L("」？仅空部门可被删除。", "”? Only empty departments can be deleted."))}</p>`, L("确认删除", "Confirm deletion"), async () => {
          await api(path, {method: "DELETE", headers});
          await done(L("部门已删除", "Department deleted"));
        });
      }
      break;
    }
    case "edit-organization": {
      const org = await api(orgPath);
      formDialog(L("编辑组织信息", "Edit organization"), `<label class="field">${e(L("组织名称", "Organization name"))}<input name="name" required maxlength="180" value="${e(org.name)}"></label>
        <label class="field">${e(L("联系邮箱", "Contact email"))}<input name="contact_email" type="email" maxlength="254" value="${e(org.contact_email || "")}"></label>
        ${reasonInput(L("更新组织信息", "Update organization"), false)}`, L("保存", "Save"), async fields => {
          await send(orgPath, {...fields, version: org.version, reason: fields.reason || L("更新组织信息", "Update organization")}, "PATCH");
          await done(L("组织信息已更新", "Organization updated"));
        });
      break;
    }
  }
}

document.addEventListener("click", async event => {
  for (const disclosure of document.querySelectorAll(".top details[open]")) {
    if (!disclosure.contains(event.target) || event.target.closest(".mobile-nav a")) disclosure.open = false;
  }
  const control = event.target.closest("[data-action]");
  if (!control) return;
  if (control.dataset.action === "skip-main") event.preventDefault();
  if (control.dataset.action === "remove-script-row") {
    control.closest(".script-row")?.remove();
    return;
  }
  if (control instanceof HTMLButtonElement) control.disabled = true;
  try { await action(control.dataset.action, control.dataset.value); }
  catch (error) { message(error, true); }
  finally { if (control instanceof HTMLButtonElement) control.disabled = false; }
});

document.addEventListener("input", ev => {
  if (ev.target.id === "channel-search-input") {
    state.channelSearch = ev.target.value;
    clearTimeout(state._chSearchTimer);
    state._chSearchTimer = setTimeout(() => {
      const pos = ev.target.selectionStart;
      render().then(() => {
        const inp = document.getElementById("channel-search-input");
        if (inp) { inp.focus(); try { inp.setSelectionRange(pos, pos); } catch {} }
      });
    }, 220);
  }
});

document.addEventListener("change", async event => {
  const el = event.target;
  if (el.name === "skill_target") {
    updateSkillTargets(el);
  } else if (el.id === "onboarding-department") {
    consoleState().onboardingDepartment = el.value;
    await render();
  } else if (el.id === "hero-model-select") {
    state.heroModel = el.value;
    await refreshHeroClientSetup(el.value);
  } else if (el.id === "toggle-remember-key") {
    const keep = Boolean(el.checked);
    try { localStorage.setItem("yue-remember-key-local", keep ? "1" : "0"); } catch {}
    const cur = getSavedPersonalKey();
    if (cur) savePersonalKeyLocal(cur, keep);
    message(keep ? L("已开启跨会话记住密钥", "Key saved across sessions") : L("已切换为仅当前会话记住密钥", "Key saved for this session only"));
  }
});

document.addEventListener("submit", async event => {
  const form = event.target;
  if (form.id === "authorize-client") {
    event.preventDefault();
    dismissToast();
    const authorization_id = authorizeID();
    const decision = event.submitter?.value;
    const user_code = String(new FormData(form).get("user_code") || "").trim();
    if (!authorization_id || authorization_id !== form.dataset.id || !user_code || form.dataset.sending ||
        event.submitter?.disabled || !["approve", "deny"].includes(decision)) return;
    form.dataset.sending = "1";
    try {
      await send("/api/v1/device-authorizations/confirm", {authorization_id, user_code, decision});
      history.replaceState(null, "", location.pathname + "#home");
      loginShell(decision === "approve" ? L("已授权，请返回客户端", "Approved. Return to the client.") : L("已拒绝登录", "Sign-in denied"),
        button(L("进入工作台", "Open workbench"), "refresh", "", "primary"));
    } catch (error) {
      message(error, true);
    } finally {
      delete form.dataset.sending;
    }
    return;
  }
  if (form.id === "chargeback-export") {
    event.preventDefault();
    dismissToast();
    try { exportChargeback(form); } catch (err) { message(err, true); }
    return;
  }
  if (form.id === "hero-paste-key-form") {
    event.preventDefault();
    dismissToast();
    const fd = new FormData(form);
    const val = String(fd.get("token") || "").trim();
    if (!val.startsWith("yue_sk_")) return message(L("请输入以 yue_sk_ 开头的个人 API Key", "Enter a personal API key starting with yue_sk_"), true);
    const remember = fd.get("remember_local") === "on";
    try { localStorage.setItem("yue-remember-key-local", remember ? "1" : "0"); } catch {}
    savePersonalKeyLocal(val, remember);
    state.showKeyPaste = false;
    message(L("已将个人 API Key 填入配置", "Personal API key added to configuration"));
    await refreshHeroClientSetup(state.heroModel);
    return;
  }
  if (["quick-publish-simple-form", "quick-publish-zip-form", "skill-import-git"].includes(form.id)) {
    event.preventDefault();
    dismissToast();
    const btn = event.submitter || form.querySelector('button[type="submit"]');
    if (btn) btn.disabled = true;
    try {
      if (form.id === "quick-publish-simple-form") await handleQuickPublishSimple(form);
      else if (form.id === "skill-import-git") await importSkillsFromGit(form);
      else await handleQuickPublishZip(form);
    } catch (error) { message(error, true); }
    finally { if (btn) btn.disabled = false; }
    return;
  }
  if (form.id === "playground-form") {
    event.preventDefault();
    dismissToast();
    const input = document.getElementById("playground-input");
    const text = input?.value || "";
    if (!text.trim()) return;
    input.value = "";
    await sendPlaygroundPrompt(text);
    return;
  }
  if (["org-notifications-form", "ops-guardrails-form"].includes(form.id)) {
    event.preventDefault();
    dismissToast();
    const btn = event.submitter || form.querySelector('button[type="submit"]');
    if (btn) btn.disabled = true;
    try { await (form.id === "ops-guardrails-form" ? saveGuardrails(form) : saveOrgNotifications(form)); }
    catch (error) { message(error, true); }
    finally { if (btn) btn.disabled = false; }
    return;
  }
  if (!["skill-search", "members-filter", "usage-search"].includes(form.id)) return;
  event.preventDefault();
  dismissToast();
  const fields = Object.fromEntries(new FormData(form));
  const submitBtn = event.submitter || form.querySelector('button[type="submit"]');
  if (submitBtn) submitBtn.disabled = true;
  try {
    if (form.id === "members-filter") {
      consoleState().members = {query: fields, page: 1};
      await render();
    } else if (form.id === "usage-search") {
      if (fields.start && fields.end && fields.start > fields.end) throw new Error(L("截止日期须在开始日期当天或之后", "End date must be on or after the start date"));
      state.usageFilters = fields;
      state.usagePages = [""];
      await render();
    } else if (form.id === "skill-search") {
      Object.assign(staffSkillView(), {query: fields.q, department: fields.department, category: fields.category, tags: fields.tags, sort: fields.sort, risk_level: fields.risk_level, cursors: [""]});
      await render();
    }
  } catch (error) {
    message(error, true);
  } finally {
    if (submitBtn) submitBtn.disabled = false;
  }
});

window.addEventListener("hashchange", () => {
  dismissToast();
  if (dialog.open) dialog.close();
  state.loginIssue = null;
  if (inviteCode() || !state.me) initialize();
  else render();
});

document.addEventListener("keydown", event => {
  if (event.key !== "Escape" || dialog.open) return;
  const disclosure = document.querySelector(".top details[open]");
  if (disclosure) {
    disclosure.open = false;
    disclosure.querySelector("summary")?.focus();
  }
});

initialize();
