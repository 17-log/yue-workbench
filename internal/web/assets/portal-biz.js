"use strict";

/*
 * YUE AI Workbench — Core Business Views & Workflows:
 *   #home          — Visual Readiness Strip, Guided First Task, Desktop Helper & 6-Client Setup
 *   #skills        — Video-Aligned 3-Tab Skill Center (Browse / Upload / My Installs) + Office Connectors
 *   #keys          — Personal API Keys, Personal Sub2API Analytics & Billing Statements
 *   #admin-channels — 2-Step Provider Onboarding Wizard, 13-Provider Catalog & Route-Grouped Channels
 *   #admin-skills  — Team Skill Policy, Default Stars & Office Connector Presets
 *   #admin-members — Departments, Members (incl. Ops Role), CSV Import & Budget Approvals
 * Strict CSP compliant: ZERO inline styles or inline event handlers.
 */

const LOCAL_BRIDGE_BASE = "http://127.0.0.1:18789";

const UNIFIED_PROVIDER_PRESETS = [
  {id: "openai", label: "OpenAI", base: "https://api.openai.com/v1", auth: "bearer", source: "official", proto: "both", model: "gpt-4.1", display: "OpenAI GPT-4.1", ip: "14.50", cp: "3.63", op: "58.00", input_limit: 1000000, output_limit: 32768},
  {id: "anthropic", get label() { return isTech() ? "Anthropic Claude" : "Claude"; }, base: "https://api.anthropic.com/v1", auth: "x-api-key", source: "official", proto: "anthropic_messages", model: "claude-sonnet-4-5", display: "Claude Sonnet 4.5", ip: "21.75", cp: "2.18", op: "108.75", input_limit: 200000, output_limit: 64000},
  {id: "deepseek", get label() { return L("DeepSeek 官方", "DeepSeek Official"); }, base: "https://api.deepseek.com/v1", auth: "bearer", source: "official", proto: "chat_completions", model: "deepseek-chat", display: "DeepSeek V3", ip: "2.00", cp: "0.50", op: "8.00", input_limit: 128000, output_limit: 8192},
  {id: "gemini", label: "Google Gemini", base: "https://generativelanguage.googleapis.com/v1beta/openai", auth: "bearer", source: "official", proto: "chat_completions", model: "gemini-2.5-pro", display: "Gemini 2.5 Pro", ip: "9.06", cp: "2.27", op: "72.50", input_limit: 1000000, output_limit: 65536},
  {id: "dashscope", get label() { return L("通义百炼 (Qwen)", "DashScope (Qwen)"); }, base: "https://dashscope.aliyuncs.com/compatible-mode/v1", auth: "bearer", source: "official", proto: "chat_completions", model: "qwen3-coder-plus", get display() { return L("通义千问 Coder Plus", "Qwen Coder Plus"); }, ip: "3.50", cp: "0.70", op: "7.00", input_limit: 262144, output_limit: 32768},
  {id: "openrouter", label: "OpenRouter", base: "https://openrouter.ai/api/v1", auth: "bearer", source: "proxy", proto: "chat_completions", model: "claude-sonnet-4-5", upstream_model: "anthropic/claude-sonnet-4.5", display: "OpenRouter Claude", ip: "21.75", cp: "2.18", op: "108.75", input_limit: 200000, output_limit: 64000},
  {id: "azure", label: "Azure OpenAI", base: "https://YOUR-RESOURCE.openai.azure.com/openai/deployments/YOUR-DEPLOY?api-version=2024-10-21", auth: "api-key", source: "official", proto: "chat_completions", model: "gpt-4.1", display: "Azure GPT-4.1", ip: "14.50", cp: "3.63", op: "58.00", input_limit: 1000000, output_limit: 32768},
  {id: "ollama", get label() { return L("本地 Ollama", "Local Ollama"); }, base: "http://127.0.0.1:11434/v1", auth: "none", source: "local", proto: "chat_completions", model: "qwen3:32b", get display() { return L("本地 Qwen3 32B", "Local Qwen3 32B"); }, ip: "0.00", cp: "0.00", op: "0.00", input_limit: 131072, output_limit: 16384},
  {id: "vllm", label: "vLLM / SGLang", base: "http://127.0.0.1:8000/v1", auth: "bearer", source: "local", proto: "chat_completions", model: "qwen3-coder", get display() { return L("私有化推理模型", "Private inference"); }, ip: "0.00", cp: "0.00", op: "0.00"},
  {id: "newapi", label: "New API / OneAPI", base: "http://127.0.0.1:3000/v1", auth: "bearer", source: "proxy", proto: "chat_completions", model: "deepseek-chat", get display() { return L("聚合网关模型", "Gateway model"); }, ip: "2.00", cp: "0.50", op: "8.00", input_limit: 128000, output_limit: 8192},
  {id: "litellm", label: "LiteLLM Proxy", base: "http://127.0.0.1:4000/v1", auth: "bearer", source: "proxy", proto: "chat_completions", model: "gpt-4.1", get display() { return L("LiteLLM 网关模型", "LiteLLM gateway"); }, ip: "14.50", cp: "3.63", op: "58.00", input_limit: 1000000, output_limit: 32768},
  {id: "sub2api", get label() { return L("Sub2API 双协议", "Sub2API dual protocol"); }, base: "http://127.0.0.1:8080/v1", auth: "bearer", source: "proxy", proto: "both", model: "gpt-5.2-codex", display: "Codex via Sub2API", ip: "12.69", cp: "1.27", op: "101.50", input_limit: 272000, output_limit: 65536},
  {id: "openai_compatible", get label() { return L("自定义 OpenAI 兼容", "Custom OpenAI-compatible"); }, base: "https://api.example.com/v1", auth: "bearer", source: "proxy", proto: "chat_completions", model: "custom-model", get display() { return L("自定义模型", "Custom model"); }, ip: "2.00", cp: "0.50", op: "8.00"}
];

const FALLBACK_MODEL_CATALOG = [
  {model: "deepseek-chat", get display_name() { return L("DeepSeek V3 (日常对话与编码)", "DeepSeek V3 (chat and coding)"); }, provider: "deepseek", protocol: "chat_completions", official_input_cny_1m: 2.0, official_cached_cny_1m: 0.5, official_output_cny_1m: 8.0, input_limit: 128000, output_limit: 8192},
  {model: "deepseek-reasoner", get display_name() { return L("DeepSeek R1 (深度推理)", "DeepSeek R1 (reasoning)"); }, provider: "deepseek", protocol: "chat_completions", official_input_cny_1m: 4.0, official_cached_cny_1m: 1.0, official_output_cny_1m: 16.0, input_limit: 128000, output_limit: 32768},
  {model: "gpt-5.2-codex", get display_name() { return L("GPT-5.2 Codex (研发旗舰)", "GPT-5.2 Codex (development)"); }, provider: "openai", protocol: "both", official_input_cny_1m: 12.69, official_cached_cny_1m: 1.27, official_output_cny_1m: 101.50, input_limit: 272000, output_limit: 65536},
  {model: "claude-sonnet-4-5", display_name: "Claude Sonnet 4.5", provider: "anthropic", protocol: "anthropic_messages", official_input_cny_1m: 21.75, official_cached_cny_1m: 2.18, official_output_cny_1m: 108.75, input_limit: 200000, output_limit: 64000},
  {model: "gemini-2.5-pro", display_name: "Google Gemini 2.5 Pro", provider: "gemini", protocol: "chat_completions", official_input_cny_1m: 9.06, official_cached_cny_1m: 2.27, official_output_cny_1m: 72.50, input_limit: 1000000, output_limit: 65536},
  {model: "qwen3-coder-plus", get display_name() { return L("通义千问 Qwen3 Coder Plus", "Qwen3 Coder Plus"); }, provider: "dashscope", protocol: "chat_completions", official_input_cny_1m: 3.5, official_cached_cny_1m: 0.7, official_output_cny_1m: 7.0, input_limit: 262144, output_limit: 32768},
  {model: "gpt-4.1", display_name: "OpenAI GPT-4.1", provider: "openai", protocol: "both", official_input_cny_1m: 14.50, official_cached_cny_1m: 3.63, official_output_cny_1m: 58.00, input_limit: 1000000, output_limit: 32768},
  {model: "qwen3:32b", get display_name() { return L("本地 Ollama · Qwen3 32B", "Local Ollama · Qwen3 32B"); }, provider: "ollama", protocol: "chat_completions", official_input_cny_1m: 0.0, official_cached_cny_1m: 0.0, official_output_cny_1m: 0.0, input_limit: 131072, output_limit: 16384}
];

const OFFICE_CONNECTOR_PRESETS = {
  dingtalk_cli: {preset: "dingtalk_cli", slug: "dingtalk-cli", get name() { return L("钉钉办公 CLI (dws)", "DingTalk CLI (dws)"); }, kind: "cli_tool", auth_mode: "per_user", transport: "stdio", command: "dws", package: "@dingtalk-real-ai/dws", install_hint: "npm install -g @dingtalk-real-ai/dws", auth_command: "dws auth login", get summary() { return L("使用个人钉钉账号读写文档、表格、日程与群消息", "Use your DingTalk account to manage documents, sheets, calendars and group messages"); }},
  feishu_cli: {preset: "feishu_cli", slug: "feishu-cli", get name() { return L("飞书办公 CLI", "Feishu CLI"); }, kind: "cli_tool", auth_mode: "per_user", transport: "stdio", command: "lark-cli", package: "@larksuite/cli", install_hint: "npm install -g @larksuite/cli", auth_command: "lark-cli auth login", get summary() { return L("使用个人飞书身份操作云文档、多维表格与日程", "Use your Feishu account for docs, Base and calendars"); }},
  wecom_cli: {preset: "wecom_cli", slug: "wecom-cli", get name() { return L("企业微信 CLI", "WeCom CLI"); }, kind: "cli_tool", auth_mode: "per_user", transport: "stdio", command: "wecom-cli", package: "@wecom/wecom-cli", install_hint: "npm install -g @wecom/wecom-cli", auth_command: "wecom-cli auth login", get summary() { return L("连接企业微信文档、微盘、邮件与日程", "Access WeCom docs, Drive, mail and calendars"); }},
  github_mcp: {preset: "github_mcp", slug: "github-mcp", name: "GitHub MCP", kind: "mcp", auth_mode: "per_user", transport: "streamable_http", endpoint_url: "https://api.githubcopilot.com/mcp/", get summary() { return L("查询仓库、PR、Issue 与代码检索", "Search repositories, pull requests, issues and code"); }},
  custom: {preset: "custom", slug: "", name: "", kind: "mcp", auth_mode: "shared", transport: "streamable_http", endpoint_url: "", summary: ""}
};

const HERO_CLIENTS = [
  {id: "codex", label: "Codex", tag: "Responses"},
  {id: "claude_code", label: "Claude Code", tag: "Anthropic"},
  {id: "cursor", label: "Cursor", tag: "IDE"},
  {id: "qwen_code", label: "Qwen Code", tag: "CLI"},
  {id: "opencode", label: "OpenCode", tag: "CLI"},
  {id: "cherry_studio", label: "Cherry Studio", tag: "Desktop"}
];

const ASSISTANT_DOWNLOADS = [
  {target: "windows-x64", label: "Windows 10/11"},
  {target: "macos-arm64", label: "macOS Apple Silicon"},
  {target: "macos-x64", label: "macOS Intel"},
  {target: "linux-x64", label: "Linux x64"},
  {target: "linux-arm64", label: "Linux ARM64"}
];

let copyCodeBank = [];

function registerCopyCode(text) {
  const idx = copyCodeBank.length;
  copyCodeBank.push(String(text || ""));
  return String(idx);
}

function renderCodeCard(title, content, copyLabel = L("一键复制", "Copy")) {
  if (!content) return "";
  const idx = registerCopyCode(content);
  return `<div class="code-card">
    <div class="code-card-head">
      <span>${e(title)}</span>
      ${button(copyLabel, "copy-code-idx", idx, "sm")}
    </div>
    <pre class="code-card-pre"><code>${e(content)}</code></pre>
  </div>`;
}

function isSelfHosted() {
  return Boolean(state.me?.self_hosted ?? state.auth?.self_hosted ?? isCommunityEdition());
}

function portalSubBrandText() {
  const tenantName = (state.me?.tenant_name || state.auth?.tenant_name || "").trim();
  const brand = currentBrandName();
  if (tenantName && tenantName !== brand && !tenantName.includes("YUE")) {
    return `${tenantName} · ${brand}`;
  }
  return brand;
}

function formatCNYPrecise(microVal, emptyText = "—") {
  return fmtMoney(microVal, emptyText);
}

function compactTokens(n) {
  return fmtCompactTokens(n);
}

function signedMicro(raw) {
  const trimmed = String(raw || "").trim();
  if (!trimmed) throw new Error(L("请输入有效金额", "Enter a valid amount"));
  const negative = trimmed.startsWith("-");
  const unsigned = trimmed.replace(/^[+-]/, "").trim();
  const base = micro(unsigned);
  if (!base) throw new Error(L("请输入有效金额", "Enter a valid amount"));
  return (negative ? -1n : 1n) * BigInt(base);
}

function generateRandomPasscode(len = 14) {
  const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789";
  const bytes = new Uint8Array(len);
  if (globalThis.crypto?.getRandomValues) crypto.getRandomValues(bytes);
  else for (let i = 0; i < len; i++) bytes[i] = Math.floor(Math.random() * 256);
  return Array.from(bytes, b => alphabet[b % alphabet.length]).join("");
}

async function submitPortalLogin(accountRaw, code) {
  const account = String(accountRaw || "").trim();
  if (!account) return send("/preview/login", {code});
  for (const [path, payload] of [
    ["/preview/login", {account, code}],
    ["/preview/login", {username: account, code}],
    ["/api/v1/session", {account, code}]
  ]) {
    try {
      return await send(path, payload);
    } catch (err) {
      if (err.status !== 400 && err.status !== 404) throw err;
    }
  }
  return send("/preview/login", {code});
}

async function submitAcceptInvite(invite, code, usernameRaw = "") {
  const username = String(usernameRaw || "").trim();
  if (username) {
    try {
      return await send("/preview/accept-invite", {invite, code, username});
    } catch (err) {
      if (err.status !== 400) throw err;
    }
  }
  return send("/preview/accept-invite", {invite, code});
}

function personalKeyStorageKey() {
  if (!state.me) return "yue-personal-key/anon";
  return `yue-personal-key/${state.me.tenant_id}/${state.me.member_id}`;
}

function isKeyRememberLocalEnabled() {
  try { return localStorage.getItem("yue-remember-key-local") === "1"; } catch { return false; }
}

function getSavedPersonalKey() {
  try {
    return sessionStorage.getItem(personalKeyStorageKey()) || localStorage.getItem(personalKeyStorageKey()) || "";
  } catch {
    return "";
  }
}

function savePersonalKeyLocal(token, rememberInLocal = isKeyRememberLocalEnabled()) {
  try {
    if (!token) {
      sessionStorage.removeItem(personalKeyStorageKey());
      localStorage.removeItem(personalKeyStorageKey());
    } else {
      sessionStorage.setItem(personalKeyStorageKey(), token);
      if (rememberInLocal) localStorage.setItem(personalKeyStorageKey(), token);
      else localStorage.removeItem(personalKeyStorageKey());
    }
  } catch {}
}

function renderAdminSetupBanner() {
  if (currentRole() !== "admin") return "";
  const channelCount = state.modelChannels?.length ?? state.adminChannelCount ?? 0;
  if (channelCount > 0) return "";
  return `<section class="setup-banner" aria-label="${e(L("首次开通指引", "Get started"))}">
    <div>
      <strong>${e(L("尚未接入模型渠道 · 2 步即可开启团队 AI 工作台", "Connect a model channel to open your team's workspace"))}</strong>
      <small class="muted">${e(isTech() ? L("支持 OpenAI、Anthropic、DeepSeek、Gemini、通义百炼、Ollama、Sub2API 等 13 种模型源，自动拉取模型列表与主备容灾。", "Choose from 13 sources including OpenAI, Anthropic, DeepSeek, Gemini, DashScope, Ollama and Sub2API. Discover models and configure failover.") : L("选择模型供应方，再选择团队可用的模型。", "Choose a provider and select models for the team."))}</small>
    </div>
    <div class="actions">
      ${button(L("2 步快速接入供应方", "Connect provider in two steps"), "provider-wizard-open", "", "primary")}
      <a class="btn" href="#admin-channels">${e(L("前往模型渠道", "Open Providers"))}</a>
    </div>
  </section>`;
}

function shareBarHTML(part, total, warn = false) {
  const pct = total > 0 ? Math.min(100, Math.max(0, Math.round((Number(part || 0) / Number(total)) * 100))) : 0;
  const bucket = Math.round(pct / 5) * 5;
  return `<div class="share-track" aria-hidden="true"><div class="share-fill w-${e(bucket)}${warn ? " warn" : ""}"></div></div>`;
}

function skillFilesFromManifest(skill) {
  if (Array.isArray(skill?.files) && skill.files.length) return skill.files;
  const files = Array.isArray(skill?.manifest?.files) ? skill.manifest.files : [];
  return files.map(f => (typeof f === "string" ? f : f?.path || "")).filter(Boolean);
}

function skillScriptLanguages(skill) {
  const files = skillFilesFromManifest(skill);
  const langs = new Set();
  for (const f of files) {
    if (/\.py$/i.test(f)) langs.add("Python");
    else if (/\.(sh|bash|zsh|ps1|bat|cmd)$/i.test(f)) langs.add("Shell");
    else if (/\.(js|mjs|cjs|ts)$/i.test(f)) langs.add("Node/TS");
    else if (/\.go$/i.test(f)) langs.add("Go");
  }
  return Array.from(langs);
}

function skillHasScripts(skill) {
  if (skill?.has_scripts) return true;
  return skillScriptLanguages(skill).length > 0;
}

function bumpPatchVersion(ver) {
  const parts = String(ver || "1.0.0").split(".").map(n => Number.parseInt(n, 10));
  if (parts.length === 3 && parts.every(Number.isFinite)) {
    return `${parts[0]}.${parts[1]}.${parts[2] + 1}`;
  }
  return "1.0.1";
}

function formatSingleMCPConnectorJSON(c, httpType = "http") {
  const entry = {};
  if (c.transport === "stdio") {
    entry.command = c.command || "";
    if (Array.isArray(c.args) && c.args.length) entry.args = c.args;
    if (Array.isArray(c.env_keys) && c.env_keys.length) {
      entry.env = Object.fromEntries(c.env_keys.map(k => [k, `\${${k}}`]));
    }
  } else if (c.transport === "sse") {
    entry.type = "sse";
    entry.url = c.endpoint_url || "";
  } else {
    entry.type = httpType;
    entry.url = c.endpoint_url || "";
  }
  return JSON.stringify({mcpServers: {[c.slug]: entry}}, null, 2);
}

/* --------------------------------------------------------------------------
 * Local Desktop Helper Bridge (127.0.0.1:18789)
 * -------------------------------------------------------------------------- */
const SKILL_TARGETS = {codex: "Codex", claude_code: "Claude Code", cursor: "Cursor", opencode: "OpenCode", qwen_code: "Qwen Code", gemini_cli: "Gemini CLI"};
const skillTargetKey = "yue-skill-install-targets";

function getSelectedSkillTargets() {
  try {
    const saved = JSON.parse(readPref(skillTargetKey, "[]"));
    const targets = Object.keys(SKILL_TARGETS).filter(key => Array.isArray(saved) && saved.includes(key));
    if (targets.length) return targets;
  } catch {}
  const defaults = (state.localBridge?.targets || []).filter(t => t.default_on).map(t => t.id);
  const selected = Object.keys(SKILL_TARGETS).filter(id => defaults.includes(id));
  return selected.length ? selected : ["codex"];
}

function skillTargetPicker() {
  const targets = getSelectedSkillTargets();
  return `<div class="skill-targets" role="group" aria-label="${e(L("安装目标", "Target clients"))}">
    <strong>${e(L("安装目标", "Target clients"))}</strong>${Object.entries(SKILL_TARGETS).map(([key, name]) =>
      `<label class="inline"><input type="checkbox" name="skill_target" value="${e(key)}" ${targets.includes(key) ? "checked" : ""}>${e(name)}</label>`).join("")}
  </div>`;
}

function updateSkillTargets(el) {
  const checked = el.closest(".skill-targets").querySelectorAll("input:checked");
  const targets = Array.from(checked, box => box.value);
  if (!targets.length) targets.push("codex");
  writePref(skillTargetKey, JSON.stringify(targets));
  document.querySelectorAll(".skill-targets input").forEach(box => { box.checked = targets.includes(box.value); });
  document.querySelectorAll("[data-skill-install-btn]").forEach(btn => {
    if (!btn.classList.contains("good-btn")) btn.textContent = skillInstallLabel();
  });
}

function skillInstallLabel() {
  const targets = getSelectedSkillTargets();
  return targets.length === 1 && targets[0] === "codex" ? t("skills.installToCodex") : L("安装到所选客户端", "Install to selected");
}

function skillReadyHint(displayName, targets, prompt = "") {
  const hint = L(prompt || `用「${displayName}」这个技能帮我完成今天的任务`, `Use the ${displayName} skill to help with today's work.`);
  const note = targets.includes("codex") ? L("如 Codex 正在运行，新开会话即可生效", "If Codex is running, open a new session to activate")
    : L("请在所选客户端新开会话", "Start a new session in the selected clients");
  return `<div class="skill-ready-hint"><div class="inline"><code class="mono">${e(hint)}</code>
    ${button(L("复制触发口令", "Copy prompt"), "copy-text", hint, "sm")}</div><small>${e(note)}</small></div>`;
}

let pendingBridgeProbe;
function probeLocalAgentBridge() {
  if (!pendingBridgeProbe) pendingBridgeProbe = readLocalBridge().finally(() => { pendingBridgeProbe = null; });
  return pendingBridgeProbe;
}

async function readLocalBridge() {
  const ctrl = new AbortController();
  const timer = setTimeout(() => ctrl.abort(), 900);
  try {
    const res = await fetch(`${LOCAL_BRIDGE_BASE}/bridge/ping`, {method: "GET", signal: ctrl.signal, cache: "no-store"});
    const data = res.ok ? await res.json() : null;
    const list = key => Array.isArray(data[key]) ? data[key] : [];
    state.localBridge = data?.ok ? {
      view_mode: data.view_mode, local_connectors: list("local_connectors"),
      installed_skills: Array.isArray(data.installed_skills) ? data.installed_skills : null,
      pair_pending: data.pair_pending, last_sync_at: data.last_sync_at, last_sync_result: data.last_sync_result,
      last_sync_summary: data.last_sync_summary, skill_sync_interval_sec: data.skill_sync_interval_sec,
      sync_errors: list("sync_errors"), conflicts: list("conflicts"), checked_at: new Date().toISOString(),
      ok: true, version: data.version, logged_in: data.logged_in,
      server_url: data.server_url, tenant_name: data.tenant_name, user_name: data.user_name, targets: list("targets")
    } : null;
    adoptHelperView(state.localBridge?.view_mode);
    return state.localBridge;
  } catch {
    state.localBridge = null;
    return null;
  } finally {
    state.bridgeChecked = true;
    state.installedSkills = state.localBridge?.installed_skills || [];
    clearTimeout(timer);
  }
}

async function fetchBridgeJSON(path, options, timeoutMs) {
  const ctrl = new AbortController();
  const timer = setTimeout(() => ctrl.abort(), timeoutMs);
  try {
    const res = await fetch(LOCAL_BRIDGE_BASE + path, {...options, redirect: "error", signal: ctrl.signal});
    return {res, data: await res.json().catch(() => null)};
  } catch {
    throw Object.assign(new Error(), {code: path === "/bridge/pair" ? "PAIR_OFFLINE" : "BRIDGE_OFFLINE"});
  } finally {
    clearTimeout(timer);
  }
}

async function fetchBridgeInstallNonce() {
  const {res, data} = await fetchBridgeJSON("/bridge/install-nonce", {method: "GET", cache: "no-store"}, 3000);
  if (!res.ok || typeof data?.bridge_nonce !== "string" || !data.bridge_nonce) {
    throw Object.assign(new Error(), {code: data?.code || "BRIDGE_NONCE_INVALID", status: res.status});
  }
  return {nonce: data.bridge_nonce};
}

function bridgeSyncSummary() {
  const b = state.localBridge;
  if (!b) return `<p class="muted">${e(simpleTerm("offline"))}</p>`;
  const time = b.last_sync_at && new Date(b.last_sync_at).toLocaleTimeString(getLang(), {hour: "2-digit", minute: "2-digit", hourCycle: "h23"});
  const result = {
    unchanged: L("技能已是最新", "Skills are up to date"),
    updated: L("技能已更新", "Skills updated"),
    partial: L("部分技能需要处理", "Some skills need attention"),
    error: L("未能更新技能，请打开本地助手查看", "Open the helper to check the update issue")
  }[b.last_sync_result];
  const conflicts = [...b.conflicts];
  for (const item of state.installedSkills) {
    if (item.update_conflict && !conflicts.some(c => c.slug === item.slug)) conflicts.push(item);
  }
  let summary = result;
  if (b.last_sync_result && b.last_sync_summary) {
    const zh = b.last_sync_result === "unchanged" && b.last_sync_summary === "已是最新" ? result : b.last_sync_summary;
    summary = L(zh, result || b.last_sync_summary);
  }
  if (!summary && (conflicts.length || b.sync_errors.length)) summary = L("有技能需要处理", "Skills need attention");
  if (!summary) summary = b.installed_skills ? simpleTerm("sync", L("技能同步", "Skill sync"))
    : L("请更新本地助手以查看安装情况", "Update the helper to view local installs");
  const errors = !isTech() && ["partial", "error"].includes(b.last_sync_result) ? b.sync_errors : [];
  return `<div class="stack-tight">
    <small class="muted">${e(summary)}${time ? e(L(` · ${time} 自动检查`, ` · Checked automatically at ${time}`)) : ""}</small>
    ${errors.map(item => {
      const name = item.slug && item.name;
      const text = name ? L(`${name}：${item.message}`, `${name}: ${item.message}`) : item.message;
      return `<div class="callout warn"><div>${e(text)}</div>
        ${item.hint ? `<small>${e(L("怎么办：", "Next step: ") + item.hint)}</small>` : ""}</div>`;
    }).join("")}
    ${b.sync_errors.length && !conflicts.length ? `<a href="yue://open?tab=skills">${e(L("去本地助手处理", "Resolve in the helper"))}</a>` : ""}
    ${conflicts.map(c => {
      const name = c.name || state.installedSkills.find(s => s.slug === c.slug)?.name || L("技能", "Skill");
      const text = c.reason === "revoked_local_modified"
        ? L(`“${name}”已被公司下架，你的修改已保留`, `Your team removed “${name}”. Your edits are safe.`)
        : L(`“${name}”公司发布了新版本，你的修改已保留`, `Your team updated “${name}”. Your edits are safe.`);
      return `<div class="callout warn">${e(text)}
        <a href="yue://open?tab=skills">${e(L("去本地助手处理", "Resolve in the helper"))}</a></div>`;
    }).join("")}
    ${isTech() ? `<small class="mono">${e(L("来源", "Source"))} · bridge · ${e(date(b.checked_at))} · ${e(date(b.last_sync_at))} · ${e(b.last_sync_summary)} ${b.skill_sync_interval_sec ? e(b.skill_sync_interval_sec) + "s" : ""}</small>
      ${[...b.sync_errors, ...b.conflicts].map(item => `<details><summary>${e([item.name, item.slug, item.target, item.message || item.reason].filter(Boolean).join(" · "))}</summary><pre>${e(JSON.stringify(item, null, 2))}</pre></details>`).join("")}` : ""}
  </div>`;
}

function helperTarget() {
  const platform = navigator.userAgentData?.platform || navigator.platform || navigator.userAgent;
  if (/mac/i.test(platform)) {
    const intel = /x86_64|x64/i.test(platform) || navigator.userAgentData?.architecture === "x86";
    return intel ? "macos-x64" : "macos-arm64";
  }
  return /win/i.test(platform) ? "windows-x64" : "linux-x64";
}

function helperChecksum(target) {
  for (const source of [state.heroSetup, state.me, state.auth]) {
    const bundles = source?.deployment_bundles;
    const item = Array.isArray(bundles) ? bundles.find(d => d.target === target) : bundles?.[target];
    if (item?.sha256 || item?.checksum) return item.sha256 || item.checksum;
  }
}

function helperDownload() {
  const target = helperTarget();
  const link = d => {
    const primary = d.target === target;
    const mac = d.target.startsWith("macos");
    const tip = mac ? L("右键「打开」→ 再点「打开」。仍被拦截？系统设置 › 隐私与安全性 › 仍要打开", "Right-click Open → Open again. Still blocked? System Settings › Privacy & Security › Open Anyway")
      : d.target.startsWith("windows") ? L("「更多信息」→「仍要运行」", "More info → Run anyway")
      : L("解压后打开本地助手", "Extract the archive and open the helper");
    const checksum = isTech() && (d.sha256 || helperChecksum(d.target));
    return `<div class="helper-download">
      <a class="btn ${primary ? "primary" : "sm"}" href="/api/v1/deployment-bundles/${e(d.target)}" download>${e(primary ? L("下载本地助手 · ", "Download helper · ") + d.label : d.label)}</a>
      <small>${e(tip)}</small>
      ${isTech() && mac ? `<code>${e("xattr -cr <app>")}</code>` : ""}
      ${isTech() && checksum ? `<code>SHA-256 ${e(checksum)}</code>` : ""}
    </div>`;
  };
  return `<div class="stack-tight">${link(ASSISTANT_DOWNLOADS.find(d => d.target === target))}
    <details><summary>${e(L("其他系统", "Other systems"))}</summary>
    ${ASSISTANT_DOWNLOADS.filter(d => d.target !== target).map(link).join("")}</details></div>`;
}

function showOfflineInstallDialog(slug, verId, targets, displayName) {
  const launcher = `yue://install-skill?slug=${encodeURIComponent(slug)}&version_id=${encodeURIComponent(verId)}&targets=${encodeURIComponent(targets.join(","))}`;
  const cliCmd = `yue skills install ${slug}`;
  const downloadURL = `/api/v1/skills/${encodeURIComponent(verId)}/bundle.zip`;
  showDialog(`${L("安装技能 ·", "Install skill ·")} ${displayName}`, `<div class="stack">
    <div class="callout warn">
      ${e(L("暂未连接到支持安全安装的本地助手，请启动或更新助手。", "Start or update the local helper to enable secure installation."))}
    </div>
    ${button(L("打开/下载本地助手", "Open or download helper"), "open-helper-download", "", "primary")}
    ${isTech() ? `<a class="btn" href="${e(launcher)}">${e(launcher)}</a>
      ${renderCodeCard(L("终端安装命令", "Terminal command"), cliCmd, L("复制安装命令", "Copy install command"))}` : ""}
    <details ${isTech() ? "open" : ""}><summary>${e(L("其他方式", "Other options"))}</summary>
      <div class="actions">
        <a class="btn" href="${e(downloadURL)}" download>${e(L("下载技能包 (.zip)", "Download skill (.zip)"))}</a>
        ${button(L("先在网页在线试跑", "Try in chat"), "skill-try-playground", verId)}
      </div>
    </details>
  </div>`);
}

async function installSkillViaBridge(skillVersionId, targets) {
  const all = [...(state.skills || []), ...(state.homeSkills || []), ...(state.installedSkills || []), ...(state.adminSkills || [])];
  const sk = all.find(s => s.skill_version_id === skillVersionId || s.version_id === skillVersionId || s.id === skillVersionId || s.latest_version_id === skillVersionId || s.slug === skillVersionId);
  const slug = sk?.slug || (state.playground?.activeSkillVersionId === skillVersionId && state.playground.activeSkillSlug) || skillVersionId;
  const displayName = sk?.display_name || sk?.name || (isTech() ? slug : L("团队技能", "Team skill"));
  const verId = sk?.latest_version_id || sk?.skill_version_id || skillVersionId;

  const escSel = s => (globalThis.CSS?.escape ? CSS.escape(s) : String(s).replace(/["\\]/g, "\\$&"));
  const cardBtn = document.querySelector(`[data-skill-install-btn="${escSel(verId)}"]`);
  const progWrap = document.querySelector(`[data-skill-prog="${escSel(verId)}"]`);
  const progFill = progWrap?.querySelector(".quota-progress-fill");

  const setProgress = (bucket, label) => {
    if (progWrap) progWrap.hidden = false;
    if (progFill) progFill.className = `quota-progress-fill w-${bucket}`;
    if (cardBtn && label) cardBtn.textContent = label;
  };

  const originalLabel = cardBtn?.textContent;
  let installed = false;
  setProgress(35, t("skills.installing"));
  try {
    const bridge = await probeLocalAgentBridge();
    targets ??= getSelectedSkillTargets();
    if (!bridge) return showOfflineInstallDialog(slug, verId, targets, displayName);
    if (bridge.logged_in === false) throw Object.assign(new Error(), {code: "DIRECT_NOT_LOGGED_IN"});

    for (let attempt = 0; attempt < 2; attempt++) {
      const {nonce} = await fetchBridgeInstallNonce();
      setProgress(70, t("skills.installing"));
      const {res, data} = await fetchBridgeJSON("/bridge/install-skill", {
        method: "POST", headers: {"Content-Type": "application/json", "X-YUE-Bridge-Nonce": nonce},
        body: JSON.stringify({version_id: verId, slug, targets})
      }, 15000);
      if (res.status === 403 && data?.code === "BRIDGE_NONCE_INVALID" && attempt === 0) continue;
      if (!res.ok || !data?.ok) {
        throw Object.assign(new Error(), {code: data?.code, status: res.status, payload: data, traceId: data?.trace_id});
      }
      installed = true;
      if (dialog.open) dialog.close();
      message(`${displayName} · ${L("安装完成", "Installation complete")} · ${targets.map(k => SKILL_TARGETS[k]).join(", ")}`);
      await render();
      return;
    }
  } catch (err) {
    if (err.code === "DIRECT_NOT_LOGGED_IN" && state.localBridge) {
      state.localBridge.logged_in = false;
      const hero = document.querySelector(".onboarding-hero");
      if (hero) hero.outerHTML = onboardingHero(state.homeOnboarding);
      clearTimeout(helperCheck);
      waitForHelper(revision);
    }
    err.bridge = "install";
    message(err, true);
  } finally {
    if (progWrap) progWrap.hidden = true;
    if (!installed && cardBtn) cardBtn.textContent = originalLabel;
  }
}

/* ============================================================================
 * 1. Employee #home — Visual Readiness Strip, Guided First Task & Client Setup
 * ============================================================================ */

function buildLocalClientSetupFallback(model, token, availableModels = []) {
  const gwOpenAI = location.origin + "/gateway/v1";
  const gwAnthropic = location.origin + "/gateway";
  const safeKey = token || "<YOUR_YUE_API_KEY>";
  const m = model || availableModels[0] || "deepseek-chat";
  const codexToml = `model = "${m}"\nmodel_provider = "yue"\n\n[model_providers.yue]\nname = "YUE AI Gateway"\nbase_url = "${gwOpenAI}"\nwire_api = "responses"\nrequires_openai_auth = false\nsupports_websockets = false\nhttp_headers = { Authorization = "Bearer ${safeKey}" }\n`;
  const claudeSettings = JSON.stringify({env: {ANTHROPIC_BASE_URL: gwAnthropic, ANTHROPIC_AUTH_TOKEN: safeKey, ANTHROPIC_MODEL: m}}, null, 2);
  const qwenSettings = JSON.stringify({env: {OPENAI_BASE_URL: gwOpenAI, OPENAI_API_KEY: safeKey, OPENAI_MODEL: m}}, null, 2);
  const opencodeModels = {};
  for (const name of (availableModels.length ? availableModels : [m])) {
    opencodeModels[name] = {name, limit: {context: 128000, output: 16384}};
  }
  const opencodeJSON = JSON.stringify({
    $schema: "https://opencode.ai/config.json",
    model: `yue/${m}`,
    provider: {yue: {npm: "@ai-sdk/openai-compatible", name: currentBrandName(), options: {baseURL: gwOpenAI, apiKey: safeKey}, models: opencodeModels}}
  }, null, 2);
  const bashWrite = (dir, file, content, label) =>
    `mkdir -p ${dir} && cat <<'YUE_EOF' > ${dir}/${file}\n${content.trimEnd()}\nYUE_EOF\necho "✓ ${label} ${L("已接入网关", "Gateway connected")}"`;
  const psWrite = (relDir, file, content, label) =>
    `$dir = Join-Path $HOME "${relDir}"; New-Item -ItemType Directory -Force -Path $dir | Out-Null\n$content = @'\n${content.trimEnd()}\n'@\n[System.IO.File]::WriteAllText((Join-Path $dir "${file}"), $content + "\`n", (New-Object System.Text.UTF8Encoding($false)))\nWrite-Host "${label} ${L("已接入网关", "Gateway connected")}"`;
  return {
    gateway_base_url: gwOpenAI,
    anthropic_base_url: gwAnthropic,
    recommended_model: m,
    available_models: availableModels.length ? availableModels : [m],
    mcp_json: JSON.stringify({mcpServers: {}}, null, 2),
    clients: {
      codex: {
        title: "Codex", config_toml: codexToml,
        shell: `export YUE_API_KEY="${safeKey}"\nexport OPENAI_BASE_URL="${gwOpenAI}"\nexport OPENAI_API_KEY="${safeKey}"`,
        powershell: `$env:YUE_API_KEY = "${safeKey}"\n$env:OPENAI_BASE_URL = "${gwOpenAI}"\n$env:OPENAI_API_KEY = "${safeKey}"`,
        setup_bash: bashWrite("$HOME/.codex", "config.toml", codexToml, "Codex"),
        setup_powershell: psWrite(".codex", "config.toml", codexToml, "Codex")
      },
      claude_code: {
        title: "Claude Code", settings_json: claudeSettings,
        shell: `export ANTHROPIC_BASE_URL="${gwAnthropic}"\nexport ANTHROPIC_AUTH_TOKEN="${safeKey}"\nexport ANTHROPIC_MODEL="${m}"`,
        powershell: `$env:ANTHROPIC_BASE_URL = "${gwAnthropic}"\n$env:ANTHROPIC_AUTH_TOKEN = "${safeKey}"\n$env:ANTHROPIC_MODEL = "${m}"`,
        setup_bash: bashWrite("$HOME/.claude", "settings.json", claudeSettings, "Claude Code"),
        setup_powershell: psWrite(".claude", "settings.json", claudeSettings, "Claude Code")
      },
      cursor: {
        title: "Cursor", base_url: gwOpenAI,
        guide: `${L("1. 打开 Cursor Settings → Models", "1. Open Cursor Settings → Models")}\n${L("2. 开启 Override OpenAI Base URL，填入：", "2. Enable Override OpenAI Base URL and enter ")}${gwOpenAI}\n${L("3. 在 OpenAI API Key 填入：", "3. Enter the OpenAI API key ")}${safeKey}\n${L("4. 添加自定义模型：", "4. Add a custom model ")}${m}`,
        mcp_json: JSON.stringify({mcpServers: {}}, null, 2)
      },
      qwen_code: {
        title: "Qwen Code", settings_json: qwenSettings,
        shell: `export OPENAI_BASE_URL="${gwOpenAI}"\nexport OPENAI_API_KEY="${safeKey}"\nexport OPENAI_MODEL="${m}"`,
        powershell: `$env:OPENAI_BASE_URL = "${gwOpenAI}"\n$env:OPENAI_API_KEY = "${safeKey}"\n$env:OPENAI_MODEL = "${m}"`,
        setup_bash: bashWrite("$HOME/.qwen", "settings.json", qwenSettings, "Qwen Code"),
        setup_powershell: psWrite(".qwen", "settings.json", qwenSettings, "Qwen Code")
      },
      opencode: {
        title: "OpenCode", opencode_json: opencodeJSON,
        shell: `export OPENAI_BASE_URL="${gwOpenAI}"\nexport OPENAI_API_KEY="${safeKey}"\nexport OPENAI_MODEL="${m}"`,
        setup_bash: bashWrite("$HOME/.config/opencode", "opencode.json", opencodeJSON, "OpenCode"),
        setup_powershell: psWrite(".config\\opencode", "opencode.json", opencodeJSON, "OpenCode")
      },
      cherry_studio: {
        title: "Cherry Studio", base_url: gwOpenAI,
        guide: `${L("1. 打开 Cherry Studio → 设置 → 模型服务 → 添加「OpenAI」兼容服务", "1. Open Cherry Studio → Settings → Model Services and add an OpenAI-compatible provider")}\n${L("2. API 地址填入：", "2. Set the API URL to ")}${gwOpenAI}\n${L("3. API 密钥填入：", "3. Enter your API key ")}${safeKey}\n${L("4. 点击「管理」自动拉取可用模型（推荐", "4. Select Manage to fetch models (recommended ")} ${m}${L("）", ")")}`,
        mcp_json: JSON.stringify({mcpServers: {}}, null, 2)
      }
    }
  };
}

async function fetchHeroSetupData(selectedModel = "") {
  const token = getSavedPersonalKey() || state.lastMintedToken || "";
  const body = {};
  if (selectedModel) body.model = selectedModel;
  if (token) body.token = token;
  let setup = await send("/api/v1/me/client-setup", body, "POST").catch(() => null);
  if (!setup || !setup.clients) {
    const avail = (state.homeModels || []).map(m => m.public_name);
    setup = buildLocalClientSetupFallback(selectedModel || avail[0], token, avail);
  }
  state.heroSetup = setup;
  if (!state.heroModel || (setup.available_models?.length && !setup.available_models.includes(state.heroModel))) {
    state.heroModel = selectedModel || setup.recommended_model || setup.available_models?.[0] || "deepseek-chat";
  }
  return setup;
}

function agentInstallPrompt() {
  return `帮我安装并配置公司 YUE 工作台 CLI: ${location.origin}/cli-install.md`;
}

function renderAgentInstallCardHTML() {
  return `<section class="cc-hero agent-install-card" id="cc-hero-card" aria-label="${e(L("通过 AI Agent 安装工作台 CLI", "Install workbench CLI with an AI agent"))}">${renderHeroSetupInnerHTML()}</section>`;
}

function renderHeroSetupInnerHTML() {
  const activeMode = state.heroViewMode || "agent";
  const agentMode = activeMode !== "desktop" && activeMode !== "developer";
  const modeSwitcher = `<div class="sub-tabs" role="tablist" aria-label="${e(L("配置方式切换", "Setup method"))}">
    <button type="button" class="sub-tab-btn${agentMode ? " active" : ""}" data-action="hero-view-mode" data-value="agent">${e(L("通过 AI Agent 安装", "Install with an AI agent"))}</button>
    <button type="button" class="sub-tab-btn${activeMode === "desktop" ? " active" : ""}" data-action="hero-view-mode" data-value="desktop">${e(L("桌面助手客户端", "Desktop helper"))}</button>
    <button type="button" class="sub-tab-btn${activeMode === "developer" ? " active" : ""}" data-action="hero-view-mode" data-value="developer">${e(L("手动配置", "Manual setup"))}</button>
  </div>`;
  if (agentMode) {
    const prompt = agentInstallPrompt();
    return `<div class="cc-hero-head">
      <div>
        <h2>${e(L("仅需一行指令，在 Codex / Claude Code / Cursor 中使用工作台", "One prompt to use the workbench in Codex, Claude Code or Cursor"))}</h2>
        <p class="muted">${e(L("将下方提示词复制给你的 AI 助手，它会自动完成安装与浏览器授权引导。", "Copy this prompt into your AI assistant. It installs the CLI and guides you through browser sign-in."))}</p>
      </div>
      ${modeSwitcher}
    </div>
    <div class="agent-prompt-box"><span class="agent-prompt-label">${e(L("提示词", "Prompt"))}</span><code class="mono">${e(prompt)}</code></div>
    <div class="agent-install-actions">${button(L("复制提示词", "Copy prompt"), "copy-text", prompt, "primary")}</div>
    <div class="agent-install-foot">${e(L("✓ 配置完成后，新开一个 AI Agent 会话即可使用", "After setup, start a new agent session"))} · <a href="/cli-guide.md" target="_blank" rel="noopener">${e(L("使用指南", "Guide"))}</a> · <a href="/cli-install.md" target="_blank" rel="noopener">${e(L("CLI 文档", "CLI docs"))}</a></div>`;
  }

  const setup = state.heroSetup || buildLocalClientSetupFallback(state.heroModel, getSavedPersonalKey());
  const activeClient = state.heroClient || "codex";
  const activeSubTab = state.heroSubTab || "commands";
  const activeModel = state.heroModel || setup.recommended_model || setup.available_models?.[0] || "deepseek-chat";
  const token = getSavedPersonalKey() || state.lastMintedToken || "";
  const clientData = {...(setup.clients?.[activeClient] || setup.clients?.codex)};
  if (getLang() === "en-US") {
    if (clientData.guide) {
      const endpoint = clientData.base_url || setup.gateway_base_url || location.origin + "/gateway/v1";
      const models = setup.available_models?.join(", ") || activeModel;
      clientData.guide = activeClient === "cursor"
        ? `1. Open Cursor Settings → Models.\n2. Override the OpenAI Base URL with ${endpoint}\n3. Enter your personal API key.\n4. Add models from this list · ${models}\n5. For MCP, save the JSON below to ~/.cursor/mcp.json.`
        : `1. Open Cherry Studio → Settings → Model Services.\n2. Add an OpenAI-compatible provider at ${endpoint}\n3. Enter your personal API key.\n4. Select Manage to load your models · ${models}\n5. For MCP, choose Import from JSON and paste the settings below.`;
    }
    for (const key of ["setup_bash", "setup_powershell"]) {
      if (clientData[key]) clientData[key] = clientData[key].replace(/已接入 YUE 企业网关（原配置已备份为 (.+?)）/g,
        "connected to YUE (previous settings backed up to $1)");
    }
  }
  const gwOpenAI = setup.gateway_base_url || (location.origin + "/gateway/v1");
  const gwAnthropic = setup.anthropic_base_url || (location.origin + "/gateway");

  if (activeMode === "desktop") {
    const bridgeOnline = Boolean(state.localBridge?.ok);
    return `<div class="cc-hero-head">
      <div>
        <span class="cc-hero-kicker">${e(L("零代码 · 30 秒接入 Codex 与团队技能", "Connect Codex and team skills in 30 seconds"))}</span>
        <h2>${e(L("使用 YUE 本地助手一键配置", "Set up with the YUE helper"))}</h2>
        <p>${e(L("下载解压并登录账号，即可自动配置 Codex、Claude Code、Cursor、Qwen Code、OpenCode、Cherry Studio，并支持网页技能中心 1 秒直装。", "Download, extract and sign in to set up Codex, Claude Code, Cursor, Qwen Code, OpenCode and Cherry Studio. Install shared skills from your browser."))}</p>
      </div>
      ${modeSwitcher}
    </div>
    <div class="desktop-guide-grid">
      <div class="guide-step-card">
        <span class="step-num">1</span>
        <div>
          <strong>${e(L("下载并打开本地助手", "Download and open the helper"))}</strong>
          <small class="muted">${e(L("免安装复杂环境，双击运行后输入本工作台账号即可自动绑定。", "Run the helper and sign in with your workbench account."))}</small>
        </div>
      </div>
      <div class="guide-step-card">
        <span class="step-num">2</span>
        <div>
          <strong>${e(L("勾选常用 AI 客户端一键写入", "Select your AI clients"))}</strong>
          <small class="muted">${e(L("自动备份原配置，同步模型网关地址、API Key 与办公连接工具。", "Back up your settings and sync the gateway URL, API key and office tools."))}</small>
        </div>
      </div>
      <div class="guide-step-card">
        <span class="step-num">3</span>
        <div>
          <strong>${e(L("在技能中心点一下直装到 Codex", "Install skills from the Skill Center"))}</strong>
          <small class="muted">${e(L("安装完成后直接在 Codex 中用自然中文唤醒，如「用客户晨会这个技能…」。", "Ask Codex to use a skill by name, such as “Use the customer briefing skill”."))}</small>
        </div>
      </div>
    </div>
    <div class="assistant-bar-inner">
      <div class="inline">
        ${bridgeOnline
          ? `<span class="status good"><i class="status-dot good" aria-hidden="true"></i>${e(L("本地助手在线 (v", "Helper online (v"))}${e(state.localBridge.version || "1.0.0")})</span>`
          : `<span class="status"><i class="status-dot idle" aria-hidden="true"></i>${e(L("本地助手未启动（下载后打开即可直装技能）", "Helper offline. Open it to install skills."))}</span>`}
      </div>
      ${helperDownload()}
    </div>
    <div class="row">
      <small class="muted">${e(L("OpenAI 入口：", "OpenAI endpoint: "))}<code class="mono">${e(gwOpenAI)}</code> ${e(L("· Anthropic 入口：", "· Anthropic endpoint: "))}<code class="mono">${e(gwAnthropic)}</code></small>
      <div class="actions">
        <a class="btn sm" href="#skills">${e(L("去技能中心挑技能", "Browse skills"))}</a>
        <a class="btn primary sm" href="#playground">${e(L("直接网页在线对话 →", "Chat now →"))}</a>
      </div>
    </div>`;
  }

  // Developer Mode: 6-client commands + manual config files
  const modelChoices = (setup.available_models?.length ? setup.available_models : (state.homeModels || []).map(m => m.public_name));
  const uniqueModels = modelChoices.length ? Array.from(new Set(modelChoices)) : [activeModel];
  const modelOptions = uniqueModels.map(m => `<option value="${e(m)}" ${m === activeModel ? "selected" : ""}>${e(m)}</option>`).join("");

  const pillsHTML = HERO_CLIENTS.map(c => `<button type="button" class="client-pill${c.id === activeClient ? " active" : ""}" data-action="hero-client" data-value="${e(c.id)}">
    <span>${e(c.label)}</span><span class="client-pill-tag">${e(c.tag)}</span>
  </button>`).join("");

  const mintedBanner = state.lastMintedToken ? `<div class="callout good-callout compact-callout">
    <div class="row">
      <span><strong>${e(L("新密钥已生成并自动填入下方配置（完整明文仅展示一次）：", "New key added to your settings. Copy the full key now. It is only shown once."))}</strong> <code class="mono minted-token-code">${e(state.lastMintedToken)}</code></span>
      <div class="actions">
        ${button(L("复制密钥", "Copy key"), "copy-text", state.lastMintedToken, "primary sm")}
        ${button(L("关闭", "Dismiss"), "dismiss-minted-token", "", "sm")}
      </div>
    </div>
  </div>` : "";

  const pasteRow = state.showKeyPaste ? `<form id="hero-paste-key-form" class="cc-key-paste">
    <input name="token" class="mono" required placeholder="${e(L("粘贴已有个人密钥 yue_sk_...", "Paste your personal key yue_sk_..."))}" value="${e(token)}">
    <label class="inline small-check"><input type="checkbox" name="remember_local" ${isKeyRememberLocalEnabled() ? "checked" : ""}> ${e(L("记住到本机", "Remember on this device"))}</label>
    <button type="submit" class="btn primary sm">${e(L("填入配置", "Use this key"))}</button>
    ${button(L("取消", "Cancel"), "toggle-key-paste", "", "sm")}
  </form>` : "";

  const keyControlHTML = `<div class="field">
    <span>${e(L("个人 API Key (yue_sk_…)", "Personal API key (yue_sk_…)"))}</span>
    <div class="cc-key-box">
      ${token
        ? `<span class="status good">${e(L("✓ 已填入", "✓ Key added"))} ${e(token.slice(0, 10))}…${e(token.slice(-4))}</span>`
        : `<span class="status warn">${e(L("尚未填入真实密钥", "Key required"))}</span>`}
      <div class="actions">
        ${button(token ? L("重新生成新密钥", "Generate another key") : L("⚡ 一键生成专属密钥并填入配置", "⚡ Create and use a key"), "hero-mint-key", activeModel, token ? "sm" : "primary sm")}
        ${button(L("粘贴已有 Key", "Paste existing key"), "toggle-key-paste", "", "sm")}
      </div>
    </div>
    ${pasteRow}
  </div>`;

  let bodyBlocks = "";
  if (activeSubTab === "commands") {
    if (activeClient === "cursor" || activeClient === "cherry_studio") {
      const mcpTarget = activeClient === "cursor" ? "$HOME/.cursor/mcp.json" : "";
      const mcpBash = activeClient === "cursor" && clientData.mcp_json
        ? `mkdir -p "$HOME/.cursor" && cat <<'YUE_EOF' > "$HOME/.cursor/mcp.json"\n${clientData.mcp_json}\nYUE_EOF\necho "${L("✓ Cursor MCP 已写入 ~/.cursor/mcp.json", "✓ Cursor MCP saved to ~/.cursor/mcp.json")}"`
        : "";
      const mcpPS = activeClient === "cursor" && clientData.mcp_json
        ? `$dir = Join-Path $HOME ".cursor"; New-Item -ItemType Directory -Force -Path $dir | Out-Null\n$c = @'\n${clientData.mcp_json}\n'@\n[System.IO.File]::WriteAllText((Join-Path $dir "mcp.json"), $c, (New-Object System.Text.UTF8Encoding($false)))`
        : "";
      bodyBlocks = `<div class="grid3">
        <div class="gw-copy-row"><span><strong>Base URL</strong><br><code class="mono">${e(clientData.base_url || gwOpenAI)}</code></span>${button(L("复制", "Copy"), "copy-text", clientData.base_url || gwOpenAI, "sm")}</div>
        <div class="gw-copy-row"><span><strong>${e(L("默认模型", "Default model"))}</strong><br><code class="mono">${e(activeModel)}</code></span>${button(L("复制", "Copy"), "copy-text", activeModel, "sm")}</div>
        <div class="gw-copy-row"><span><strong>API Key</strong><br><code class="mono">${e(token ? token.slice(0, 12) + "…" : L("点击上方一键生成", "Generate a key above"))}</code></span>${token ? button(L("复制", "Copy"), "copy-text", token, "sm") : button(L("一键生成", "Generate key"), "hero-mint-key", activeModel, "primary sm")}</div>
      </div>` +
        renderCodeCard(`${clientData.title || activeClient} ${L("快速接入步骤", "Setup steps")}`, clientData.guide || "") +
        (mcpBash ? renderCodeCard(`${L("macOS / Linux 一键写入 MCP (", "macOS / Linux · Write MCP settings (")}${mcpTarget})`, mcpBash) : "") +
        (mcpPS ? renderCodeCard(L("Windows PowerShell 一键写入 MCP", "Windows PowerShell · Write MCP settings"), mcpPS) : "");
    } else {
      bodyBlocks = renderCodeCard(L("macOS / Linux · 终端一键配置命令 (Bash / Zsh)", "macOS / Linux · Bash or Zsh"), clientData.setup_bash || clientData.shell || "", L("复制 Bash 命令", "Copy Bash command")) +
        renderCodeCard(L("Windows · PowerShell 一键配置命令", "Windows · PowerShell"), clientData.setup_powershell || clientData.powershell || "", L("复制 PowerShell 命令", "Copy PowerShell command"));
    }
  } else {
    if (activeClient === "codex") {
      const directToml = token && clientData.config_toml
        ? clientData.config_toml.replace(/^env_key = "YUE_API_KEY"$/m, () => `http_headers = { Authorization = ${JSON.stringify("Bearer " + token)} }`)
        : (clientData.config_toml || "");
      bodyBlocks = renderCodeCard(L("配置文件：~/.codex/config.toml", "File · ~/.codex/config.toml"), directToml, L("复制 config.toml", "Copy config.toml")) +
        renderCodeCard(L("终端环境变量（可选）", "Environment variables (optional)"), clientData.shell || "", L("复制环境变量", "Copy variables"));
    } else if (activeClient === "claude_code") {
      bodyBlocks = renderCodeCard(L("配置文件：~/.claude/settings.json", "File · ~/.claude/settings.json"), clientData.settings_json || "", L("复制 settings.json", "Copy settings.json")) +
        renderCodeCard(L("macOS / Linux 环境变量", "macOS / Linux environment"), clientData.shell || "", L("复制环境变量", "Copy variables")) +
        renderCodeCard(L("Windows PowerShell 环境变量", "Windows PowerShell environment"), clientData.powershell || "", L("复制环境变量", "Copy variables"));
    } else if (activeClient === "qwen_code") {
      bodyBlocks = renderCodeCard(L("配置文件：~/.qwen/settings.json", "File · ~/.qwen/settings.json"), clientData.settings_json || "", L("复制 settings.json", "Copy settings.json")) +
        renderCodeCard(L("终端环境变量", "Environment variables"), clientData.shell || "", L("复制环境变量", "Copy variables"));
    } else if (activeClient === "opencode") {
      bodyBlocks = renderCodeCard(L("配置文件：~/.config/opencode/opencode.json", "File · ~/.config/opencode/opencode.json"), clientData.opencode_json || "", L("复制 opencode.json", "Copy opencode.json"));
    } else {
      bodyBlocks = renderCodeCard(`${clientData.title || activeClient} ${L("配置说明", "Setup instructions")}`, clientData.guide || "", L("复制说明", "Copy instructions")) +
        renderCodeCard(L("MCP Servers JSON（~/.cursor/mcp.json 或客户端导入）", "MCP servers JSON (~/.cursor/mcp.json or client import)"), clientData.mcp_json || setup.mcp_json || "", L("复制 MCP JSON", "Copy MCP JSON"));
    }
  }

  return `<div class="cc-hero-head">
      <div>
        <span class="cc-hero-kicker">${e(L("开发者直连配置 · 6 大 AI 客户端", "Developer setup · Six AI clients"))}</span>
        <h2>${e(L("终端命令与手动配置文件", "Terminal commands and configuration files"))}</h2>
        <p>${e(L("选择常用工具与模型，生成个人 API Key 并复制终端命令或配置文件，即刻直连统一模型网关。", "Choose a client and model, create a personal key and copy the command or settings to connect to the gateway."))}</p>
      </div>
      ${modeSwitcher}
    </div>
    <div class="row">
      <div class="client-pills client-pills-grow" role="group" aria-label="${e(L("选择 AI 客户端", "Select an AI client"))}">${pillsHTML}</div>
    </div>
    <div class="row">
      <div class="sub-tabs" role="tablist" aria-label="${e(L("命令或手动切换", "Setup mode"))}">
        <button type="button" class="sub-tab-btn${activeSubTab === "commands" ? " active" : ""}" data-action="hero-subtab" data-value="commands">${e(L("一键命令", "Commands"))}</button>
        <button type="button" class="sub-tab-btn${activeSubTab === "manual" ? " active" : ""}" data-action="hero-subtab" data-value="manual">${e(L("手动配置文件", "Config files"))}</button>
      </div>
      <small class="muted">${e(L("默认仅保存在当前会话（sessionStorage）", "Stored in this session by default"))}</small>
    </div>
    ${mintedBanner}
    <div class="cc-controls">
      <label class="field">${e(L("默认模型", "Default model"))}
        <select id="hero-model-select">${modelOptions}</select>
      </label>
      ${keyControlHTML}
    </div>
    <div class="code-stack">${bodyBlocks}</div>
    <div class="row">
      <small class="muted">${e(L("OpenAI 端点：", "OpenAI endpoint: "))}<code class="mono">${e(gwOpenAI)}</code> ${e(L("· Anthropic 端点：", "· Anthropic endpoint: "))}<code class="mono">${e(gwAnthropic)}</code></small>
      <a class="btn sm" href="#playground">${e(L("直接网页在线对话 →", "Chat now →"))}</a>
    </div>`;
}

async function refreshHeroClientSetup(selectedModel = "") {
  const host = document.getElementById("cc-hero-card");
  if (!host) return;
  if ((state.heroViewMode || "agent") === "developer") await fetchHeroSetupData(selectedModel || state.heroModel || "");
  copyCodeBank = [];
  host.innerHTML = renderHeroSetupInnerHTML();
}

function renderReadinessStripHTML(onboarding, enabledModels, connectorsStatus, installedCount) {
  const ob = onboarding || {};
  const readyConns = (connectorsStatus || []).filter(c => c.status === "ready").length;
  const totalConns = (connectorsStatus || []).length;
  const firstModel = enabledModels[0];
  const channelText = enabledModels.length
    ? `${enabledModels.length} ${L("个可用", "available")}${firstModel?.display_name ? " · " + firstModel.display_name : ""}`
    : L("尚未接入模型", "No models configured");

  const connected = Boolean(state.localBridge?.logged_in && !state.localBridge?.pair_pending) || Boolean(ob.key_or_client_connected);
  const nodes = [
    {label: L("模型入口", "Model access"), ok: connected, href: "#keys",
      val: isTech() ? (connected ? L("已连通网关", "Gateway connected") : L("待签发密钥", "Key needed"))
        : (connected ? L("已连接", "Connected") : L("待连接", "Not connected"))},
    {label: L("模型渠道", "Model channels"), ok: enabledModels.length > 0, val: channelText, href: isOpsOrAdmin() ? "#admin-channels" : "#playground"},
    {label: L("办公工具", "Office tools"), ok: readyConns > 0 || totalConns === 0, val: totalConns > 0 ? `${L("已接通", "Connected")} ${readyConns}/${totalConns}` : L("按需接入", "Optional"), href: "#skills"},
    {label: L("已装技能", "Skills"), ok: installedCount > 0 || Boolean(ob.skill_installed), val: installedCount > 0 ? `${L("已安装", "Installed")} ${installedCount} ${L("个", "skills")}` : ob.skill_installed ? L("已安装", "Installed") : L("去挑选工作方法", "Choose a skill"), href: "#skills"}
  ];

  return `<section class="readiness-strip" aria-label="${e(L("工作台就绪状态", "Workspace readiness"))}">
    ${nodes.map(n => `<a class="readiness-node${n.ok ? " is-ok" : ""}" href="${e(n.href)}">
      <span class="readiness-dot${n.ok ? " ok" : ""}" aria-hidden="true">${e(n.ok ? "✓" : "•")}</span>
      <span class="readiness-text">
        <small class="muted">${e(n.label)}</small>
        <strong>${e(n.val)}</strong>
      </span>
    </a>`).join("")}
  </section>`;
}

function renderFirstTaskStepperHTML(onboarding, topSkills) {
  const ob = onboarding || {};
  const steps = [
    {num: 1, title: isTech() ? L("连接工作台 / AI 客户端", "Connect an AI client") : L("连接你的 AI 助手", "Connect your AI assistant"),
      desc: isTech() ? L("下载本地助手或生成个人 API Key 接入 Codex / Claude Code", "Download the helper or create a personal API key for Codex or Claude Code")
        : L("复制下方提示词给 AI 助手，或下载桌面助手完成登录", "Copy the prompt below into your AI assistant, or sign in with the desktop helper"),
      done: Boolean(state.localBridge?.logged_in && !state.localBridge?.pair_pending) || Boolean(ob.key_or_client_connected), href: "#keys"},
    {num: 2, title: L("安装第一个团队技能", "Install your first team skill"), desc: topSkills[0] ? `${L("推荐试试「", "Try “")}${topSkills[0].display_name}${L("」", "”")}` : L("前往技能中心挑选或上传常用工作方法", "Browse or share a workflow in the Skill Center"), done: Boolean(state.installedSkills.length || state.localBridge?.installed_skills?.length || ob.skill_installed), href: "#skills?tab=skills"},
    {num: 3, title: L("跑通第一条任务并自查输出", "Run a task and check the output"),
      desc: isTech() ? L("在 Codex 或网页在线对话发出第一条指令并核对结果", "Send a prompt in Codex or Playground and review the result")
        : L("在 AI 助手或网页在线对话里试跑一次真实工作并核对结果", "Try a real task in your AI assistant or online chat and review the output"),
      done: Boolean(ob.first_request_settled), href: "#playground"}
  ];
  const doneCnt = steps.filter(s => s.done).length;
  const allReady = doneCnt === steps.length;

  return `<details class="first-task-card" ${allReady ? "" : "open"}>
    <summary class="first-task-head">
      <div class="inline">
        <strong>${e(allReady ? L("✓ 工作台已准备好", "✓ Workspace ready") : L("一起完成第一项任务", "Complete your first task"))}</strong>
        <span class="status ${allReady ? "good" : ""}">${e(L("已完成", "Completed"))} ${e(doneCnt)} / ${e(steps.length)}</span>
      </div>
      <small class="muted">${e(allReady ? L("点击展开核对步骤", "View checklist") : L("用自己的真实工作跑一遍，3 分钟上手", "Try a real task in three minutes"))}</small>
    </summary>
    <div class="first-task-steps">
      ${steps.map(s => `<a class="first-task-step${s.done ? " is-done" : ""}" href="${e(s.href)}">
        <span class="step-badge">${e(s.done ? "✓" : s.num)}</span>
        <div>
          <strong>${e(s.title)}</strong>
          <small class="muted">${e(s.desc)}</small>
        </div>
      </a>`).join("")}
    </div>
  </details>`;
}

function onboardingHero(ob = {}) {
  const b = state.localBridge;
  const connected = !b?.pair_pending && (b?.logged_in ?? ob.key_or_client_connected);
  const installed = b?.installed_skills ? b.installed_skills.length > 0 : Boolean(ob.skill_installed);
  const steps = [
    [L("连接 AI 助手", "Connect your AI assistant"), Boolean(b) || Boolean(ob.key_or_client_connected)],
    [L("登录/连接账号", "Sign in and connect your account"), connected],
    [L("装好第一个技能", "Install your first skill"), installed],
    [L("在 Codex 里试一次", "Try it in Codex"), ob.first_request_settled]
  ];
  const next = steps.findIndex(([, done]) => !done);
  const count = steps.filter(([, done]) => !done).length;
  const prompt = L("请用已安装的团队技能，帮我列出今天的工作计划。", "Use an installed team skill to plan my work today.");
  const title = count ? L(`今天还差 ${count} 步`, count === 1 ? "1 step left today" : `${count} steps left today`) : L("一切就绪", "All set");
  let cta = "";
  if (next === 0) cta = button(L("复制提示词", "Copy prompt"), "copy-text", agentInstallPrompt(), "primary");
  if (next === 1) cta = `<a class="btn primary" href="yue://open">${e(L("打开本地助手，点“用浏览器登录”", "Open the helper and choose Sign in with browser"))}</a>`;
  if (next === 2) cta = `<a class="btn primary" href="#skills?tab=skills">${e(steps[next][0])}</a>`;
  if (next === 3) cta = button(L("复制示例，粘贴到 Codex", "Copy an example to paste in Codex"), "copy-text", prompt, "primary");
  return `<section class="panel onboarding-hero"><h2>${e(title)}</h2>${cta}
    <ol class="onboarding-dots">${steps.map(([label, done], i) => `<li class="${done ? "complete" : ""}" ${i === next ? 'aria-current="step"' : ""}><span>${done ? "✓" : "•"}</span> ${e(label)}</li>`).join("")}</ol>
  </section>`;
}

async function renderQuickStartHome() {
  copyCodeBank = [];
  const [budgetRes, modelsRes, skillsRes, onboardRes] = await Promise.allSettled([
    api("/api/v1/me/budget"),
    api("/api/v1/models?limit=100"),
    api("/api/v1/skills?limit=4", {headers: skillDirectoryHeaders}),
    api("/api/v1/me/onboarding-status")
  ]);

  const budget = budgetRes.status === "fulfilled" ? budgetRes.value : {limit_micro: null, used_micro: 0, reserved_micro: 0, remaining_micro: null};
  const enabledModels = modelsRes.status === "fulfilled" ? (modelsRes.value.items || []).filter(m => m.enabled) : [];
  state.homeModels = enabledModels;
  const topSkills = skillsRes.status === "fulfilled" ? [...(skillsRes.value.items || [])]
    .sort((a, b) => Number(Boolean(b.is_default)) - Number(Boolean(a.is_default))).slice(0, 3) : [];
  state.homeSkills = topSkills;
  const onboarding = onboardRes.status === "fulfilled" ? onboardRes.value : null;
  const connStatuses = state.localBridge?.local_connectors || [];
  const installedItems = state.installedSkills;
  if ((state.heroViewMode || "agent") === "developer") await fetchHeroSetupData(state.heroModel || enabledModels[0]?.public_name || "");

  // Budget & Gateway summary strip
  const used = Number(budget.used_micro || 0);
  const reserved = Number(budget.reserved_micro || 0);
  const limit = budget.limit_micro != null && Number(budget.limit_micro) > 0 ? Number(budget.limit_micro) : null;
  const pct = limit ? Math.min(100, Math.round(((used + reserved) / limit) * 100)) : 0;
  const pctBucket = Math.round(pct / 5) * 5;
  const warn80 = Boolean(limit && pct >= 80);

  const budgetCard = `<article class="summary-card">
    <div class="summary-card-head">
      <span class="summary-label">${e(limit ? L("本月剩余额度", "Remaining this month") : L("本月已用费用", "Spent this month"))}</span>
      <div class="actions">
        ${limit ? status(pct >= 100 ? "failed" : warn80 ? "reconciliation_required" : "passed", `${e(L("已用", "Used"))} ${pct}%`) : status("passed", L("不限额", "Unlimited"))}
        ${button(L("申请提额", "Request increase"), "budget-ask", "", warn80 && isTech() ? "primary sm" : "sm")}
      </div>
    </div>
    <div class="row">
      <strong class="summary-big">${e(limit ? fmtMoney(budget.remaining_micro) : fmtMoney(used))}</strong>
      <small class="muted">${limit ? `${e(L("总额", "Total"))} ${fmtMoney(limit)} ${e(L("· 已用", "· Used"))} ${fmtMoney(used)}` : L("本月已结算消费 · 按量计费", "Settled this month · Metered")}</small>
    </div>
    ${limit ? `<div class="quota-progress" role="progressbar" aria-valuenow="${e(pct)}" aria-valuemin="0" aria-valuemax="100">
      <div class="quota-progress-fill w-${e(pctBucket)}${pct >= 100 ? " danger" : warn80 ? " warn" : ""}"></div>
    </div>` : `<small class="muted">${e(L("按实际 Token 透明计量，随时在「密钥与用量」查看个人趋势图", "See your token usage and trends under Keys & Usage"))}</small>`}
  </article>`;

  const gwOpenAI = state.heroSetup?.gateway_base_url || (location.origin + "/gateway/v1");
  const gatewayCard = !isTech() ? "" : `<article class="summary-card">
    <div class="summary-card-head">
      <span class="summary-label">${e(L("统一模型网关入口", "Gateway endpoints"))}</span>
      ${enabledModels.length > 0 ? status("online", L(`可用模型 ${enabledModels.length} 个`, `${enabledModels.length} models available`)) : status("warn", L("待接入模型", "Models to connect"))}
    </div>
    <div class="gw-copy-row">
      <code class="mono">${e(gwOpenAI)}</code>
      ${button(L("复制地址", "Copy URL"), "copy-text", gwOpenAI, "sm")}
    </div>
    <div class="row">
      <small class="muted">${e(L("同时兼容 OpenAI Chat/Responses 与 Anthropic Messages 协议", "Supports OpenAI Chat, Responses and Anthropic Messages"))}</small>
      <a class="btn sm" href="#keys">${e(L("查看密钥与用量", "View Keys & Usage"))}</a>
    </div>
  </article>`;

  const skillsStrip = `<section class="panel" aria-label="${e(L("团队共享技能精选", "Featured team skills"))}">
    <div class="row console-section">
      <div>
        <h2>${e(L("团队共享技能精选", "Featured team skills"))}</h2>
        <small class="muted">${e(L("同事沉淀的常用工作方法，点击即可安装到 Codex 或先在网页试跑", "Install a shared workflow in Codex or try it in Playground first."))}</small>
      </div>
      <a class="btn sm" href="#skills?tab=skills">${e(L("进入技能中心 →", "Open Skill Center →"))}</a>
    </div>
    ${topSkills.length ? `<div class="store-grid">${topSkills.map(renderEmployeeSkillCard).join("")}</div>`
      : empty(L("暂未发布团队技能。前往「技能中心 → 上传我的技能」即可分享第一个工作方法。", "Share your first workflow from Skill Center → Upload Skill."))}
  </section>`;

  state.homeOnboarding = onboarding || {};
  const hero = onboardingHero(state.homeOnboarding);
  const installedCount = Math.max(installedItems.length, (state.localBridge?.installed_skills || []).length);
  const readiness = renderReadinessStripHTML(onboarding, enabledModels, connStatuses, installedCount);
  const firstTask = renderFirstTaskStepperHTML(onboarding, topSkills);
  if (!isTech()) return hero + readiness + firstTask + renderAgentInstallCardHTML() + budgetCard + skillsStrip;
  return `${hero}${state.me.demo ? `<div class="callout warn">${e(L("演练环境 · 测试模型与模拟余额", "Demo environment · Test models and simulated balance"))}</div>` : ""}
    ${renderAdminSetupBanner()}
    ${bridgeSyncSummary()}
    ${readiness}
    ${firstTask}
    <section class="summary-strip" aria-label="${e(L("额度与网关状态", "Budget and gateway"))}">${budgetCard}${gatewayCard}</section>
    ${renderAgentInstallCardHTML()}
    ${skillsStrip}`;
}

/* ============================================================================
 * 2. Employee #skills — Video-Aligned 3-Tab Skill Center + Office Connectors
 * ============================================================================ */

function connectorLabel(slug, fallback = slug) {
  const labels = {"dingtalk-cli": L("钉钉 CLI", "DingTalk CLI"), "feishu-cli": L("飞书 CLI", "Feishu CLI"),
    "wecom-cli": L("企微 CLI", "WeCom CLI"), "github-mcp": "GitHub MCP"};
  return Object.hasOwn(labels, slug) ? labels[slug] : fallback;
}

function riskLabel(level) {
  return {low: L("低风险", "Low risk"), medium: L("中风险", "Medium risk"), high: L("高风险", "High risk")}[level] || level || "—";
}

function skillMetadataHTML(skill) {
  const verified = skill.signature_verified === true || skill.signature_status === "verified";
  if (!isTech()) return verified ? status("passed", simpleTerm("verified")) : "";
  const hash = skill.sha256 || skill.archive_sha256 || skill.manifest?.archive_sha256 || skill.version_hash;
  const sig = skill.signature_status || (verified ? L("已验证", "Verified") : skill.signature_verified === false
    ? L("未通过", "Invalid") : skill.ed25519_sig || skill.signature ? L("已签名", "Signed") : L("未提供", "Unavailable"));
  return `<div class="tech-only skill-meta mono">
    <div>${e(L("英文标识 (slug)", "Slug"))} ${e(skill.slug)} · SHA-256 ${e(hash || "—")} · Ed25519 ${e(sig)}</div>
    ${skill.slug && skill.version ? `<div>${e(L("调用标记", "Invocation marker"))} ${e(`yue:skill=${skill.slug}@${skill.version}`)}</div>` : ""}
  </div>`;
}

function stripSkillMarker(md) {
  return String(md || "").replace(/^[ \t]*<!--\s*yue:skill=[a-z0-9]+(?:-[a-z0-9]+)*@[0-9A-Za-z._-]{1,32}\s*-->[ \t]*\r?\n?/gm, "");
}

function skillBadges(skill) {
  const level = skill.risk_level;
  const tone = {low: "passed", medium: "warn", high: "failed"}[level];
  return `${skillMetadataHTML(skill)}<div class="file-chips">
    ${tone ? status(tone, riskLabel(level)) : ""}
    ${skillHasScripts(skill) ? status("warn", L("含脚本需管理员审核", "Includes scripts · Admin review")) : ""}
    ${isTech() && skill.forked_from_slug ? status("info", L("改编自 ", "Forked from ") + skill.forked_from_slug) : ""}
    ${isTech() && skill.source_repo_url ? `<span class="file-chip">Git · ${e(skill.source_repo_url)}</span>` : ""}
  </div>`;
}

function skillFindings(skill) {
  if (!skill.risk_findings?.length) return "";
  const rules = {
    "exfil-http-upload": L("可能把文件或个人信息发送到外部网站。", "May send files or personal data to another site."),
    "reverse-shell": L("可能让外部人员远程控制电脑。", "May allow remote control of your computer."),
    "sensitive-file-access": L("尝试读取密码、密钥或敏感文件。", "Attempts to read credentials or sensitive files."),
    "encoded-exec": L("可能运行来源不明的命令。", "May run commands from an unknown source."),
    "destructive-fs": L("可能删除文件或更改系统权限。", "May delete files or change permissions."),
    "script-network-call": L("脚本会访问网络，请核对访问地址。", "Check the sites contacted by the script."),
    "script-shell-exec": L("脚本会启动其他程序，请确认用途。", "Check why the script starts other programs."),
    "script-env-access": L("脚本可能读取电脑中保存的密钥。", "The script may read stored secrets."),
    "prompt-injection": L("包含可能诱导助手泄露信息的指令。", "Instructions may cause information leaks.")
  };
  const findings = skill.risk_findings;
  const reasons = findings.map(f => {
    const fallback = f.message || f.summary;
    const reason = (Object.hasOwn(rules, f.rule_id) && rules[f.rule_id]) || (fallback && !/[{}]|\/tmp\/|[A-Z]+_[A-Z_]+/.test(fallback) ? fallback :
      L("请检查并移除可能泄露的密钥或敏感内容。", "Remove possible secrets or sensitive content."));
    const severity = ["high", "medium", "low"].includes(f.severity) ? riskLabel(f.severity) + " · " : "";
    const file = String(f.file || "").split(/[\\/]/).pop();
    const where = file && file !== "openai.yaml" ? file + " · " : "";
    return `<li>${e(where)}${e(severity)}${e(reason)}${f.line ? e(L(`（第 ${f.line} 行）`, ` (line ${f.line})`)) : ""}</li>`;
  });
  return `<div class="risk-findings"><h3>${e(L("安全扫描结果", "Scan results"))}</h3><ul>${reasons.join("")}</ul>
    ${isTech() ? `<details><summary>${e(L("查看扫描详情", "Scan details"))}</summary><pre>${e(JSON.stringify(findings, null, 2))}</pre></details>` : ""}</div>`;
}

function reviewReason(skill) {
  const reason = skill.review_reason || skill.reason || "";
  if (!isTech() && /[{}]|[A-Z]+_[A-Z_]+|\/tmp\//.test(reason)) return L("请查看安全扫描结果。", "Review the scan results.");
  if (getLang() !== "en-US") return reason;
  if (/高风险/.test(reason)) return "High-risk content requires admin review.";
  if (/脚本/.test(reason)) return "Skills with scripts require admin review.";
  if (/直接发布/.test(reason)) return "Direct publishing is disabled. Admin review is required.";
  return reason;
}

function showPublishResult(skill) {
  const name = skill.display_name || skill.name || L("团队技能", "Team skill");
  const pending = skill.state === "submitted";
  const rejected = skill.state === "rejected" || skill.state === "failed";
  if (rejected) return showDialog(L("未通过安全检查", "Security check failed"), skillFindings(skill) || empty(reviewReason(skill)));
  const shareURL = `${location.origin}/#skills?install=${encodeURIComponent(skill.slug)}`;
  showDialog(pending ? L("已提交审核", "Submitted for review") : L("技能已发布", "Skill published"),
    `<section class="panel publish-result stack"><h3>${e(name)}</h3>
      ${pending ? `<p>${e(L("管理员审核通过后，同事就能通过链接安装。", "Your team can install from the link once approved."))}</p>` : ""}
      ${skill.slug ? button(L("复制分享链接", "Copy share link"), "copy-text", shareURL, "primary") : ""}
      ${skillBadges(skill)}${skillFindings(skill)}</section>`);
}

function skillMetadataFields(skill) {
  return `<div class="grid2">
    <label class="field">${e(L("分类", "Category"))}<input name="category" maxlength="80" value="${e(skill?.category)}"></label>
    <label class="field">${e(L("标签（逗号分隔）", "Tags (comma-separated)"))}<input name="tags" value="${e(skill?.tags?.join(", "))}"></label>
  </div>`;
}

function skillMetadata(fd) {
  const tags = String(fd.get("tags") || "").split(/[,，]/).map(v => v.trim()).filter(Boolean);
  return {category: String(fd.get("category") || "").trim(), tags: [...new Set(tags)]};
}

async function forkSkill(versionId) {
  const src = await api(`/api/v1/skills/${encodeURIComponent(versionId)}/readme`);
  if (!src.skill_id) throw new Error(L("来源技能不可用", "Source skill unavailable"));
  const suffix = Array.from(crypto.getRandomValues(new Uint8Array(6)), n => n.toString(16).padStart(2, "0")).join("");
  const slug = src.slug.slice(0, 46).replace(/-+$/, "") + "-copy-" + suffix;
  openPublishSkillModal({
    display_name: (src.name || src.display_name || src.slug).slice(0, 70) + L(" (改版)", " (Copy)"),
    slug, category: src.category, tags: src.tags, summary: src.summary, fork_from_skill_id: src.skill_id,
    skill_markdown: (src.skill_md || src.skill_markdown || "").replace(/^(---\r?\nname:\s*).*/i, "$1" + slug)
  });
}

function gitImportForm() {
  return `<form class="stack" id="skill-import-git">
    <label class="field">${e(L("Git 仓库地址", "Git repository URL"))}<input required type="url" name="repo_url" placeholder="https://github.com/team/skills"></label>
    <div class="grid2">
      <label class="field">${e(L("分支、标签或提交（选填）", "Branch, tag or commit (optional)"))}<input name="ref" placeholder="main"></label>
      <label class="field">${e(L("子目录（选填）", "Subdirectory (optional)"))}<input name="subpath" placeholder="skills/"></label>
    </div>
    ${skillMetadataFields()}
    <label class="field">${e(L("可见范围", "Visibility"))}<select name="department_id">
      <option value="">${e(L("全团队可见", "Entire team"))}</option>${state.departments.map(d => billOption(d.id, d.name)).join("")}</select></label>
    ${currentRole() === "admin" ? `<label class="inline"><input type="checkbox" name="is_default"> ${e(L("设为团队推荐默认技能", "Recommend by default"))}</label>` : ""}
    <div class="actions"><button type="submit" class="btn primary">${e(L("从 Git 仓库导入", "Import from Git"))}</button></div>
  </form>`;
}

async function importSkillsFromGit(form) {
  const fd = new FormData(form);
  let result;
  try {
    result = await send("/api/v1/skills/import-git", {
      repo_url: fd.get("repo_url").trim(), ref: fd.get("ref").trim(), subpath: fd.get("subpath").trim(),
      ...skillMetadata(fd), department_id: fd.get("department_id"), is_default: fd.has("is_default")
    });
  } catch (err) {
    if (!err.details?.skipped) throw err;
    result = err.details;
  }
  const {imported = [], skipped = []} = result;
  if (imported.length) { form.reset(); await render(); }
  showDialog(L("Git 导入结果", "Git import results"), `<div class="stack dialog-wide-form">
    <h3>${e(L("已导入 ·", "Imported ·"))} ${e(imported.length)}</h3>${table([L("技能", "Skill"), L("状态", "Status"), L("风险", "Risk"), L("说明", "Notes")], imported.map(item =>
      [e(item.display_name || item.name) + button(L("复制分享链接", "Copy share link"), "copy-text", `${location.origin}/#skills?install=${encodeURIComponent(item.slug)}`, "sm"), status(item.state), skillBadges(item), e(reviewReason(item))]), L("没有导入技能", "No skills imported"))}
    <h3>${e(L("已跳过 ·", "Skipped ·"))} ${e(skipped.length)}</h3>${table([L("路径", "Path"), L("原因", "Reason")], skipped.map(item =>
      [e(isTech() ? item.path : item.path?.split("/").pop()), e(isTech() ? [item.code, item.message].join(" · ") : portalErrorMessage(item.message, item.code, 400)) + skillFindings(item)]), L("没有跳过的技能", "No skills skipped"))}
  </div>`);
}

function skillAuthorLabel(skill) {
  const name = skill.author_name || skill.publisher;
  return name === "工作台管理员" ? L("工作台管理员", "Workspace admin") : name || L("团队成员", "Team member");
}

function renderEmployeeSkillCard(skill) {
  const verId = skill.skill_version_id || skill.version_id || skill.id || "";
  const langs = skillScriptLanguages(skill);
  const steps = Array.isArray(skill.steps_preview) ? skill.steps_preview.slice(0, 3) : [];
  const deptName = state.departments.find(d => d.id === skill.department_id || d.department_id === skill.department_id)?.name || L("团队共享", "Team");
  const author = skillAuthorLabel(skill);
  const showSteps = steps.length > 0 && (isTech() || state.page !== "home");
  const summaryText = skill.summary || L("团队共享标准工作方法", "Shared team workflow");
  const scenario = skill.scenario?.trim();
  const metadata = scenario && (showSteps || scenario !== summaryText.trim()) ? scenario : deptName;
  const targets = Array.isArray(skill.target_clients) && skill.target_clients.length ? skill.target_clients : ["codex", "claude_code"];
  const targetLabels = SKILL_TARGETS;
  const reqConns = Array.isArray(skill.required_connectors) ? skill.required_connectors : [];
  const local = state.installedSkills.find(item => item.slug && item.slug === skill.slug);
  const isInstalled = Boolean(local);
  const modified = local?.local_modified || local?.update_conflict;

  const stepsHTML = showSteps
    ? `<ul class="skill-steps-list">${steps.map(st => `<li>${e(st)}</li>`).join("")}</ul>`
    : `<p class="store-summary">${e(summaryText)}</p>`;

  return `<article class="store-card skill-human-card">
    <div class="skill-card-top">
      <span class="skill-shared-line">✓ ${e(L(author + "已共享", "Shared by " + author))}</span>
      <div class="stack-tight">
        ${button(simpleTerm("fork", L("Fork", "Fork")), "skill-fork", verId, "sm tertiary")}
        ${skill.is_default ? `<span class="status good">${e(L("★ 推荐", "★ Recommended"))}</span>` : ""}
        ${langs.map(l => `<span class="status script-tag">${e(l)}</span>`).join("")}
      </div>
    </div>
    <div>
      <h3 class="skill-human-title">${e(skill.display_name || skill.name || (isTech() ? skill.slug : L("团队技能", "Team skill")))}</h3>
      <small class="muted">${e([...new Set([metadata, skill.category].filter(Boolean))].join(" · "))} · ${e(adminNumber(skill.install_count))} ${e(L("次安装", "installs"))}</small>
      ${skillBadges(skill)}
      ${isInstalled ? status("info", modified ? L("保留了本地修改", "Local edits kept") : simpleTerm("managed", L("已受管", "Managed"))) : ""}
    </div>
    ${stepsHTML}
    <div class="file-chips" aria-label="${e(L("支持客户端与连接工具", "Supported clients and tools"))}">
      ${targets.slice(0, 4).map(cid => `<span class="file-chip">${e(targetLabels[cid] || cid)}</span>`).join("")}
      ${reqConns.map(c => `<span class="source-pill official">${e(connectorLabel(c))}</span>`).join("")}
    </div>
    <div class="quota-progress skill-install-prog" data-skill-prog="${e(verId)}" hidden>
      <div class="quota-progress-fill w-0"></div>
    </div>
    <div data-skill-status="${e(verId)}" ${isInstalled ? "" : "hidden"}>${isInstalled ? skillReadyHint(skill.display_name || skill.name, local.targets || []) : ""}</div>
    <div class="store-card-foot">
      <button type="button" class="btn ${isInstalled ? "good-btn" : state.page === "home" && !isTech() ? "sm" : "primary"}" data-action="skill-bridge-install" data-value="${e(verId)}" data-skill-install-btn="${e(verId)}">
        ${isInstalled ? e(t("skills.installedReady")) : e(skillInstallLabel())}
      </button>
      ${button(t("skills.tryPlayground"), "skill-try-playground", verId, "sm")}
      ${button(t("skills.viewDetail"), "skill-doc", verId, "sm")}

    </div>
  </article>`;
}

function proxyBadge(c) {
  return c.proxied === true ? status("info", L("网关中心代理 · 企业密钥不落盘", "Gateway Proxied · Secrets Stay on Server")) : "";
}

function cliSetup(c) {
  const docs = /^https?:\/\//i.test(c.docs_url) ? `<a class="btn sm" target="_blank" rel="noopener noreferrer" href="${e(c.docs_url)}">${e(L("使用文档 ↗", "Documentation ↗"))}</a>` : "";
  return `${renderCodeCard(L("安装命令", "Install command"), c.install_hint, L("复制安装命令", "Copy install command"))}
    ${renderCodeCard(L("个人授权", "Personal authorization"), c.auth_command, L("复制授权命令", "Copy auth command"))}<div class="actions">${docs}</div>`;
}

function renderEmployeeConnectorCard(c) {
  const statusMap = {
    ready: {label: L("✓ 已授权连接", "✓ Connected"), cls: "good"},
    needs_login: {label: L("请在本地助手登录", "Sign in with the helper"), cls: "warn"},
    needs_auth: {label: L("待个人授权", "Authorization needed"), cls: "warn"},
    not_installed: {label: L("未安装本地 CLI", "CLI missing"), cls: ""},
    error: {label: L("连接异常", "Connection error"), cls: "bad"},
    unknown: {label: state.localBridge ? L("请在本地助手查看", "Check the helper") : simpleTerm("offline"), cls: ""}
  };
  const local = state.localBridge?.local_connectors.find(item => item.slug === c.slug);
  const st = statusMap[local?.status] || statusMap.unknown;
  if (!isTech()) return `<article class="store-card"><h3>${e(local?.name || connectorLabel(c.slug, c.name))}</h3>
    <span class="status ${e(st.cls)}">${e(st.label)}</span><p>${e(c.summary)}</p></article>`;
  if (c.kind === "cli_tool") {
    return `<article class="store-card"><div class="store-card-head"><h3>${e(connectorLabel(c.slug, c.name))}</h3>
      <span class="status ${e(st.cls)}">${e(st.label)}</span></div>${cliSetup(c)}</article>`;
  }
  const kindLabel = ({streamable_http: "Streamable HTTP", sse: "SSE", stdio: L("本地 MCP", "Local MCP")}[c.transport] || "MCP");
  const snippet = c.snippet || formatSingleMCPConnectorJSON(c);
  const idx = registerCopyCode(snippet);
  const targetText = c.transport === "stdio"
    ? [c.command, ...(c.args || [])].filter(Boolean).join(" ")
    : (c.endpoint_url || "—");

  return `<article class="store-card">
    <div class="store-card-head">
      <div class="inline">
        <span class="store-icon" aria-hidden="true">❖</span>
        <div>
          <h3>${e(connectorLabel(c.slug, c.name))}</h3>
          <small class="muted">${e(kindLabel)} · ${e(c.auth_mode === "per_user" ? L("个人授权读取", "Personal access") : L("团队共享凭证", "Shared credentials"))}</small>
        </div>
      </div>
      <span class="status ${e(st.cls)}">${e(st.label)}</span>
    </div>
    ${proxyBadge(c)}
    <p class="store-summary">${e(c.summary || L("按授权读取办公文档、表格与消息", "Access documents, sheets and messages with your permissions"))}</p>
    <div class="gw-copy-row"><code class="mono">${e(targetText)}</code></div>
    <div class="store-card-foot">
      ${button(L("复制配置片段", "Copy configuration"), "copy-code-idx", idx, "primary sm")}
      ${button(L("预览 JSON", "Preview JSON"), "mcp-preview-one", c.id || c.connector_id, "sm")}
    </div>
  </article>`;
}

function renderInlineUploadSkillTab(policy) {
  const mode = state.skillUploadMode || "simple";
  const directPub = policy?.allow_member_direct_publish !== false || state.me?.role === "admin";
  const subModeTabs = `<div class="sub-tabs" role="tablist" aria-label="${e(L("上传方式", "Upload method"))}">
    <button type="button" class="sub-tab-btn${mode === "simple" ? " active" : ""}" data-action="skill-upload-mode" data-value="simple">${e(L("简单填写（推荐 · 零代码）", "Simple form (recommended)"))}</button>
    <button type="button" class="sub-tab-btn${mode === "git" ? " active" : ""}" data-action="skill-upload-mode" data-value="git">${e(L("从 Git 仓库导入", "Import from Git"))}</button>
    <button type="button" class="sub-tab-btn${mode === "zip" ? " active" : ""}" data-action="skill-upload-mode" data-value="zip">${e(L("上传 .zip / .md 技能包", "Upload .zip or .md"))}</button>
  </div>`;

  const policyNote = directPub
    ? `<div class="callout good-callout compact-callout">${e(L("已开启直接共享。含脚本或高风险内容的成员上传仍需管理员审核。", "Direct sharing is enabled. Member uploads containing scripts or high-risk content still require admin review."))}</div>`
    : `<div class="callout compact-callout">${e(L("当前工作区需管理员复核：提交后将进入审核队列，通过后全员可见。", "Admin review is required. Approved skills become visible to your team."))}</div>`;

  if (mode === "git") return `<section class="panel">${subModeTabs}${policyNote}${gitImportForm()}</section>`;
  if (mode === "zip") {
    return `<section class="panel">
      <div class="row console-section">
        <div>
          <h2>${e(L("上传技能压缩包 (.zip) 或 SKILL.md", "Upload a .zip or SKILL.md"))}</h2>
          <small class="muted">${e(isTech() ? L("支持直接上传含中文文件夹名的 Codex 技能目录打包 .zip，后端自动生成安全 ASCII 标识与 agents/openai.yaml。", "Upload a zipped Codex skill directory. The gateway generates a safe slug and agents/openai.yaml.") : L("可上传技能文件夹压缩包或说明文件。", "Upload a zipped skill folder or instructions."))}</small>
        </div>
        ${subModeTabs}
      </div>
      ${policyNote}
      <form id="quick-publish-zip-form" class="stack">
        ${skillMetadataFields()}
        <div id="quick-publish-alert" class="callout danger-callout" hidden role="alert"></div>
        <div class="grid2">
          <label class="field">${e(L("技能显示名称（选填，留空自动读取 SKILL.md）", "Display name (optional, defaults to SKILL.md)"))}<input name="display_name" maxlength="80" placeholder="${e(L("例如：客户晨会", "e.g. Customer briefing"))}"></label>
          <label class="field">${e(L("适用场景（选填）", "Use case (optional)"))}<input name="scenario" maxlength="120" placeholder="${e(L("例如：销售跟进简报", "e.g. Sales follow-up"))}"></label>
        </div>
        <label class="field">${e(L("选择 .zip 或 .md 文件", "Select a .zip or .md file"))}<input type="file" name="file" accept=".zip,.md,application/zip,text/markdown" required></label>
        <div class="grid2">
          <label class="field">${e(L("可见范围", "Visibility"))}<select name="department_id">
            <option value="">${e(L("全团队可见", "Entire team"))}</option>
            ${state.departments.map(d => `<option value="${e(d.id)}">${e(d.name)}</option>`).join("")}
          </select></label>
          ${state.me?.role === "admin" ? `<label class="inline checkbox-align"><input type="checkbox" name="is_default"> ${e(L("设为新成员推荐默认技能", "Recommend to new members"))}</label>` : "<div></div>"}
        </div>
        <div class="actions">
          <button type="submit" class="btn primary">${e(t("skills.uploadSubmit"))}</button>
        </div>
      </form>
    </section>`;
  }

  return `<section class="panel">
    <div class="row console-section">
      <div>
        <h2>${e(L("把好用的工作做法存进技能中心", "Share a workflow with your team"))}</h2>
        <small class="muted">${e(isTech() ? L("直接用中文填写名称和步骤即可，无需编写 YAML 或英文标识；同事下载后直接在 Codex 里使用。", "Enter a name and steps. The workbench generates the YAML and slug for you.") : L("填写名称和步骤，同事安装后即可使用。", "Enter a name and steps to share your workflow."))}</small>
      </div>
      ${subModeTabs}
    </div>
    ${policyNote}
    <form id="quick-publish-simple-form" class="stack">
      ${skillMetadataFields()}
      <div id="quick-publish-alert" class="callout danger-callout" hidden role="alert"></div>
      <div class="grid2">
        <label class="field">${e(L("技能名称（支持纯中文或英文）", "Skill name"))}<input name="display_name" required maxlength="80" placeholder="${e(L("例如：客户晨会", "e.g. Customer briefing"))}"></label>
        <label class="field">${e(L("适用场景", "Use case"))}<input name="scenario" maxlength="120" placeholder="${e(L("例如：销售跟进简报 / 周报整理", "e.g. Sales follow-up or weekly report"))}"></label>
      </div>
      <label class="field">${e(L("一句话说明", "Short description"))}<input name="summary" maxlength="300" placeholder="${e(L("例如：自动读取跟进表并整理今天优先联系的客户简报", "e.g. Read sales notes and identify today's priority customers"))}"></label>
      <div class="grid3">
        <label class="field">${e(L("步骤 1", "Step 1"))}<input name="step1" required maxlength="200" placeholder="${e(L("例如：读取客户跟进表与报价记录", "Read sales notes and quotes"))}"></label>
        <label class="field">${e(L("步骤 2", "Step 2"))}<input name="step2" maxlength="200" placeholder="${e(L("例如：按紧急程度整理今天优先联系的客户", "Rank customers by urgency"))}"></label>
        <label class="field">${e(L("步骤 3", "Step 3"))}<input name="step3" maxlength="200" placeholder="${e(L("例如：输出结构化晨会简报，供员工检查后发送", "Draft a briefing for review before sending"))}"></label>
      </div>
      <div class="field">
        <span>${e(L("需要配合的办公工具（选填）", "Office tools (optional)"))}</span>
        <div class="actions actions-wrap">
          <label class="inline"><input type="checkbox" name="connectors" value="dingtalk-cli"> ${e(L("钉钉 CLI", "DingTalk CLI"))}</label>
          <label class="inline"><input type="checkbox" name="connectors" value="feishu-cli"> ${e(L("飞书 CLI", "Feishu CLI"))}</label>
          <label class="inline"><input type="checkbox" name="connectors" value="wecom-cli"> ${e(L("企微 CLI", "WeCom CLI"))}</label>
          <label class="inline"><input type="checkbox" name="connectors" value="github-mcp"> GitHub MCP</label>
        </div>
      </div>
      <details class="pg-system-box">
        <summary>${e(isTech() ? L("高级选项（选填：自定义完整 SKILL.md、英文标识、版本号与可见部门）", "Advanced options · SKILL.md, slug, version and department") : L("说明文件与可见范围", "Instructions and visibility"))}</summary>
        <div class="stack console-section">
          <div class="grid3">
            ${isTech() ? `<label class="field">${e(L("自定义英文标识 (slug，留空自动生成)", "Slug (optional)"))}<input name="slug" maxlength="64" placeholder="${e(L("自动根据中文名称生成", "Generated from the skill name"))}"></label>` : ""}
            <label class="field">${e(L("版本号", "Version"))}<input name="version" maxlength="32" placeholder="1.0.0"></label>
            <label class="field">${e(L("可见范围", "Visibility"))}<select name="department_id">
              <option value="">${e(L("全团队可见", "Entire team"))}</option>
              ${state.departments.map(d => `<option value="${e(d.id)}">${e(d.name)}</option>`).join("")}
            </select></label>
          </div>
          <label class="field">${e(L("完整 SKILL.md 正文（留空则根据上方步骤自动生成标准 SKILL.md）", "SKILL.md (leave blank to generate from the steps above)"))}<textarea name="skill_md" class="mono" rows="6" placeholder="${e(L("可选：粘贴已有 SKILL.md 正文…", "Paste existing SKILL.md content…"))}"></textarea></label>
          ${state.me?.role === "admin" ? `<label class="inline"><input type="checkbox" name="is_default"> ${e(L("设为团队推荐默认技能", "Recommend by default"))}</label>` : ""}
        </div>
      </details>
      <div class="actions">
        <button type="submit" class="btn primary">${e(t("skills.uploadSubmit"))}</button>
      </div>
    </form>
  </section>`;
}

function renderMyDownloadsTab(items) {
  const title = L("我的已安装技能", "My installed skills");
  if (!state.localBridge?.installed_skills) return panel(title, bridgeSyncSummary());
  const rows = items.map(it => [
    `<strong>${e(it.name || it.display_name || L("团队技能", "Team skill"))}</strong>${skillMetadataHTML(it)}`,
    e((it.targets || []).map(t => SKILL_TARGETS[t] || t).join(", ")) + (isTech() ? `<small> · ${e(it.version)}</small>` : ""),
    it.local_modified || it.update_conflict ? status("info", L("保留了本地修改", "Local edits kept")) :
      status("passed", simpleTerm("managed", L("已受管", "Managed"))),
    `<div class="actions"><a href="yue://open?tab=skills">${e(L("在本地助手管理", "Manage in helper"))}</a>
      ${it.slug ? `<a class="btn sm" href="#skills?install=${e(encodeURIComponent(it.slug))}">${e(L("重新安装", "Reinstall"))}</a>` : ""}</div>`
  ]);
  return panel(title, bridgeSyncSummary() + table([L("技能", "Skill"), L("目标工具", "Client"), L("更新方式", "Updates"), L("操作", "Actions")],
    rows, L("还没安装技能，去浏览技能挑一个吧。", "Browse skills to install your first one.")));
}

async function serverReport(path) {
  if (!isTech()) return "";
  const report = await api(path).catch(() => null);
  if (!report || !isTech()) return "";
  return `<details class="tech-only"><summary>${e(L("服务端上报记录", "Server report"))} · ${e(date(report.generated_at || Date.now()))}</summary>
    <pre>${e(JSON.stringify(report.items || [], null, 2))}</pre></details>`;
}

async function openSkillInstallLink(slug, run) {
  let skill = state.skills.find(s => s.slug === slug);
  if (!skill && slug.length <= 64 && /^[a-z0-9]+(?:-[a-z0-9]+)*$/.test(slug)) {
    const query = new URLSearchParams({q: slug, limit: "100"});
    do {
      const res = await api("/api/v1/skills?" + query, {headers: skillDirectoryHeaders}).catch(() => null);
      if (run !== revision) return;
      skill = res?.items?.find(s => s.slug === slug);
      if (!res?.next_cursor || res.next_cursor === query.get("cursor")) break;
      query.set("cursor", res.next_cursor);
    } while (!skill);
    if (skill) state.skills.push(skill);
  }
  if (!skill) return showDialog(L("找不到这个技能", "Skill not found"), empty(L("可能尚未发布或未向你共享，请向分享人确认。", "It may be unpublished or private. Check with the sender.")));
  showDialog(skill.display_name || skill.name || L("安装技能", "Install skill"), `<div class="stack">
    <p>${e(skill.summary)}</p>${skillMetadataHTML(skill)}
    ${button(L("一键安装", "Install now"), "skill-bridge-install", skill.skill_version_id || skill.version_id || skill.id, "primary")}
    ${button(t("skills.viewDetail"), "skill-doc", skill.skill_version_id || skill.version_id || skill.id, "sm")}</div>`);
}

async function renderSkillStorePage() {
  copyCodeBank = [];
  state.skillStoreTab ||= "skills";
  const subTabs = consoleTabs([
    ["skills", t("skills.tab.browse")],
    ["upload", t("skills.tab.upload")],
    ["downloads", t("skills.tab.downloads")],
    ["mcp", t("skills.tab.connectors")]
  ], state.skillStoreTab, "skill-store-tab");

  if (state.skillStoreTab === "upload") {
    const policy = await api("/api/v1/tenant/skill-policy").catch(() => ({allow_member_direct_publish: true}));
    return `${subTabs}${renderInlineUploadSkillTab(policy)}`;
  }

  if (state.skillStoreTab === "downloads") {
    return subTabs + renderMyDownloadsTab(state.installedSkills) + await serverReport("/api/v1/me/installed-skills");
  }

  if (state.skillStoreTab === "mcp") {
    const [connsRes, report, mcpCfg] = await Promise.all([
      api("/api/v1/connectors").catch(() => ({items: []})),
      serverReport("/api/v1/client/connector-status"),
      isTech() ? api("/api/v1/me/mcp-config").catch(() => null) : null
    ]);
    const items = connsRes.items || [];
    const merge = (c, kind) => ({...c, kind});
    const cli = (connsRes.cli_tools ?? items.filter(c => c.kind === "cli_tool")).map(c => merge(c, "cli_tool"));
    const mcp = (connsRes.mcp_connectors ?? items.filter(c => c.kind !== "cli_tool")).map(c => merge(c, "mcp"));
    for (const local of state.localBridge?.local_connectors || []) {
      if (![...cli, ...mcp].some(c => c.slug === local.slug)) cli.push({...local, kind: "cli_tool"});
    }
    if (!isTech()) {
      const cards = [...cli, ...mcp].map(renderEmployeeConnectorCard).join("");
      return subTabs + (cards ? `<div class="store-grid">${cards}</div>` : empty(state.localBridge ? L("暂无办公工具", "No office tools") : simpleTerm("offline")));
    }
    const servers = Object.create(null);
    for (const c of mcp) {
      const entry = mcpCfg?.mcpServers?.[c.slug] || JSON.parse(formatSingleMCPConnectorJSON(c)).mcpServers[c.slug];
      servers[c.slug] = entry;
      c.snippet = JSON.stringify({mcpServers: {[c.slug]: entry}}, null, 2);
    }
    state.employeeConnectors = mcp;
    const allIdx = registerCopyCode(mcpCfg?.mcp_json || JSON.stringify({mcpServers: servers}, null, 2));
    return `${subTabs}${bridgeSyncSummary()}${report}
      ${cli.length ? `<section class="stack"><h2>${e(L("办公 CLI 工具", "Office CLI tools"))}</h2><div class="store-grid">${cli.map(renderEmployeeConnectorCard).join("")}</div></section>` : ""}
      ${mcp.length ? `<section class="stack console-section"><div class="row"><h2>MCP</h2>
        <div class="actions">${button(L("复制全部 MCP JSON", "Copy all MCP JSON"), "copy-code-idx", allIdx, "primary sm")}
          ${button(L("预览全部 JSON", "Preview all JSON"), "mcp-preview-all", allIdx, "sm")}</div></div>
        <div class="store-grid">${mcp.map(renderEmployeeConnectorCard).join("")}</div></section>` : ""}
      ${!mcp.length && !cli.length ? empty(L("尚未配置办公工具或 MCP 连接器。", "No office tools or MCP connectors configured.")) : ""}`;
  }

  // Default Tab: Browse Skills
  const view = staffSkillView();
  const params = new URLSearchParams({q: view.query, department_id: view.department, category: view.category, tags: view.tags, sort: view.sort, cursor: view.cursors.at(-1), limit: "24"});
  if (view.risk_level) params.set("risk_level", view.risk_level);
  const res = await api("/api/v1/skills?" + params, {headers: skillDirectoryHeaders});
  state.skills = res.items || [];
  view.next = res.next_cursor;

  return `${subTabs}${bridgeSyncSummary()}
    <details class="skill-filters" ${isTech() && state.skills.length > 6 ? "open" : ""}>
    <summary>${e(L("筛选 / 安装到哪里", "Filters / Where to install"))}</summary>
    <form class="search" id="skill-search">
      <input name="q" aria-label="${e(L("搜索团队技能", "Search team skills"))}" maxlength="200" value="${e(view.query)}" placeholder="${e(L("搜索工作方法名称、适用场景或作者…", "Search by workflow, use case or author…"))}">
      <select name="department" aria-label="${e(L("按部门筛选", "Filter by department"))}">
        <option value="">${e(L("全部范围", "All scopes"))}</option>
        ${state.departments.map(d => `<option value="${e(d.id)}" ${view.department === d.id ? "selected" : ""}>${e(d.name)}</option>`).join("")}
      </select>
      <input name="category" value="${e(view.category)}" placeholder="${e(L("分类", "Category"))}" aria-label="${e(L("分类", "Category"))}">
      <input name="tags" value="${e(view.tags)}" placeholder="${e(L("标签（逗号分隔）", "Tags (comma-separated)"))}" aria-label="${e(L("标签", "Tags"))}">
      <select name="sort" aria-label="${e(L("排序", "Sort"))}">${[["default", L("默认排序", "Default order")], ["latest", L("最新", "Latest")], ["popular", L("最热门", "Popular")]].map(([k,v]) => billOption(k,v,view.sort)).join("")}</select>
      <select name="risk_level" aria-label="${e(L("风险", "Risk"))}">${billOption("", L("全部风险", "All risks"), view.risk_level)}${["low","medium","high"].map(k => billOption(k,riskLabel(k),view.risk_level)).join("")}</select>
      <button class="btn" type="submit">${e(L("搜索", "Search"))}</button>
      ${view.query || view.department || view.category || view.tags || view.risk_level || view.sort !== "default" ? button(L("重置", "Reset"), "skill-search-reset") : ""}
      ${button(L("从 Git 仓库导入", "Import from Git"), "skill-import-git")}
      ${button(L("+ 上传我的技能", "+ Upload skill"), "skill-store-tab", "upload", "primary")}
    </form>
    ${skillTargetPicker()}
    </details>
    <div id="skill-results">
      ${state.skills.length ? `<div class="store-grid">${state.skills.map(renderEmployeeSkillCard).join("")}</div>` : empty(L("暂无符合条件的共享技能，点击「+ 上传我的技能」分享第一套工作方法。", "No matching skills. Choose Upload skill to share a workflow."))}
      ${pageControls(view, view.next, "skill-directory")}
    </div>`;
}

function renderGitleaksFindingsHTML(err) {
  const findings = [err.details?.risk_findings, err.payload?.risk_findings, err.details?.findings, err.payload?.findings]
    .find(list => Array.isArray(list) && list.length);
  const [title, hint] = errorAdvice(err);
  if (Array.isArray(findings) && findings.length) {
    return skillFindings({risk_findings: findings}) + e(L("怎么办：请修改以上内容后重新上传。", "Next step: Fix the issues above and upload again."));
  }
  if (["SKILL_BINARY_FORBIDDEN", "SKILL_EXECUTABLE_UNSUPPORTED"].includes(err.code)) {
    return e(L("技能包里含可执行程序，请删除后重新上传。", "Remove executable files and upload again.")) + errorDetails(err);
  }
  return `<strong>${e(title)}</strong><div>${e(L("怎么办：", "Next step: ") + hint)}</div>${errorDetails(err)}`;
}

async function handleQuickPublishSimple(form) {
  const alertBox = form.querySelector("#quick-publish-alert");
  if (alertBox) alertBox.hidden = true;
  const fd = new FormData(form);
  const steps = [fd.get("step1"), fd.get("step2"), fd.get("step3")].map(x => String(x || "").trim()).filter(Boolean);
  const connectors = fd.getAll("connectors").map(String).filter(Boolean);
  const payload = {
    display_name: String(fd.get("display_name") || "").trim(),
    scenario: String(fd.get("scenario") || "").trim(),
    summary: String(fd.get("summary") || "").trim(),
    steps,
    required_connectors: connectors,
    ...skillMetadata(fd),
    department_id: String(fd.get("department_id") || ""),
    slug: String(fd.get("slug") || "").trim(),
    version: String(fd.get("version") || "").trim(),
    skill_md: String(fd.get("skill_md") || "").trim(),
    is_default: Boolean(form.querySelector('input[name="is_default"]')?.checked)
  };
  try {
    const res = await send("/api/v1/skills/quick-publish", payload);
    form.reset();
    await switchPortalTab("skills");
    showPublishResult(res);
  } catch (err) {
    if (alertBox) {
      alertBox.hidden = false;
      alertBox.innerHTML = renderGitleaksFindingsHTML(err);
      alertBox.scrollIntoView({block: "center"});
    } else {
      message(err, true);
    }
  }
}

async function handleQuickPublishZip(form) {
  const alertBox = form.querySelector("#quick-publish-alert");
  if (alertBox) alertBox.hidden = true;
  const fileInput = form.querySelector('input[type="file"]');
  const file = fileInput?.files?.[0];
  if (!file) throw new Error(L("请选择要上传的 .zip 或 .md 文件", "Choose a .zip or .md file"));
  const fd = new FormData(form);

  try {
    const headers = {"Accept": "application/json"};
    if (state.me?.csrf_token) headers["X-CSRF-Token"] = state.me.csrf_token;
    headers["Idempotency-Key"] = globalThis.crypto?.randomUUID?.() ?? String(Date.now());
    let resp;
    if (/\.md$/i.test(file.name)) {
      const mdText = await file.text();
      resp = await fetch("/api/v1/skills/quick-publish", {
        method: "POST",
        headers: {...headers, "Content-Type": "application/json"},
        body: JSON.stringify({
          display_name: String(fd.get("display_name") || "").trim() || file.name.replace(/\.md$/i, ""),
          scenario: String(fd.get("scenario") || "").trim(),
          department_id: String(fd.get("department_id") || ""),
          skill_md: mdText,
          ...skillMetadata(fd),
          is_default: Boolean(form.querySelector('input[name="is_default"]')?.checked)
        })
      });
    } else {
      fd.set("tags", skillMetadata(fd).tags.join(","));
      resp = await fetch("/api/v1/skills/quick-publish", {method: "POST", headers, body: fd});
    }
    const data = await resp.json().catch(() => ({}));
    if (!resp.ok) {
      const code = data.code || data.error?.code;
      const err = new Error(portalErrorMessage(data.message || data.error?.message, code, resp.status));
      Object.assign(err, {status: resp.status, code, details: data.details, payload: data, traceId: data.trace_id});
      throw err;
    }
    form.reset();
    await switchPortalTab("skills");
    showPublishResult(data);
  } catch (err) {
    if (alertBox) {
      alertBox.hidden = false;
      alertBox.innerHTML = renderGitleaksFindingsHTML(err);
      alertBox.scrollIntoView({block: "center"});
    } else {
      message(err, true);
    }
  }
}

function stripSkillFrontmatter(md) {
  const m = String(md || "").match(/^---\r?\n([\s\S]*?)\r?\n---\r?\n?([\s\S]*)$/);
  if (!m) return {frontmatter: "", body: String(md || "")};
  return {frontmatter: m[1], body: m[2]};
}

async function openSkillDocModal(skillVersionId) {
  const cachedSkill = [...(state.skills || []), ...(state.homeSkills || []), ...(state.adminSkills || []), ...(state.installedSkills || []), ...(state.skillDrafts || [])]
    .find(s => s.skill_version_id === skillVersionId || s.latest_version_id === skillVersionId || s.skill_id === skillVersionId);

  const draft = state.skillDrafts?.find(d => d.skill_version_id === skillVersionId);
  const docPath = draft ? `/preview/drafts/${encodeURIComponent(skillVersionId)}`
    : `/api/v1/skills/${encodeURIComponent(skillVersionId)}/readme`;
  const readme = await api(docPath);
  const skillMD = readme?.skill_md || readme?.skill_markdown || "";
  const title = readme?.name || cachedSkill?.display_name || L("技能详情", "Skill details");
  const marker = skillMD.match(/^[ \t]*<!--\s*yue:skill=([a-z0-9]+(?:-[a-z0-9]+)*)@([0-9A-Za-z._-]{1,32})\s*-->[ \t]*\r?$/m);
  const slug = marker?.[1] || readme?.slug || cachedSkill?.slug || "";
  const shareURL = slug ? `${location.origin}/#skills?install=${encodeURIComponent(slug)}` : "";
  const version = marker?.[2] || readme?.version || cachedSkill?.version || "";
  const summary = readme?.summary || cachedSkill?.summary || "";
  const files = Array.isArray(readme?.files) && readme.files.length ? readme.files : skillFilesFromManifest(cachedSkill);
  const langs = skillScriptLanguages(readme || cachedSkill);
  const downloadURL = `/api/v1/skills/${encodeURIComponent(skillVersionId)}/bundle.zip`;
  const {body} = stripSkillFrontmatter(stripSkillMarker(skillMD));
  const copyIdx = isTech() ? registerCopyCode(skillMD || summary) : null;

  showDialog(`${title} ${L("· 技能详情", "· Skill details")}`, `<div class="stack dialog-wide-form">
    <div class="row">
      <div class="stack-tight">
        ${version ? `<span class="status good">v${e(version)}</span>` : ""}
        ${isTech() && cachedSkill?.has_openai_yaml ? `<span class="status good">${e(L("Codex 原生卡片 (openai.yaml)", "Native Codex card (openai.yaml)"))}</span>` : ""}
        ${langs.map(l => `<span class="status script-tag">${e(l)}</span>`).join("")}
      </div>
      ${draft ? status(draft.state) : `<div class="actions">
        ${button(skillInstallLabel(), "skill-bridge-install", skillVersionId, "primary sm")}
        ${button(simpleTerm("fork", L("基于此技能二次改版 (Fork)", "Fork & Customize")), "skill-fork", skillVersionId, "sm")}
        ${button(t("skills.tryPlayground"), "skill-try-playground", skillVersionId, "sm")}
        ${shareURL ? button(L("复制分享链接", "Copy share link"), "copy-text", shareURL, "sm") : ""}
        <a class="btn sm" href="${e(downloadURL)}" download>${e(L("下载 .zip", "Download .zip"))}</a>
      </div>`}
    </div>
    ${draft && reviewReason(draft) ? `<p class="callout warn">${e(reviewReason(draft))}</p>` : ""}
    ${skillBadges({...cachedSkill, ...readme, slug, version})}${skillFindings({...cachedSkill, ...readme})}
    ${summary ? `<p class="muted">${e(summary)}</p>` : ""}
    <div class="skill-doc-body pg-md">${body.trim() ? renderPlaygroundMarkdown(body, false) : empty(L("请下载 .zip 查看完整技能包内容。", "Download the .zip to inspect this skill."))}</div>
    ${isTech() ? `<details class="pg-system-box">
      <summary>${e(L("开发者信息（技术标识、文件清单与 SKILL.md 源码）", "Developer details, files and SKILL.md"))}</summary>
      <div class="stack console-section">
        <div class="stack-tight">
          ${slug ? `<code class="mono">slug: ${e(slug)}</code>` : ""}
          ${button(L("复制 SKILL.md", "Copy SKILL.md"), "copy-code-idx", copyIdx, "sm")}
        </div>
        ${files.length ? `<div class="file-chips">${files.map(f => `<span class="file-chip">${e(f)}</span>`).join("")}</div>` : ""}
        ${skillMD ? `<textarea class="mono skill-doc-raw" rows="9" readonly>${e(skillMD)}</textarea>` : ""}
      </div>
    </details>` : ""}
  </div>`);
}

function defaultSkillMarkdownTemplate(slug, summary) {
  const s = slug || "team-workflow";
  const d = summary || L("说明此技能解决的业务问题与适用场景", "Explain the purpose and use case of this skill");
  return `---\nname: ${s}\ndescription: ${d}\n---\n\n# ${s}\n\n${L("## 适用场景", "## When to use")}\n${L("- 描述成员在什么任务下调用此技能", "- Describe when the team should use this skill")}\n\n${L("## 执行步骤", "## Steps")}\n${L("1. 读取指定的输入文件或上下文", "1. Read the input or context")}\n${L("2. 按团队规范输出结构化结果", "2. Return structured results following team conventions")}\n`;
}

function openPublishSkillModal(prefill = null) {
  const initName = prefill?.display_name || "";
  const initSlug = prefill?.slug || "";
  const initSummary = prefill?.summary || "";
  const initVersion = prefill?.version ? bumpPatchVersion(prefill.version) : "1.0.0";
  const initDept = prefill?.department_id || "";
  const initMD = prefill?.skill_markdown || defaultSkillMarkdownTemplate(initSlug || "team-helper", initSummary);

  showDialog(prefill?.fork_from_skill_id ? simpleTerm("fork", L("基于此技能二次改版 (Fork)", "Fork & Customize")) : prefill ? `${L("发布新版本 ·", "Publish new version ·")} ${prefill.display_name}` : L("发布新技能", "Publish skill"), `<form id="publish-skill-form" class="stack dialog-wide-form">
    ${skillMetadataFields(prefill)}
    <div id="publish-skill-alert" class="callout danger-callout" hidden role="alert"></div>
    <div class="grid2">
      <label class="field">${e(L("技能名称（支持中文/英文）", "Skill name"))}<input name="display_name" required maxlength="80" value="${e(initName)}" placeholder="${e(L("例如：客户晨会", "e.g. Customer briefing"))}"></label>
      ${isTech() ? `<label class="field">${e(L("英文标识 (slug，留空自动生成)", "Slug (optional)"))}<input name="slug" maxlength="64" value="${e(initSlug)}" placeholder="${e(L("自动生成 ASCII 标识", "Generated automatically"))}" ${prefill ? "readonly" : ""}></label>` : ""}
    </div>
    <div class="grid2">
      <label class="field">${e(L("版本号 (SemVer)", "Version (SemVer)"))}<input name="version" maxlength="32" value="${e(initVersion)}" placeholder="1.0.0"></label>
      <label class="field">${e(L("可见范围", "Visibility"))}<select name="department_id">
        <option value="">${e(L("全团队可见", "Entire team"))}</option>
        ${state.departments.map(d => `<option value="${e(d.id)}" ${initDept === d.id ? "selected" : ""}>${e(d.name)}</option>`).join("")}
      </select></label>
    </div>
    <label class="field">${e(L("技能简介", "Summary"))}<input name="summary" required maxlength="1024" value="${e(initSummary)}" placeholder="${e(L("一句话说明技能用途与输出物", "Describe the purpose and output"))}"></label>
    <div class="field">
      <div class="row">
        <span>${e(L("SKILL.md 正文", "SKILL.md content"))} <small class="muted">${e(isTech() ? L("（自动通过 Gitleaks 安全扫描并生成 Codex agents/openai.yaml）", " (Gitleaks scan and automatic Codex agents/openai.yaml generation)") : L("发布前会自动检查安全性", "Checked for safety before publishing"))}</small></span>
        <label class="btn sm">${e(L("导入 .md 文件", "Import .md file"))}<input type="file" id="publish-md-file" accept=".md,.txt,text/markdown,text/plain" hidden></label>
      </div>
      <textarea name="skill_markdown" id="publish-skill-md" class="mono" rows="8" required>${e(isTech() ? initMD : stripSkillMarker(initMD))}</textarea>
    </div>
    <div class="stack">
      <div class="row">
        <strong>${e(L("附带脚本 / 辅助文件，选填，例如", "Optional scripts or supporting files, e.g."))} <code class="mono">scripts/helper.py</code></strong>
        ${button(L("+ 添加脚本文件", "+ Add script"), "add-skill-script-row", "", "sm")}
      </div>
      <div id="publish-script-rows" class="script-list"></div>
    </div>
    <div class="actions dialog-footer-actions">
      <small class="muted">${e(isTech() ? L("发布时自动执行 Gitleaks 密钥与二进制安全扫描", "Runs Gitleaks secret and binary safety scans on publish") : L("发布时自动做安全与密钥防泄漏检查", "Automatically checks for safety and leaked secrets on publish"))}</small>
      <button type="submit" class="btn primary">${e(L("安全扫描并发布", "Scan and publish"))}</button>
    </div>
  </form>`);

  const form = dialog.querySelector("#publish-skill-form");
  const mdInput = form.querySelector("#publish-skill-md");
  form.querySelector("#publish-md-file")?.addEventListener("change", async ev => {
    const f = ev.target.files?.[0];
    if (!f) return;
    if (f.size > 128000) return message(L("SKILL.md 文件不能超过 128 KB", "SKILL.md must be 128 KB or smaller"), true);
    mdInput.value = isTech() ? await f.text() : stripSkillMarker(await f.text());
  });

  form.addEventListener("submit", async ev => {
    ev.preventDefault();
    dismissToast();
    const alertBox = form.querySelector("#publish-skill-alert");
    alertBox.hidden = true;
    const submitBtn = ev.submitter || form.querySelector('button[type="submit"]');
    submitBtn.disabled = true;
    try {
      const fd = new FormData(form);
      const files = {};
      form.querySelectorAll(".script-row").forEach(row => {
        const p = row.querySelector("[data-script-path]")?.value.trim();
        const c = row.querySelector("[data-script-content]")?.value ?? "";
        if (p) files[p] = c;
      });
      const payload = {
        display_name: String(fd.get("display_name") || "").trim(),
        slug: String(fd.get("slug") || initSlug).trim(),
        version: String(fd.get("version") || "").trim(),
        department_id: String(fd.get("department_id") || ""),
        summary: String(fd.get("summary") || "").trim(),
        skill_markdown: String(fd.get("skill_markdown") || ""),
        ...skillMetadata(fd),
        fork_from_skill_id: prefill?.fork_from_skill_id || "",
        publish_immediately: true
      };
      if (Object.keys(files).length > 0) payload.files = files;

      const created = await send("/api/v1/skills/quick-publish", payload);
      form.reset();
      dialog.close();
      await render();
      showPublishResult(created);
    } catch (err) {
      alertBox.hidden = false;
      alertBox.innerHTML = renderGitleaksFindingsHTML(err);
      alertBox.scrollIntoView({block: "center"});
    } finally {
      submitBtn.disabled = false;
    }
  });
}

function appendSkillScriptRow(defaultPath = "", defaultContent = "") {
  const list = dialog.querySelector("#publish-script-rows");
  if (!list) return;
  const idx = list.querySelectorAll(".script-row").length + 1;
  const pathVal = defaultPath || `scripts/helper${idx === 1 ? "" : "_" + idx}.py`;
  const row = document.createElement("div");
  row.className = "script-row";
  row.innerHTML = `<div class="row">
      <input type="text" data-script-path value="${e(pathVal)}" placeholder="scripts/helper.py" required maxlength="180">
      <label class="btn sm">${e(L("选文件", "Choose file"))}<input type="file" data-script-file hidden></label>
      <button type="button" class="btn danger sm" data-action="remove-script-row">${e(L("移除", "Remove"))}</button>
    </div>
    <textarea data-script-content class="mono" rows="4" placeholder="${e(L("粘贴脚本内容（支持 Python / Shell / JS 等，发布前执行安全扫描）…", "Paste script content (Python, Shell, JS and more) for scanning before publication…"))}">${e(defaultContent)}</textarea>`;
  list.appendChild(row);
  row.querySelector("[data-script-file]")?.addEventListener("change", async ev => {
    const f = ev.target.files?.[0];
    if (!f) return;
    if (f.size > 256000) return message(L("单个脚本文件不能超过 256 KB", "Each script must be 256 KB or smaller"), true);
    const pInput = row.querySelector("[data-script-path]");
    if (pInput && (!pInput.value.trim() || pInput.value.startsWith("scripts/helper"))) {
      pInput.value = `scripts/${f.name}`;
    }
    row.querySelector("[data-script-content]").value = await f.text();
  });
}

/* ============================================================================
 * 3. Employee #keys — Keys + Personal Sub2API Analytics + Budget & Statements
 * ============================================================================ */

async function renderKeysAndUsagePage() {
  if (state.myUsageTenant !== state.me.tenant_id) {
    state.myUsageTenant = state.me.tenant_id;
    state.myUsagePages = [""];
  }
  const cursor = state.myUsagePages.at(-1);
  const usageParams = new URLSearchParams({limit: "15", member_id: state.me.member_id});
  if (cursor) usageParams.set("cursor", cursor);

  const [keysRes, budget, nextBudget, requestsRes, usageRes, modelsRes, personalAnalyticsHTML] = await Promise.all([
    api("/api/v1/me/api-keys").catch(() => ({items: []})),
    api("/api/v1/me/budget"),
    api(projectedBudget("/api/v1/me/budget", "next_period_default")).catch(() => ({limit_micro: null})),
    api(budgetApplicationsPath + "?scope=me", {headers: budgetListHeaders}).catch(() => ({items: []})),
    !isTech() ? {items: []} : api(usagePath + "?" + usageParams, {headers: usageDetailsHeaders}).catch(() => ({items: [], next_cursor: null})),
    api("/api/v1/models?limit=100").catch(() => ({items: []})),
    renderPersonalUsageAnalytics()
  ]);

  const keys = keysRes.items || [];
  state.availableModelsForKey = (modelsRes.items || []).filter(m => m.enabled);
  const savedKey = getSavedPersonalKey();

  const mintedBanner = state.lastMintedToken ? `<div class="callout good-callout">
    <strong>${e(L("请立即复制新生成的个人 API Key（完整明文仅展示一次）：", "Copy your personal API key now. The full key is shown only once."))}</strong>
    <div class="row console-section">
      <code class="mono minted-token-code">${e(state.lastMintedToken)}</code>
      <div class="actions">
        ${button(L("复制密钥", "Copy key"), "copy-text", state.lastMintedToken, "primary sm")}
        ${button(L("关闭", "Dismiss"), "dismiss-minted-token", "", "sm")}
        <a class="btn sm" href="#home">${e(L("去快速接入使用", "Use in Quick Setup"))}</a>
      </div>
    </div>
  </div>` : "";

  const keyRows = keys.map(k => {
    const scopeText = Array.isArray(k.allowed_models) && k.allowed_models.length
      ? k.allowed_models.map(m => `<span class="file-chip">${e(m)}</span>`).join(" ")
      : `<span class="muted">${e(L("全部已授权模型", "All authorized models"))}</span>`;
    return [
      `<strong>${e(k.name)}</strong>${isTech() ? `<br><code class="mono">${e(k.token_hint)}</code>` : ""}`,
      `<div class="file-chips">${scopeText}</div>`,
      e(k.expires_at ? date(k.expires_at) : L("永不过期", "Never expires")),
      e(k.last_used_at ? date(k.last_used_at) : L("尚未使用", "No activity")),
      button(L("吊销", "Revoke"), "revoke-api-key", k.id, "danger sm")
    ];
  });

  const keysPanel = panel(L("个人 API Key 管理", "Personal API keys"), `
    <div class="setting-row">
      <div>
        <strong>${e(L("已签发", "Issued"))} ${e(keys.length)} ${e(L("把有效密钥", "active keys"))}</strong>
        <small>${e(L("密钥默认仅缓存在当前浏览器标签页会话（sessionStorage），保障公用电脑安全。", "Keys stay in this browser tab by default."))}</small>
      </div>
      <div class="actions">
        <label class="inline small-check"><input type="checkbox" id="toggle-remember-key" ${isKeyRememberLocalEnabled() ? "checked" : ""}> ${e(L("跨会话记住密钥", "Remember key across sessions"))}</label>
        ${savedKey ? button(L("清除缓存密钥", "Clear saved key"), "clear-saved-personal-key", "", "sm") : ""}
        ${button(L("+ 新建 API Key", "+ New API key"), "open-create-api-key", "", "primary")}
      </div>
    </div>
    ${mintedBanner}
    ${table([isTech() ? L("名称与前缀", "Name and prefix") : L("名称", "Name"), L("允许模型范围", "Allowed models"), L("到期时间", "Expires"), L("最近使用", "Last used"), L("操作", "Actions")], keyRows, L("尚未创建个人 API Key。点击右上角「+ 新建 API Key」即可生成。", "No personal keys yet. Select New API key to create one."))}`);

  const used = Number(budget.used_micro || 0);
  const reserved = Number(budget.reserved_micro || 0);
  const limit = budget.limit_micro != null && Number(budget.limit_micro) > 0 ? Number(budget.limit_micro) : null;
  const pct = limit ? Math.min(100, Math.round(((used + reserved) / limit) * 100)) : 0;
  const pctBucket = Math.round(pct / 5) * 5;
  const warn80 = Boolean(limit && pct >= 80);

  const budgetPanel = panel(L("我的月度额度", "My monthly budget"), `
    <div class="metrics">
      ${metric(L("本月月限额", "Monthly limit"), fmtMoney(budget.limit_micro))}
      ${metric(L("本月剩余可用", "Remaining this month"), limit ? fmtMoney(budget.remaining_micro) : L("不限额", "Unlimited"))}
      ${metric(L("已结算 / 在途预留", "Settled / Reserved"), `${fmtMoney(used)} / ${fmtMoney(reserved)}`)}
    </div>
    ${limit ? `<div class="quota-progress" role="progressbar" aria-valuenow="${e(pct)}" aria-valuemin="0" aria-valuemax="100"><div class="quota-progress-fill w-${e(pctBucket)}${pct >= 100 ? " danger" : warn80 ? " warn" : ""}"></div></div>` : ""}
    <div class="setting-row">
      <small class="muted">${e(L("下月默认限额：", "Next month's default: "))}${e(fmtMoney(nextBudget.limit_micro))} ${e(L("· 请求完成后按实际 Token 自动退差结算", "· Final charges reflect actual token use"))}</small>
      ${button(L("申请提额", "Request increase"), "budget-ask", "", warn80 ? "primary" : "")}
    </div>
    ${(requestsRes.items || []).length ? `<div class="console-section"><h3>${e(L("提额申请记录", "Budget requests"))}</h3></div>` +
      table([L("生效月份", "Effective month"), L("目标限额", "Requested limit"), L("申请原因", "Reason"), L("状态", "Status")], requestsRes.items.map(b => [
        e(budgetTerm(b)), e(fmtMoney(b.requested_micro_cny)), e(b.reason), status(b.state)
      ]), "") : ""}`);

  const usagePanel = !isTech() ? "" : panel(L("我的账单与调用明细", "My bills and requests"), `
    ${requestTraceTable(usageRes.items || [], true)}
    ${state.myUsagePages.length > 1 || usageRes.next_cursor ? `<div class="actions console-section">
      ${state.myUsagePages.length > 1 ? button(L("上一页", "Previous"), "my-usage-prev", "", "sm") : ""}
      ${usageRes.next_cursor ? button(L("下一页", "Next"), "my-usage-next", usageRes.next_cursor, "sm") : ""}
    </div>` : ""}`);

  return keysPanel + personalAnalyticsHTML + budgetPanel + usagePanel;
}

async function openCreateAPIKeyModal() {
  let models = state.availableModelsForKey;
  if (!models) {
    const res = await api("/api/v1/models?limit=100").catch(() => ({items: []}));
    models = (res.items || []).filter(m => m.enabled);
    state.availableModelsForKey = models;
  }
  const modelBoxes = models.length
    ? `<fieldset class="model-checklist"><legend>${e(L("限定可用模型（可选，不勾选则允许全部已授权模型）", "Restrict models (optional, leave unchecked to allow all authorized models)"))}</legend>
        ${models.map(m => `<label class="model-choice"><input type="checkbox" name="allowed_models" value="${e(m.public_name)}">
          <span><strong>${e(m.display_name)}</strong> <small class="mono">${e(m.public_name)}</small></span></label>`).join("")}
      </fieldset>`
    : "";

  formDialog(L("新建个人 API Key", "New personal API key"), `
    <p class="muted">${e(L("生成后可填入 Codex、Claude Code、Cursor、Cherry Studio 或远程开发机，完整明文仅展示一次。", "Use this key with Codex, Claude Code, Cursor, Cherry Studio or remote development tools. The full key is shown only once."))}</p>
    <div class="grid2">
      <label class="field">${e(L("密钥名称", "Key name"))}<input name="name" required maxlength="64" value="${e(L("日常办公与编码", "Work and coding"))}" placeholder="${e(L("例如 Codex / Cursor", "e.g. Codex / Cursor"))}"></label>
      <label class="field">${e(L("有效期", "Expires in"))}<select name="expires_in_days">
        <option value="30">${e(L("30 天", "30 days"))}</option>
        <option value="90" selected>${e(L("90 天（推荐）", "90 days (recommended)"))}</option>
        <option value="365">${e(L("365 天", "365 days"))}</option>
        <option value="0">${e(L("永不过期", "Never expires"))}</option>
      </select></label>
    </div>
    ${modelBoxes}`,
    L("立即生成密钥", "Generate key"), async () => {
      const form = dialog.querySelector("form");
      const fd = new FormData(form);
      const allowedModels = fd.getAll("allowed_models").map(String).filter(Boolean);
      const created = await send("/api/v1/me/api-keys", {
        name: String(fd.get("name") || "").trim(),
        expires_in_days: Number(fd.get("expires_in_days") || 90),
        allowed_models: allowedModels
      });
      if (created?.token) {
        state.lastMintedToken = created.token;
        savePersonalKeyLocal(created.token);
      }
      await done(L("个人 API Key 已生成并缓存在当前会话", "Personal API key created and cached in this session"));
    });
}

/* ============================================================================
 * 4. Admin #admin-channels — 2-Step Provider Wizard + Route-Grouped Channels
 * ============================================================================ */

async function fetchBuiltinPricingCatalog() {
  if (state.pricingCatalogCache?.length) return state.pricingCatalogCache;
  try {
    const res = await api("/api/v1/tenant/model-channels/catalog");
    if (Array.isArray(res?.items) && res.items.length) {
      state.pricingCatalogCache = res.items;
      return res.items;
    }
  } catch {}
  state.pricingCatalogCache = FALLBACK_MODEL_CATALOG;
  return FALLBACK_MODEL_CATALOG;
}

function channelNormalized(ch) {
  const inPrice = ch.input_cny_per_million ?? ch.input_price_cny_per_1m ?? "0.00";
  const cachePrice = ch.cached_input_cny_per_million ?? ch.cached_price_cny_per_1m ?? "0.00";
  const outPrice = ch.output_cny_per_million ?? ch.output_price_cny_per_1m ?? "0.00";
  const wsIn = ch.wholesale_input_cny_per_1m ?? ch.wholesale_input_cny_per_million ?? (ch.wholesale_input_micro != null && Number(ch.wholesale_input_micro) > 0 ? (Number(ch.wholesale_input_micro) / 1e6).toFixed(2) : "");
  const wsCache = ch.wholesale_cached_cny_per_1m ?? ch.wholesale_cached_cny_per_million ?? (ch.wholesale_cached_micro != null && Number(ch.wholesale_cached_micro) > 0 ? (Number(ch.wholesale_cached_micro) / 1e6).toFixed(2) : "");
  const wsOut = ch.wholesale_output_cny_per_1m ?? ch.wholesale_output_cny_per_million ?? (ch.wholesale_output_micro != null && Number(ch.wholesale_output_micro) > 0 ? (Number(ch.wholesale_output_micro) / 1e6).toFixed(2) : "");
  const cooldownUntil = Number(ch.cooldown_until || 0);
  const inCooldown = cooldownUntil > Math.floor(Date.now() / 1000);
  const healthy = ch.healthy !== false && !inCooldown && !ch.drained;
  return {
    ...ch,
    protocol: ch.protocol === "anthropic" ? "anthropic_messages" : (ch.protocol || "chat_completions"),
    provider_type: ch.provider_type || ch.provider || "openai_compatible",
    upstream_base_url: ch.upstream_base_url || ch.upstream_url || "",
    api_key_hint: ch.api_key_hint || ch.api_key_masked || "",
    has_api_key: Boolean(ch.has_api_key || ch.api_key_hint || ch.api_key_masked),
    priority: Number(ch.priority || 1),
    weight: Number(ch.weight || 100),
    input_cny_per_million: String(inPrice),
    cached_input_cny_per_million: String(cachePrice),
    output_cny_per_million: String(outPrice),
    wholesale_input_cny_per_1m: String(wsIn || ""),
    wholesale_cached_cny_per_1m: String(wsCache || ""),
    wholesale_output_cny_per_1m: String(wsOut || ""),
    healthy,
    inCooldown,
    failover_count: Number(ch.failover_count || 0),
    last_error: ch.last_error || ""
  };
}

function formatRate2(num) {
  const v = Math.max(0, Number(num || 0));
  return v.toFixed(4).replace(/(\.\d{2})0+$/, "$1").replace(/(\.\d*[1-9])0+$/, "$1");
}

function renderProviderCard(p) {
  return `<article class="provider-card">
    <div class="row">
      <div>
        <h3>${e(p.name)}</h3>
        ${isTech() ? `<small class="mono muted">${e(p.base_url)}</small>` : ""}
      </div>
      <div class="stack-tight">
        ${sourcePill(p.source_label || p.provider_type + " · " + p.source_kind)}
        <span class="status ${p.healthy_channel_count > 0 ? "good" : ""}">${e(p.healthy_channel_count || 0)}/${e(p.channel_count || 0)} ${e(L("线路", "channels"))}</span>
      </div>
    </div>
    <div class="row">
      ${isTech() ? `<small class="muted">${p.has_api_key ? `${e(L("密钥", "Key"))} ${e(p.api_key_hint)}` : L("免密钥", "No key")} ${e(L("· 认证", "· Authentication"))} <code class="mono">${e(p.auth_mode || "bearer")}</code></small>` : ""}
      ${currentRole() === "admin" ? `<div class="actions">
        ${button(simpleTerm("sync", L("同步上游模型", "Sync models")), "provider-sync-open", p.id, "primary sm")}
        ${button(L("编辑 / 换 Key", "Edit or rotate key"), "provider-edit", p.id, "sm")}
        ${button(L("删除", "Delete"), "provider-delete", p.id, "danger sm")}
      </div>` : status("info", L("仅管理员可管理", "Admin only"))}
    </div>
  </article>`;
}

async function renderAdminChannelsPage() {
  const [{items}, grant, channelsRes, providersRes] = await Promise.all([
    currentRole() === "admin" ? api(tenantModelOptions) : {items: []},
    currentRole() === "admin" ? api(tenantModelGrant) : null,
    api(modelChannelsPath).catch(() => ({items: []})),
    api("/api/v1/tenant/model-providers").catch(() => ({items: []}))
  ]);
  state.modelChannels = (channelsRes.items || []).map(channelNormalized);
  state.modelProviders = providersRes.items || [];
  state.adminChannelCount = state.modelChannels.length;

  const protoLabel = {
    chat_completions: "OpenAI Chat",
    responses: "OpenAI Responses",
    both: L("双协议 (Chat+Responses)", "Chat + Responses"),
    anthropic_messages: "Anthropic Messages",
    anthropic: "Anthropic Messages"
  };

  const canManage = currentRole() === "admin";
  const firstRunCard = canManage && state.modelChannels.length === 0 && state.modelProviders.length === 0
    ? `<section class="panel first-run-provider-panel">
        <div class="stack">
          <div>
            <span class="cc-hero-kicker">${e(L("首次接入向导 · 自由配置任意模型源", "Get started · Connect any provider"))}</span>
            <h2>${e(L("选择您的第一个模型供应方", "Choose your first model provider"))}</h2>
            <p class="muted">${e(L("点击任意卡片即可进入 2 步向导：填入 API Key → 自动拉取模型列表并设置主备路由。", "Pick a provider, enter the API key and discover models to configure primary and backup routes."))}</p>
          </div>
          <div class="provider-preset-grid">
            ${UNIFIED_PROVIDER_PRESETS.slice(0, 9).map(p => `<button type="button" class="provider-preset-tile" data-action="provider-wizard-open" data-value="${e(p.id)}">
              <strong>${e(p.label)}</strong>
              ${isTech() ? `<small class="mono muted">${e(p.base.replace(/^https?:\/\//, "").slice(0, 32))}</small>` : ""}
            </button>`).join("")}
          </div>
        </div>
      </section>` : "";

  const providersPanel = panel(!canManage || !isTech() ? L("模型供应方", "Model providers") : L("模型供应方账号（统一密钥管理与一键同步）", "Model providers"), `
    <div class="setting-row">
      <div>
        <strong>${e(L("已接入", "Connected"))} ${e(state.modelProviders.length)} ${e(L("个模型供应方", "providers"))}</strong>
        <small>${e(!canManage
          ? L("供应方、凭证与定价由管理员管理。运维可测试、启停渠道并调整路由。", "Admins manage providers, credentials and pricing. Ops can test, enable or disable channels and adjust routing.")
          : !isTech() ? L("更新供应方密钥或地址后，关联的线路会自动更新。", "Key and address changes apply to all linked lines.") : L("修改供应方 API Key 或地址时自动级联更新全部绑定渠道，支持一键同步 /models 与 Ollama /api/tags。", "Changing a key or URL updates linked channels. Discover models via /models or Ollama /api/tags."))}</small>
      </div>
      ${canManage ? `<div class="actions">
        ${button(L("+ 接入模型供应方", "+ Connect model provider"), "provider-wizard-open", "", "primary")}
        ${button(L("+ 手动添加单条渠道", "+ Add a channel manually"), "channel-new")}
        ${button(L("批量发现导入", "Bulk discovery and import"), "channel-discover-wizard", "", "sm tertiary")}
      </div>` : ""}
    </div>
    ${state.modelProviders.length
      ? `<div class="channel-grid">${state.modelProviders.map(renderProviderCard).join("")}</div>`
      : !canManage ? empty(L("请联系管理员接入模型供应方。", "Ask an admin to connect a model provider."))
      : empty(!isTech() ? L("点击「接入模型供应方」添加第一条线路。", "Connect a provider to add your first line.") : L("尚未创建供应方凭证。点击「+ 接入模型供应方」统一管理 OpenAI / DeepSeek / Anthropic / Gemini / Ollama 等模型源。", "Choose Connect model provider to manage credentials for OpenAI, DeepSeek, Anthropic, Gemini, Ollama and other model sources."))}`);

  // Route-grouped channels with search & health filter
  const q = (state.channelSearch || "").trim().toLowerCase();
  const hFilter = state.channelHealthFilter || "all";
  const filtered = state.modelChannels.filter(ch => {
    if (hFilter === "healthy" && (!ch.enabled || !ch.healthy)) return false;
    if (hFilter === "unhealthy" && (ch.healthy && ch.enabled)) return false;
    if (hFilter === "disabled" && ch.enabled) return false;
    if (!q) return true;
    return (ch.public_name || "").toLowerCase().includes(q)
      || (ch.display_name || "").toLowerCase().includes(q)
      || (ch.upstream_base_url || "").toLowerCase().includes(q)
      || (ch.source_label || "").toLowerCase().includes(q)
      || (ch.channel_group || "").toLowerCase().includes(q);
  });

  const grouped = new Map();
  for (const ch of filtered) {
    const key = ch.public_name || L("未命名模型", "Unnamed model");
    if (!grouped.has(key)) grouped.set(key, []);
    grouped.get(key).push(ch);
  }

  const filterBar = `<div class="finops-toolbar">
    <div class="inline">
      <input type="search" id="channel-search-input" class="compact-search" placeholder="${e(L("搜索对外模型名、渠道、分组…", "Search models, channels and groups…"))}" value="${e(state.channelSearch || "")}">
      <div class="pill-group" role="group" aria-label="${e(L("渠道健康筛选", "Channel health"))}">
        ${[["all", L("全部", "All")], ["healthy", L("健康", "healthy")], ["unhealthy", L("异常/冷却", "Unhealthy")], ["disabled", L("已停用", "Disabled")]].map(([v, l]) =>
          `<button type="button" class="pill-btn${hFilter === v ? " active" : ""}" data-action="channel-health-filter" data-value="${e(v)}">${e(l)}</button>`).join("")}
      </div>
    </div>
    <div class="actions">
      <a class="btn sm" href="#admin-ops">${e(L("前往运维监控查看实时健康 →", "View live channel health →"))}</a>
    </div>
  </div>`;

  const seen = new Set();
  const routeGroupsHTML = grouped.size
    ? `<div class="ops-groups">${Array.from(grouped.entries()).map(([pubName, list]) => `
        <section class="ops-route-group">
          <header class="ops-route-head">
            <div class="inline">
              <strong class="mono ops-route-name">${e(pubName)}</strong>
              <span class="status">${e(list.length)} ${e(L("条线路", "routes"))}</span>
            </div>
            ${canManage ? button(L("+ 为此模型加备用", "+ Add backup"), "channel-add-backup", list[0].id, "sm") : ""}
          </header>
          <div class="channel-grid">
            ${list.map(ch => {
              const routeBadge = !isTech() ? status("info", lineLabel(ch)) : ch.priority <= 1
                ? `<span class="status good">${e(L("主线路 P1 · W", "Primary P1 · W"))}${e(ch.weight)}</span>`
                : `<span class="status warn">${e(L("备用 P", "Backup P"))}${e(ch.priority)} · W${e(ch.weight)}</span>`;
              const healthBadge = !ch.enabled ? status("offline", L("已停用", "Disabled"))
                : ch.drained ? status("warn", simpleTerm("drain", L("已排空", "Drained")))
                : ch.circuit_state === "half_open" ? status("warn", simpleTerm("recovering", L("半开恢复中", "Half-open")))
                : ch.healthy && ch.circuit_state !== "open" ? status("online", L("健康在线", "Healthy"))
                : status("failed", simpleTerm("paused", L("熔断冷却中", "Cooling down")));
              const wsPrice = ch.wholesale_input_cny_per_1m && Number(ch.wholesale_input_cny_per_1m) > 0
                ? `¥${ch.wholesale_input_cny_per_1m} / ¥${ch.wholesale_output_cny_per_1m}`
                : "—";
              const chMeta = [
                ...(ch.wholesale_visible === false ? [] : [`${L("采购", "Wholesale")} ${wsPrice}`]),
                ...(ch.channel_group ? [`${L("组", "Group")} ${ch.channel_group}`] : [])
              ].join(" · ");
              return `<article class="channel-card${ch.enabled ? "" : " disabled-card"}">
                <div class="row">
                  <div>
                    <h3>${e(ch.display_name)}</h3>
                    <small class="mono">${e(ch.public_name)}${isTech() && ch.upstream_model && ch.upstream_model !== ch.public_name ? " → " + e(ch.upstream_model) : ""}</small>
                  </div>
                  <div class="stack-tight">${healthBadge}${routeBadge}</div>
                </div>
                <div class="channel-meta-grid">
                  ${isTech() ? `<div><span class="muted">${e(L("协议与来源", "Protocol and source"))}</span><strong>${e(protoLabel[ch.protocol] || ch.protocol)}</strong><small class="mono">${ch.source_label ? sourcePill(ch.source_label) : e(ch.upstream_base_url)}</small></div>` : ""}
                  <div><span class="muted">${e(L("¥ / 百万 Token（输入 / 输出）", "CNY / 1M Tokens (In / Out)"))}</span><strong class="num-cell">¥${e(ch.input_cny_per_million)} / ¥${e(ch.output_cny_per_million)}</strong>${chMeta ? `<small class="muted">${e(chMeta)}</small>` : ""}</div>
                </div>
                <div class="row">
                  <small class="muted">${ch.has_api_key ? isTech() ? `${e(L("密钥", "Key"))} ${e(ch.api_key_hint)}` : e(L("已配置", "Configured")) : e(L("免密钥", "No key"))} · ${e(L(`切备 ${ch.failover_count} 次`, `${ch.failover_count} failovers`))}</small>
                  <div class="actions">
                    ${button(L("测连通", "Test"), "channel-test", ch.id, "sm")}
                    ${button(ch.enabled ? L("停用", "Disable") : L("启用", "Enable"), "channel-toggle", ch.id, "sm")}
                    ${button(L("编辑", "Edit"), "channel-edit", ch.id, "sm")}
                    ${canManage ? button(L("删除", "Delete"), "channel-delete", ch.id, "danger sm") : ""}
                  </div>
                </div>
                ${upstreamDetails(ch.last_error, seen)}
              </article>`;
            }).join("")}
          </div>
        </section>`).join("")}</div>`
    : empty(L("暂无符合条件的模型渠道。", "No matching channels."));

  return firstRunCard + providersPanel +
    panel(`${L("模型路由与渠道列表 (", "Model routes and channels (")}${state.modelChannels.length})`, filterBar + routeGroupsHTML) +
    (grant ? panel(L("全局可用模型目录", "Workspace model catalog"), `
      <div class="setting-row">
        <div><strong>${e(L("当前共", "Total"))} ${e(items.length)} ${e(L("个模型", "models"))}</strong><small>${e(L("全局已开放", "Enabled globally"))} ${e(grant.effective_model_ids.length)} ${e(L("个 · 部门级白名单可在「成员与额度 → 部门与组织」单独配置", "models · Set department access under Members → Departments"))}</small></div>
        ${button(L("设置全局可用模型", "Set workspace models"), "tenant-model-settings", "", "primary sm")}
      </div>
      ${modelsTable(items, grant.effective_model_ids, L("暂无模型目录，请先在上方接入模型供应方。", "Connect a provider above to populate this catalog."))}`) : "");
}

/* --------------------------------------------------------------------------
 * Unified 2-Step Provider Onboarding & Model Sync Wizard
 * -------------------------------------------------------------------------- */
function openProviderWizardModal(presetId = "", existingProvider = null) {
  const preset = UNIFIED_PROVIDER_PRESETS.find(p => p.id === (existingProvider?.provider_type || presetId)) || UNIFIED_PROVIDER_PRESETS[2]; // DeepSeek default
  const pName = existingProvider?.name || preset.label;
  const pType = existingProvider?.provider_type || preset.id;
  const pBase = existingProvider?.base_url || preset.base;
  const pAuth = existingProvider?.auth_mode || preset.auth;
  const pSource = existingProvider?.source_kind || preset.source;
  const title = existingProvider ? `${e(L("编辑供应方 ·", "Edit provider ·"))} ${existingProvider.name}` : L("2 步接入模型供应方", "Connect a model provider");

  showDialog(title, `<div class="stack dialog-wide-form" id="provider-wizard-root" data-provider-id="${e(existingProvider?.id || "")}">
    ${existingProvider ? "" : `<div class="preset-chips-wrap">
      ${UNIFIED_PROVIDER_PRESETS.map(p => `<button type="button" class="btn sm${p.id === pType ? " primary" : ""}" data-action="provider-wizard-preset" data-value="${e(p.id)}">${e(p.label)}</button>`).join("")}
    </div>`}
    <form id="provider-step1-form" class="stack">
      <div class="grid2">
        <label class="field">${e(L("供应方名称", "Provider name"))}<input name="name" required maxlength="128" value="${e(pName)}"></label>
        <label class="field">${e(L("供应方类型", "Provider type"))}<select name="provider_type">
          ${UNIFIED_PROVIDER_PRESETS.map(p => `<option value="${e(p.id)}" ${p.id === pType ? "selected" : ""}>${e(p.label)}</option>`).join("")}
        </select></label>
      </div>
      <label class="field">${e(L("上游 Base URL", "Upstream base URL"))}<input name="base_url" required maxlength="500" value="${e(pBase)}" placeholder="https://api.deepseek.com/v1"></label>
      <div class="grid3">
        <label class="field">API Key${e(existingProvider ? L("（留空保持不变）", " (leave blank to keep)") : L("（Ollama 可留空）", " (optional for Ollama)"))}<input name="api_key" type="password" autocomplete="new-password" placeholder="${existingProvider?.has_api_key ? L("已配置 ", "Configured ") + (isTech() ? e(existingProvider.api_key_hint) : "") : "sk-..."}"></label>
        <label class="field">${e(L("认证头模式", "Authentication"))}<select name="auth_mode">
          <option value="bearer" ${pAuth === "bearer" ? "selected" : ""}>Authorization: Bearer</option>
          <option value="x-api-key" ${pAuth === "x-api-key" ? "selected" : ""}>${e(isTech() ? "x-api-key (Anthropic)" : "Claude")}</option>
          <option value="api-key" ${pAuth === "api-key" ? "selected" : ""}>api-key (Azure)</option>
          <option value="none" ${pAuth === "none" ? "selected" : ""}>${e(L("无认证 (本地 Ollama)", "None (local Ollama)"))}</option>
        </select></label>
        <label class="field">${e(L("渠道来源标注", "Source"))}<select name="source_kind">
          <option value="official" ${pSource === "official" ? "selected" : ""}>${e(L("官方渠道 (official)", "Official"))}</option>
          <option value="proxy" ${pSource === "proxy" ? "selected" : ""}>${e(L("聚合/中转代理 (proxy)", "Proxy or aggregator"))}</option>
          <option value="local" ${pSource === "local" ? "selected" : ""}>${e(L("本地私有部署 (local)", "Local deployment"))}</option>
        </select></label>
      </div>
      <div class="actions dialog-footer-actions">
        ${existingProvider ? `<button type="submit" class="btn primary" data-mode="save-only">${e(L("保存修改（级联更新线路）", "Save and update routes"))}</button>` : ""}
        <button type="submit" class="btn ${existingProvider ? "" : "primary"}" data-mode="save-and-sync">${e(existingProvider ? isTech() ? L("保存并同步上游模型 →", "Save and sync models →") : L("保存并更新模型 →", "Save and update models →") : L("① 保存并探测拉取模型 →", "① Save and discover models →"))}</button>
      </div>
    </form>
    <div id="provider-step2-area" hidden></div>
  </div>`);

  const form = dialog.querySelector("#provider-step1-form");
  form.addEventListener("submit", async ev => {
    ev.preventDefault();
    dismissToast();
    const submitBtn = ev.submitter || form.querySelector('button[type="submit"]');
    const mode = submitBtn?.dataset?.mode || "save-and-sync";
    submitBtn.disabled = true;
    try {
      const fd = Object.fromEntries(new FormData(form));
      const payload = {
        name: String(fd.name || "").trim(),
        provider_type: fd.provider_type,
        base_url: String(fd.base_url || "").trim(),
        auth_mode: fd.auth_mode,
        source_kind: fd.source_kind,
        enabled: true
      };
      if (fd.api_key && String(fd.api_key).trim()) payload.api_key = String(fd.api_key).trim();
      const root = dialog.querySelector("#provider-wizard-root");
      let providerId = root?.dataset?.providerId || "";
      if (providerId) {
        await send(`/api/v1/tenant/model-providers/${encodeURIComponent(providerId)}`, payload, "PATCH");
      } else {
        const created = await send("/api/v1/tenant/model-providers", payload, "POST");
        providerId = created?.id || "";
        if (root) root.dataset.providerId = providerId;
      }
      if (mode === "save-only") {
        await done(L("模型供应方已更新", "Provider updated"));
        return;
      }
      await loadProviderSyncStep2(providerId, fd.source_kind);
    } catch (err) {
      message(err, true);
    } finally {
      submitBtn.disabled = false;
    }
  });
}

async function openProviderSyncModal(providerId) {
  const p = (state.modelProviders || []).find(x => x.id === providerId);
  showDialog(`${simpleTerm("sync", L("同步上游模型", "Sync models")) + " ·"} ${p?.name || L("供应方", "Provider")}`, `<div class="stack dialog-wide-form" id="provider-wizard-root" data-provider-id="${e(providerId)}">
    <div id="provider-step2-area">${empty(L("正在探测上游并拉取模型列表…", "Probing upstream and loading models…"))}</div>
  </div>`);
  await loadProviderSyncStep2(providerId);
}

async function loadProviderSyncStep2(providerId, sourceKind) {
  const provider = state.modelProviders.find(p => p.id === providerId);
  const area = dialog.querySelector("#provider-step2-area");
  if (!area) return;
  area.hidden = false;
  area.innerHTML = empty(L("正在连接上游拉取 /models（Ollama 自动尝试 /api/tags）…", "Loading /models or Ollama /api/tags…"));
  const res = await send(`/api/v1/tenant/model-providers/${encodeURIComponent(providerId)}/sync-models`, {dry_run: true});
  const kind = sourceKind || res.provider?.source_kind || res.source_kind || provider?.source_kind;
  const models = Array.isArray(res?.models) ? res.models : [];
  const anyMatched = models.some(m => m.matched_catalog);
  state.providerSyncModels = models.map((m, idx) => ({
    ...m,
    public_name: m.public_name || m.upstream_model,
    _checked: anyMatched ? Boolean(m.matched_catalog) : idx < 8
  }));
  state.providerSyncFilter = "";

  if (!models.length) {
    area.innerHTML = empty(L("上游未返回可用模型列表，请检查 Base URL、认证头与 API Key。", "No usable models returned. Check the base URL, authentication and key."));
    return;
  }

  // Render static filter/controls ONCE so typing in #prov-sync-filter NEVER destroys focus!
  area.innerHTML = `<div class="stack">
    <div class="callout good-callout compact-callout">${e(L("✓ 已从上游发现", "✓ Found"))} <strong>${e(models.length)}</strong> ${e(isTech() ? L("个可用模型，勾选后即可一键同步到路由池。", "models. Select those to add to the route pool.") : L("个模型，请勾选团队要用的模型。", "models. Select the ones your team needs."))}</div>
    <div class="grid3">
      <label class="field">${e(L("路由分组", "Route Group"))}<input id="psync-group" placeholder="${e(L("默认同供应方名称", "Defaults to provider name"))}"></label>
      <label class="field">${e(L("优先级", "Priority"))}<select id="psync-priority"><option value="1" selected>${e(L("1 = 主线路", "1 = Primary"))}</option><option value="2">${e(L("2 = 备用容灾", "2 = Backup"))}</option></select></label>
      <label class="field">${e(simpleTerm("weight", L("负载均衡权重", "Load balancing weight")))}<input id="psync-weight" type="number" min="1" max="1000" value="100"></label>
    </div>
    <small class="muted">${e(L("¥ / 百万 Token（输入 / 输出）", "CNY / 1M Tokens (In / Out)"))} · ${e(L("100 = 原价，30 = 原价的 30%，90 = 原价的 90%", "100 = list price, 30 = 30% of list, 90 = 90% of list"))}</small>
    <div class="grid3">
      <label class="field">${e(L("采购价占原价 (%)", "Wholesale (% of list)"))}<input id="psync-ws" type="number" step="0.1" min="0" max="200" value="100"></label>
      <label class="field">${e(L("结算价占原价 (%)", "Retail (% of list)"))}<input id="psync-rt" type="number" step="0.1" min="0" max="200" value="100"></label>
      <label class="inline checkbox-align"><input type="checkbox" id="psync-autogrant" ${["official", "local"].includes(kind) ? "checked" : ""}> ${e(L("更新后自动开放给成员", "Grant members access after update"))}</label>
    </div>
    <div class="row">
      <input id="prov-sync-filter" type="search" placeholder="${e(L("筛选模型名称（共", "Filter models ("))} ${e(models.length)} ${e(L("个）…", "total)…"))}">
      <div class="actions">
        ${button(L("全选", "Select all"), "psync-select-mode", "all", "sm")}
        ${button(L("仅已匹配", "Matched only"), "psync-select-mode", "matched", "sm")}
        ${button(L("清空", "Clear"), "psync-select-mode", "none", "sm")}
      </div>
    </div>
    <div id="prov-sync-list-body" class="model-checklist"></div>
    <div class="row">
      <small id="prov-sync-count" class="muted"></small>
      <button type="button" id="prov-sync-submit-btn" class="btn primary" data-action="provider-sync-submit" data-value="${e(providerId)}">${e(isTech() ? L("② 一键同步已选模型", "② Sync selected models") : L("② 更新所选模型", "② Update selected models"))}</button>
    </div>
  </div>`;

  area.querySelector("#prov-sync-filter")?.addEventListener("input", ev => {
    state.providerSyncFilter = ev.target.value;
    paintProviderSyncModelRows();
  });
  paintProviderSyncModelRows();
}

function paintProviderSyncModelRows() {
  const listEl = dialog.querySelector("#prov-sync-list-body");
  if (!listEl) return;
  const list = state.providerSyncModels || [];
  const q = (state.providerSyncFilter || "").trim().toLowerCase();
  const filtered = list.filter(m => !q || (m.upstream_model || "").toLowerCase().includes(q) || (m.display_name || "").toLowerCase().includes(q));
  listEl.innerHTML = filtered.length
    ? filtered.map(m => {
        const idx = list.indexOf(m);
        return `<label class="discover-row">
          <input type="checkbox" data-psync-idx="${e(idx)}" ${m._checked ? "checked" : ""}>
          <span class="discover-row-main">
            <strong>${e(m.display_name || m.upstream_model)}</strong>
            <code class="mono">${e(m.upstream_model)}</code>
            ${m.matched_catalog ? `<span class="status good">${e(L("已匹配价目", "Price matched"))}</span>` : `<span class="status">${e(L("自定义", "Custom"))}</span>`}
          </span>
          <span class="discover-row-price muted">¥${e(formatRate2(m.official_input_cny_1m || 0))} / ¥${e(formatRate2(m.official_output_cny_1m || 0))}</span>
        </label>`;
      }).join("")
    : empty(L("没有匹配的模型。", "No matching models."));

  listEl.querySelectorAll("[data-psync-idx]").forEach(cb => {
    cb.addEventListener("change", () => {
      const item = state.providerSyncModels[Number(cb.dataset.psyncIdx)];
      if (item) item._checked = cb.checked;
      updateProviderSyncCounter();
    });
  });
  updateProviderSyncCounter();
}

function updateProviderSyncCounter() {
  const list = state.providerSyncModels || [];
  const sel = list.filter(m => m._checked).length;
  const cntEl = dialog.querySelector("#prov-sync-count");
  if (cntEl) cntEl.textContent = `${L("已选择", "Selected")} ${sel} / ${list.length} ${L("个模型", "models")}`;
  const btn = dialog.querySelector("#prov-sync-submit-btn");
  if (btn) btn.textContent = `${isTech() ? L("② 一键同步已选 (", "② Sync selection (") : L("② 更新所选模型 (", "② Update selection (")}${sel})`;
}

async function submitProviderSyncModels(providerId) {
  const picked = (state.providerSyncModels || []).filter(m => m._checked);
  if (!picked.length) throw new Error(L("请至少勾选 1 个模型", "Select at least one model"));
  const payload = {
    models: picked.map(m => m.upstream_model),
    channel_group: (dialog.querySelector("#psync-group")?.value || "").trim(),
    priority: Number(dialog.querySelector("#psync-priority")?.value || 1),
    weight: Number(dialog.querySelector("#psync-weight")?.value || 100),
    wholesale_discount: Math.max(0, Number(dialog.querySelector("#psync-ws")?.value || 100)) / 100,
    retail_discount: Math.max(0, Number(dialog.querySelector("#psync-rt")?.value || 100)) / 100,
    auto_grant: Boolean(dialog.querySelector("#psync-autogrant")?.checked)
  };
  const res = await send(`/api/v1/tenant/model-providers/${encodeURIComponent(providerId)}/sync-models`, payload);
  await done(`${e(isTech() ? L("同步完成：新增", "Sync complete · Added") : L("更新完成，新增", "Updated · Added"))} ${res?.created ?? picked.length} ${e(L("条线路", "routes"))}${res?.skipped?.length ? `${e(L("（跳过已存在", " (skipped"))} ${res.skipped.length} ${e(L("条）", "existing)"))}` : ""}`);
}

async function toggleModelChannelEnabled(id) {
  const ch = (state.modelChannels || []).find(x => x.id === id);
  if (!ch) throw new Error(L("未找到模型渠道，请刷新重试", "Channel missing. Refresh and retry."));
  await send(`${modelChannelsPath}/${encodeURIComponent(id)}`, {enabled: !ch.enabled}, "PATCH");
  await done(ch.enabled ? `${e(L("渠道「", "Channel “"))}${ch.display_name}${e(L("」已停用", "” disabled"))}` : `${e(L("渠道「", "Channel “"))}${ch.display_name}${e(L("」已启用", "” enabled"))}`);
}

async function openModelChannelDialogV080(existing = null, backupSource = null, presetKey = "") {
  const canManage = currentRole() === "admin";
  if (!canManage && !existing) return;
  const disabled = canManage ? "" : "disabled";
  const catalog = canManage ? await fetchBuiltinPricingCatalog() : [];
  const preset = presetKey ? UNIFIED_PROVIDER_PRESETS.find(p => p.id === presetKey) : null;
  const base = existing ? channelNormalized(existing) : backupSource ? {
    ...channelNormalized(backupSource),
    id: "",
    display_name: backupSource.display_name.replace(/（主线路）|\(主线路\)/g, "") + L(" (备用线路)", " (backup)"),
    priority: Math.max(2, Number(backupSource.priority || 1) + 1),
    weight: 100,
    has_api_key: false,
    api_key_hint: ""
  } : preset ? {
    public_name: preset.model, display_name: preset.display, provider_type: preset.id,
    protocol: preset.proto, upstream_base_url: preset.base, upstream_model: preset.upstream_model || preset.model,
    priority: 1, weight: 100, input_limit: preset.input_limit || 200000, output_limit: preset.output_limit || 32768, price_version: "byok-v1",
    input_cny_per_million: preset.ip, cached_input_cny_per_million: preset.cp, output_cny_per_million: preset.op,
    wholesale_input_cny_per_1m: "", wholesale_cached_cny_per_1m: "", wholesale_output_cny_per_1m: "",
    channel_group: "", source_kind: preset.source, enabled: true
  } : {
    public_name: "deepseek-chat", display_name: "DeepSeek V3", provider_type: "deepseek",
    protocol: "chat_completions", upstream_base_url: "https://api.deepseek.com/v1", upstream_model: "deepseek-chat",
    priority: 1, weight: 100, input_limit: 128000, output_limit: 8192, price_version: "byok-v1",
    input_cny_per_million: "2.00", cached_input_cny_per_million: "0.50", output_cny_per_million: "8.00",
    wholesale_input_cny_per_1m: "", wholesale_cached_cny_per_1m: "", wholesale_output_cny_per_1m: "",
    channel_group: "", source_kind: "official", enabled: true
  };

  const matchedCat = catalog.find(c => c.model === base.public_name) || null;
  const offIn = matchedCat?.official_input_cny_1m ?? Number(base.input_cny_per_million || 0);
  const offCache = matchedCat?.official_cached_cny_1m ?? Number(base.cached_input_cny_per_million || 0);
  const offOut = matchedCat?.official_output_cny_1m ?? Number(base.output_cny_per_million || 0);

  const presetBtns = existing ? "" : `<div class="actions actions-wrap preset-bar">
    ${UNIFIED_PROVIDER_PRESETS.slice(0, 10).map(p => button(p.label, "channel-preset", p.id, "sm")).join("")}
  </div>`;

  const catalogOptions = `<option value="">${e(L("— 选择主流模型官方基准价模板 —", "— Choose list price template —"))}</option>` +
    catalog.map(item => `<option value="${e(item.model)}" ${item.model === base.public_name ? "selected" : ""}>${e(item.display_name)} (${e(item.model)}${e(L(") · 输入 ¥", ") · In ¥"))}${e(item.official_input_cny_1m)} ${e(L("/ 输出 ¥", "/ Out ¥"))}${e(item.official_output_cny_1m)}</option>`).join("");

  const title = existing ? L("编辑模型渠道", "Edit channel") : backupSource ? `${e(L("为", "For"))} ${backupSource.public_name} ${e(L("添加备用容灾线路", "add a backup route"))}` : L("新增单条模型渠道", "Add a single channel");
  showDialog(title, `<form class="stack dialog-wide-form" id="model-channel-form"
      data-off-in="${e(offIn)}" data-off-cache="${e(offCache)}" data-off-out="${e(offOut)}">
    ${canManage ? `${presetBtns}
    <label class="field">${e(L("主流模型价格模板", "List price templates"))}
      <select id="channel-catalog-select" name="_catalog_pick">${catalogOptions}</select>
    </label>` : `<div class="callout">${e(L(
      "运维可修改显示名称、路由分组、优先级、权重及启用状态，也可在保存前测连通。上游凭证、地址和定价仅管理员可修改。",
      "Ops can edit the display name, route group, priority, weight and enabled status, and test before saving. Only admins can change upstream credentials, URLs and pricing."
    ))}</div>`}
    <div class="grid2">
      <label class="field">${e(L("对外模型标识（客户端调用名）", "Public model ID (for client requests)"))}<input name="public_name" ${disabled} required maxlength="128" value="${e(base.public_name)}"></label>
      <label class="field">${e(L("显示名称", "Display name"))}<input name="display_name" required maxlength="128" value="${e(base.display_name)}"></label>
    </div>
    <div class="grid2">
      <label class="field">${e(L("供应方类型", "Provider type"))}<select name="provider_type" ${disabled}>
        ${UNIFIED_PROVIDER_PRESETS.map(p => `<option value="${e(p.id)}" ${base.provider_type === p.id ? "selected" : ""}>${e(p.label)}</option>`).join("")}
      </select></label>
      ${isTech() ? `<label class="field">${e(L("网关上游协议", "Gateway protocol"))}<select name="protocol" ${disabled}>
        ${[
          ["chat_completions", "OpenAI Chat Completions (/v1/chat/completions)"],
          ["both", L("双协议直通 (Chat + Responses)", "Dual protocol (Chat + Responses)")],
          ["responses", "OpenAI Responses (/v1/responses)"],
          ["anthropic_messages", "Anthropic Messages (/v1/messages)"]
        ].map(([v, l]) => `<option value="${e(v)}" ${base.protocol === v ? "selected" : ""}>${e(l)}</option>`).join("")}
      </select></label>` : `<input type="hidden" name="protocol" ${disabled} value="${e(base.protocol)}">`}
    </div>
    <div class="grid2">
      <label class="field">${e(L("上游 Base URL", "Upstream base URL"))}<input name="upstream_base_url" ${disabled} required maxlength="500" value="${e(base.upstream_base_url)}" placeholder="https://api.deepseek.com/v1"></label>
      <label class="field">${e(L("上游实际模型名（别名映射，留空同对外标识）", "Upstream model name (defaults to public ID)"))}<input name="upstream_model" ${disabled} maxlength="128" value="${e(base.upstream_model || base.public_name)}"></label>
    </div>
    <div class="grid2">
      ${canManage ? `<label class="field">${e(L("上游 API Key", "Upstream API key"))}${e(existing ? L("（留空保持不变）", " (leave blank to keep)") : L("（内网可留空）", " (optional for internal endpoints)"))}<input name="api_key" type="password" autocomplete="new-password" maxlength="1024" placeholder="${existing && base.has_api_key ? L("已配置 ", "Configured ") + (isTech() ? e(base.api_key_hint) : "") : "sk-..."}"></label>`
        : `<label class="field">${e(L("上游 API Key", "Upstream API key"))}
          <input disabled value="${e(base.has_api_key ? L("已配置", "Configured") : L("未配置", "Not configured"))}">
          <small class="muted">${e(L("仅管理员可修改", "Admin only"))}</small>
        </label>`}
      <label class="field">${e(L("路由分组", "Route Group"))}<input name="channel_group" maxlength="80" value="${e(base.channel_group || "")}" placeholder="${e(L("例如 default / cn-prod", "e.g. default / cn-prod"))}"></label>
    </div>

    <fieldset class="calc-box">
      <legend>${e(L("主备容灾与负载均衡", "Failover and load balancing"))}</legend>
      <div class="grid3">
        <label class="field">${e(L("线路优先级", "Route priority"))}<select name="priority">
          <option value="1" ${base.priority <= 1 ? "selected" : ""}>${e(L("1 = 主线路", "1 = Primary"))}</option>
          <option value="2" ${base.priority === 2 ? "selected" : ""}>${e(L("2 = 第一备用", "2 = First backup"))}</option>
          <option value="3" ${base.priority >= 3 ? "selected" : ""}>${e(L("3 = 二级兜底", "3 = Second backup"))}</option>
        </select></label>
        <label class="field">${e(simpleTerm("weight", L("负载均衡权重", "Load balancing weight")))}<input name="weight" type="number" min="1" max="1000" value="${e(base.weight || 100)}"></label>
        <label class="field">${e(L("来源标注", "Source"))}<select name="source_kind" ${disabled}>
          <option value="official" ${base.source_kind === "official" ? "selected" : ""}>${e(L("官方渠道", "Official"))}</option>
          <option value="proxy" ${base.source_kind === "proxy" ? "selected" : ""}>${e(L("代理/聚合", "Proxy"))}</option>
          <option value="local" ${base.source_kind === "local" ? "selected" : ""}>${e(L("本地部署", "Local"))}</option>
        </select></label>
      </div>
    </fieldset>

    <details class="pg-system-box">
      <summary>${e(L("定价、采购成本与高级 Token 上限", "Pricing, wholesale cost and token limits"))}</summary>
      <div class="stack console-section">
        ${canManage ? `<div class="row calc-presets">
          <small id="channel-official-bench" class="muted">${e(matchedCat ? L("官方基准价：输入 ¥", "List price · Input ¥") : L("当前费率基准：输入 ¥", "Current rate · Input ¥"))}${e(offIn)} ${e(L("· 缓存 ¥", "· Cache ¥"))}${e(offCache)} ${e(L("· 输出 ¥", "· Output ¥"))}${e(offOut)} / 1M</small>
          <div class="actions">
            ${button(L("采购 30% / 结算 90%", "Wholesale 30% / Retail 90%"), "discount-quick", "30|90", "sm")}
            ${button(L("官方原价 (100%)", "List price (100%)"), "discount-quick", "100|100", "sm")}
            ${button(L("0 元内网", "Free internal route"), "discount-quick", "0|0", "sm")}
          </div>
        </div>
        <small class="muted">${e(L("¥ / 百万 Token（输入 / 输出）", "CNY / 1M Tokens (In / Out)"))} · ${e(L("100 = 原价，30 = 原价的 30%，90 = 原价的 90%", "100 = list price, 30 = 30% of list, 90 = 90% of list"))}</small>
        <div class="grid2">
          <label class="field">${e(L("上游采购价占原价 (%)", "Wholesale (% of list)"))}<input id="calc-ws-pct" type="number" step="0.1" min="0" max="200" placeholder="30 = 30%"></label>
          <label class="field">${e(L("结算价占原价 (%)", "Retail (% of list)"))}<input id="calc-rt-pct" type="number" step="0.1" min="0" max="200" placeholder="90 = 90%"></label>
        </div>` : ""}
        <div class="grid3">
          <label class="field">${e(L("结算输入 (¥/1M)", "Retail input (¥/1M)"))}<input name="input_cny_per_million" ${disabled} required value="${e(base.input_cny_per_million)}"></label>
          <label class="field">${e(L("结算缓存 (¥/1M)", "Retail cache (¥/1M)"))}<input name="cached_input_cny_per_million" ${disabled} required value="${e(base.cached_input_cny_per_million)}"></label>
          <label class="field">${e(L("结算输出 (¥/1M)", "Retail output (¥/1M)"))}<input name="output_cny_per_million" ${disabled} required value="${e(base.output_cny_per_million)}"></label>
        </div>
        <div class="grid3">
          <label class="field">${e(L("采购输入 (选填)", "Wholesale input (optional)"))}<input name="wholesale_input_cny_per_1m" ${disabled} value="${e(base.wholesale_input_cny_per_1m)}"></label>
          <label class="field">${e(L("采购缓存 (选填)", "Wholesale cache (optional)"))}<input name="wholesale_cached_cny_per_1m" ${disabled} value="${e(base.wholesale_cached_cny_per_1m)}"></label>
          <label class="field">${e(L("采购输出 (选填)", "Wholesale output (optional)"))}<input name="wholesale_output_cny_per_1m" ${disabled} value="${e(base.wholesale_output_cny_per_1m)}"></label>
        </div>
        <small id="channel-margin-preview" class="muted"></small>
        <div class="grid3">
          <label class="field">${e(L("最大输入 Token", "Max input tokens"))}<input name="input_limit" ${disabled} type="number" min="1" max="2000000" value="${e(base.input_limit || 128000)}"></label>
          <label class="field">${e(L("最大输出 Token", "Max output tokens"))}<input name="output_limit" ${disabled} type="number" min="1" max="256000" value="${e(base.output_limit || 8192)}"></label>
          <label class="field">${e(L("价格版本", "Price version"))}<input name="price_version" ${disabled} maxlength="128" value="${e(base.price_version || "byok-v1")}"></label>
        </div>
      </div>
    </details>

    <label class="inline"><input type="checkbox" name="enabled" ${base.enabled ? "checked" : ""}> ${e(canManage ? L("启用此渠道并开放可用模型", "Enable channel and grant model access") : L("启用此渠道", "Enable channel"))}</label>
    <div id="channel-probe-status" class="callout" hidden role="status"></div>
    <div class="actions dialog-footer-actions">
      ${button(L("保存前测连通", "Test before saving"), "channel-probe", existing?.id || "")}
      <button type="submit" class="btn primary">${e(existing ? L("保存修改", "Save changes") : L("创建渠道", "Create channel"))}</button>
    </div>
  </form>`);

  const form = dialog.querySelector("#model-channel-form");
  const updateMarginPreview = () => {
    const rtOut = Number(form.elements.output_cny_per_million.value || 0);
    const wsOut = Number(form.elements.wholesale_output_cny_per_1m.value || 0);
    const previewEl = form.querySelector("#channel-margin-preview");
    if (rtOut > 0 && form.elements.wholesale_output_cny_per_1m.value.trim() !== "") {
      previewEl.textContent = `${L("预计输出毛利率", "Estimated output margin")} ${(((rtOut - wsOut) / rtOut) * 100).toFixed(1)}%`;
    } else if (previewEl) {
      previewEl.textContent = "";
    }
  };
  const applyDiscountCalc = () => {
    const oIn = Number(form.dataset.offIn || 0);
    const oCa = Number(form.dataset.offCache || 0);
    const oOut = Number(form.dataset.offOut || 0);
    const wsPct = form.querySelector("#calc-ws-pct")?.value.trim() || "";
    const rtPct = form.querySelector("#calc-rt-pct")?.value.trim() || "";
    if (wsPct !== "" && !Number.isNaN(Number(wsPct))) {
      const f = Number(wsPct) / 100;
      form.elements.wholesale_input_cny_per_1m.value = formatRate2(oIn * f);
      form.elements.wholesale_cached_cny_per_1m.value = formatRate2(oCa * f);
      form.elements.wholesale_output_cny_per_1m.value = formatRate2(oOut * f);
    }
    if (rtPct !== "" && !Number.isNaN(Number(rtPct))) {
      const f = Number(rtPct) / 100;
      form.elements.input_cny_per_million.value = formatRate2(oIn * f);
      form.elements.cached_input_cny_per_million.value = formatRate2(oCa * f);
      form.elements.output_cny_per_million.value = formatRate2(oOut * f);
    }
    updateMarginPreview();
  };

  form.querySelector("#channel-catalog-select")?.addEventListener("change", ev => {
    const picked = catalog.find(c => c.model === ev.target.value);
    if (!picked) return;
    form.elements.public_name.value = picked.model;
    form.elements.display_name.value = picked.display_name;
    if (picked.provider && form.elements.provider_type.querySelector(`option[value="${picked.provider}"]`)) {
      form.elements.provider_type.value = picked.provider;
    }
    if (picked.protocol) form.elements.protocol.value = picked.protocol === "anthropic" ? "anthropic_messages" : picked.protocol;
    form.elements.upstream_model.value = picked.model;
    if (picked.input_limit) form.elements.input_limit.value = picked.input_limit;
    if (picked.output_limit) form.elements.output_limit.value = picked.output_limit;
    form.dataset.offIn = String(picked.official_input_cny_1m ?? 0);
    form.dataset.offCache = String(picked.official_cached_cny_1m ?? 0);
    form.dataset.offOut = String(picked.official_output_cny_1m ?? 0);
    form.querySelector("#channel-official-bench").textContent =
      `${L("官方基准价：输入 ¥", "List price · Input ¥")}${picked.official_input_cny_1m} ${L("· 缓存 ¥", "· Cache ¥")}${picked.official_cached_cny_1m} ${L("· 输出 ¥", "· Output ¥")}${picked.official_output_cny_1m} / 1M`;
    form.elements.input_cny_per_million.value = formatRate2(picked.official_input_cny_1m);
    form.elements.cached_input_cny_per_million.value = formatRate2(picked.official_cached_cny_1m);
    form.elements.output_cny_per_million.value = formatRate2(picked.official_output_cny_1m);
    applyDiscountCalc();
  });

  form.querySelector("#calc-ws-pct")?.addEventListener("input", applyDiscountCalc);
  form.querySelector("#calc-rt-pct")?.addEventListener("input", applyDiscountCalc);
  form.elements.output_cny_per_million.addEventListener("input", updateMarginPreview);
  form.elements.wholesale_output_cny_per_1m.addEventListener("input", updateMarginPreview);
  updateMarginPreview();

  form.addEventListener("submit", async event => {
    event.preventDefault();
    dismissToast();
    const submitBtn = event.submitter || form.querySelector('button[type="submit"]');
    submitBtn.disabled = true;
    try {
      const fd = Object.fromEntries(new FormData(form));
      const routing = {
        display_name: fd.display_name.trim(),
        channel_group: (fd.channel_group || "").trim(),
        priority: Number(fd.priority || 1),
        weight: Number(fd.weight || 100),
        enabled: Boolean(form.querySelector('input[name="enabled"]')?.checked)
      };
      if (currentRole() !== "admin") {
        if (!existing) return;
        await send(`${modelChannelsPath}/${encodeURIComponent(existing.id)}`, routing, "PATCH");
        await done(L("模型渠道已更新", "Channel updated"));
        return;
      }
      const basePayload = {
        public_name: fd.public_name.trim(),
        ...routing,
        provider_type: fd.provider_type,
        protocol: fd.protocol,
        upstream_base_url: fd.upstream_base_url.trim(),
        upstream_model: (fd.upstream_model || fd.public_name).trim(),
        api_key: fd.api_key || "",
        source_kind: fd.source_kind || "",
        input_limit: Number(fd.input_limit || 128000),
        output_limit: Number(fd.output_limit || 8192),
        price_version: fd.price_version || "byok-v1",
        input_cny_per_million: fd.input_cny_per_million.trim() || "0.00",
        cached_input_cny_per_million: fd.cached_input_cny_per_million.trim() || "0.00",
        output_cny_per_million: fd.output_cny_per_million.trim() || "0.00"
      };
      const hasWs = fd.wholesale_input_cny_per_1m.trim() !== "" || fd.wholesale_output_cny_per_1m.trim() !== "";
      const fullPayload = hasWs ? {
        ...basePayload,
        wholesale_input_cny_per_1m: fd.wholesale_input_cny_per_1m.trim() || "0.00",
        wholesale_cached_cny_per_1m: fd.wholesale_cached_cny_per_1m.trim() || "0.00",
        wholesale_output_cny_per_1m: fd.wholesale_output_cny_per_1m.trim() || "0.00"
      } : basePayload;
      const method = existing ? "PATCH" : "POST";
      const targetUrl = existing ? `${modelChannelsPath}/${encodeURIComponent(existing.id)}` : modelChannelsPath;
      await send(targetUrl, fullPayload, method);
      await done(existing ? L("模型渠道已更新", "Channel updated") : L("模型渠道已创建并生效", "Channel created"));
    } catch (error) {
      message(error, true);
    } finally {
      submitBtn.disabled = false;
    }
  });
}

async function runChannelPreSaveProbe(channelId = "") {
  const form = dialog.querySelector("#model-channel-form");
  if (!form) return;
  const banner = form.querySelector("#channel-probe-status");
  banner.hidden = false;
  banner.className = "callout";
  banner.textContent = L("正在探测上游连通性与协议响应…", "Probing upstream connection and protocol…");
  const channel = state.modelChannels.find(ch => ch.id === channelId);
  const fd = currentRole() === "admin" ? Object.fromEntries(new FormData(form)) : {};
  const payload = {
    ...(channelId ? {channel_id: channelId} : {}),
    provider: fd.provider_type ?? channel?.provider_type,
    protocol: fd.protocol ?? channel?.protocol,
    upstream_url: (fd.upstream_base_url ?? channel?.upstream_base_url ?? "").trim(),
    upstream_model: ((fd.upstream_model ?? channel?.upstream_model) || fd.public_name || channel?.public_name || "").trim(),
    ...(fd.api_key?.trim() ? {api_key: fd.api_key} : {})
  };
  try {
    const res = await send("/api/v1/tenant/model-channels/probe", payload);
    if (res.ok) {
      banner.className = "callout good-callout";
      banner.textContent = `✓ ${localizedServerText(res.message, L("连接正常", "Connected"))} ${L("· 延迟", "· Latency")} ${fmtLatency(res.latency_ms)}${isTech() && res.detected_protocol ? ` ${L("· 识别协议", "· Protocol")} ${res.detected_protocol}` : ""}`;
    } else {
      banner.className = "callout warn";
      banner.textContent = `${L("✕ 探测未通过", "✕ Probe failed")} · ${localizedServerText(res.message || res.detail, L("请核对 Base URL、模型名与 API Key", "Check the base URL, model name and API key"))}`;
    }
  } catch (err) {
    banner.className = "callout warn";
    banner.textContent = `${L("✕ 探测请求失败", "✕ Probe request failed")} · ${err.message}`;
  }
}

/* Batch Discover Wizard — FIXED #disc-filter focus-loss bug! */
function openChannelDiscoverWizard() {
  state.discoveredModels = [];
  state.discoverFilterText = "";
  showDialog(L("批量发现并导入上游模型", "Discover and import models"), `<div class="stack dialog-wide-form" id="discover-wizard">
    <p class="muted">${e(L("填入上游 Base URL 与 API Key，自动请求", "Enter the upstream URL and API key to query"))} <code class="mono">/models</code> ${e(L("并匹配内置基准价库，勾选即可批量导入。", " and match list prices, then choose models to import."))}</p>
    <div class="actions actions-wrap preset-bar">
      ${UNIFIED_PROVIDER_PRESETS.slice(0, 10).map(p => button(p.label, "discover-preset", p.id, "sm")).join("")}
    </div>
    <div class="grid2">
      <label class="field">${e(L("供应方类型", "Provider type"))}<select id="disc-provider">
        ${UNIFIED_PROVIDER_PRESETS.map(p => `<option value="${e(p.id)}" ${p.id === "deepseek" ? "selected" : ""}>${e(p.label)}</option>`).join("")}
      </select></label>
      <label class="field">${e(L("线路优先级", "Route priority"))}<select id="disc-priority">
        <option value="1" selected>${e(L("1 = 主线路", "1 = Primary"))}</option>
        <option value="2">${e(L("2 = 备用容灾线路", "2 = Backup"))}</option>
      </select></label>
    </div>
    <div class="grid2">
      <label class="field">${e(L("上游 Base URL", "Upstream base URL"))}<input id="disc-url" required value="https://api.deepseek.com/v1" placeholder="https://api.deepseek.com/v1"></label>
      <label class="field">${e(L("上游 API Key", "Upstream API key"))}<input id="disc-key" type="password" autocomplete="new-password" placeholder="sk-..."></label>
    </div>
    <small class="muted">${e(L("¥ / 百万 Token（输入 / 输出）", "CNY / 1M Tokens (In / Out)"))} · ${e(L("100 = 原价，30 = 原价的 30%，90 = 原价的 90%", "100 = list price, 30 = 30% of list, 90 = 90% of list"))}</small>
    <div class="grid3">
      <label class="field">${e(L("采购价占原价 (%)", "Wholesale (% of list)"))}<input id="disc-ws-pct" type="number" step="0.1" min="0" max="200" value="100"></label>
      <label class="field">${e(L("结算价占原价 (%)", "Retail (% of list)"))}<input id="disc-rt-pct" type="number" step="0.1" min="0" max="200" value="100"></label>
      <label class="field">${e(simpleTerm("weight", L("权重", "Weight")))}<input id="disc-weight" type="number" min="1" max="1000" value="100"></label>
    </div>
    <div class="actions">
      ${button(L("① 发现上游模型列表", "① Discover models"), "discover-fetch", "", "primary")}
      <label class="inline"><input type="checkbox" id="disc-autogrant" checked> ${e(L("导入后自动开放可用", "Grant access after import"))}</label>
    </div>
    <div id="discover-results-area">${empty(L("点击上方「发现上游模型列表」拉取上游可用模型。", "Select Discover models to fetch the upstream catalog."))}</div>
  </div>`);
  dialog.querySelectorAll("#disc-ws-pct, #disc-rt-pct").forEach(el => el.addEventListener("input", renderDiscoveredModelsList));
  dialog.querySelector("#disc-provider").addEventListener("change", ev => {
    const preset = UNIFIED_PROVIDER_PRESETS.find(p => p.id === ev.target.value);
    if (!preset) return;
    dialog.querySelector("#disc-url").value = preset.base;
    dialog.querySelector("#disc-autogrant").checked = preset.source !== "proxy";
    state.discoveredModels = [];
    dialog.querySelector("#discover-results-area").innerHTML = empty(L("请重新发现模型列表", "Discover models for this provider."));
  });
}

function renderDiscoveredModelsShell() {
  const area = dialog.querySelector("#discover-results-area");
  if (!area) return;
  const list = state.discoveredModels || [];
  if (!list.length) {
    area.innerHTML = empty(L("上游未返回可用模型，请检查 Base URL 与 API Key。", "No models found. Check the base URL and key."));
    return;
  }
  // Mount the search input ONCE so typing NEVER destroys focus!
  area.innerHTML = `<div class="stack">
    <div class="row">
      <input id="disc-filter" type="search" placeholder="${e(L("筛选模型（共", "Filter models ("))} ${e(list.length)} ${e(L("个）…", "total)…"))}" value="${e(state.discoverFilterText || "")}">
      <div class="actions">
        ${button(L("全选", "Select all"), "discover-select-mode", "all", "sm")}
        ${button(L("仅已匹配", "Matched only"), "discover-select-mode", "matched", "sm")}
        ${button(L("清空", "Clear"), "discover-select-mode", "none", "sm")}
      </div>
    </div>
    <div id="disc-list-body" class="model-checklist"></div>
    <div class="row">
      <small id="disc-summary-label" class="muted"></small>
      <button type="button" id="disc-import-btn" class="btn primary" data-action="discover-import-submit">${e(L("② 批量导入已选", "② Import selection"))}</button>
    </div>
  </div>`;
  area.querySelector("#disc-filter")?.addEventListener("input", ev => {
    state.discoverFilterText = ev.target.value;
    renderDiscoveredModelsList();
  });
  renderDiscoveredModelsList();
}

function renderDiscoveredModelsList() {
  const body = dialog.querySelector("#disc-list-body");
  if (!body) return;
  const list = state.discoveredModels || [];
  const q = (state.discoverFilterText || "").trim().toLowerCase();
  const wsFactor = Math.max(0, Number(dialog.querySelector("#disc-ws-pct")?.value || 100)) / 100;
  const rtFactor = Math.max(0, Number(dialog.querySelector("#disc-rt-pct")?.value || 100)) / 100;

  const filtered = list.filter(m => !q || m.upstream_model.toLowerCase().includes(q) || (m.display_name || "").toLowerCase().includes(q));
  body.innerHTML = filtered.length
    ? filtered.map(m => {
        const idx = list.indexOf(m);
        const rtIn = formatRate2((m.official_input_cny_1m || 0) * rtFactor);
        const rtOut = formatRate2((m.official_output_cny_1m || 0) * rtFactor);
        return `<label class="discover-row">
          <input type="checkbox" data-disc-idx="${e(idx)}" ${m._checked ? "checked" : ""}>
          <span class="discover-row-main">
            <strong>${e(m.display_name || m.public_name || m.upstream_model)}</strong>
            <code class="mono">${e(m.upstream_model)}</code>
            ${m.matched_catalog ? `<span class="status good">${e(L("已匹配价目", "Price matched"))}</span>` : `<span class="status">${e(L("默认 ¥0.00", "Default ¥0.00"))}</span>`}
          </span>
          <span class="discover-row-price">${e(L("结算 ¥", "Retail ¥"))}${e(rtIn)} / ¥${e(rtOut)}</span>
        </label>`;
      }).join("")
    : empty(L("没有匹配的模型。", "No matching models."));

  body.querySelectorAll("[data-disc-idx]").forEach(cb => {
    cb.addEventListener("change", () => {
      const item = state.discoveredModels[Number(cb.dataset.discIdx)];
      if (item) item._checked = cb.checked;
      updateDiscoverCounter(wsFactor, rtFactor);
    });
  });
  updateDiscoverCounter(wsFactor, rtFactor);
}

function updateDiscoverCounter(wsFactor, rtFactor) {
  const selectedCount = (state.discoveredModels || []).filter(m => m._checked).length;
  const summary = dialog.querySelector("#disc-summary-label");
  if (summary) summary.textContent = `${L("已选", "Selected")} ${selectedCount} ${L("个（采购", " models (wholesale")} ${(wsFactor * 100).toFixed(1)}${L("% · 结算", "% · retail")} ${(rtFactor * 100).toFixed(1)}%${L("）", ")")}`;
  const btn = dialog.querySelector("#disc-import-btn");
  if (btn) btn.textContent = `${L("② 批量导入已选 (", "② Import selection (")}${selectedCount})`;
}

async function fetchDiscoverModelsAction() {
  const provider = dialog.querySelector("#disc-provider")?.value || "deepseek";
  const upstream_url = (dialog.querySelector("#disc-url")?.value || "").trim();
  const api_key = dialog.querySelector("#disc-key")?.value || "";
  if (!upstream_url) throw new Error(L("请填写上游 Base URL", "Enter an upstream base URL"));
  const area = dialog.querySelector("#discover-results-area");
  if (area) area.innerHTML = empty(L("正在连接上游拉取 /models 清单…", "Loading upstream /models…"));
  const res = await send("/api/v1/tenant/model-channels/discover", {provider, upstream_url, api_key});
  const models = Array.isArray(res?.models) ? res.models : [];
  const anyMatched = models.some(m => m.matched_catalog);
  state.discoveredModels = models.map((m, idx) => ({
    ...m,
    public_name: m.public_name || m.upstream_model,
    display_name: m.display_name || m.upstream_model,
    protocol: provider === "sub2api" ? "both" : (m.protocol || "chat_completions"),
    official_input_cny_1m: Number(m.official_input_cny_1m || 0),
    official_cached_cny_1m: Number(m.official_cached_cny_1m || 0),
    official_output_cny_1m: Number(m.official_output_cny_1m || 0),
    input_limit: Number(m.input_limit || 128000),
    output_limit: Number(m.output_limit || 8192),
    _checked: anyMatched ? Boolean(m.matched_catalog) : idx < 8
  }));
  state.discoverFilterText = "";
  renderDiscoveredModelsShell();
}

async function submitBatchImportModels() {
  const picked = (state.discoveredModels || []).filter(m => m._checked);
  if (!picked.length) throw new Error(L("请至少勾选 1 个模型", "Select at least one model"));
  const provider = dialog.querySelector("#disc-provider")?.value || "deepseek";
  const upstream_url = (dialog.querySelector("#disc-url")?.value || "").trim();
  const api_key = dialog.querySelector("#disc-key")?.value || "";
  const priority = Number(dialog.querySelector("#disc-priority")?.value || 1);
  const weight = Number(dialog.querySelector("#disc-weight")?.value || 100);
  const wholesaleDiscount = Math.max(0, Number(dialog.querySelector("#disc-ws-pct")?.value || 100)) / 100;
  const retailDiscount = Math.max(0, Number(dialog.querySelector("#disc-rt-pct")?.value || 100)) / 100;
  const auto_grant = Boolean(dialog.querySelector("#disc-autogrant")?.checked);

  const models = picked.map(m => ({
    public_name: m.public_name || m.upstream_model,
    display_name: m.display_name || m.upstream_model,
    upstream_model: m.upstream_model,
    protocol: m.protocol || (provider === "sub2api" ? "both" : "chat_completions"),
    input_price_micro: Math.round((m.official_input_cny_1m || 0) * retailDiscount * 1_000_000),
    cached_price_micro: Math.round((m.official_cached_cny_1m || 0) * retailDiscount * 1_000_000),
    output_price_micro: Math.round((m.official_output_cny_1m || 0) * retailDiscount * 1_000_000),
    wholesale_input_micro: Math.round((m.official_input_cny_1m || 0) * wholesaleDiscount * 1_000_000),
    wholesale_cached_micro: Math.round((m.official_cached_cny_1m || 0) * wholesaleDiscount * 1_000_000),
    wholesale_output_micro: Math.round((m.official_output_cny_1m || 0) * wholesaleDiscount * 1_000_000),
    input_limit: Number(m.input_limit || 128000),
    output_limit: Number(m.output_limit || 8192)
  }));

  const res = await send("/api/v1/tenant/model-channels/batch", {
    provider, upstream_url, api_key, priority, weight,
    retail_discount: retailDiscount, wholesale_discount: wholesaleDiscount, auto_grant, models
  });
  await done(`${e(L("已批量导入", "Imported"))} ${res?.created ?? models.length} ${e(L("个模型渠道", "channels"))}`);
}

/* ============================================================================
 * 5. Admin #admin-skills — Skills Policy, Default Stars & Office Connectors
 * ============================================================================ */

function canApproveSkillDraft(draft) {
  if (draft.mine && !(isSelfHosted() && currentRole() === "admin")) return false;
  return currentRole() === "admin" || (!skillHasScripts(draft) && draft.risk_level !== "high");
}

function skillReviewActions(draft) {
  const id = draft.skill_version_id;
  const canApprove = canApproveSkillDraft(draft);
  if (draft.state === "draft" && draft.uploaded) {
    return canApprove ? button(L("一键上架", "Publish now"), "admin-draft-publish", id, "primary sm")
      : button(L("提交审核", "Submit for review"), "skill-action", id + "|submit", "primary sm");
  }
  if (!["submitted", "approved"].includes(draft.state)) return "";
  if (!canApprove) {
    return status("waiting_user", draft.mine ? L("等待他人审核", "Awaiting another reviewer") : L("等待管理员审核", "Awaiting admin review"));
  }
  if (draft.state === "submitted") {
    return button(L("通过并发布", "Approve and publish"), "admin-draft-publish", id, "primary sm")
      + button(L("退回", "Reject"), "skill-action", id + "|review|rejected", "sm");
  }
  return draft.state === "approved" ? button(L("发布", "Publish"), "skill-action", id + "|publish", "primary sm") : "";
}

async function renderAdminSkillsMCPPage() {
  const view = consoleState();
  view.adminSkillsTab ||= "skills";
  const tabs = consoleTabs([
    ["skills", L("团队技能管理", "Team skills")],
    ["mcp", L("办公工具与 MCP 连接器", "Office tools & MCP")]
  ].filter(([id]) => id !== "mcp" || currentRole() === "admin"), view.adminSkillsTab, "admin-skills-tab");

  if (view.adminSkillsTab === "mcp" && currentRole() === "admin") {
    const data = await api("/api/v1/connectors?scope=admin");
    state.connectors = data.items || [...(data.cli_tools || []), ...(data.mcp_connectors || [])];
    const rows = state.connectors.map(c => {
      const kindLabel = c.kind === "cli_tool" ? L("办公 CLI", "Office CLI") : ({streamable_http: "Streamable HTTP", sse: "SSE", stdio: L("本地 stdio", "Local stdio")}[c.transport] || c.transport);
      return [
        `<strong>${e(connectorLabel(c.slug, c.name))}</strong><br><small class="mono">${isTech() ? e(c.slug) : ""}</small>`,
        `<span class="file-chip">${e(kindLabel)}</span>${proxyBadge(c)}`,
        isTech() ? `<code class="mono">${e(c.endpoint_url || c.command || "—")}</code>${c.env_keys?.length ? `<br><small class="muted">${e(L("环境变量名称 ·", "Environment variables ·"))} ${e(c.env_keys.join(", "))}</small>` : ""}` : e(c.summary || "—"),
        e(c.auth_mode === "per_user" ? L("个人授权", "Personal authorization") : L("共享凭证", "Shared credentials")),
        status(c.enabled ? "online" : "offline", c.enabled ? L("已启用", "Enabled") : L("已停用", "Disabled")),
        `<div class="actions">
          ${button(L("测连通", "Test"), "connector-test", c.id, "sm")}
          ${button(c.enabled ? L("停用", "Disable") : L("启用", "Enable"), "connector-toggle", c.id, "sm")}
          ${button(L("编辑", "Edit"), "connector-edit", c.id, "sm")}
          ${button(L("删除", "Delete"), "connector-delete", c.id, "danger sm")}
        </div>`
      ];
    });

    const presetStrip = `<div class="actions actions-wrap preset-bar">
      <small class="muted">${e(L("一键添加办公连接器：", "Presets"))}</small>
      ${button(L("+ 钉钉 CLI (dws)", "+ DingTalk CLI (dws)"), "connector-preset-new", "dingtalk_cli", "sm")}
      ${button(L("+ 飞书 CLI", "+ Feishu CLI"), "connector-preset-new", "feishu_cli", "sm")}
      ${button(L("+ 企微 CLI", "+ WeCom CLI"), "connector-preset-new", "wecom_cli", "sm")}
      ${button("+ GitHub MCP", "connector-preset-new", "github_mcp", "sm")}
      ${button(L("+ 自定义 MCP", "+ Custom MCP"), "connector-new", "", "primary sm")}
    </div>`;

    return `${tabs}${panel(L("办公连接工具与 MCP", "Office tools & MCP"), `
      <div class="setting-row">
        <div><strong>${e(L("已配置", "Configured"))} ${e(state.connectors.length)} ${e(L("个连接器", "connectors"))}</strong><small>${e(isTech() ? L("启用后自动纳入本地助手同步，支持个人授权型办公 CLI 与团队共享 MCP。", "The helper syncs enabled office tools and shared MCP servers.") : L("启用后，本地助手会自动更新办公工具。", "The helper automatically updates enabled tools."))}</small></div>
      </div>
      ${presetStrip}
      ${table([L("连接器", "Connector"), L("类型", "Type"), isTech() ? L("入口 / 命令", "Endpoint / Command") : L("说明", "Description"), L("授权模式", "Authorization"), L("状态", "Status"), L("操作", "Actions")], rows, L("尚未配置连接器，点击上方快捷按钮一键添加钉钉/飞书/企微/GitHub。", "No connectors yet. Add DingTalk, Feishu, WeCom or GitHub using the presets above."))}`)}`;
  }

  const [publishedRes, draftsRes, policyRes, topSkills] = await Promise.all([
    api("/api/v1/skills?limit=100", {headers: skillDirectoryHeaders}),
    api("/preview/drafts").catch(() => ({items: []})),
    api("/api/v1/tenant/skill-policy").catch(() => ({allow_member_direct_publish: true})),
    skillLeaderboard(true)
  ]);
  state.adminSkills = publishedRes.items || [];
  const pendingDrafts = (draftsRes.items || []).filter(d => d.state !== "published" && d.state !== "revoked");
  state.skillDrafts = pendingDrafts;
  const allowDirect = Boolean(policyRes?.allow_member_direct_publish);

  const policyCard = state.me?.role === "admin" ? `<section class="panel"><div class="row">
    <div>
      <strong>${e(L("成员直接共享策略", "Member publishing policy"))}</strong>
      <small class="muted">${e(L("开启后，成员可直接发布通过扫描的技能。含脚本或高风险内容仍需管理员审核。", "Members can publish skills that pass scanning. Scripts and high-risk content still require admin review."))}</small>
    </div>
    <div class="actions">
      <span class="status ${allowDirect ? "good" : ""}">${e(allowDirect ? L("已开启直发", "Direct publishing") : L("需管理员审核", "Review required"))}</span>
      ${button(allowDirect ? L("切换为需审核", "Require review") : L("开启同事直发", "Enable direct publishing"), "toggle-skill-policy", allowDirect ? "0" : "1", allowDirect ? "sm" : "primary sm")}
    </div>
  </div></section>` : "";

  const pubRows = state.adminSkills.map(s => {
    const langs = skillScriptLanguages(s);
    const deptName = state.departments.find(d => d.id === s.department_id)?.name || L("全团队", "Entire team");
    return [
      `<strong>${e(s.display_name)}</strong> ${skillBadges(s)}${langs.map(l => `<span class="status script-tag">${e(l)}</span>`).join(" ")}<br><small class="mono">${e(L("· 作者", "· By"))} ${e(skillAuthorLabel(s))}</small>`,
      `<span class="status good">v${e(s.version)}</span>`,
      `<span class="num-cell">${e(adminNumber(s.install_count || 0))} ${e(L("次安装", "installs"))}</span>`,
      e(deptName),
      `<div class="actions">
        ${state.me?.role === "admin" ? button(s.is_default ? L("★ 默认推荐", "★ Default") : L("☆ 设为默认", "☆ Make default"), "toggle-default-skill", `${s.slug}|${s.is_default ? "0" : "1"}`, s.is_default ? "good-btn sm" : "sm") : ""}
        ${button(L("详情", "Details"), "skill-doc", s.skill_version_id, "sm")}
        ${button(simpleTerm("fork", L("Fork", "Fork")), "skill-fork", s.skill_version_id, "sm")}
        ${currentRole() === "admin" || draftsRes.items?.some(d => d.mine && d.skill_version_id === s.skill_version_id)
          ? button(L("发新版本", "New version"), "admin-skill-new-version", s.skill_version_id, "sm") : ""}
        ${currentRole() === "admin" || (isDeptAdmin() && s.department_id && state.departments.some(d => d.id === s.department_id))
          ? button(L("下架", "Unpublish"), "admin-skill-archive", `${s.skill_id}|${s.skill_version_id}`, "danger sm") : ""}
      </div>`
    ];
  });

  const draftPanel = pendingDrafts.length ? panel(L("待审核与草稿版本", "Drafts and pending reviews"), table(
    [L("技能", "Skill"), L("版本", "Version"), L("状态", "Status"), L("说明", "Notes"), L("操作", "Actions")],
    pendingDrafts.map(d => [
      `<strong>${e(d.display_name)}</strong><br><small class="mono">${isTech() ? e(d.slug) : ""}</small>`,
      e(d.version),
      status(d.state),
      skillBadges(d) + e(reviewReason(d) || "—") + skillFindings(d),
      `<div class="actions">
        ${d.uploaded ? button(L("查看文档", "View docs"), "skill-doc", d.skill_version_id, "sm") : ""}
        ${skillReviewActions(d)}
      </div>`
    ]), "")) : "";

  return `${tabs}${topSkills}${policyCard}${panel(L("已上架团队技能", "Published team skills"), `
    <div class="setting-row">
      <div><strong>${e(L("当前已上架", "Published"))} ${e(state.adminSkills.length)} ${e(L("个技能", "skills"))}</strong><small>${e(isTech() ? L("支持中文名称自动转写、agents/openai.yaml 生成、Gitleaks 安全扫描与 Ed25519 签名。", "Automatic slug generation, agents/openai.yaml, Gitleaks scans and Ed25519 signing.") : L("发布前会自动检查安全性", "Checked for safety before publishing"))}</small></div>
      <div class="actions">${button(L("从 Git 仓库导入", "Import from Git"), "skill-import-git")}${button(L("+ 发布新技能", "+ Publish skill"), "open-publish-skill", "", "primary")}</div>
    </div>
    ${table([L("技能与作者", "Skill and author"), L("版本", "Version"), L("安装量", "Installs"), L("可见范围", "Visibility"), L("操作", "Actions")], pubRows, L("尚未上架技能。点击「+ 发布新技能」立即创建。", "Choose Publish skill to create the first team skill."))}`)}${draftPanel}`;
}

async function toggleConnectorEnabled(id) {
  const c = (state.connectors || []).find(x => x.id === id);
  if (!c) throw new Error(L("未找到连接器，请刷新重试", "Connector missing. Refresh and retry."));
  const payload = {
    slug: c.slug, name: c.name, summary: c.summary || "",
    kind: c.kind || "mcp", preset: c.preset || "", auth_mode: c.auth_mode || "shared",
    transport: c.transport, endpoint_url: c.endpoint_url || "", command: c.command || "",
    args: Array.isArray(c.args) ? c.args : [], env_keys: Array.isArray(c.env_keys) ? c.env_keys : [],
    department_id: c.department_id || "", enabled: !c.enabled
  };
  await send(`${connectorsPath}/${encodeURIComponent(c.id)}`, payload, "PATCH");
  await done(c.enabled ? `${e(L("连接器「", "Connector “"))}${c.name}${e(L("」已停用", "” disabled"))}` : `${e(L("连接器「", "Connector “"))}${c.name}${e(L("」已启用", "” enabled"))}`);
}

async function testConnectorAction(id) {
  message(L("正在测试连接器连通性…", "Testing connector…"));
  const res = await send(`${connectorsPath}/${encodeURIComponent(id)}/test`, {});
  if (res.mode === "local_cli") {
    if (!isTech()) {
      await probeLocalAgentBridge();
      const connector = state.connectors.find(c => c.id === id);
      return showDialog(L("办公工具连接情况", "Office tool connection"), renderEmployeeConnectorCard(connector || res));
    }
    showDialog(L("本地 CLI 验证", "Verify local CLI"), `<div class="stack">
      <p>${e(L("请在本机终端完成安装和个人授权，再通过本地助手验证。网关无法远程确认本机登录状态。", "Install and authorize the CLI in your terminal, then verify it with the local helper. The gateway cannot check your local sign-in remotely."))}</p>
      ${cliSetup(res)}</div>`);
    return;
  }
  if (res.ok) message(`✓ ${localizedServerText(res.message, L("连接器就绪", "Connector ready"))}${res.latency_ms ? ` (${res.latency_ms}ms)` : ""}`);
  else message(`✕ ${localizedServerText(res.message, L("连接失败", "Connection failed"))}`, true);
}

async function archiveAdminSkill(skillId, versionId) {
  formDialog(L("下架并归档技能", "Unpublish and archive skill"), `
    <p>${e(L("确认下架该技能当前已发布版本并将其归档？下架后该技能将从团队技能中心隐藏。", "Unpublish and archive this version? It will disappear from the team Skill Center."))}</p>
    ${reasonInput(L("管理员下架归档", "Archived by admin"))}`,
    L("确认下架归档", "Confirm archive"), async fields => {
      if (versionId) {
        await send(`/api/v1/skill-versions/${encodeURIComponent(versionId)}/revoke`, {reason: fields.reason});
      }
      const meta = await api(`/api/v1/skills/${encodeURIComponent(skillId)}`).catch(() => null);
      if (meta?.version) {
        await api(`/api/v1/skills/${encodeURIComponent(skillId)}`, {
          method: "PATCH", headers: {"If-Match": `"${meta.version}"`}, data: {archived: true}
        });
      }
      await done(L("技能已下架并归档", "Skill unpublished and archived"));
    });
}

async function openSkillNewVersionModal(versionId) {
  const s = (state.adminSkills || []).find(x => x.skill_version_id === versionId);
  if (!s) throw new Error(L("未找到对应技能，请刷新重试", "Skill missing. Refresh and retry."));
  const readme = await api(`/api/v1/skills/${encodeURIComponent(versionId)}/readme`).catch(() => null);
  openPublishSkillModal({
    slug: s.slug, display_name: s.display_name, summary: s.summary, category: s.category, tags: s.tags,
    version: s.version, department_id: s.department_id || "",
    skill_markdown: readme?.skill_md || readme?.skill_markdown || ""
  });
}

/* ============================================================================
 * 6. Admin #admin-members — Departments, Members (incl. Ops), CSV & Approvals
 * ============================================================================ */

function memberReminder(member) {
  const steps = {
    key: L("下载并打开本地助手，登录你的账号", "download the helper and sign in"),
    first_request: L("在 Codex 里试一次，发送一条消息", "send a message in Codex"),
    skill: L("到技能中心安装第一个技能", "install your first skill in the Skill Center")
  };
  const step = steps[member.stuck_stage] || L("打开首页查看下一步", "check the home page for your next step");
  return L(`${member.name}你好，你的 AI 工作台还差一步：${step}。打开 ${location.origin} 按首页提示操作即可，有问题随时找我～`,
    `Hi ${member.name}, your next step in AI Workbench is to ${step}. Follow the steps at ${location.origin}. Happy to help if you get stuck!`);
}

async function renderTeamOnboarding(view) {
  const dept = isDeptAdmin() ? "" : view.onboardingDepartment || "";
  const board = await api("/api/v1/tenant/onboarding-status" + (dept ? "?department_id=" + encodeURIComponent(dept) : ""));
  const stages = {all: L("全部", "All"), key: L("待连接账号", "Connect account"), first_request: L("待首调", "First request needed"), skill: L("待装技能", "Skill needed"), ready: L("已就绪", "Ready")};
  const stage = view.onboardingStage || "all";
  const flag = ok => ok ? status("passed", "✓") : status("pending", L("待完成", "Pending"));
  const rows = (board.items || []).filter(m => stage === "all" || m.stuck_stage === stage).map(m => [
    `<strong>${e(m.name)}</strong><br><small>${e(departmentName(m.department_name))}</small>`,
    flag(m.key_or_client_connected), flag(m.first_request_settled) + " · " + e(adminNumber(m.total_requests)),
    flag(m.skill_installed), flag(m.connector_ready), status(m.stuck_stage === "ready" ? "passed" : "warn", stages[m.stuck_stage]),
    e(billDate(m.last_active_at)),
    m.stuck_stage === "ready" ? "" : button(L("复制提醒", "Copy reminder"), "copy-member-reminder", memberReminder(m), "sm")
  ]);
  const cards = [[stages.ready, adminNumber(board.ready_members) + " / " + adminNumber(board.total_members)],
    [stages.key, adminNumber(board.stuck_key_count)], [stages.first_request, adminNumber(board.stuck_first_request_count)],
    [stages.skill, adminNumber(board.stuck_skill_count)]];
  return `<section class="kpi-grid">${cards.map(([label, value]) => `<div class="kpi-card">
    <span class="muted">${e(label)}</span><strong class="kpi-val">${e(value)}</strong></div>`).join("")}</section>
    <section class="panel"><div class="finops-toolbar">
      <div class="pill-group">${Object.entries(stages).map(([key, label]) =>
        `<button class="pill-btn${stage === key ? " active" : ""}" data-action="onboarding-stage" data-value="${e(key)}">${e(label)}</button>`).join("")}</div>
      ${isDeptAdmin() ? "" : departmentFilter("onboarding-department", dept)}
    </div>${table([L("成员与部门", "Member and department"), L("客户端 / Key", "Client / Key"), L("首次调用", "First request"), L("安装技能", "Skill installed"), L("办公工具", "Office tools"), L("进度", "Stage"), L("最近活跃", "Last active"), L("提醒", "Reminder")], rows, L("暂无符合条件的成员。", "No matching members."))}</section>`;
}

async function renderAdminMembersPage() {
  const view = consoleState();
  view.membersTab ||= "members";
  const tabs = consoleTabs([
    ["members", L("成员名单与角色", "Members and roles")],
    ["onboarding", t("members.onboarding")],
    ["departments", L("部门与组织", "Departments")],
    ["requests", L("提额审批", "Budget requests"), state.pendingBudgetRequests],
    ["invites", L("待激活邀请", "Pending invitations")]
  ].filter(([id]) => !isDeptAdmin() || ["members", "onboarding", "requests"].includes(id)), view.membersTab, "members-tab");

  if (view.membersTab === "onboarding") return tabs + await renderTeamOnboarding(view);

  if (view.membersTab === "departments") {
    const org = await api(orgPath);
    state.orgSettings = org;
    const deptRows = state.departments.map(d => {
      const defCap = d.default_limit_micro != null && Number(d.default_limit_micro) > 0
        ? fmtMoney(d.default_limit_micro) : `<span class="muted">${e(L("继承全局默认", "Workspace default"))}</span>`;
      return [
        `<strong>${e(d.name)}</strong>`, `${e(d.member_count)} ${e(L("人", "members"))}`, defCap,
        `<div class="actions">
          ${button(L("默认月限额", "Default monthly limit"), "dept-budget", d.id, "sm")}
          ${button(L("模型白名单", "Allowed models"), "dept-models", d.id, "sm")}
          ${button(L("重命名", "Rename"), "rename-department", d.id, "sm")}
          ${d.member_count === 0 ? button(L("删除", "Delete"), "delete-department", d.id, "danger sm") : ""}
        </div>`
      ];
    });
    return `${tabs}
      ${panel(L("部门与默认策略", "Departments and defaults"), `
        <div class="setting-row">
          <div><strong>${e(L("共", "Total"))} ${e(state.departments.length)} ${e(L("个部门", "departments"))}</strong><small>${e(L("优先级：成员个人 > 部门策略 > 全局默认", "Priority · Individual > Department > Workspace"))}</small></div>
          ${button(L("+ 新增部门", "+ Add department"), "department", "", "primary")}
        </div>
        ${table([L("部门名称", "Department name"), L("成员数", "Members"), L("部门默认月限额", "Department default"), L("操作", "Actions")], deptRows, L("暂无部门，点击「+ 新增部门」建立组织架构。", "Create a department to organize your workspace."))}`)}
      ${panel(L("工作区基本信息", "Workspace details"), `
        <div class="setting-row"><strong>${e(L("工作区名称", "Workspace name"))}</strong><span>${e(org.name)}</span></div>
        <div class="setting-row"><strong>${e(L("联系邮箱", "Contact email"))}</strong><span>${e(org.contact_email || L("未设置", "Unset"))}</span></div>
        <div class="setting-row"><strong>${e(L("计费时区", "Billing time zone"))}</strong><span class="mono">${e(billingZone())}</span></div>
        <div class="actions console-section">${button(L("编辑组织信息", "Edit organization"), "edit-organization", "", "sm")}</div>`)}`;
  }

  if (view.membersTab === "requests") {
    const reqs = await api(budgetApplicationsPath, {headers: budgetListHeaders});
    view.applications = reqs.items || [];
    state.pendingBudgetRequests = view.applications.filter(b => b.state === "pending").length;
    return `${tabs}${panel(L("员工提额申请审批", "Member budget requests"), table(
      [L("成员", "Member"), L("生效月份", "Effective month"), L("目标限额", "Requested limit"), L("申请原因", "Reason"), L("状态", "Status"), L("操作", "Actions")],
      view.applications.map(b => [
        `<strong>${e(b.name)}</strong>`, e(budgetTerm(b)), `<strong>${e(fmtMoney(b.requested_micro_cny))}</strong>`,
        e(b.reason), status(b.state),
        b.state === "pending" && canReviewBudgetRequest(b)
          ? `<div class="actions">${button(L("批准", "Approve"), "budget-review", b.request_id + "|approved", "primary sm")}${button(L("拒绝", "Reject"), "budget-review", b.request_id + "|rejected", "sm")}</div>`
          : "—"
      ]),
      L("当前没有待处理的提额申请。", "No pending requests.")))}`;
  }

  if (view.membersTab === "invites") {
    const invites = await api("/preview/tenant/invitations");
    return `${tabs}${panel(L("待激活成员邀请", "Pending invitations"), `
      <div class="setting-row">
        <div><strong>${e(L("共", "Total"))} ${e((invites.items || []).length)} ${e(L("条待激活邀请", "pending invitations"))}</strong><small>${e(L("可导出 CSV 发给团队成员，打开专属链接设密即可使用。", "Share the CSV with team members. Each link lets one member set a password."))}</small></div>
        <div class="actions">
          <a class="btn primary" href="/api/v1/tenant/members/invitations-export.csv" download="yue-pending-invitations.csv">${e(L("⬇ 导出邀请链接 CSV", "⬇ Export invitation links CSV"))}</a>
          ${button(L("CSV 批量导入", "Import CSV"), "member-import")}
          ${button(L("+ 邀请成员", "+ Invite member"), "invite")}
        </div>
      </div>
      ${table([L("邮箱", "Email"), L("分发状态", "Delivery"), L("创建时间", "Created"), L("操作", "Actions")], (invites.items || []).map(v => [
        e(v.email), e({queued: L("待分发", "Queued"), sent: L("已发邮件", "Sent"), failed: L("发送失败", "Delivery failed")}[v.delivery_status] || L("待分发", "Queued")),
        e(date(v.created)), button(L("查看邀请链接", "View link"), "invite-link", v.id, "sm")
      ]), L("暂无待激活的邀请。", "No pending invitations."))}`)}`;
  }

  const [members, defSetting] = await Promise.all([directory(view.members), isDeptAdmin() ? null : api(budgetDefaultPath).catch(() => ({limit_micro: null}))]);
  state.lastMemberTotal = members.total;

  const counters = `<div class="metrics">
    ${metric(L("成员总数", "Members"), adminNumber(members.total))}
    ${metric(L("已启用成员", "Active members"), adminNumber(members.active))}
    ${defSetting ? metric(L("新成员默认月限额", "Default for new members"), fmtMoney(defSetting.limit_micro)) : ""}
  </div>`;

  const actionBar = isDeptAdmin() ? `<a class="btn sm" href="#admin-usage?tab=members">${e(L("前往滑块调额 →", "Adjust quotas →"))}</a>` : `<div class="setting-row">
    <div class="actions">
      ${button(L("+ 邀请成员", "+ Invite member"), "invite", "", "primary")}
      ${button(L("CSV 批量导入", "Import CSV"), "member-import")}
      <a class="btn" href="/api/v1/tenant/members/invitations-export.csv" download="yue-pending-invitations.csv">${e(L("⬇ 导出邀请 CSV", "⬇ Export invitations CSV"))}</a>
    </div>
    <div class="actions">
      <a class="btn sm" href="#admin-usage?tab=members">${e(L("前往滑块调额 →", "Adjust quotas →"))}</a>
      ${button(L("默认月限额", "Default monthly limit"), "budget-member-default", "", "sm")}
      ${button(L("闲置调配", "Reallocate"), "budget-reallocate", "", "sm")}
    </div>
  </div>`;

  const rows = members.items.map(m => [
    `<div class="member-label"><span class="member-avatar" aria-hidden="true">${e(Array.from(m.display_name)[0])}</span><span><strong>${e(m.display_name)}</strong>${m.email ? `<small>${e(m.email)}</small>` : ""}</span></div>`,
    `<span class="status ${m.role === "ops" ? "script-tag" : m.role === "admin" ? "good" : ""}">${e(statusNames[m.role] || m.role)}</span>`,
    e(state.departments.find(d => d.id === m.department_id)?.name || L("未分配", "Unassigned")),
    status(m.active ? "online" : "offline", m.active ? L("已启用", "Enabled") : L("已停用", "Disabled")),
    `<strong class="num-cell">${e(fmtMoney(m.limit_micro_cny))}</strong>`,
    `<div class="actions">
      ${button(L("调额", "Adjust"), "budget-cap", `${m.member_id}|${m.budget_version}`, "sm")}
      ${state.me?.role === "admin" ? button(L("管理", "Manage"), "directory-manage", m.member_id, "sm") : ""}
    </div>`
  ]);
  const lastPage = Math.max(1, Math.ceil(members.matched / members.page_size));

  return `${tabs}${counters}<section class="panel">${actionBar}${directoryFilters(view.members, "members")}
    ${table([L("成员", "Member"), L("角色", "Role"), L("部门", "Department"), L("状态", "Status"), L("本月限额", "Monthly cap"), L("操作", "Actions")], rows, L("没有符合条件的成员。", "No matching members."))}
    <div class="directory-footer">
      <span>${e(L("共", "Total"))} ${e(adminNumber(members.matched))} ${e(L("人 · 第", "members · Page"))} ${e(adminNumber(members.page))} / ${e(adminNumber(lastPage))} ${e(L("页", " "))}</span>
      <div class="actions">
        ${members.page > 1 ? button(L("上一页", "Previous"), "directory-page", `members|${members.page - 1}`, "sm") : ""}
        ${members.page < lastPage ? button(L("下一页", "Next"), "directory-page", `members|${members.page + 1}`, "sm") : ""}
      </div>
    </div>
  </section>`;
}

function openDeptBudgetDialog(deptId) {
  const dept = state.departments.find(d => d.id === deptId);
  if (!dept) throw new Error(L("未找到对应部门，请刷新重试", "Department missing. Refresh and retry."));
  const currentMicro = dept.default_limit_micro != null && Number(dept.default_limit_micro) > 0 ? dept.default_limit_micro : null;
  formDialog(`${L("部门默认月限额 ·", "Default monthly limit ·")} ${dept.name}`, `
    <p class="muted">${e(L("划入「", "New members in “"))}${e(dept.name)}${e(L("」的新成员默认继承此月度额度上限；留空或填 0 继承全局默认。", "” inherit this cap. Leave blank or enter 0 for the workspace default."))}</p>
    <label class="field">${e(L("部门默认月限额（元 ¥）", "Department default (CNY ¥)"))}<input name="limit_cny" inputmode="decimal" value="${e(currentMicro ? capInputValue(currentMicro) : "")}" placeholder="${e(L("例如 300", "e.g. 300"))}"></label>`,
    L("保存", "Save"), async fields => {
      const raw = (fields.limit_cny || "").trim();
      const limitMicro = raw ? Number(micro(raw)) : 0;
      await api(`/api/v1/tenant/departments/${encodeURIComponent(dept.id)}`, {
        method: "PATCH", headers: {"If-Match": `"${dept.version}"`}, data: {name: dept.name, default_limit_micro: limitMicro}
      });
      await done(`${e(L("已更新「", "Updated “"))}${dept.name}${e(L("」默认月限额", "” monthly default"))}`);
    });
}

async function openDeptModelsDialog(deptId) {
  const dept = state.departments.find(d => d.id === deptId);
  if (!dept) throw new Error(L("未找到对应部门，请刷新重试", "Department missing. Refresh and retry."));
  await editModelGrant(`/api/v1/tenant/departments/${encodeURIComponent(dept.id)}/model-grants`, tenantModelOptions, `${e(L("部门模型白名单 ·", "Allowed models ·"))} ${dept.name}`, "department");
}

function openMemberImportModalV080() {
  formDialog(L("成员名单 CSV 批量导入", "Import members from CSV"), `
    <p class="muted">${e(L("支持 UTF-8 CSV 表头：", "UTF-8 CSV columns · "))}<code class="mono">email</code>, <code class="mono">username</code>, <code class="mono">display_name</code>, <code class="mono">department</code>, <code class="mono">role</code>${e(L("（支持 member/ops/reviewer/dept_admin/admin）、", " (member/ops/reviewer/dept_admin/admin), "))}<code class="mono">monthly_limit_cny</code></p>
    <div class="actions actions-wrap">
      <a class="btn sm" href="/api/v1/tenant/members/import-template.csv" download="yue-members-import-template.csv">${e(L("⬇ 下载标准 CSV 模板", "⬇ Download CSV template"))}</a>
      <a class="btn sm" href="/api/v1/tenant/members/invitations-export.csv" download="yue-pending-invitations.csv">${e(L("⬇ 导出待激活邀请 CSV", "⬇ Export pending invitations CSV"))}</a>
    </div>
    <label class="field">${e(L("选择成员名单 CSV 文件", "Choose a CSV file"))}<input type="file" accept=".csv,text/csv" name="members" required></label>`,
    L("校验并预览", "Validate and preview"), async fields => {
      if (!fields.members.size || fields.members.size > 480000) throw new Error(L("请选择小于 480 KB 的 CSV 文件", "Choose a CSV smaller than 480 KB"));
      const preview = await send("/preview/tenant/member-import-csv", {csv: await fields.members.text()});
      showMemberImportPreview(preview);
    });
}

function openSelfHostedCreditDialog() {
  formDialog(L("调整组织总额度池", "Adjust workspace balance"), `
    <p class="muted">${e(L("直接调整内部可用额度池（正数追加，负数扣减，自动记录审计日志）。", "Use positive amounts to add funds or negative amounts to deduct them. Changes appear in the audit log."))}</p>
    <div class="actions actions-wrap">
      ${button("+ ¥1,000", "credit-preset", "1000", "sm")}
      ${button("+ ¥5,000", "credit-preset", "5000", "sm")}
      ${button("+ ¥10,000", "credit-preset", "10000", "sm")}
      ${button("+ ¥50,000", "credit-preset", "50000", "sm")}
    </div>
    <label class="field">${e(L("调整金额（人民币元 ¥）", "Amount (CNY ¥)"))}<input name="amount_cny" inputmode="decimal" required value="10000" placeholder="${e(L("例如 10000 或 -500", "e.g. 10000 or -500"))}"></label>
    <label class="field">${e(L("备注说明", "Notes"))}<input name="note" required maxlength="200" value="${e(L("调整组织 AI 额度池", "Adjust workspace AI balance"))}"></label>`,
    L("立即生效", "Apply now"), async fields => {
      const amountMicro = signedMicro(fields.amount_cny);
      if (amountMicro === 0n) throw new Error(L("调整金额不能为 0", "Amount cannot be zero"));
      await send("/api/v1/tenant/wallet/self-hosted-credit", {amount_micro: Number(amountMicro), note: fields.note.trim()});
      await done(L("组织额度池已更新", "Workspace balance updated"));
    });
}

async function openBudgetReallocateDialog(preselectTo = "") {
  const [membersRes, analytics] = await Promise.all([
    api("/api/v1/tenant/member-directory?page=1"),
    api("/api/v1/tenant/usage/analytics?days=30").catch(() => null)
  ]);
  const usageMap = new Map((analytics?.by_member || []).map(m => [m.member_id, m]));
  const items = (membersRes.items || []).filter(m => m.active);
  if (items.length < 2) {
    showDialog(L("闲置额度调配", "Reallocate"), empty(L("至少需要 2 名已启用成员才能互相调配月度额度。", "At least two active members are required for transfers.")));
    return;
  }
  const sortedLow = [...items].sort((a, b) => Number(usageMap.get(a.member_id)?.usage_pct || 0) - Number(usageMap.get(b.member_id)?.usage_pct || 0));
  const sortedHigh = [...items].sort((a, b) => Number(usageMap.get(b.member_id)?.usage_pct || 0) - Number(usageMap.get(a.member_id)?.usage_pct || 0));
  const defaultFrom = sortedLow[0]?.member_id || "";
  const defaultTo = preselectTo || sortedHigh.find(m => m.member_id !== defaultFrom)?.member_id || items[1]?.member_id || "";

  const memberOpt = (m, sel) => {
    const st = usageMap.get(m.member_id);
    const usedText = st ? `${e(L("已用", "Used"))} ${fmtMoney(st.retail_micro)} (${Number(st.usage_pct || 0).toFixed(0)}%)` : L("低消耗", "Low usage");
    const capText = m.limit_micro_cny != null ? `${e(L("限额", "Limit"))} ${fmtMoney(m.limit_micro_cny)}` : L("不限额", "Unlimited");
    return `<option value="${e(m.member_id)}" ${m.member_id === sel ? "selected" : ""}>${e(m.display_name)} · ${e(capText)} · ${e(usedText)}</option>`;
  };

  formDialog(L("闲置额度调配", "Reallocate"), `
    <p class="muted">${e(L("将闲置成员的月度限额划拨给高频成员，立即生效并记录审计日志。", "Transfer monthly budget between members. Changes take effect immediately and are logged."))}</p>
    <label class="field">${e(L("调出成员", "From"))}<select name="from_member_id" required>${items.map(m => memberOpt(m, defaultFrom)).join("")}</select></label>
    <label class="field">${e(L("调入成员", "To"))}<select name="to_member_id" required>${items.map(m => memberOpt(m, defaultTo)).join("")}</select></label>
    <label class="field">${e(L("调配金额（人民币元 ¥）", "Amount (CNY ¥)"))}<input name="amount_cny" inputmode="decimal" required value="50"></label>
    <label class="field">${e(L("调配原因", "Reason"))}<input name="reason" required maxlength="200" value="${e(L("闲置月度额度调配", "Reallocate unused budget"))}"></label>`,
    L("确认调配", "Confirm transfer"), async fields => {
      if (fields.from_member_id === fields.to_member_id) throw new Error(L("调出成员与调入成员不能相同", "Choose two different members"));
      const amt = micro(fields.amount_cny);
      if (!amt || BigInt(amt) <= 0n) throw new Error(L("请输入大于 0 的金额", "Enter an amount greater than zero"));
      await send("/api/v1/tenant/budget/reallocate", {
        from_member_id: fields.from_member_id, to_member_id: fields.to_member_id,
        amount_micro: Number(amt), reason: fields.reason.trim()
      });
      await done(L("闲置额度调配完成", "Budget transferred"));
    });
}

function openReleaseAllHoldsDialog() {
  formDialog(L("释放挂起预扣", "Release holds"), `
    <p>${e(L("将当前处于「待核对」状态的异常中断请求预扣一次性以 ¥0.00 结案释放，立即恢复成员与组织可用额度。", "Settle interrupted requests awaiting reconciliation at ¥0.00 and immediately restore the reserved member and workspace balances."))}</p>`,
    L("确认一键释放", "Release all holds"), async () => {
      const res = await send("/api/v1/tenant/billing-reviews/release-all", {});
      const released = res?.released ?? res?.count ?? "";
      await done(released !== "" ? `${e(L("已释放", "Released"))} ${released} ${e(L("笔挂起预扣", "holds"))}` : L("挂起预扣已全部释放", "All holds released"));
    });
}

async function saveOrgNotifications(form) {
  const fd = new FormData(form);
  const payload = {
    webhook_provider: fd.get("webhook_provider") || "generic",
    webhook_url: String(fd.get("webhook_url") || "").trim(),
    notify_quota_80: fd.get("notify_quota_80") === "on",
    notify_quota_100: fd.get("notify_quota_100") === "on",
    notify_budget_request: fd.get("notify_budget_request") === "on",
    notify_channel_failover: fd.get("notify_channel_failover") === "on"
  };
  const secret = String(fd.get("webhook_secret") || "").trim();
  if (secret) payload.webhook_secret = secret;
  await send("/api/v1/tenant/notifications", payload, "PATCH");
  message(L("告警 Webhook 设置已保存", "Alert webhook saved"));
  await render();
}

async function testOrgWebhookNotification() {
  const form = document.getElementById("org-notifications-form");
  if (form) {
    const urlVal = String(new FormData(form).get("webhook_url") || "").trim();
    if (urlVal) {
      try { await saveOrgNotifications(form); } catch {}
    }
  }
  const res = await send("/api/v1/tenant/notifications/test", {});
  if (res.ok !== false) message(localizedServerText(res.message, L("测试通知已发送！", "Test notification sent")));
  else message(localizedServerText(res.message, L("测试通知发送失败，请检查 Webhook 地址", "Delivery failed. Check the webhook URL.")), true);
}
