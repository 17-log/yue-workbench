"use strict";

/*
 * YUE AI Workbench — Theme (Light Pine / Dark Slate), i18n (zh-CN / en-US),
 * Currency (CNY / USD), Edition Capability & Number Formatting Primitives.
 * Strict CSP compliant: ZERO inline styles or inline event handlers.
 */

const YUE_PREF_KEYS = {
  theme: "yue-pref-theme",
  lang: "yue-pref-lang",
  currency: "yue-pref-currency"
};

let yueFxCnyPerUsd = 7.25;

function getFxCnyPerUsd() {
  return yueFxCnyPerUsd;
}

function syncFxRate(payload) {
  const rate = [payload?.fx_cny_per_usd, globalThis.state?.me?.fx_cny_per_usd,
    globalThis.state?.auth?.fx_cny_per_usd, 7.25].map(Number).find(n => Number.isFinite(n) && n > 0);
  yueFxCnyPerUsd = rate;
}

function L(zh, en) {
  return getLang() === "en-US" ? en : zh;
}

const viewModeKey = "yue.viewMode";
let chosenViewMode = readPref(viewModeKey, "");

function getViewMode() {
  return document.documentElement.dataset.viewMode === "tech" ? "tech" : "simple";
}

function isTech() {
  return getViewMode() === "tech";
}

function setViewMode(mode, persist = true) {
  const value = mode === "tech" ? "tech" : "simple";
  document.documentElement.dataset.viewMode = value;
  if (persist) {
    chosenViewMode = value;
    writePref(viewModeKey, value);
  }
}

function adoptHelperView(mode) {
  if (!chosenViewMode && ["simple", "tech"].includes(mode)) setViewMode(mode, false);
}

setViewMode(chosenViewMode, false);
Object.assign(globalThis, {getViewMode, setViewMode, isTech});

const GLOSSARY = {
  fork: () => L("改一份自己的", "Make my own copy"),
  managed: () => L("团队同步版", "Team-synced"),
  sync: () => L("自动更新", "Auto-update"),
  paused: () => L("已自动暂停", "Paused automatically"),
  recovering: () => L("正在试着恢复", "Trying to recover"),
  drain: () => L("停止接新请求", "Stop new requests"),
  primary: () => L("主线路", "Main line"),
  fallback: () => L("备用线路", "Backup line"),
  speed: () => L("首字速度", "First-token speed"),
  weight: () => L("分配比例", "Traffic share"),
  role: () => L("角色设定", "Role setup"),
  verified: () => L("已通过安全校验 ✓", "Security check passed ✓"),
  offline: () => L("打开本地助手后自动同步", "Syncs automatically once the helper is open"),
  "nav.home.sub": () => L("按提示完成设置，开始使用团队技能。", "Follow the steps to start using team skills."),
  "nav.adminOps.sub": () => L("查看线路是否正常，以及最近一天的响应速度和异常记录。", "Review line health, response times and recent issues."),
  "nav.adminChannels.sub": () => L("接入模型供应方，设置主线路和备用线路。", "Connect providers and choose main and backup lines."),
  "usage.tab.roi": () => L("技能使用与投入产出", "Skill use and return on investment"),
  "ops.kpi.failovers": () => L("24 小时内切换备用线路", "Backup switches in 24h"),
  "ops.attention": () => L("条线路需要关注", "lines need attention"),
  "ops.resetAll": () => L("全部重试", "Retry all")
};

function simpleTerm(key, technical) {
  return isTech() && technical !== undefined ? technical : GLOSSARY[key]();
}

const I18N_DICT = {
  "zh-CN": {
    "app.boot": "正在打开工作台…",
    "app.defaultBrand": "YUE AI 工作台",
    "app.workspace": "工作台",
    "app.console": "管理与运维",
    "app.edition.community": "社区开源版",
    "app.edition.enterprise": "企业版",
    "app.switchToAdmin": "进入管理与运维 →",
    "app.switchToUser": "← 返回工作台",
    "app.refresh": "刷新",
    "app.retry": "重试",
    "app.logout": "退出登录",
    "app.switchTenant": "切换工作区",
    "app.themeLight": "浅色",
    "app.themeDark": "深色",
    "app.themeTitle": "切换浅色 / 深色主题",
    "app.langTitle": "切换中文 / English",
    "app.currencyTitle": "切换显示币种 (¥ / $)",
    "nav.home": "快速接入",
    "nav.home.sub": "查看工作台就绪状态、下载本地助手并一键配置六大 AI 客户端。",
    "nav.skills": "技能中心",
    "nav.skills.sub": "浏览团队共享工作方法、上传自己的技能、查看已安装列表与办公连接工具。",
    "nav.playground": "在线对话",
    "nav.playground.sub": "网页流式直连统一模型网关，实时透明计量 Token 与费用（正文零落盘）。",
    "nav.keys": "密钥与用量",
    "nav.keys.sub": "管理个人专属 API Key、查看个人 Token/缓存趋势、月度额度与账单明细。",
    "nav.adminOps": "运维监控",
    "nav.adminOps.sub": "实时监控上游模型渠道健康、熔断冷却、24 小时可用率、延迟与故障切流时间线。",
    "nav.adminUsage": "用量分析",
    "nav.adminUsage.sub": "全站 Token / 缓存命中率 / 成本分布图表、成员额度滑块管理、调用明细与告警。",
    "nav.adminChannels": "模型渠道",
    "nav.adminChannels.sub": "统一接入 OpenAI / Anthropic / DeepSeek / Gemini / 本地 Ollama 等供应方，一键同步模型与主备路由。",
    "nav.adminSkills": "技能与 MCP",
    "nav.adminSkills.sub": "管理团队技能、同事直发策略、推荐默认技能与钉钉/飞书/企微/GitHub 办公连接器。",
    "nav.adminMembers": "成员与额度",
    "nav.adminMembers.sub": "管理部门策略、成员角色（含运维角色 ops）、CSV 批量导入与员工提额审批。",
    "usage.tab.overview": "用量总览",
    "usage.tab.members": "成员额度",
    "usage.tab.billing": "调用明细",
    "usage.tab.roi": "FinOps ROI",
    "usage.tab.alerts": "告警与审计",
    "usage.range": "时间范围",
    "usage.granularity": "粒度",
    "usage.range.1h": "近 1 小时",
    "usage.range.6h": "近 6 小时",
    "usage.range.24h": "近 24 小时",
    "usage.range.7d": "近 7 天",
    "usage.range.30d": "近 30 天",
    "usage.gran.5m": "按 5 分钟",
    "usage.gran.hour": "按小时",
    "usage.gran.day": "按天",
    "usage.kpi.requests": "总请求数",
    "usage.kpi.tokens": "总 Token",
    "usage.kpi.cost": "总消费",
    "usage.kpi.latency": "平均耗时",
    "usage.inRange": "所选范围内",
    "usage.standard": "标准",
    "usage.byToken": "按 Token",
    "usage.byCost": "按实际消费",
    "usage.card.model": "模型分布",
    "usage.card.group": "分组使用分布",
    "usage.card.endpoint": "端点分布",
    "usage.card.trend": "Token 使用趋势",
    "usage.col.model": "模型",
    "usage.col.group": "分组",
    "usage.col.endpoint": "端点",
    "usage.col.requests": "请求",
    "usage.col.tokens": "Token",
    "usage.col.actual": "实际",
    "usage.col.standard": "标准",
    "usage.noData": "所选时间范围内暂无调用数据",
    "usage.updatedAt": "数据截至",
    "memberQuota.title": "公司 AI 用量与额度管理",
    "memberQuota.sub": "按员工记录用量与模型来源，选中任意成员即可直接在底部拖动滑块调整额度。",
    "memberQuota.col.member": "员工",
    "memberQuota.col.usage": "额度分配与已用情况",
    "memberQuota.col.channel": "模型渠道",
    "memberQuota.adjust": "调整额度",
    "memberQuota.save": "保存调整",
    "memberQuota.saved": "已保存 ✓",
    "memberQuota.unlimited": "不限额",
    "ops.kpi.healthy": "健康渠道",
    "ops.kpi.errorRate": "实时错误率 (1h)",
    "ops.kpi.latency": "平均 / P95 延迟",
    "ops.kpi.failovers": "24h 熔断与切备",
    "ops.timeline": "调度与容灾事件时间线",
    "ops.board": "模型路由与渠道健康看板",
    "ops.attention": "条上游渠道处于熔断或降级状态",
    "ops.probeUnhealthy": "立即探测异常",
    "ops.resetAll": "批量复位熔断",
    "ops.noChannels": "尚未接入任何上游模型渠道，前往「模型渠道」一键添加供应商。",
    "skills.tab.browse": "浏览技能",
    "skills.tab.upload": "上传我的技能",
    "skills.tab.downloads": "我的下载",
    "skills.tab.connectors": "办公工具与 MCP",
    "skills.installToCodex": "安装到 Codex",
    "skills.installing": "安装中…",
    "skills.installedReady": "✓ 已安装",
    "skills.tryPlayground": "在线试跑",
    "skills.viewDetail": "详情",
    "skills.downloadZip": "下载 .zip",
    "skills.uploadSubmit": "上传到团队技能中心",
    "role.admin": "管理员",
    "role.dept_admin": "部门管理员",
    "memberQuota.month": "本月",
    "members.onboarding": "全员落地进度",
    "role.ops": "运维",
    "role.reviewer": "审核员",
    "role.member": "成员",
    "role.finance": "财务运营"
  },
  "en-US": {
    "app.boot": "Opening workbench…",
    "app.defaultBrand": "YUE AI Workbench",
    "app.workspace": "Workspace",
    "app.console": "Admin & Ops",
    "app.edition.community": "Community",
    "app.edition.enterprise": "Enterprise",
    "app.switchToAdmin": "Admin & Ops →",
    "app.switchToUser": "← Workspace",
    "app.refresh": "Refresh",
    "app.retry": "Retry",
    "app.logout": "Sign out",
    "app.switchTenant": "Switch workspace",
    "app.themeLight": "Light",
    "app.themeDark": "Dark",
    "app.themeTitle": "Toggle Light / Dark theme",
    "app.langTitle": "Switch Chinese / English",
    "app.currencyTitle": "Toggle currency (¥ / $)",
    "nav.home": "Quick Setup",
    "nav.home.sub": "Check workspace readiness, download desktop helper, and configure 6 AI clients.",
    "nav.skills": "Skill Center",
    "nav.skills.sub": "Browse team workflows, upload your own skills, track installs, and manage office tools.",
    "nav.playground": "Playground",
    "nav.playground.sub": "Stream responses directly through the gateway with live token & cost metering.",
    "nav.keys": "Keys & Usage",
    "nav.keys.sub": "Manage personal API keys, token/cache trends, monthly budget, and request statements.",
    "nav.adminOps": "Ops Monitor",
    "nav.adminOps.sub": "Live channel health, circuit breakers, 24h uptime strips, latency, and failover timeline.",
    "nav.adminUsage": "Analytics",
    "nav.adminUsage.sub": "Token & cache hit-rate analytics, member quota slider, request logs, and alerts.",
    "nav.adminChannels": "Providers",
    "nav.adminChannels.sub": "Onboard OpenAI, Anthropic, DeepSeek, Gemini, Ollama, Sub2API & HA routes.",
    "nav.adminSkills": "Skills & MCP",
    "nav.adminSkills.sub": "Manage shared skills, direct-publish policy, default stars, and office connectors.",
    "nav.adminMembers": "Members",
    "nav.adminMembers.sub": "Departments, roles (including Ops), CSV import, and budget requests.",
    "usage.tab.overview": "Overview",
    "usage.tab.members": "Member Quotas",
    "usage.tab.billing": "Request Logs",
    "usage.tab.roi": "FinOps ROI",
    "usage.tab.alerts": "Alerts & Audit",
    "usage.range": "Range",
    "usage.granularity": "Granularity",
    "usage.range.1h": "Last 1h",
    "usage.range.6h": "Last 6h",
    "usage.range.24h": "Last 24h",
    "usage.range.7d": "Last 7d",
    "usage.range.30d": "Last 30d",
    "usage.gran.5m": "5 min",
    "usage.gran.hour": "Hourly",
    "usage.gran.day": "Daily",
    "usage.kpi.requests": "Total Requests",
    "usage.kpi.tokens": "Total Tokens",
    "usage.kpi.cost": "Total Cost",
    "usage.kpi.latency": "Avg Latency",
    "usage.inRange": "In selected range",
    "usage.standard": "Standard",
    "usage.byToken": "By Tokens",
    "usage.byCost": "By Cost",
    "usage.card.model": "Model Distribution",
    "usage.card.group": "Group Usage",
    "usage.card.endpoint": "Endpoint Distribution",
    "usage.card.trend": "Token Usage Trend",
    "usage.col.model": "Model",
    "usage.col.group": "Group",
    "usage.col.endpoint": "Endpoint",
    "usage.col.requests": "Reqs",
    "usage.col.tokens": "Tokens",
    "usage.col.actual": "Actual",
    "usage.col.standard": "Std",
    "usage.noData": "No usage records in selected range",
    "usage.updatedAt": "Data through",
    "memberQuota.title": "Team AI Usage & Quota Allocation",
    "memberQuota.sub": "Track usage and model channels per member; select any row to adjust monthly cap inline.",
    "memberQuota.col.member": "Member",
    "memberQuota.col.usage": "Quota & Usage",
    "memberQuota.col.channel": "Model Channel",
    "memberQuota.adjust": "Adjust cap",
    "memberQuota.save": "Save",
    "memberQuota.saved": "Saved ✓",
    "memberQuota.unlimited": "Unlimited",
    "ops.kpi.healthy": "Healthy Channels",
    "ops.kpi.errorRate": "Error Rate (1h)",
    "ops.kpi.latency": "Avg / P95 Latency",
    "ops.kpi.failovers": "24h Failovers",
    "ops.timeline": "Failover & Scheduling Timeline",
    "ops.board": "Route & Channel Health Board",
    "ops.attention": "upstream channel(s) tripped or degraded",
    "ops.probeUnhealthy": "Probe Unhealthy",
    "ops.resetAll": "Reset Circuits",
    "ops.noChannels": "No upstream model channels configured yet. Add a provider in Providers.",
    "skills.tab.browse": "Browse Skills",
    "skills.tab.upload": "Upload Skill",
    "skills.tab.downloads": "My Installs",
    "skills.tab.connectors": "Office Tools & MCP",
    "skills.installToCodex": "Install to Codex",
    "skills.installing": "Installing…",
    "skills.installedReady": "✓ Installed",
    "skills.tryPlayground": "Try in Chat",
    "skills.viewDetail": "Details",
    "skills.downloadZip": "Download .zip",
    "skills.uploadSubmit": "Publish to Skill Center",
    "role.admin": "Admin",
    "role.dept_admin": "Dept Admin",
    "memberQuota.month": "Current billing month",
    "members.onboarding": "Team Onboarding",
    "role.ops": "Ops",
    "role.reviewer": "Reviewer",
    "role.member": "Member",
    "role.finance": "Finance"
  }
};

function readPref(key, fallback) {
  try {
    return localStorage.getItem(key) || fallback;
  } catch {
    return fallback;
  }
}

function writePref(key, val) {
  try {
    localStorage.setItem(key, val);
  } catch {}
}

function getTheme() {
  const saved = readPref(YUE_PREF_KEYS.theme, "");
  if (saved === "light" || saved === "dark") return saved;
  return "light";
}

function applyTheme(theme) {
  const resolved = theme === "dark" ? "dark" : "light";
  document.documentElement.setAttribute("data-theme", resolved);
  const meta = document.querySelector('meta[name="theme-color"]');
  if (meta) meta.setAttribute("content", resolved === "dark" ? "#0b1120" : "#0f2e24");
  writePref(YUE_PREF_KEYS.theme, resolved);
  if (globalThis.YUECharts?.redrawAll) {
    requestAnimationFrame(() => globalThis.YUECharts.redrawAll());
  }
  return resolved;
}

function toggleTheme() {
  return applyTheme(getTheme() === "dark" ? "light" : "dark");
}

function getLang() {
  const saved = readPref(YUE_PREF_KEYS.lang, "zh-CN");
  return saved === "en-US" ? "en-US" : "zh-CN";
}

function setLang(lang) {
  const resolved = lang === "en-US" ? "en-US" : "zh-CN";
  document.documentElement.lang = resolved;
  writePref(YUE_PREF_KEYS.lang, resolved);
  return resolved;
}

function toggleLang() {
  return setLang(getLang() === "zh-CN" ? "en-US" : "zh-CN");
}

function t(key, fallback = "") {
  if (!isTech() && Object.hasOwn(GLOSSARY, key)) return simpleTerm(key);
  const lang = getLang();
  return I18N_DICT[lang]?.[key] ?? I18N_DICT["zh-CN"]?.[key] ?? (fallback || key);
}

function localizedServerText(text, fallback) {
  if (!isTech()) return fallback;
  return text && (getLang() === "zh-CN" || !/[\u3400-\u9fff]/.test(text)) ? text : fallback;
}

function humanServerText(message) {
  if (typeof message !== "string" || message.length > 200) return "";
  const text = message.trim();
  if (!text || /[{}]|[A-Z]+_[A-Z_]+|HTTP \d|\/tmp\/|请求失败 \(/.test(text)) return "";
  return /[\u3400-\u9fff]/.test(text) === (getLang() === "zh-CN") ? text : "";
}

function errorAdvice(err) {
  const retry = L("请稍后再试，仍有问题请联系管理员。", "Try again later or contact your admin.");
  const check = L("请检查填写的内容后再试。", "Check your input and try again.");
  const open = L("打开本地助手并登录，然后重试。", "Open the helper, sign in and retry.");
  const admin = L("请联系管理员。", "Contact your admin.");
  const bridge = [L("未连接到本地助手", "The helper is disconnected"), open];
  const expired = L("连接码已失效，请回到本地助手重新点“用浏览器登录”", "The code expired. Select “Sign in with browser” in the helper again.");
  const restartPair = L("回到本地助手重新点“用浏览器登录”，再在新打开的页面确认。", "Choose “Sign in with browser” again in the helper, then confirm on the new page.");
  const invalidConnection = [L("连接请求无效", "Invalid connection request"), restartPair];
  const codes = {
    PAIR_EXPIRED: [expired, L("使用新打开的页面确认连接。", "Confirm the connection on the newly opened page.")],
    PAIR_OFFLINE: [L("没找到本地助手，请先打开它再点一次", "Helper not found. Open it and try again."), open],
    PAIR_INVALID: [expired, L("连接码 10 分钟内有效且只能用一次。", "Each code is valid for 10 minutes and can only be used once.")],
    PAIR_CONNECT_FAILED: [L("本地助手没能登录你的账号", "The helper couldn't sign in to your account"),
      L("请检查本地助手能否访问工作台，然后在本地助手重新点“用浏览器登录”。", "Check that the helper can reach the workbench, then choose “Sign in with browser” again.")],
    BRIDGE_ORIGIN_FORBIDDEN: err.bridge === "pair"
      ? [L("没有找到待连接的本地助手", "No helper is waiting to connect"), restartPair]
      : [L("本地助手连接的是另一个工作台", "The helper is connected to another workbench"),
        L("在本地助手里退出后，用浏览器重新登录这个工作台。", "Sign out in the helper, then use your browser to sign in to this workbench.")],
    BRIDGE_CONTENT_TYPE_INVALID: invalidConnection,
    PAIR_BODY_TOO_LARGE: invalidConnection,
    ...(err.bridge ? {INVALID_REQUEST: invalidConnection} : {}),
    DIRECT_NOT_LOGGED_IN: [L("请先登录本地助手", "Sign in to the helper first"), open],
    BRIDGE_NONCE_INVALID: bridge, BRIDGE_OFFLINE: bridge,
    SKILL_LOCAL_CONFLICT: [L("你改过这个技能，已保留你的修改", "You edited this skill. Your changes are safe."),
      L("打开本地助手，选择保留我的修改、采用公司最新版或另存为我的新技能。", "Open the helper to keep your edits, use the latest company version, or save your edits as a new skill.")],
    SKILL_SIGNATURE_INVALID: [L("技能安全校验未通过，请联系管理员重新发布", "Skill security check failed. Ask your admin to republish."), L("重新发布后再安装。", "Install after republication.")],
    SKILL_ARCHIVE_INVALID: [L("无法读取技能压缩包", "Could not open the skill archive"), L("请检查压缩包格式和大小后再上传。", "Check the archive format and size.")],
    SKILL_VERSION_EXISTS: [L("这个版本已发布", "Version already exists"), L("请提高版本号后重新发布。", "Increase the version number and republish.")],
    SKILL_NAME_REQUIRED: [L("请填写技能名称", "Enter a skill name"), check],
    SKILL_INVALID: [L("技能包未通过检查", "The skill package failed validation"), L("请检查技能说明和所附文件。", "Review the instructions and attached files.")],
    SKILL_SECRET_DETECTED: [L("技能中可能包含密钥", "Possible secret in skill"), L("删除密钥后重新上传。", "Remove the secret and upload again.")],
    SKILL_MD_MISSING: [L("缺少技能说明文件", "Missing skill instructions"), L("请补充 SKILL.md 后重新上传。", "Add SKILL.md and upload again.")],
    INVALID_CREDENTIALS: [
      L("账号或密码错误", "Incorrect account or password"),
      L("请核对账号与密码后重试", "Check your account and password and try again")
    ],
    API_KEY_LIMIT_REACHED: [L("有效密钥已达上限", "Key limit reached"), L("请在密钥与用量中吊销不用的密钥。", "Revoke unused keys in Keys & Usage.")],
    SINGLE_REQUEST_CAP_EXCEEDED: [L("本次费用超出限额", "Request cost limit exceeded"), L("请缩短问题或减少输出。", "Shorten the prompt or reduce output.")],
    DAILY_CAP_EXCEEDED: [L("今日额度已用完", "Daily budget exhausted"), admin],
    NETWORK: [L("网络连接失败", "Network connection failed"), L("请检查网络后重试。", "Check your connection and retry.")]
  };
  const byStatus = {
    400: [L("提交的内容有误", "Invalid input"), check],
    401: [L("登录已过期，请重新登录", "Session expired. Sign in again."), L("刷新页面并重新登录。", "Refresh and sign in again.")],
    402: [L("可用额度不足", "Insufficient budget"), L("请在密钥与用量中申请提额。", "Request more budget in Keys & Usage.")],
    403: [L("没有权限，请联系管理员", "Access denied. Contact your admin."), L("请管理员检查你的访问权限。", "Ask your admin to check your access.")],
    404: [L("找不到这项内容", "Item not found"), L("请刷新列表或确认链接是否正确。", "Refresh the list or check the link.")],
    409: [L("内容已发生变化", "This record has changed"), L("刷新后重新操作。", "Refresh and try again.")],
    422: [L("内容未通过检查", "Validation failed"), check],
    429: [L("请求太频繁", "Too many requests"), retry]
  };
  const text = String(err.message || "");
  const code = err.code || text.match(/\b[A-Z]+(?:_[A-Z]+)+\b/)?.[0] || text;
  const status = err.status || Number(text.match(/(?:HTTP\s*|请求失败\s*\()(\d{3})/)?.[1]);
  if (Object.hasOwn(codes, code)) return codes[code];
  if (status >= 500) return [L("服务暂时不可用，稍后再试", "Service temporarily unavailable. Try again later."), retry];
  const title = err instanceof TypeError || err instanceof SyntaxError ? "" : humanServerText(err.message);
  if (Object.hasOwn(byStatus, status)) {
    const [fallback, hint] = byStatus[status];
    return [title || fallback, hint];
  }
  if (!err.status && !err.code && /failed to fetch|networkerror|load failed/i.test(text)) return codes.NETWORK;
  return [title || L("操作未完成", "Could not finish this action"), retry];
}

function portalErrorMessage(message, code, httpStatus) {
  return errorAdvice({message, code, status: httpStatus})[0];
}

function departmentName(name) {
  return !name || name === "未分配部门" ? L("未分配部门", "Unassigned") : name;
}

function getCurrency() {
  const saved = readPref(YUE_PREF_KEYS.currency, "");
  if (saved === "CNY" || saved === "USD") return saved;
  const serverCur = String(globalThis.state?.me?.currency || globalThis.state?.auth?.currency || "CNY").toUpperCase();
  return serverCur === "USD" ? "USD" : "CNY";
}

function setCurrency(cur) {
  const resolved = String(cur).toUpperCase() === "USD" ? "USD" : "CNY";
  writePref(YUE_PREF_KEYS.currency, resolved);
  return resolved;
}

function toggleCurrency() {
  return setCurrency(getCurrency() === "CNY" ? "USD" : "CNY");
}

function currencySymbol() {
  return getCurrency() === "USD" ? "$" : "¥";
}

function microCNYToDisplayUnit(microVal) {
  const raw = Number(microVal || 0) / 1e6;
  return getCurrency() === "USD" ? raw / getFxCnyPerUsd() : raw;
}

function fmtMoney(microVal, emptyText = null) {
  if (microVal === null || microVal === undefined) return emptyText ?? t("memberQuota.unlimited");
  const val = microCNYToDisplayUnit(microVal);
  const neg = val < 0 ? "−" : "";
  const abs = Math.abs(val);
  const sym = currencySymbol();
  if (abs === 0) return `${sym}0.00`;
  if (abs < 0.01) return `${neg}${sym}${abs.toFixed(4)}`;
  return `${neg}${sym}${abs.toLocaleString(getLang(), {minimumFractionDigits: 2, maximumFractionDigits: 2})}`;
}

function fmtMoneyPrecise(microVal, emptyText = "—") {
  if (microVal === null || microVal === undefined) return emptyText;
  const val = microCNYToDisplayUnit(microVal);
  const neg = val < 0 ? "−" : "";
  const abs = Math.abs(val);
  const sym = currencySymbol();
  if (abs === 0) return `${sym}0.00`;
  if (abs < 1) return `${neg}${sym}${abs.toFixed(4)}`;
  if (abs < 100) return `${neg}${sym}${abs.toFixed(4).replace(/0+$/, "").replace(/\.$/, ".00").replace(/(\.\d)$/, "$10")}`;
  return `${neg}${sym}${abs.toLocaleString(getLang(), {minimumFractionDigits: 2, maximumFractionDigits: 2})}`;
}

function fmtCompactTokens(n) {
  const v = Number(n || 0);
  if (!Number.isFinite(v) || v === 0) return "0";
  if (v >= 1_000_000_000) return (v / 1_000_000_000).toFixed(2).replace(/\.00$/, "") + "B";
  if (v >= 1_000_000) return (v / 1_000_000).toFixed(2).replace(/\.00$/, "") + "M";
  if (v >= 1_000) return (v / 1_000).toFixed(2).replace(/\.00$/, "").replace(/(\.\d)0$/, "$1") + "K";
  return Math.round(v).toLocaleString("en-US");
}

function fmtLatency(ms) {
  const v = Number(ms || 0);
  if (!Number.isFinite(v) || v <= 0) return "—";
  if (v >= 1000) return (v / 1000).toFixed(2) + "s";
  return Math.round(v) + "ms";
}

function fmtPct(v) {
  const n = Number(v || 0);
  if (!Number.isFinite(n) || n <= 0) return "0%";
  if (n < 0.1) return "<0.1%";
  return n.toFixed(1).replace(/\.0$/, "") + "%";
}

function currentEdition() {
  const ed = String(globalThis.state?.me?.edition || globalThis.state?.auth?.edition || "").toLowerCase();
  if (ed === "community" || ed === "enterprise") return ed;
  if (globalThis.state?.me?.self_hosted || globalThis.state?.auth?.self_hosted) return "community";
  return "enterprise";
}

function isCommunityEdition() {
  return currentEdition() === "community";
}

function currentBillingMode() {
  return String(globalThis.state?.me?.billing_mode || globalThis.state?.auth?.billing_mode || "prepaid_ledger").toLowerCase();
}

function currentBrandName() {
  const explicit = String(globalThis.state?.me?.brand_name || globalThis.state?.auth?.brand_name || "").trim();
  if (explicit && explicit !== "YUE AI 工作台") return explicit;
  return t("app.defaultBrand");
}

function currentRole() {
  return String(globalThis.state?.me?.role || "member").toLowerCase();
}

function isOpsOrAdmin() {
  const r = currentRole();
  return r === "admin" || r === "ops";
}

function isDeptAdmin() {
  return currentRole() === "dept_admin";
}

function roleLabel(r) {
  return t("role." + r, r || "—");
}

function canAccessConsole() {
  const r = currentRole();
  return r === "admin" || r === "ops" || r === "finance" || r === "reviewer" || isDeptAdmin();
}

// Initialize saved theme & language immediately on script load
applyTheme(getTheme());
document.documentElement.lang = getLang();
const bootText = document.querySelector("#app .boot");
if (bootText) bootText.textContent = t("app.boot");
