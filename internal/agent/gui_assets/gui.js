(() => {
  "use strict";

  const params = new URLSearchParams(window.location.search);
  const urlToken = params.get("token") || "";
  if (urlToken) {
    try {
      sessionStorage.setItem("yue_gui_token", urlToken);
    } catch (_) {
      // ignore storage errors
    }
    if (window.history && window.history.replaceState) {
      window.history.replaceState(null, "", "/");
    }
  }
  const guiToken =
    urlToken ||
    (() => {
      try {
        return sessionStorage.getItem("yue_gui_token") || "";
      } catch (_) {
        return "";
      }
    })();

  const appEl = document.getElementById("app");
  const hdrBrandTitleEl = document.getElementById("hdrBrandTitle");
  const hdrRightEl = document.getElementById("hdrRight");
  const modalBackdropEl = document.getElementById("modalBackdrop");
  const modalTitleEl = document.getElementById("modalTitle");
  const modalBodyEl = document.getElementById("modalBody");
  const modalFootEl = document.getElementById("modalFoot");
  const modalCloseBtnEl = document.getElementById("modalCloseBtn");
  const toastEl = document.getElementById("toast");

  const CLIENT_ORDER = ["codex", "claude_code", "cursor", "qwen_code", "opencode", "gemini_cli", "cherry_studio"];
  const TARGET_TITLES = {
    codex: "Codex",
    claude_code: "Claude Code",
    opencode: "OpenCode",
    qwen_code: "Qwen Code",
    cursor: "Cursor",
    gemini_cli: "Gemini CLI",
    agents: "Agents",
    local: "Local folder",
  };
  const OFFICE_NAMES = { dingtalk_cli: "DingTalk CLI", feishu_cli: "Feishu (Lark) CLI", wecom_cli: "WeCom CLI" };
  const CONNECTOR_PRESET_CHIPS = ["dingtalk-cli", "feishu-cli", "wecom-cli", "github-mcp"];

  let theme = loadPref("yue_gui_theme", "light");
  let lang = loadPref("yue_gui_lang", "zh");
  let viewMode = "simple";
  let menuOpen = false;
  const otherLoginOpen = {};
  let pairRequest = null;
  const officeJobs = new Map();
  let toastTimer = null;
  let errorToast = null;
  let state = null;
  let dismissedURIActionKey = "";
  let authTab = "password"; // "password" | "apikey"
  let activeTab = ["clients", "skills", "diag"].includes(params.get("tab")) ? params.get("tab") : "clients"; // "clients" | "skills" | "diag"
  let skillSubTab = "browse"; // "browse" | "upload" | "installed"
  let selectedModel = "";
  let includeMCP = true;
  let selectedClients = new Set();
  let clientsInitialized = false;
  let selectedSkillTargets = new Set();
  let skillTargetsInitialized = false;
  let skillSearch = "";
  let skillsCache = null;
  let skillsLoading = false;
  let localSkillsCache = null;
  let localSkillsLoading = false;
  let connectorsStatus = null;
  let connectorsLoading = false;
  let probeResult = null;
  let probeLoading = false;
  let busyKey = "";
  let liveStateInFlight = false;
  let lastLiveStateAt = 0;
  let livePollTimer = null;
  let livePollDelay = 0;
  let loginError = "";
  let pairing = false;
  let loginDraft = {
    portal: "",
    allowHttp: null,
    account: "",
    password: "",
    code: "",
    apiKey: "",
    onboardToken: "",
  };
  let stdioDraft = {};
  let recentInstalled = {}; // skillId -> { targets }
  const emptyUpload = {
    path: "",
    displayName: "",
    summary: "",
    scenario: "",
    connectors: "",
    isDefault: false,
  };
  let uploadDraft = { ...emptyUpload };
  let uploadResult = null;
  let previewState = { clientId: "", includeKey: false, data: null };
  let currentDocSkill = null;
  let pendingConfirmAction = null;

  function loadPref(key, fallback) {
    try {
      const val = localStorage.getItem(key);
      return val || fallback;
    } catch (_) {
      return fallback;
    }
  }

  function savePref(key, val) {
    try {
      localStorage.setItem(key, val);
    } catch (_) {
      // ignore
    }
  }

  function applyTheme(next) {
    theme = next === "dark" ? "dark" : "light";
    if (theme === "dark") {
      document.documentElement.setAttribute("data-theme", "dark");
    } else {
      document.documentElement.removeAttribute("data-theme");
    }
    savePref("yue_gui_theme", theme);
  }

  function t(zh, en) {
    return lang === "en" ? en : zh;
  }

  function esc(s) {
    return String(s ?? "").replace(/[&<>"']/g, (c) => ({
      "&": "&amp;",
      "<": "&lt;",
      ">": "&gt;",
      '"': "&quot;",
      "'": "&#39;",
    })[c]);
  }

  function fmtLatency(ms) {
    if (ms == null || !Number.isFinite(Number(ms))) return "—";
    return Number(ms) < 1 ? "<1ms" : `${Number(ms)}ms`;
  }

  function safeWebURL(raw) {
    try {
      const u = new URL(raw);
      if (["http:", "https:"].includes(u.protocol) && !u.username && !u.password) return u.href;
    } catch (_) { /* invalid address */ }
    return "";
  }

  function portalLink(base, fragment) {
    const valid = safeWebURL(base);
    if (!valid) return "";
    const u = new URL(valid);
    u.search = "";
    u.hash = "";
    return u.href.replace(/\/+$/, "") + fragment;
  }

  function isTech() {
    return viewMode === "tech";
  }

  async function toggleViewMode() {
    viewMode = isTech() ? "simple" : "tech";
    closeModal();
    modalTitleEl.textContent = "";
    modalBodyEl.replaceChildren();
    modalFootEl.replaceChildren();
    renderToast();
    renderPreserveScroll();
    try {
      await api("/api/prefs", "PUT", { view_mode: viewMode });
    } catch (e) {
      toastError(e, t("本次已切换，偏好未保存", "Mode changed for this session only"));
    }
  }

  function developerDetails(html) {
    if (!isTech()) return "";
    return `<details class="dev-details"><summary>${t("开发者详情", "Developer details")}</summary>${html}</details>`;
  }

  function fmtCNY(micro) {
    const n = Number(micro || 0);
    const yuan = n / 1e6;
    if (n !== 0 && Math.abs(n) < 10000) return "¥" + yuan.toFixed(4);
    return "¥" + yuan.toFixed(2);
  }

  function fmtShortTime(iso) {
    if (!iso) return "";
    const d = new Date(iso);
    if (Number.isNaN(d.getTime())) return String(iso);
    const pad = (n) => String(n).padStart(2, "0");
    return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
  }

  function targetTitle(id) {
    if (id === "local") return t("本地目录", "Local folder");
    if (lang === "en" && TARGET_TITLES[id]) return TARGET_TITLES[id];
    const list = state?.skill_targets || [];
    const found = list.find((item) => item.id === id);
    return humanText(found?.title, TARGET_TITLES[id] || humanText(id, t("本机", "This device")));
  }

  function buildPromptHint(displayName) {
    const name = displayName || t("这个", "this");
    return lang === "en"
      ? `Use the "${name}" skill to help me finish today's task`
      : `用「${name}」这个技能帮我完成今天的任务`;
  }

  // Older helpers sometimes return a code or a technical diagnostic as the message.
  function humanText(value, fallback = "") {
    const text = String(value ?? "").trim();
    if (isTech()) return text || fallback;
    const diagnostic = /\b[A-Z][A-Z0-9]*(?:_[A-Z0-9]+)+\b|HTTP\s*\d{3}|^\s*[\[{]|<1ms|yue_sk_|已受管/;
    const location = /https?:\/\/|\b[a-z]:[\\/]|(?:^|[\s：:("'“])(?:(?:~|\.{1,2})\/(?=\S)|\/(?:\.[\w-]|(?:Users|home|var|tmp|etc|opt|usr|srv|mnt|root|Library|Applications|private|proc|sys|dev|bin|sbin|lib)\/))|\b[0-9a-f]{32,}\b/i;
    const technical = /openai\.yaml|\b(slug|sha(?:-?256)?|ed25519|fork|system prompt|chat_completions|anthropic|both|key prefix|gateway url|npm|auth login)\b/i;
    if (diagnostic.test(text) || location.test(text) || technical.test(text)) return fallback;
    return text || fallback;
  }

  function localizedError(message, status, fallback) {
    const text = String(message || "").replace(/^[A-Z_]+:\s*/, "");
    const generic = fallback || t("请求失败，请重试", "Request failed. Please try again.");
    if ((status === 404 || status === 405) && (!text || /^40[45]|^method not allowed|^not found/i.test(text))) return fallback || t("当前助手暂不支持此操作", "This helper does not support this action yet");
    if (/签名|SHA256|校验和/.test(text)) return t("技能文件校验失败，请重新下载", "The skill failed verification. Download it again.");
    if (/^[A-Z_]+$/.test(text) || !text || text === "Failed to fetch") return generic;
    if (lang === "en" && /[\u3400-\u9fff]/.test(text)) {
      if (/非 HTTPS|仅支持 HTTPS|工作台地址/.test(text)) return t("请检查工作台地址", "Check your workspace address.");
      if (/访问令牌/.test(text)) return t("请重新打开助手", "Reopen the desktop helper to refresh your session.");
      if (/密码|凭据|密钥|未登录/.test(text) || status === 401) return t("请重新登录", "Check your credentials and sign in again.");
      if (/目录|文件/.test(text)) return t("请检查文件权限", "Check the selected folder and file permissions.");
      if (status === 403) return t("没有操作权限", "Your account does not have permission for this action.");
      if (status === 422) return t("请删除敏感信息再上传", "Remove sensitive data before uploading.");
      return generic;
    }
    return humanText(text, generic);
  }

  function hintLine(hint, localHint = "") {
    if (!hint && !localHint) return "";
    const advice = localHint || humanText(String(hint).replace(/^[A-Z_]+:\s*/, ""), t("请联系管理员", "Contact your administrator"));
    return `<div>${t("怎么办：", "What to do: ")}${esc(advice)}</div>`;
  }

  function simpleError(code) {
    switch (code) {
      case "INVALID_CREDENTIALS":
        return [t("账号或密码错误", "Incorrect account or password"),
          t("请核对账号与密码后重试", "Check your account and password and try again")];
      case "SERVER_URL_INVALID":
        return [t("公司工作台地址不正确", "Invalid workspace address"),
          t("请检查地址，例如 https://ai.your-company.com", "Check the address, for example https://ai.your-company.com")];
      case "VIEW_MODE_INVALID":
        return [t("显示模式无效", "Invalid view mode"), t("请选择简洁模式或技术排查", "Choose Simple or Diagnostics.")];
      case "DIRECT_NOT_LOGGED_IN":
        return [t("尚未登录企业工作台", "You’re signed out of your workspace"), t("请先在本地助手中登录公司账号。", "Sign in to the desktop helper with your work account.")];
      case "ALREADY_BOUND_OTHER_PORTAL":
        return [t("本机已连接其他工作台", "This device is connected to another workspace"), t("请先退出原工作台，再连接新的工作台。", "Sign out of the current workspace before connecting to a new one.")];
      case "SKILL_LOCAL_CONFLICT":
        return [t("已保留本地修改", "Your edits are safe"), t("请在技能中心处理冲突", "Resolve the conflict in Skill Center.")];
    }
    if (code?.startsWith("ONBOARDING_")) {
      return [t("无法导入企业配置", "Could not import the organization settings"), t("请从公司工作台重新下载并导入入职配置。", "Download the onboarding file from your workspace and import it again.")];
    }
    return [];
  }

  function errorHtml(err, fallback) {
    const diagnostic = isTech() ? [err.code, err.status && `HTTP ${err.status}`].filter(Boolean).join(" · ") : "";
    const message = typeof err === "string" ? err : err.message;
    const [localMessage, localHint] = isTech() ? [] : simpleError(err.code);
    return `${esc(localMessage || localizedError(message, err.status, fallback))}${hintLine(err.hint, localHint)}
      ${diagnostic ? `<small class="tech-only">${esc(diagnostic)}</small>` : ""}`;
  }

  function renderToast(message = "", extra = "") {
    toastEl.innerHTML = `${errorToast ? `<div class="toast-error" role="alert">
      <button type="button" data-action="dismiss-toast" aria-label="${t("关闭提示", "Dismiss")}">✕</button>
      ${errorHtml(errorToast.err, errorToast.fallback)}</div>` : ""}
      ${message ? `<div class="toast-info">${esc(message)}${isTech() && extra ? `<small>${esc(extra)}</small>` : ""}</div>` : ""}`;
    toastEl.classList.toggle("show", Boolean(message || errorToast));
  }

  function clearErrorToast() {
    clearTimeout(toastTimer);
    errorToast = null;
    renderToast();
  }

  function toastError(err, fallback) {
    clearTimeout(toastTimer);
    errorToast = { err, fallback };
    renderToast();
  }

  function toast(msg, isErr = false, extra = "") {
    if (isErr) return toastError(new Error(msg));
    clearTimeout(toastTimer);
    errorToast = null;
    renderToast(msg, extra);
    toastTimer = setTimeout(clearErrorToast, 3000);
  }

  async function api(path, method = "GET", body = null) {
    const headers = { "X-YUE-GUI-Token": guiToken };
    const init = { method, headers };
    if (body !== null) {
      headers["Content-Type"] = "application/json";
      init.body = JSON.stringify(body);
    }
    let res, raw;
    try {
      res = await fetch(path, init);
      raw = await res.text();
    } catch (e) {
      throw Object.assign(new Error(t("无法连接助手，请重试", "Cannot reach the helper. Try again.")), {
        code: "", hint: "", status: res?.status || 0, payload: null, cause: e,
      });
    }
    let data;
    try {
      data = JSON.parse(raw);
    } catch (_) {
      data = raw;
    }
    if (!res.ok || (data?.ok === false && path !== "/api/direct/probe") || (typeof data === "string" && raw.trim())) {
      const message = String(typeof data === "string" ? data : data?.error || "").trim();
      const prefix = message.match(/^([A-Z_][A-Z0-9_]*):\s*/);
      const code = data?.code || prefix?.[1] || (/^[A-Z_]+$/.test(message) ? message : "");
      const human = message === code ? "" : message.slice(prefix?.[0].length || 0);
      throw Object.assign(new Error(human || localizedError("", res.status)), {
        code, hint: data?.hint || "", status: res.status, payload: data,
      });
    }
    return data || {};
  }

  async function copyText(text, label) {
    try {
      await navigator.clipboard.writeText(text);
      toast(t("已复制", "Copied ") + label);
    } catch (_) {
      toast(t("自动复制受限，请手动选中复制", "Clipboard blocked; please copy manually"), true);
    }
  }

  function downloadJSON(filename, text) {
    const blob = new Blob([text], { type: "application/json;charset=utf-8" });
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    a.download = filename;
    document.body.appendChild(a);
    a.click();
    a.remove();
    URL.revokeObjectURL(url);
    toast(t("已下载 ", "Downloaded ") + filename);
  }

  function syncStdioDraftFromState() {
    const saved = state?.connector_env || {};
    for (const [slug, kv] of Object.entries(saved)) {
      if (!stdioDraft[slug]) stdioDraft[slug] = {};
      for (const [k, v] of Object.entries(kv || {})) {
        if (stdioDraft[slug][k] === undefined) {
          stdioDraft[slug][k] = v;
        }
      }
    }
  }

  function applyState(nextState) {
    state = nextState && typeof nextState === "object" ? nextState : {};
    if (state.logged_in == null) state.logged_in = Boolean(state.session);
    syncStdioDraftFromState();

    if (!skillTargetsInitialized && Array.isArray(state.skill_targets) && state.skill_targets.length > 0) {
      const defaults = state.skill_targets.filter((item) => item.default_on).map((item) => item.id);
      selectedSkillTargets = new Set(defaults.length > 0 ? defaults : ["codex", "claude_code"]);
      skillTargetsInitialized = true;
    }

    if (!state.logged_in) {
      stopLiveStatePoll();
      if (!loginDraft.portal && state.discovered?.portal_url) {
        loginDraft.portal = state.discovered.portal_url;
      }
      if (loginDraft.allowHttp === null) {
        loginDraft.allowHttp = Boolean(state.discovered?.allow_http || state.allow_http_default);
      }
      clientsInitialized = false;
      skillsCache = null;
      localSkillsCache = null;
      uploadResult = null;
      uploadDraft = { ...emptyUpload };
      officeJobs.clear();
      connectorsStatus = null;
      probeResult = null;
      recentInstalled = {};
      return;
    }

    stopPair();
    loginDraft.password = loginDraft.code = loginDraft.apiKey = "";
    const sess = state.session || {};
    const models = (sess.models || []).map((m) => m.id);
    if (!selectedModel || (models.length && !models.includes(selectedModel))) {
      selectedModel = sess.selected_model || sess.default_model || models[0] || "";
    }
    if (typeof sess.include_mcp === "boolean") {
      includeMCP = sess.include_mcp;
    }
    if (!clientsInitialized && state.clients?.clients) {
      selectedClients = new Set();
      for (const c of state.clients.clients) {
        if (c.mode === "sync" && (c.detected || c.connected)) {
          selectedClients.add(c.id);
        }
      }
      if (selectedClients.size === 0) {
        selectedClients.add("codex");
        selectedClients.add("claude_code");
      }
      clientsInitialized = true;
    }
    syncLiveStatePoll();
  }

  function stateFingerprint(s) {
    return JSON.stringify([
      Boolean(s?.logged_in ?? s?.session),
      s?.uri_action ?? null,
      s?.last_sync_at ?? s?.LastSyncAt ?? "",
      s?.last_sync_result ?? s?.LastSyncResult ?? "",
      s?.last_sync_summary ?? s?.LastSyncSummary ?? "",
      s?.conflicts ?? s?.Conflicts ?? [],
      s?.sync_errors ?? s?.SyncErrors ?? [],
      s?.skill_sync_interval_sec ?? s?.SkillSyncIntervalSec ?? null,
    ]);
  }

  async function refreshLiveState({ throttleMs = 0 } = {}) {
    if (!state?.logged_in || busyKey || liveStateInFlight) return;
    if (throttleMs > 0 && Date.now() - lastLiveStateAt < throttleMs) return;
    const timer = livePollTimer;
    if (!timer) return;
    liveStateInFlight = true;
    lastLiveStateAt = Date.now();
    let next;
    try {
      next = await api("/api/state");
    } catch (_) {
      return; // Retry silently on the next refresh.
    } finally {
      liveStateInFlight = false;
    }
    if (!state?.logged_in || busyKey) return;
    if (timer !== livePollTimer || stateFingerprint(state) === stateFingerprint(next)) return;
    if (!(next.logged_in ?? Boolean(next.session))) {
      applyState(next);
      render();
      return;
    }

    applyState(next);
    if (document.activeElement?.closest("#uploadForm")) {
      const status = document.querySelector("[data-sync-status]");
      if (status) status.outerHTML = renderSyncStatus();
      renderHeader();
      return;
    }
    renderPreserveScroll();
    if (activeTab === "skills") {
      if (!skillsLoading) void loadSkills(true);
      if (skillSubTab !== "browse" && !localSkillsLoading) void loadLocalSkills(true);
    }
  }

  function stopLiveStatePoll() {
    clearInterval(livePollTimer);
    livePollTimer = null;
    livePollDelay = 0;
  }

  function syncLiveStatePoll() {
    const delay = Math.min(Math.max((Number(state.skill_sync_interval_sec ?? state.SkillSyncIntervalSec) || 60) * 1000, 4000), 60000);
    if (!livePollTimer || livePollDelay !== delay) {
      stopLiveStatePoll();
      livePollDelay = delay;
      livePollTimer = setInterval(() => {
        if (document.visibilityState === "visible" && state?.logged_in) void refreshLiveState();
      }, delay);
    }
  }

  async function initLoad() {
    applyTheme(theme);
    const [st, prefs] = await Promise.all([api("/api/state"), api("/api/prefs").catch(() => null)]);
    viewMode = prefs?.view_mode === "tech" ? "tech" : "simple";
    applyState(st);
    render();
    if (state.logged_in) {
      void refreshBootstrapAndProbe(true);
      void loadSkills(true);
      void loadConnectorsStatus(true);
    }
  }

  async function refreshBootstrapAndProbe(silent = false) {
    if (!state?.logged_in) return;
    try {
      const res = await api("/api/direct/bootstrap", "POST", {});
      if (res.state) applyState(res.state);
      renderPreserveScroll();
      if (!silent) toast(t("已刷新账户额度、模型与连接状态", "Refreshed quota, models, and connection status"));
    } catch (e) {
      if (!silent) toastError(e);
    }
    await runGatewayProbe(true);
  }

  async function runGatewayProbe(silent = false) {
    probeLoading = true;
    renderHeader();
    if (activeTab === "diag" || state?.logged_in) renderPreserveScroll();
    try {
      probeResult = await api("/api/direct/probe", "GET");
      if (!silent) {
        if (!probeResult.ok) {
          toastError({
            message: probeResult.error, hint: probeResult.hint,
            code: probeResult.code, status: probeResult.status_code,
          }, t("连接失败", "Connection failed"));
        } else {
          toast(t("连接正常", "Connected"), false, isTech() ? fmtLatency(probeResult.latency_ms) : "");
        }
      }
    } catch (e) {
      probeResult = { ok: false, error: e.message };
      if (!silent) toastError(e);
    } finally {
      probeLoading = false;
      renderHeader();
      renderPreserveScroll();
    }
  }

  async function loadSkills(silent = false) {
    if (!state?.logged_in) return;
    skillsLoading = true;
    if (activeTab === "skills") renderPreserveScroll();
    try {
      const res = await api("/api/direct/skills", "GET");
      skillsCache = res.skills || [];
      if (Array.isArray(res.targets) && res.targets.length > 0) {
        state.skill_targets = res.targets;
        if (!skillTargetsInitialized) {
          const defaults = res.targets.filter((item) => item.default_on).map((item) => item.id);
          selectedSkillTargets = new Set(defaults.length > 0 ? defaults : ["codex", "claude_code"]);
          skillTargetsInitialized = true;
        }
      }
    } catch (e) {
      if (!silent) toastError(e);
    } finally {
      skillsLoading = false;
      renderPreserveScroll();
    }
  }

  async function loadLocalSkills(silent = false) {
    if (!state?.logged_in) return;
    localSkillsLoading = true;
    if (activeTab === "skills" && skillSubTab !== "browse") renderPreserveScroll();
    try {
      const res = await api("/api/skills/local", "GET");
      localSkillsCache = res.items || [];
    } catch (e) {
      if (!silent) toastError(e);
    } finally {
      localSkillsLoading = false;
      if (activeTab === "skills" && skillSubTab !== "browse") renderPreserveScroll();
    }
  }

  async function loadConnectorsStatus(silent = false) {
    connectorsLoading = true;
    if (activeTab === "diag") renderPreserveScroll();
    try {
      connectorsStatus = await api("/api/connectors/status", "GET");
    } catch (e) {
      if (!silent) toastError(e);
    } finally {
      connectorsLoading = false;
      renderPreserveScroll();
    }
  }

  async function syncConnectorsStatus() {
    busyKey = "connectors:sync";
    renderPreserveScroll();
    try {
      const res = await api("/api/connectors/status", "POST", { verify: true });
      connectorsStatus = res;
      if (res.sync_error) {
        toast(t("已完成本机检测，工作台同步提示：", "Probed locally; server sync notice: ") + localizedError(res.sync_error), true);
      } else {
        toast((isTech() && lang === "zh" && res.message) || (res.synced ? t("已检测并同步状态", "Connector status synced") : t("本机检测完成", "Checked on this device")));
      }
    } catch (e) {
      toastError(e);
    } finally {
      busyKey = "";
      renderPreserveScroll();
    }
  }

  function renderHeader() {
    document.documentElement.lang = t("zh-CN", "en");
    hdrBrandTitleEl.textContent = t("YUE 本地助手", "YUE Desktop Helper");
    document.title = t("YUE 本地助手 · AI 客户端一键配置与技能中心", "YUE Desktop Helper · Client Sync & Skill Center");
    modalCloseBtnEl.textContent = t("关闭", "Close");

    document.documentElement.dataset.viewMode = viewMode;
    const sess = state?.session || {};
    const logged = Boolean(state?.logged_in);
    const user = sess.user?.display_name || sess.user?.username || sess.user?.email;
    const name = logged ? [sess.tenant?.name, user].filter(Boolean).join(" · ") || t("已登录", "Signed in") : t("未登录", "Signed out");
    const warn = logged && probeResult?.ok === false;
    const bridge = state?.bridge;
    const endpoint = bridge?.enabled === false ? t("已禁用", "Disabled") : bridge?.addr || bridge?.url;
    const probe = logged && isTech();
    hdrRightEl.innerHTML = `
      <button type="button" class="hdr-pill ${probe ? "clickable" : ""}" ${probe ? 'data-action="run-probe"' : "disabled"}>
        <span class="dot ${warn ? "warn" : logged ? "ok" : ""}"></span><span class="short-name">${esc(name)}</span>
        ${warn ? t("连接异常", "Offline") : probe && probeResult?.latency_ms != null ? t("网关 ", "Gateway ") + esc(fmtLatency(probeResult.latency_ms)) : ""}
      </button>
      ${state?.version ? `<span id="hdrVer" class="hdr-pill tabular">v${esc(state.version)}</span>` : ""}
      <button type="button" class="btn sm" data-action="toggle-view-mode" aria-pressed="${isTech()}" title="${isTech() ? t("切换到简洁模式", "Switch to Simple") : t("切换到技术排查", "Switch to Diagnostics")}">
        ${isTech() ? t("技术排查", "Diagnostics") : t("简洁模式", "Simple")}
      </button>
      <div class="more-wrap">
        <button type="button" class="btn sm" data-action="toggle-more" aria-haspopup="true" aria-controls="moreMenu" aria-expanded="${menuOpen}">${t("更多", "More")} ▾</button>
        <div class="more-menu ${menuOpen ? "open" : ""}" id="moreMenu" role="menu">
          <button role="menuitem" data-action="toggle-theme">${theme === "dark" ? t("浅色", "Light") : t("深色", "Dark")}</button>
          <button role="menuitem" data-action="toggle-lang">${t("English", "中文")}</button>
          <button role="menuitem" data-action="refresh-all">${t("刷新", "Refresh")}</button>
          ${logged ? `<button role="menuitem" data-action="logout">${t("退出登录", "Sign Out")}</button>` : ""}
          <button role="menuitem" data-action="shutdown-app">${t("关闭助手", "Quit")}</button>
          ${isTech() && state?.state_dir ? `<small>${t("状态目录", "State directory")} · ${esc(state.state_dir)}</small>` : ""}
          ${isTech() && endpoint ? `<small>${t("桥接地址", "Bridge address")} · ${esc(endpoint)}</small>` : ""}
        </div>
      </div>`;
  }

  function setMenuOpen(open) {
    menuOpen = open;
    document.getElementById("moreMenu")?.classList.toggle("open", open);
    document.querySelector('[data-action="toggle-more"]')?.setAttribute("aria-expanded", String(open));
  }

  function renderPreserveScroll() {
    const x = window.scrollX;
    const y = window.scrollY;
    render();
    window.scrollTo(x, y);
  }

  function render() {
    renderHeader();
    if (!state) return;
    document.querySelector("[data-uri-action-ssr]")?.remove();
    if (!state.logged_in) {
      renderSignIn();
    } else {
      renderWorkbench();
    }
  }

  function browserSSO() {
    const link = portalLink(loginDraft.portal, "/#keys");
    if (!link) {
      loginError = t("请先填写有效的企业工作台地址", "Enter a valid portal URL first");
    } else {
      window.open(link, "_blank", "noopener,noreferrer");
      loginError = "";
      pairing = true;
      authTab = "apikey";
      otherLoginOpen[viewMode] = true;
    }
    renderSignIn();
  }

  function stopPair() {
    clearTimeout(pairRequest?.poll);
    clearTimeout(pairRequest?.expiry);
    pairRequest = null;
  }

  async function pollPair(request) {
    if (request !== pairRequest) return;
    try {
      const next = await api("/api/state");
      if (request !== pairRequest || Date.now() >= request.deadline) return;
      if (next.logged_in ?? next.session) {
        applyState(next);
        render();
        toast(t("已连接", "Connected"));
        void runGatewayProbe(true);
        void loadSkills(true);
        void loadConnectorsStatus(true);
        return;
      }
    } catch (_) {
      // A temporary connection failure shouldn't cancel a pending browser sign-in.
    }
    if (request === pairRequest) request.poll = setTimeout(() => pollPair(request), 2000);
  }

  async function startPair() {
    if (pairRequest || busyKey === "login") return;
    loginDraft.portal = (document.getElementById("portalUrl")?.value ?? loginDraft.portal).trim();
    if (loginDraft.portal && !safeWebURL(loginDraft.portal)) {
      loginError = { code: "SERVER_URL_INVALID", message: t("公司工作台地址不正确", "Invalid workspace address") };
      renderSignIn();
      return;
    }
    const request = {};
    pairRequest = request;
    pairing = false;
    loginError = "";
    renderSignIn();
    try {
      const res = await api("/api/direct/pair/start", "POST", loginDraft.portal ? {
        portal_url: loginDraft.portal, allow_http: Boolean(loginDraft.allowHttp),
      } : {});
      if (request !== pairRequest) return;
      request.url = safeWebURL(res.pair_url);
      const expires = Date.parse(res.expires_at);
      const wait = Math.min(600000, Number.isFinite(expires) ? expires - Date.now() : 600000);
      request.deadline = Date.now() + wait;
      request.expiry = setTimeout(() => {
        if (request !== pairRequest) return;
        stopPair();
        loginError = t("连接已过期，请重新登录", "Sign-in expired. Try again.");
        renderSignIn();
      }, Math.max(0, wait));
      request.poll = setTimeout(() => pollPair(request), 2000);
      renderSignIn();
    } catch (e) {
      if (request !== pairRequest) return;
      stopPair();
      if (e.status === 404 || e.status === 405) return browserSSO();
      loginError = e;
      toastError(e);
      renderSignIn();
    }
  }

  function pairLabel() {
    const url = safeWebURL(loginDraft.portal);
    const disc = state.discovered;
    if (!url || !disc?.portal_url) return t("下一步", "Next");
    const tenant = (url === safeWebURL(disc.portal_url) && disc.tenant_name) || new URL(url).host;
    return t(`用浏览器一键登录 ${tenant}`, `Sign in with browser — ${tenant}`);
  }

  function uriActionKey(ua) {
    return ua ? JSON.stringify(ua) : "";
  }

  function activeURIAction() {
    const ua = state?.uri_action;
    return ua && uriActionKey(ua) !== dismissedURIActionKey ? ua : null;
  }

  function renderURIActionBanner() {
    const ua = activeURIAction();
    if (!ua) return "";
    const skill = ua.name || ua.slug || t("该技能", "this skill");
    let message, openLabel;
    let tone = "callout";
    let role = "status";
    switch (ua.status) {
      case "installed":
        message = t(ua.message || "已安装技能", `Installed skill ${skill}${ua.version ? ` (${ua.version})` : ""}`);
        break;
      case "conflict":
        tone = "callout warn";
        role = "alert";
        message = t(ua.message, `Kept local edits for ${skill}. Resolve the conflict in Skill Center.`);
        openLabel = t("前往处理冲突", "Resolve in Skill Center");
        break;
      case "error":
        tone = "callout err";
        role = "alert";
        message = t(ua.message, `Failed to install ${skill}. Check your sign-in status and network connection, then try again.`);
        break;
      case "login_required":
        tone = "callout warn";
        if (state.logged_in) {
          message = t(`已登录，现在可以安装${skill}。`, `You're signed in. You can now install ${skill}.`);
          openLabel = t("前往技能中心", "Open Skill Center");
        } else {
          message = t(`${ua.message}${ua.slug ? `（${ua.slug}）` : ""}`, `Sign in to install ${skill}.`);
        }
        break;
      default:
        return "";
    }
    const detail = ua.status === "error" && isTech() && ua.error;
    return `<aside id="uriActionBanner" data-uri-action-status="${esc(ua.status)}" class="${tone} row mb-md" role="${role}">
      <div>${esc(message)}${detail ? `<br><small class="tech-only">${esc(detail)}</small>` : ""}</div>
      <div class="actions">
        ${openLabel ? `<button type="button" class="btn sm" data-action="uri-action-open-skills">${openLabel}</button>` : ""}
        <button type="button" class="btn sm" data-action="dismiss-uri-action">${t("关闭", "Dismiss")}</button>
      </div>
    </aside>`;
  }

  function renderSignIn() {
    const disc = state.discovered;
    const allowChecked = Boolean(loginDraft.allowHttp);
    const portalVal = loginDraft.portal || "";
    const isBusy = busyKey === "login";

    const discovered = safeWebURL(disc?.portal_url);
    const address = `<label class="field">
      <span>${t("公司工作台地址", "Workspace address")}</span>
      <input id="portalUrl" type="url" data-field="portal" placeholder="https://ai.your-company.com" value="${esc(portalVal)}">
    </label>`;
    if (pairRequest) {
      appEl.innerHTML = `<div class="auth-wrap"><section class="card">
        <h2>${t("浏览器登录", "Browser sign-in")}</h2>
        <p class="muted" role="status">${pairRequest.poll ? t("请在浏览器中点击「确认连接」…", "In your browser, select “Confirm connection”…") : t("正在打开浏览器…", "Opening your browser…")}</p>
        <div class="actions mt-md">
          ${pairRequest.url ? `<a class="btn soft" href="${esc(pairRequest.url)}" target="_blank" rel="noopener noreferrer">${t("打开登录页", "Open sign-in page")}</a>` : ""}
          <button class="btn" data-action="cancel-pair">${t("取消", "Cancel")}</button>
        </div></section></div>`;
      return;
    }
    const errBanner = loginError ? `<div class="callout err mb-sm">${errorHtml(loginError)}</div>` : "";

    const formInner =
      authTab === "password"
        ? `
        <form data-action="submit-password-login">
          <label class="field">
            <span>${t("账号 / 用户名 / 邮箱", "Account / Username / Email")}</span>
            <input id="loginAccount" type="text" autocomplete="username" data-field="account" placeholder="${esc(t("例如 alice 或 name@company.com", "e.g. alice or name@company.com"))}" value="${esc(loginDraft.account)}">
          </label>
          <label class="field">
            <span>${t("密码", "Password")}</span>
            <input id="loginPassword" type="password" autocomplete="current-password" data-field="password" placeholder="${esc(t("输入工作台登录密码", "Enter workspace password"))}" value="${esc(loginDraft.password)}">
          </label>
          <details class="mt-xs mb-md">
            <summary>${t("使用管理员初始激活码登录（可选）", "Sign in with initial activation code (optional)")}</summary>
            <label class="field mt-xs">
              <span>${t("初始激活码", "Activation Code")}</span>
              <input id="loginCode" type="password" data-field="code" placeholder="${esc(t("留空则使用上方账号密码登录", "Leave blank to use password above"))}" value="${esc(loginDraft.code)}">
            </label>
          </details>
          <button type="submit" class="btn primary lg" ${isBusy ? "disabled" : ""}>${isBusy ? t("正在登录并拉取企业配置…", "Signing in & syncing config…") : t("登录并连接工作台", "Sign In & Connect")}</button>
        </form>
      `
        : `
        <form data-action="submit-key-connect">
          <label class="field">
            <span>${t("个人 API Key", "Personal API Key")}</span>
            <input id="connectApiKey" class="mono" type="password" autocomplete="off" data-field="apiKey" placeholder="${esc(t("粘贴个人密钥", "Paste your personal key"))}" value="${esc(loginDraft.apiKey)}">
          </label>
          <p class="subtle mb-md">${t("可在工作台「密钥与用量」创建个人密钥。", "Create a personal key under Keys & Usage in the portal.")}</p>
          <button type="submit" class="btn primary lg" ${isBusy ? "disabled" : ""}>${isBusy ? t("正在校验 API Key…", "Verifying API Key…") : t("API Key 一键直连", "Connect with API Key")}</button>
        </form>
      `;

    appEl.innerHTML = `
      <div class="auth-wrap">
        <section class="card">
          <h2>${t("登录 YUE 本地助手", "Sign in to YUE Desktop Helper")}</h2>
          ${renderURIActionBanner()}
          <div class="mt-md">${errBanner}</div>
          <form data-action="submit-pair">
            ${discovered ? "" : address}
            <button type="submit" class="btn primary lg" data-action="pair-start" ${isBusy ? "disabled" : ""}>
              ${esc(pairLabel())}
            </button>
          </form>
          <details class="other-login" ${(otherLoginOpen[viewMode] ?? isTech()) ? "open" : ""}>
            <summary data-action="other-login">${t("其他登录方式", "Other sign-in options")}</summary>
            ${discovered ? address : ""}
            <label class="check-row mt-xs mb-xs">
              <input id="allowHttp" type="checkbox" data-action="toggle-allow-http" ${allowChecked ? "checked" : ""}>
              <span>${t("允许非 HTTPS 内网/IP 地址（仅限可信企业内网或自部署 IP）", "Allow non-HTTPS intranet/IP address (trusted LAN or self-hosted only)")}</span>
            </label>

            <div class="seg-tabs" role="tablist">
              <button type="button" class="seg-tab ${authTab === "password" ? "active" : ""}" data-action="switch-auth-tab" data-tab="password">${t("账号密码登录", "Password Sign-In")}</button>
              <button type="button" class="seg-tab ${authTab === "apikey" ? "active" : ""}" data-action="switch-auth-tab" data-tab="apikey">${t("API Key 直连", "Direct API Key")}</button>
            </div>

            <button type="button" class="btn soft mb-sm" data-action="oidc-pair" ${isBusy ? "disabled" : ""}>${t("浏览器登录并配对", "Sign In via Browser (OIDC/SSO)")}</button>
            ${pairing && authTab === "apikey" ? `<p class="callout mb-sm"><a href="${esc(portalLink(loginDraft.portal, "/#keys"))}" target="_blank" rel="noopener noreferrer">${t("打开工作台", "Open workspace")}</a> · ${t("在浏览器中完成企业单点登录，进入「密钥与用量」创建个人 API Key。回到这里粘贴密钥，点击「API Key 一键直连」完成配对。", "Sign in with SSO in your browser. Create a personal API key under Keys & Usage, then paste it here and select Connect with API Key to pair this device.")}</p>` : ""}
            ${formInner}

            <div id="onboardDrop" class="drop-inline mt-md" data-action="trigger-onboard-file">
              ${t("有企业下发的 ", "Have an organization ")}<strong>yue-onboard.json</strong>${t("？点击选择或拖入此处自动填充地址", "? Click or drop it here to auto-fill")}
            </div>
            <input id="onboardFile" type="file" accept=".json,application/json" class="hidden" data-action="onboard-file-change">

            <div class="token-paste-row">
              <input id="onboardTokenInput" type="text" class="mono" data-field="onboardToken" placeholder="${esc(t("或直接粘贴 yue1:... 快速接入码 / JSON", "Or paste yue1:... onboarding token / JSON"))}" value="${esc(loginDraft.onboardToken)}">
              <button type="button" class="btn soft sm" data-action="import-onboard-token">${t("导入接入码", "Import Token")}</button>
            </div>

            ${isTech() ? renderMacTipDetails(state.platform_os) : ""}
          </details>
        </section>
      </div>`;
  }

  function renderReadinessStrip() {
    const sess = state.session || {};
    const models = sess.models || [];
    const healthyModels = models.filter((m) => m.healthy !== false);
    const primarySource = isTech() && (healthyModels[0]?.source_label || models[0]?.source_label);

    // Node 1: Gateway
    let gwTone = "warn";
    let gwIcon = "…";
    let gwText = t("测速中…", "Probing…");
    if (!probeLoading && probeResult) {
      if (probeResult.ok) {
        gwTone = "ok";
        gwIcon = "✓";
        gwText = t(`已连通 · ${healthyModels.length} 个健康模型`, `Online · ${healthyModels.length} healthy models`);
      } else {
        gwTone = "bad";
        gwIcon = "!";
        gwText = t("网关连通异常", "Unreachable");
      }
    } else if (!probeLoading) {
      gwTone = "ok";
      gwIcon = "✓";
      gwText = t("已登录", "Signed in");
    }

    // Node 2: Model Channels
    let modelTone = healthyModels.length > 0 ? "ok" : "warn";
    let modelIcon = healthyModels.length > 0 ? "✓" : "!";
    let modelText =
      healthyModels.length > 0
        ? `${healthyModels.length}/${models.length} ${t("可用", "healthy")}${primarySource ? " · " + primarySource : ""}`
        : t("暂无可用模型渠道", "No healthy models");

    // Node 3: Office Tools / Connectors
    const connItems = (connectorsStatus?.items || []).filter((c) => Object.hasOwn(OFFICE_NAMES, c.preset));
    const readyConns = connItems.filter(officeReady).length;
    const needsAuthConns = connItems.filter((c) => !officeReady(c) && (c.installed || c.status === "needs_auth")).length;
    let connTone = "neutral";
    let connIcon = "○";
    let connText = connectorsLoading ? t("检测中…", "Checking…") : t("待检测本机办公工具", "Check local tools");
    if (!connectorsLoading && connItems.length > 0) {
      if (readyConns > 0) {
        connTone = "ok";
        connIcon = "✓";
        connText = `${t("本机已授权", "Signed in")} (${readyConns}/${connItems.length})`;
      } else if (needsAuthConns > 0) {
        connTone = "warn";
        connIcon = "!";
        connText = `${t("待验证授权", "Check sign-in")} (${needsAuthConns})`;
      } else {
        connTone = "neutral";
        connIcon = "○";
        connText = t("暂未安装办公工具", "No office tools yet");
      }
    }

    // Node 4: Installed Skills
    const allSkills = skillsCache || [];
    const installedSkills = allSkills.filter((s) => (s.installed_targets || []).length > 0);
    const updateSkills = installedSkills.filter((s) => s.status === "update_available");
    let skillTone = installedSkills.length > 0 ? (updateSkills.length > 0 ? "warn" : "ok") : "neutral";
    let skillIcon = installedSkills.length > 0 ? (updateSkills.length > 0 ? "↑" : "✓") : "+";
    let skillText = skillsLoading && skillsCache === null
      ? t("加载中…", "Loading…")
      : installedSkills.length > 0
        ? updateSkills.length > 0
          ? `${t("已装", "Installed")} ${installedSkills.length} · ${updateSkills.length} ${t("有更新", "updates")}`
          : `${t("已装", "Installed")} ${installedSkills.length} ${t("项技能", "skills")}`
        : t("尚未安装技能 · 去浏览", "Browse & install");

    return `
      <section class="readiness-strip" aria-label="${esc(t("环境就绪状态", "Readiness status"))}">
        <button type="button" class="readiness-node ${gwTone}" data-action="goto-tab" data-tab="diag">
          <span class="readiness-icon">${gwIcon}</span>
          <span class="readiness-body">
            <span class="readiness-label">${t("模型入口", "Gateway Entry")}</span>
            <span class="readiness-value tabular">${esc(gwText)}</span>
          </span>
        </button>
        <button type="button" class="readiness-node ${modelTone}" data-action="goto-tab" data-tab="clients">
          <span class="readiness-icon">${modelIcon}</span>
          <span class="readiness-body">
            <span class="readiness-label">${t("模型渠道", "Model Channels")}</span>
            <span class="readiness-value tabular">${esc(modelText)}</span>
          </span>
        </button>
        <button type="button" class="readiness-node ${connTone}" data-action="goto-tab" data-tab="diag">
          <span class="readiness-icon">${connIcon}</span>
          <span class="readiness-body">
            <span class="readiness-label">${t("办公工具", "Office Tools")}</span>
            <span class="readiness-value tabular">${esc(connText)}</span>
          </span>
        </button>
        <button type="button" class="readiness-node ${skillTone}" data-action="goto-tab" data-tab="skills">
          <span class="readiness-icon">${skillIcon}</span>
          <span class="readiness-body">
            <span class="readiness-label">${t("已装技能", "Installed Skills")}</span>
            <span class="readiness-value tabular">${esc(skillText)}</span>
          </span>
        </button>
      </section>`;
  }

  function renderWorkbench() {
    const clients = orderedClients();
    const configuredCount = clients.filter((c) => c.connected).length;
    const skillsCount = skillsCache !== null ? skillsCache.length : state.session?.skills_count || 0;
    const updatesCount = (skillsCache || []).filter((s) => s.status === "update_available").length;

    let tabContent = "";
    if (activeTab === "clients") tabContent = renderClientsTab(clients);
    else if (activeTab === "skills") tabContent = renderSkillsTab();
    else tabContent = renderDiagTab();

    appEl.innerHTML = `
      ${renderURIActionBanner()}
      ${renderReadinessStrip()}
      <nav class="nav-tabs" role="tablist">
        <button type="button" class="nav-tab ${activeTab === "clients" ? "active" : ""}" data-action="goto-tab" data-tab="clients">
          ${t("一键配置客户端", "Client Sync")} <span class="tab-count">${t("已配置", "Configured")} ${configuredCount}/${clients.length}</span>
        </button>
        <button type="button" class="nav-tab ${activeTab === "skills" ? "active" : ""}" data-action="goto-tab" data-tab="skills">
          ${t("技能中心", "Skill Center")}
          <span class="tab-count ${updatesCount > 0 ? "update" : ""}">${updatesCount > 0 ? `${updatesCount} ${t("有更新", "updates")}` : skillsCount}</span>
        </button>
        <button type="button" class="nav-tab ${activeTab === "diag" ? "active" : ""}" data-action="goto-tab" data-tab="diag">
          ${t("连接与诊断", "Status & Diagnostics")}
        </button>
      </nav>
      ${tabContent}`;
  }

  function orderedClients() {
    const list = state?.clients?.clients || [];
    const byId = Object.fromEntries(list.map((c) => [c.id, c]));
    return CLIENT_ORDER.map((id) => byId[id]).filter(Boolean);
  }

  function enabledMCPConnectors() {
    return state?.clients?.connectors || [];
  }

  const clientDescriptions = {
    codex: "OpenAI CLI and desktop app · Gateway, MCP and skills",
    claude_code: "Terminal coding assistant · Anthropic gateway, MCP and skills",
    cursor: "AI code editor · Sync MCP, skills and rules, then set up the gateway",
    qwen_code: "Qwen terminal assistant · Gateway, MCP and skills",
    opencode: "Open-source terminal client · Authorized models, MCP and skills",
    gemini_cli: "Google coding assistant · Gateway, MCP and skills",
    cherry_studio: "Desktop chat and knowledge base · Export or copy the JSON profile",
  };
  const detectionReasons = {
    "已检测到配置目录": "configuration folder",
    "已检测到配置文件": "configuration file",
    "已检测到命令行程序": "command-line executable",
    "已安装受管运行包": "managed runtime",
  };

  function renderInstallGuide() {
    if (!isTech()) return `<div class="callout row mb-md">
      <strong>${t("还没装 Codex？", "Don't have Codex yet?")}</strong>
      <div class="actions">
        <a class="btn primary sm" href="https://chatgpt.com/codex" target="_blank" rel="noopener noreferrer">${t("下载 Codex 桌面版", "Download Codex Desktop")}</a>
        <button class="btn sm" data-action="refresh-all">${t("刷新检测", "Detect again")}</button>
      </div></div>`;
    const links = [
      ["Codex", "https://developers.openai.com/codex/cli/"],
      ["Claude Code", "https://code.claude.com/docs/en/quickstart"],
      ["Cursor", "https://cursor.com/download"],
      ["OpenCode", "https://opencode.ai/docs/"],
      ["Gemini CLI", "https://github.com/google-gemini/gemini-cli"],
    ];
    return `<div class="callout get-started mb-md">
      <h3>${t("先安装一个 AI 客户端", "Install your first AI client")}</h3>
      <p class="mt-xs">${t("本机还没检测到客户端。选择下方官方安装指南，安装并打开客户端后，回到这里刷新检测。", "No clients detected. Choose an official guide, install and open the client, then refresh here.")}</p>
      <div class="actions">
        ${links.map(([name, url]) => `<a class="btn sm" href="${url}" target="_blank" rel="noopener noreferrer">${name} ↗</a>`).join("")}
        <button type="button" class="btn primary sm" data-action="refresh-all">${t("刷新检测", "Detect Again")}</button>
      </div>
    </div>`;
  }

  function renderClientsTab(clients) {
    const sess = state.session || {};
    const models = sess.models || [];
    const mcpList = enabledMCPConnectors();
    const modelOptions = models.length
      ? models
          .map((m, i) => {
            const label = humanText(m.display_name, humanText(m.id, t(`模型 ${i + 1}`, `Model ${i + 1}`)));
            const base = !isTech() ? label : m.display_name && m.display_name !== m.id ? `${m.id}（${m.display_name}）` : m.id;
            const prov = isTech() && m.source_label ? ` · ${m.source_label}` : "";
            const suffix = m.healthy === false ? t(" [冷却中]", " [cooldown]") : "";
            return `<option value="${esc(m.id)}" ${m.id === selectedModel ? "selected" : ""}>${esc(base + prov + suffix)}</option>`;
          })
          .join("")
      : `<option value="">${t("暂无已授权模型", "No authorized models")}</option>`;

    const stdioEnvConns = isTech() && includeMCP
      ? mcpList.filter((c) => String(c.transport || "").toLowerCase() === "stdio" && Array.isArray(c.env_keys) && c.env_keys.length > 0)
      : [];

    const stdioPanel = stdioEnvConns.length
      ? `
      <div id="stdioPanel" class="callout warn mb-md">
        <strong>${t("以下本地命令行 MCP 需要个人环境变量（仅保存在本机，不上传服务器）", "Local stdio MCP connectors require personal env vars (stored locally only)")}</strong>
        <div class="grid-2 mt-xs">
          ${stdioEnvConns
            .map((conn) => {
              const slug = conn.slug || conn.id;
              return conn.env_keys
                .map((k) => {
                  const val = stdioDraft?.[slug]?.[k] ?? state.connector_env?.[slug]?.[k] ?? "";
                  return `
                <label class="field field-compact">
                  <span>${esc(conn.name)} · <code class="mono">${esc(k)}</code></span>
                  <input type="password" data-action="stdio-env-input" data-conn-slug="${esc(slug)}" data-env-key="${esc(k)}" value="${esc(val)}" placeholder="${esc(t(`填写 ${k}（留空则读取系统环境）`, `Enter ${k} (or use OS env)`))}">
                </label>`;
                })
                .join("");
            })
            .join("")}
        </div>
        <div class="actions mt-sm">
          <button type="button" class="btn sm primary" data-action="save-stdio-env">${t("保存本地 MCP 变量", "Save Local MCP Env")}</button>
        </div>
      </div>`
      : "";

    const cardsHtml = clients
      .map((st) => {
        const checked = selectedClients.has(st.id);
        const isExport = st.mode === "export";
        const modeBadge = isExport
          ? `<span class="badge gold">${t("导出导入模式", "Export Mode")}</span>`
          : `<span class="badge neutral">${t("直写同步", "Direct Sync")}</span>`;
        const statusBadge = st.connected
          ? `<span class="badge ok">${t("已配置", "Configured")}${isTech() && st.synced_model ? " · " + esc(st.synced_model) : ""}</span>`
          : `<span class="badge neutral">${t("未配置", "Not Configured")}</span>`;
        const reason = t(st.detected_reason, detectionReasons[st.detected_reason] || "local installation");
        const skillCount = (skillsCache || []).filter((sk) => sk.installed_targets?.includes(st.id) || sk.target_states?.[st.id]?.installed).length;
        const skillBadge = st.supports_skills && skillsCache !== null
          ? `<span class="badge ${skillCount ? "ok" : "neutral"}">${t(`已装技能 ${skillCount}`, `Skills installed · ${skillCount}`)}</span>` : "";
        const detectChip = st.detected
          ? `<span class="badge info" title="${esc(isTech() && reason || t("已检测到本地安装", "Detected locally"))}">${t("已检测", "Detected")}</span>`
          : "";
        const pathsText = lang === "en" && isExport ? "Cherry Studio JSON profile" : (st.config_paths || []).join("  ·  ");
        const syncingThis = busyKey === "sync:" + st.id || busyKey === "sync:selected";

        const metaFacts = [];
        if (st.detected && st.detected_reason) {
          metaFacts.push(`${t("检测依据：", "Detected via: ")}${reason}`);
        }
        if (st.synced_skills > 0) {
          metaFacts.push(t(`已同步 ${st.synced_skills} 个技能`, `${st.synced_skills} skills synced`));
        }
        if (st.synced_mcp > 0) {
          metaFacts.push(t(`已写入 ${st.synced_mcp} 个 MCP`, `${st.synced_mcp} MCP servers`));
        }
        if (st.updated_at) {
          metaFacts.push(`${t("最近同步：", "Last sync: ")}${fmtShortTime(st.updated_at)}`);
        }

        const primaryBtn = !isTech()
          ? `<button type="button" class="btn primary sm" data-action="sync-client" data-id="${esc(st.id)}" ${busyKey ? "disabled" : ""}>${syncingThis ? t("配置中…", "Setting up…") : isExport ? t("生成导入文件", "Create import file") : t("一键配置", "Set up")}</button>
             ${st.has_backup ? `<button class="btn sm" data-action="restore-client" data-id="${esc(st.id)}" ${busyKey ? "disabled" : ""}>${t("还原备份", "Restore backup")}</button>` : ""}`
          : isExport
          ? `<button type="button" class="btn primary sm" data-action="preview-client" data-id="${esc(st.id)}">${t("预览并导出 JSON", "Preview & Export JSON")}</button>
             <button type="button" class="btn soft sm" data-action="sync-client" data-id="${esc(st.id)}" ${syncingThis ? "disabled" : ""}>${syncingThis ? t("生成中…", "Exporting…") : t("生成本地导出文件", "Write Export File")}</button>`
          : `<button type="button" class="btn primary sm" data-action="sync-client" data-id="${esc(st.id)}" ${syncingThis ? "disabled" : ""}>${syncingThis ? t("写入中…", "Writing…") : t("一键写入", "Sync Now")}</button>
             ${st.has_backup ? `<button type="button" class="btn sm" data-action="restore-client" data-id="${esc(st.id)}" ${busyKey ? "disabled" : ""}>${t("还原备份", "Restore Backup")}</button>` : ""}
             <button type="button" class="btn sm" data-action="preview-client" data-id="${esc(st.id)}">${t("预览配置", "Preview")}</button>`;

        return `
        <div class="item-card ${st.connected ? "configured" : ""} ${checked ? "selected" : ""}" data-client-card="${esc(st.id)}">
          <div>
            <div class="item-head">
              <label class="item-title-wrap">
                <input type="checkbox" class="client-checkbox" data-action="toggle-client" data-id="${esc(st.id)}" ${checked ? "checked" : ""}>
                <h3>${esc(humanText(st.title, targetTitle(st.id)))}</h3>
              </label>
              <div class="actions actions-tight">${isTech() ? modeBadge : ""}${detectChip}${statusBadge}${skillBadge}</div>
            </div>
            ${isTech() ? `<p class="muted mt-xs">${esc(t(st.subtitle, clientDescriptions[st.id]))}</p>
            <div class="path-line">${esc(pathsText)}</div>
            ${metaFacts.length ? `<div class="meta-line">${metaFacts.map((f) => `<span class="chip">${esc(f)}</span>`).join("")}</div>` : ""}` : ""}
          </div>
          <div class="actions">
            ${primaryBtn}
          </div>
        </div>`;
      })
      .join("");

    const selectedCount = selectedClients.size;
    return `
      <section class="card">
        <div class="row mb-md">
          ${renderSyncStatus(true)}
          ${renderQuota()}
        </div>
        ${clients.some((c) => (isTech() || c.id === "codex") && (c.detected || c.connected)) ? "" : renderInstallGuide()}
        <div class="toolbar">
          <div class="toolbar-group">
            <div class="inline-field">
              <label for="modelSelect" class="inline-label">${t("默认模型：", "Default Model:")}</label>
              <select id="modelSelect" data-action="select-model">${modelOptions}</select>
            </div>
            <label class="check-row">
              <input id="includeMcpToggle" type="checkbox" data-action="toggle-include-mcp" ${includeMCP ? "checked" : ""}>
              <span>${!isTech() ? t("包含办公工具", "Include office tools") : t(`包含企业 MCP (${mcpList.length} 个)`, `Include MCP (${mcpList.length})`)}</span>
            </label>
          </div>
          <div class="actions">
            <button type="button" class="btn sm" data-action="select-all-clients">${t("全选", "Select All")}</button>
            <button type="button" id="syncSelectedBtn" class="btn primary" data-action="sync-selected-clients" ${busyKey || selectedCount === 0 ? "disabled" : ""}>
              ${busyKey === "sync:selected" ? t("正在同步…", "Syncing…") : t(`一键同步全部已选 (${selectedCount})`, `Sync Selected (${selectedCount})`)}
            </button>
          </div>
        </div>
        ${stdioPanel}
        <div class="grid-clients">${cardsHtml}</div>
      </section>`;
  }

  function updateClientSelectionDOM() {
    const selectedCount = selectedClients.size;
    document.querySelectorAll("[data-client-card]").forEach((card) => {
      const id = card.getAttribute("data-client-card");
      const checked = selectedClients.has(id);
      card.classList.toggle("selected", checked);
      const cb = card.querySelector('input[data-action="toggle-client"]');
      if (cb) cb.checked = checked;
    });
    const btn = document.getElementById("syncSelectedBtn");
    if (btn) {
      btn.disabled = Boolean(busyKey) || selectedCount === 0;
      if (busyKey !== "sync:selected") {
        btn.textContent = t(`一键同步全部已选 (${selectedCount})`, `Sync Selected (${selectedCount})`);
      }
    }
  }

  function renderQuota() {
    const sess = state.session || {};
    const link = portalLink(sess.portal_url, "/#keys?action=request-budget");
    const quota = sess.quota;
    if (!quota) return "";
    return `<div class="actions subtle">
      ${quota.unlimited ? t("额度不限", "Unlimited quota") : t("剩余额度 ", "Remaining ") + fmtCNY(quota.remaining_micro_cny)}
      ${!quota.unlimited && link ? `<a class="btn sm" href="${esc(link)}" target="_blank" rel="noopener noreferrer">${t("申请提额", "Request Budget")}</a>` : ""}
    </div>`;
  }

  function skillName(item) {
    const label = item.display_name || item.name || item.folder_name;
    if (isTech()) return label || item.slug || t("未命名技能", "Untitled skill");
    if (label && label !== item.slug) return humanText(label, t("未命名技能", "Untitled skill"));
    const words = humanText(item.slug).split(/[-_]+/);
    if (words.length > 1) return words.map((word) => word.charAt(0).toUpperCase() + word.slice(1)).join(" ");
    return t("未命名技能", "Untitled skill");
  }

  function skillSummary(item) {
    return !isTech() && item.summary === item.slug ? "" : humanText(item.summary);
  }

  function renderSyncError(it) {
    const name = it.name ?? it.Name;
    const slug = it.slug ?? it.Slug;
    const label = name || slug ? skillName({ name, slug }) : "";
    return `<div class="callout err">
      ${label ? `<strong>${esc(label)}</strong> · ` : ""}${esc(localizedError(it.message ?? it.Message))}
      ${hintLine(it.hint ?? it.Hint)}
      ${isTech() ? `<div class="subtle">${esc([slug, it.target ?? it.Target, it.detail ?? it.Detail].filter(Boolean).join(" · "))}</div>` : ""}
    </div>`;
  }

  function renderSyncStatus(compact = false) {
    const at = state.last_sync_at ?? state.LastSyncAt;
    const result = state.last_sync_result ?? state.LastSyncResult;
    const errors = state.sync_errors ?? state.SyncErrors;
    const conflicts = state.conflicts ?? state.Conflicts;
    const issues = Array.isArray(errors) ? errors.filter(Boolean) : [];
    const pending = Array.isArray(conflicts) ? conflicts.filter(Boolean) : [];
    const when = at && Number.isFinite(Date.parse(at)) ? fmtShortTime(at).slice(-5) : "";
    const interval = state.skill_sync_interval_sec ?? state.SkillSyncIntervalSec;
    const failed = issues.length > 0 || result === "error";
    const time = when ? " · " + when : "";
    let line = interval === 0 ? t("技能自动同步已关闭", "Automatic skill sync is off") : t("将自动检查技能更新", "Skills will be checked automatically");
    if (failed) {
      const count = issues.filter((it) => it.slug || it.Slug || it.name || it.Name).length;
      line = (count ? t(`有 ${count} 个技能没更新成功`, `${count} skills failed to update`) : t("技能更新未完成", "Skill update incomplete")) + time;
    } else if (pending.length) {
      line = t(`有 ${pending.length} 项技能冲突待处理`, `Skill conflicts to resolve: ${pending.length}`) + time;
    } else if (when) {
      line = interval === 0
        ? t(`技能已是最新 · ${when} 检查`, `Skills up to date · checked ${when}`)
        : t(`技能已是最新 · ${when} 自动检查`, `Skills up to date · auto-checked ${when}`);
    }
    if (compact) {
      if (failed && pending.length) line += t(` · ${pending.length} 项待处理`, ` · ${pending.length} need attention`);
      return `<button class="sync-summary" data-action="goto-tab" data-tab="skills">${esc(line)}</button>`;
    }
    const debug = [result, state.last_sync_summary ?? state.LastSyncSummary,
      interval > 0 && t(`每 ${interval} 秒检查`, `Checks every ${interval} seconds`)].filter(Boolean);
    return `<div class="stack-sm mb-sm" data-sync-status>
      <div class="${failed ? "callout warn" : "muted"}">${esc(line)}
        ${isTech() ? `<div class="subtle">${esc(debug.join(" · "))}</div>` : ""}
      </div>
      ${issues.map(renderSyncError).join("")}
      ${pending.map(renderConflict).join("")}
    </div>`;
  }

  function renderConflict(item) {
    const slug = item.slug ?? item.Slug;
    const target = item.target ?? item.Target;
    const name = skillName({ name: item.name ?? item.Name, slug });
    const revoked = (item.reason ?? item.Reason) === "revoked_local_modified";
    const message = revoked
      ? t(`“${name}”公司已下架，你改过的版本还保留在本机`, `Your company removed “${name}”. Your edits are still on this device.`)
      : t(`“${name}”公司发布了新版本，你的修改已保留`, `Your company updated “${name}”. Your edits are safe.`);
    const choices = [
      ["keep_local", revoked ? t("保留为个人版", "Keep as personal skill") : t("保留我的修改", "Keep my edits")],
      ["use_company", revoked ? t("备份并移除", "Back up and remove") : t("采用公司最新版", "Use company version")],
      ["fork_local", t("另存为我的新技能", "Save as my new skill")],
    ];
    return `<div class="callout warn">
      <strong>${esc(message)}</strong>
      ${isTech() ? `<div class="subtle">${esc([slug, target, item.local_version ?? item.LocalVersion, item.staged_version ?? item.StagedVersion, item.staged_at ?? item.StagedAt].filter(Boolean).join(" · "))}</div>` : ""}
      <div class="actions mt-sm">${choices.map(([choice, label]) => `<button class="btn sm" data-action="resolve-conflict"
        data-slug="${esc(slug)}" data-target="${esc(target)}" data-name="${esc(name)}" data-choice="${choice}"
        ${busyKey || !slug || !target ? "disabled" : ""}>${label}</button>`).join("")}</div>
    </div>`;
  }

  async function changeLocalSkill({ slug, target, choice, name }) {
    if (busyKey || !slug || !target) return;
    busyKey = "skills:local";
    renderPreserveScroll();
    try {
      if (choice) {
        try {
          const res = await api("/api/skills/resolve-conflict", "POST", { slug, target, action: choice });
          const message = choice === "fork_local"
            ? t(`已另存为“${name}（我的版本）”`, `Saved as “${name} (my version)”`)
            : t("已处理", "Conflict resolved");
          toast(message, false, [res.fork_slug, res.fork_path, res.backup_path].filter(Boolean).join(" · "));
        } catch (e) {
          if (e.status !== 404) throw e;
          toast(t("这个冲突已经处理过了", "This conflict has already been resolved."));
        }
        await Promise.all([api("/api/state").then(applyState), loadLocalSkills(), loadSkills(true)]);
      } else {
        const res = await api("/api/skills/fork-local", "POST", { slug, target });
        const copy = skillName(res);
        toast(t(`已复制一份“${copy}”，可以直接改了`, `Copied “${copy}”. You can edit it now.`), false, res.path);
        await loadLocalSkills();
      }
    } catch (e) {
      toastError(e);
    } finally {
      busyKey = "";
      renderPreserveScroll();
    }
  }

  function renderSkillsTab() {
    const allSkills = skillsCache || [];
    const installedSkills = allSkills.filter((s) => (s.installed_targets || []).length > 0);
    const local = localSkillsCache || [];
    const localCount = local.length;
    const extra = local.filter((it) => !it.managed || !installedSkills.some((sk) =>
      sk.slug === it.slug && sk.installed_targets.includes(it.target || it.source)));

    let bodyHtml = "";
    if (skillSubTab === "browse") {
      bodyHtml = renderSkillsBrowseView();
    } else if (skillSubTab === "upload") {
      bodyHtml = renderSkillsUploadView();
    } else {
      bodyHtml = renderSkillsInstalledView(installedSkills, extra);
    }

    return `
      <section class="card">
        ${renderSyncStatus()}
        <div class="sub-tabs" role="tablist">
          <button type="button" class="sub-tab ${skillSubTab === "browse" ? "active" : ""}" data-action="set-skill-subtab" data-subtab="browse">
            ${t("浏览技能", "Browse Skills")} <span class="tab-count">${allSkills.length}</span>
          </button>
          <button type="button" class="sub-tab ${skillSubTab === "upload" ? "active" : ""}" data-action="set-skill-subtab" data-subtab="upload">
            ${t("上传我的技能", "Upload My Skill")} ${localSkillsCache !== null ? `<span class="tab-count">${localCount}</span>` : ""}
          </button>
          <button type="button" class="sub-tab ${skillSubTab === "installed" ? "active" : ""}" data-action="set-skill-subtab" data-subtab="installed">
            ${t("我的下载", "My Downloads")} <span class="tab-count">${installedSkills.length + extra.length}</span>
          </button>
        </div>
        ${bodyHtml}
      </section>`;
  }

  function renderTargetPickerToolbar() {
    const targets = state.skill_targets || [];
    const targetsHtml = targets
      .map(
        (tgt) => `
      <label class="check-row" title="${isTech() ? esc(tgt.abs_path || tgt.display_path) : ""}">
        <input type="checkbox" data-action="toggle-skill-target" data-target="${esc(tgt.id)}" ${selectedSkillTargets.has(tgt.id) ? "checked" : ""}>
        <span><strong>${esc(targetTitle(tgt.id))}</strong> ${isTech() ? `<code class="mono">${esc(tgt.display_path)}</code>` : ""}</span>
      </label>`
      )
      .join("");

    return `
      <div class="toolbar">
        <div class="target-picker">
          <span class="inline-label">${t("安装目标：", "Install Targets:")}</span>
          ${targetsHtml}
        </div>
        <div class="actions">
          <input id="skillSearchInput" type="search" class="search-input" data-action="skill-search" placeholder="${esc(t("搜索技能名称、场景或作者…", "Search name, scenario, author…"))}" value="${esc(skillSearch)}">
          <button type="button" class="btn sm" data-action="reload-skills" ${skillsLoading ? "disabled" : ""}>${t("刷新列表", "Refresh")}</button>
          <button type="button" id="syncAllSkillsBtn" class="btn primary" data-action="sync-all-skills" ${busyKey || selectedSkillTargets.size === 0 ? "disabled" : ""}>
            ${busyKey === "skills:all" ? t("正在同步…", "Syncing…") : t("同步默认及已装技能", "Sync Defaults & Installed")}
          </button>
        </div>
      </div>`;
  }

  function renderSkillsBrowseView() {
    return `
      ${renderTargetPickerToolbar()}
      <div id="skillsListContainer">${renderSkillsGridHtml()}</div>`;
  }

  function renderSkillsGridHtml() {
    const q = skillSearch.trim().toLowerCase();
    const allSkills = skillsCache || [];
    const filtered = q
      ? allSkills.filter(
          (s) =>
            (s.display_name || "").toLowerCase().includes(q) ||
            (s.name || "").toLowerCase().includes(q) ||
            (s.slug || "").toLowerCase().includes(q) ||
            (s.summary || "").toLowerCase().includes(q) ||
            (s.scenario || "").toLowerCase().includes(q) ||
            (s.author_name || "").toLowerCase().includes(q)
        )
      : allSkills;

    if (skillsLoading && skillsCache === null) {
      return `<div class="empty-box">${t("正在从技能中心加载…", "Loading Skill Center…")}</div>`;
    }
    if (filtered.length === 0) {
      return `<div class="empty-box">${allSkills.length === 0 ? t("技能中心暂无已发布的技能。可以切换到「上传我的技能」分享你的第一个本地技能。", "No published skills yet. Switch to Upload My Skill to publish your first local skill.") : t("没有匹配搜索关键词的技能。", "No matching skills found.")}</div>`;
    }
    return `<div class="grid-skills">${filtered.map((sk) => renderSkillCard(sk, false)).join("")}</div>`;
  }

  function skillVersion(current, next) {
    if (!isTech() || !current) return "";
    return ` v${esc(current)}${next ? " → v" + esc(next) : ""}`;
  }

  function renderTargetStatePills(sk) {
    const targets = state.skill_targets || [];
    const tsMap = sk.target_states || {};
    const pills = [];
    for (const tgt of targets) {
      const ts = tsMap[tgt.id];
      if (!ts) continue;
      if (ts.update_conflict) {
        pills.push(
          `<span class="target-pill conflict">${esc(targetTitle(tgt.id))} · ${t("有冲突", "Conflict")}${skillVersion(ts.version, ts.staged_version)}</span>`
        );
      } else if (ts.installed && ts.update_available) {
        pills.push(
          `<span class="target-pill warn" title="${isTech() ? esc(ts.path || tgt.display_path) : ""}">${esc(targetTitle(tgt.id))} · ${t("有更新", "Update")}${skillVersion(ts.version || "?", sk.version)}</span>`
        );
      } else if (ts.installed) {
        pills.push(
          `<span class="target-pill ok" title="${isTech() ? esc(ts.path || tgt.display_path) : ""}">${esc(targetTitle(tgt.id))} · ${t("已安装", "Installed")}${skillVersion(ts.version || sk.version)}</span>`
        );
      } else if (ts.unmanaged_exists) {
        pills.push(
          `<span class="target-pill conflict" title="${esc(t("检测到同名本地自建技能，安装时将安全备份至助手状态目录，卸载后可恢复", "A local skill with the same name will be backed up on install"))}">${esc(targetTitle(tgt.id))} · ${t("存在本地同名冲突", "Local name conflict")}</span>`
        );
      }
    }
    return pills.length ? `<div class="target-pills">${pills.join("")}</div>` : "";
  }

  function renderSkillCard(sk, installedView) {
    const title = skillName(sk);
    const busyThis = busyKey === "skill:" + sk.id || busyKey === "skills:all";
    const fresh = recentInstalled[sk.id];
    const installedTargets = sk.installed_targets || [];

    let statusBadge = `<span class="badge neutral">${t("未安装", "Not Installed")}</span>`;
    let cardClass = "";
    let actionLabel =
      selectedSkillTargets.size === 1 && selectedSkillTargets.has("codex")
        ? t("安装到 Codex", "Install to Codex")
        : t("一键安装", "Install");
    let actionBtnClass = "btn primary sm";

    if (sk.status === "conflict") {
      statusBadge = `<span class="badge warn">${t("有冲突待处理", "Conflict pending")}</span>`;
      cardClass = "has-update";
      actionLabel = t("重新同步", "Resync");
      actionBtnClass = "btn soft sm";
    } else if (sk.status === "installed") {
      statusBadge = `<span class="badge ok">${t("已安装", "Installed")}${skillVersion(sk.local_version || sk.version)}</span>`;
      cardClass = "configured";
      actionLabel = t("重新同步", "Resync");
      actionBtnClass = "btn soft sm";
    } else if (sk.status === "update_available") {
      statusBadge = `<span class="badge warn">${t("有更新", "Update")}${skillVersion(sk.local_version || "?", sk.version)}</span>`;
      cardClass = "has-update";
      actionLabel = t("一键更新", "Update Now");
      actionBtnClass = "btn primary sm";
    }

    const steps = Array.isArray(sk.steps_preview) ? sk.steps_preview.slice(0, 3).map((step) => humanText(step)).filter(Boolean) : [];
    const reqConns = Array.isArray(sk.required_connectors) ? sk.required_connectors : [];
    const promptHint = buildPromptHint(title);

    const progressHtml = busyThis
      ? `
      <div class="install-progress-wrap">
        <div class="install-progress-label">${t("正在检查并安装技能…", "Checking and installing the skill…")}</div>
        <div class="progress-track"><div class="progress-fill"></div></div>
      </div>`
      : "";

    let readyHtml = "";
    if (!busyThis && sk.status !== "conflict" && (fresh || (installedView && installedTargets.length > 0))) {
      const targetLabels = (fresh?.targets || installedTargets).map(targetTitle).join(" / ");
      readyHtml = `
        <div class="install-ready-box">
          <div class="install-ready-head">
            <span>✓ ${t("已安装到", "Installed to")} ${esc(targetLabels || "Codex")}</span>
          </div>
          ${(fresh?.targets || installedTargets).includes("codex") ? `<div class="subtle mt-xs">${t("如 Codex 正在运行，新开会话即可使用", "If Codex is running, open a new session to use this skill")}</div>` : ""}
          <div class="prompt-hint-row">
            <span>${esc(promptHint)}</span>
            <button type="button" class="btn sm" data-action="copy-text" data-copy="${esc(promptHint)}" data-label="${esc(t("提示词", "prompt"))}">${t("复制提示词", "Copy Prompt")}</button>
          </div>
        </div>`;
    }

    return `
      <div class="item-card ${cardClass}">
        <div>
          <div class="item-head">
            <div>
              <h3>${esc(title)}</h3>
              <div class="meta-line">
                ${sk.author_name ? `<span>${t("作者：", "By ")}${esc(sk.author_name)}</span>` : ""}
                ${sk.scenario ? `<span>· ${esc(humanText(sk.scenario))}</span>` : ""}
                ${sk.is_default ? `<span class="badge gold">${t("团队默认", "Team Default")}</span>` : ""}
                ${isTech() && sk.has_openai_yaml ? `<span class="badge info">Codex Ready</span>` : ""}
                ${isTech() && sk.has_scripts ? `<span class="badge neutral">${t("含脚本", "Scripts")}</span>` : ""}
              </div>
            </div>
            ${statusBadge}
          </div>

          <p class="muted mt-xs">${esc(skillSummary(sk) || t("企业标准工作技能", "Standard team skill"))}</p>

          ${steps.length ? `<ol class="steps-list">${steps.map((step) => `<li>${esc(step)}</li>`).join("")}</ol>` : ""}

          ${isTech() && reqConns.length ? `<div class="chips">${reqConns.map((c) => `<span class="chip">${t("依赖工具：", "Tool: ")}${esc(c)}</span>`).join("")}</div>` : ""}

          ${renderTargetStatePills(sk)}
          ${installedView ? installedTargets.map((target) => {
            const local = localSkillsCache?.find((it) => it.managed && it.slug === sk.slug && (it.target || it.source) === target);
            return localActions({ ...sk, ...sk.target_states?.[target], ...local, managed: true, target });
          }).join("") : ""}
          ${progressHtml}
          ${readyHtml}
        </div>

        <div class="actions">
          <button type="button" class="${actionBtnClass}" data-action="install-skill" data-id="${esc(sk.id)}" ${busyThis || selectedSkillTargets.size === 0 ? "disabled" : ""}>${busyThis ? t("安装中…", "Installing…") : actionLabel}</button>
          <button type="button" class="btn sm" data-action="view-skill-doc" data-id="${esc(sk.id)}">${t("查看详情", "Details")}</button>
          ${installedTargets.length > 0 ? `<button type="button" class="btn danger sm" data-action="confirm-remove-skill" data-slug="${esc(sk.slug)}" data-title="${esc(title)}" ${busyKey ? "disabled" : ""}>${t("卸载", "Uninstall")}</button>` : ""}
        </div>
      </div>`;
  }

  function localActions(item) {
    const target = item.target || item.source;
    const changed = item.local_modified || item.update_conflict || item.LocalModified || item.UpdateConflict;
    return `<div class="actions mt-sm">
      <span class="badge ${item.managed ? "info" : "ok"}">${item.managed ? t("团队同步版", "Team synced") : t("个人版", "Personal")}</span>
      ${changed ? `<span class="badge warn">${t("你改过", "Edited by you")}</span>` : ""}
      ${target ? `<span class="subtle">${esc(targetTitle(target))}</span>` : ""}
      ${item.managed ? `<button class="btn sm" data-action="fork-local" data-slug="${esc(item.slug)}" data-target="${esc(target)}"
        ${busyKey || !item.slug || !target ? "disabled" : ""}>${t("改一份自己的", "Make my own copy")}</button>`
        : `<button class="btn sm" data-action="upload-local" data-index="${localSkillsCache.indexOf(item)}" ${busyKey || !item.path ? "disabled" : ""}>${t("上传为我的版本", "Upload as my version")}</button>`}
    </div>
    ${isTech() ? developerDetails(`<div class="subtle">${esc([item.slug, item.path, item.sha256].filter(Boolean).join(" · "))}</div>`) : ""}`;
  }

  function renderSkillsInstalledView(installedSkills, extra) {
    if (!installedSkills.length && !extra.length) {
      if (skillsLoading || localSkillsLoading) return `<div class="empty-box">${t("正在加载已安装技能…", "Loading installed skills…")}</div>`;
      return `<div class="empty-box">
        <p>${t("本机还没有技能", "No skills installed yet")}</p>
        <button class="btn primary sm" data-action="set-skill-subtab" data-subtab="browse">${t("去浏览并一键安装", "Browse & Install")}</button>
      </div>`;
    }
    const hasUpdates = installedSkills.some((s) => s.status === "update_available");
    return `
      <div class="toolbar">
        <div class="toolbar-group">
          <span class="inline-label">${t(`共 ${installedSkills.length + extra.length} 项技能`, `${installedSkills.length + extra.length} skills`)}</span>
          ${hasUpdates ? `<span class="badge warn">${t("部分技能有新版本可更新", "Updates available")}</span>` : ""}
        </div>
        <div class="actions">
          <button type="button" class="btn sm" data-action="reload-skills" ${skillsLoading ? "disabled" : ""}>${t("检查更新", "Check Updates")}</button>
          <button type="button" class="btn primary sm" data-action="sync-all-skills" ${busyKey || selectedSkillTargets.size === 0 ? "disabled" : ""}>${t("一键同步更新", "Sync Updates")}</button>
        </div>
      </div>
      <div class="grid-skills">
        ${extra.map((it) => `<div class="item-card">
          <div><h3>${esc(skillName(it))}</h3><p class="muted">${esc(skillSummary(it))}</p></div>
          ${localActions(it)}
        </div>`).join("")}
        ${installedSkills.map((sk) => renderSkillCard(sk, true)).join("")}
      </div>`;
  }

  function findingReason(finding) {
    const file = humanText(String(finding?.file || finding?.path || "").split(/[\\/]/).pop());
    const rule = [finding?.rule_id, finding?.rule, finding?.description].join(" ");
    if (file && /key|token|password|secret|credential|密码|密钥/i.test(rule)) {
      return t(`文件 ${file} 里疑似有密码或密钥，请删除后再上传`, `File ${file} may contain a password or key. Remove it before uploading.`);
    }
    const reason = t("发现疑似密钥或敏感信息，请删除后再上传", "Remove possible secrets or sensitive data before uploading");
    return file ? `${file} · ${reason}` : reason;
  }

  function uploadRejectionHint(hint) {
    return hint || t("删除或脱敏上述敏感信息后，再重新上传", "Remove or redact the sensitive items above, then upload again.");
  }

  function renderSkillsUploadView() {
    const items = localSkillsCache || [];
    const isAdmin = state.session?.user?.role === "admin";
    const pushing = busyKey === "skills:push";

    const selected = items.some((item) => item.path === uploadDraft.path);
    const pathInput = !isTech() ? "" : `<label class="field">
      <span>${t("本地技能目录路径", "Local Skill Folder Path")}</span>
      <input type="text" class="mono" data-upload-field="path" placeholder="~/.codex/skills/morning-brief" value="${esc(uploadDraft.path)}">
    </label>`;
    const listHtml = localSkillsLoading && localSkillsCache === null
      ? `<div class="empty-box">${t("正在扫描本机技能目录…", "Scanning local skill folders…")}</div>`
      : items.length === 0
        ? `<div class="empty-box">${t("还没有本地技能，可先去浏览技能。", "No local skills yet. Browse skills to get started.")}</div>`
        : `<div class="local-skill-list">
            ${items
              .map((it) => {
                if (it.managed) return `<div class="local-skill-item">
                  <strong>${esc(skillName(it))}</strong>
                  ${localActions(it)}
                </div>`;
                const active = uploadDraft.path === it.path;
                return `
              <div class="local-skill-item ${active ? "active" : ""}">
                <button type="button" class="select-skill" data-action="select-local-skill" data-index="${localSkillsCache.indexOf(it)}" aria-pressed="${active}">
                <div class="row">
                  <strong>${esc(skillName(it))}</strong>
                  <span class="badge ok">${t("上传为我的版本", "Upload as my version")}</span>
                  <div class="actions actions-tight">
                    <span class="badge info">${esc(targetTitle(it.source))}</span>
                    ${it.local_modified || it.update_conflict ? `<span class="badge warn">${t("你改过", "Edited by you")}</span>` : ""}
                  </div>
                </div>
                <div class="subtle">${esc(skillSummary(it))}</div>
                <span class="subtle">${it.files_count != null ? t(`${it.files_count} 个文件`, `${it.files_count} files`) : ""}</span>
                </button>
                ${isTech() ? developerDetails(`<code class="mono">${esc(it.path)}</code>
                  <div class="subtle">Slug · ${esc(it.slug || it.folder_name)}${it.has_openai_yaml ? " · agents/openai.yaml" : ""}</div>`) : ""}
              </div>`;
              })
              .join("")}
          </div>`;

    let resultBanner = "";
    if (uploadResult) {
      if (uploadResult.ok) {
        const isSubmitted = uploadResult.state === "submitted";
        const link = uploadResult.slug && portalLink(state.session?.portal_url || state.portal_url, "/#skills?install=" + encodeURIComponent(uploadResult.slug));
        resultBanner = `<div id="uploadResult" class="install-ready-box mb-md" role="status">
          <h3>✓ ${t("技能已上传", "Skill uploaded")} · ${isSubmitted ? t("已提交审核", "Submitted for review") : t("已发布", "Published")}</h3>
          ${link ? `<div>${isSubmitted ? t("审核通过后，同事可打开链接安装", "Colleagues can install after approval") : t("同事打开链接即可一键安装", "Colleagues can open the link to install in one click")}</div>
            <button class="btn primary lg" data-action="copy-text" data-copy="${esc(link)}" data-label="${t("分享链接", "share link")}">${t("复制分享链接", "Copy share link")}</button>` : ""}
          ${isTech() ? `<div class="subtle">${esc(link || uploadResult.slug)}</div>` : ""}
        </div>`;
      } else {
        const findings = Array.isArray(uploadResult.findings) ? uploadResult.findings : [];
        resultBanner = `<div id="uploadResult" class="callout err mb-md">
          <strong>${findings.length ? t("上传已被安全扫描拦截", "Upload blocked by security scan") : t("上传失败", "Upload failed")}</strong>
          ${findings.length ? `<ul class="findings-list">${findings.map((f) => `<li>${esc(findingReason(f))}</li>`).join("")}</ul>
            ${hintLine(uploadRejectionHint(uploadResult.error.hint))}
            ${isTech() ? developerDetails(`<pre>${esc(JSON.stringify(findings, null, 2))}</pre>`) : ""}` : errorHtml(uploadResult.error)}
        </div>`;
      }
    }

    return `
      <div class="toolbar">
        <div class="toolbar-group">
          <span class="inline-label">${t("选择本地技能，上传前会自动进行安全扫描。", "Choose a local skill. Files are scanned for secrets before publishing.")}</span>
        </div>
        <div class="actions">
          <button type="button" class="btn sm" data-action="scan-local-skills" ${localSkillsLoading ? "disabled" : ""}>${localSkillsLoading ? t("扫描中…", "Scanning…") : t("重新扫描本机目录", "Rescan Local Folders")}</button>
        </div>
      </div>

      ${resultBanner}
      <div class="upload-layout">
        <div>
          <h3 class="mb-sm">${t("本机发现的技能", "Discovered Local Skills")}</h3>
          ${listHtml}
        </div>

        <div class="card card-compact">
          <h3>${t("填写技能说明并上传到技能中心", "Describe & Upload to Skill Center")}</h3>
          <p class="subtle mb-sm">${t("选择个人技能可自动填写。团队同步版请先复制。", "Choose a personal skill to fill in the form. Make a copy of team skills first.")}</p>

          <form id="uploadForm" data-action="submit-skill-push">
            ${isTech() && selected ? developerDetails(pathInput) : pathInput}
            <label class="field">
              <span>${t("技能名称（直接写中文或英文）", "Skill Display Name")}</span>
              <input type="text" data-upload-field="displayName" placeholder="${esc(t("例如：客户晨会助手", "e.g. Morning Customer Brief"))}" value="${esc(humanText(uploadDraft.displayName))}">
            </label>
            <label class="field">
              <span>${t("一句话简介", "Short Summary")}</span>
              <input type="text" data-upload-field="summary" placeholder="${esc(t("整理今日重点客户跟进清单与待办", "Summarize priority customer follow-ups"))}" value="${esc(humanText(uploadDraft.summary))}">
            </label>
            <label class="field">
              <span>${t("适用场景（可选）", "Scenario (optional)")}</span>
              <input type="text" data-upload-field="scenario" placeholder="${esc(t("每天早上 9 点销售晨会前", "Daily morning sales standup"))}" value="${esc(uploadDraft.scenario)}">
            </label>
            ${isTech() ? `<label class="field">
              <span>${t("关联办公工具（逗号分隔，可选）", "Required Connectors (comma-separated, optional)")}</span>
              <input type="text" class="mono" data-upload-field="connectors" placeholder="dingtalk-cli, feishu-cli" value="${esc(uploadDraft.connectors)}">
            </label>
            <div class="chips mb-sm">
              ${CONNECTOR_PRESET_CHIPS.map((c) => `<button type="button" class="chip-btn" data-action="append-upload-connector" data-connector="${esc(c)}">+ ${esc(c)}</button>`).join("")}
            </div>` : ""}
            ${isAdmin ? `
              <label class="check-row mb-md">
                <input type="checkbox" data-action="toggle-upload-default" ${uploadDraft.isDefault ? "checked" : ""}>
                <span>${t("设为团队默认推荐技能（新同事同步客户端自动安装）", "Mark as team default skill")}</span>
              </label>` : ""}
            <button type="submit" class="btn primary lg" ${pushing || !uploadDraft.path.trim() ? "disabled" : ""}>
              ${pushing ? t("正在打包、安全扫描并上传…", "Packaging, scanning & uploading…") : t("上传到技能中心", "Upload to Skill Center")}
            </button>
          </form>
        </div>
      </div>`;
  }

  function officeReady(c) {
    return c.status === "ready" && c.auth_ready === true;
  }

  function renderConnectorCommands(c) {
    return `${c.install_hint ? `<div class="setup-command">
      <span>${t("安装命令", "Install command")}</span>
      <code class="mono">${esc(c.install_hint)}</code>
      <button class="btn sm" type="button" data-action="copy-text" data-copy="${esc(c.install_hint)}" data-label="${t("安装命令", "install command")}">${t("复制", "Copy")}</button>
    </div>` : ""}
    ${c.auth_command ? `<div class="setup-command">
      <code class="mono">${esc(c.auth_command)}</code>
      <button class="btn sm soft" type="button" data-action="copy-text" data-copy="${esc(c.auth_command)}" data-label="${t("登录命令", "sign-in command")}">${t("一键复制登录命令", "Copy Sign-In Command")}</button>
    </div>` : ""}`;
  }

  function renderOffice(c, job) {
    const preset = c.preset;
    const ready = officeReady(c);
    const installed = ready || c.installed || c.status === "needs_auth";
    const retry = job?.state === "failed" || job?.state === "need_node";
    const manual = job?.state === "manual";
    const pending = job && !retry && !manual && job.state !== "legacy";
    const name = {
      dingtalk_cli: t("钉钉", "DingTalk"),
      feishu_cli: t("飞书", "Feishu"),
      wecom_cli: t("企业微信", "WeCom"),
    }[preset];
    const status = ready ? t("本机已授权", "Signed in locally")
      : manual ? t("需手动确认", "Action required")
      : c.status === "needs_auth" ? t("需要登录", "Needs sign-in")
      : installed ? t("授权未验证", "Sign-in unverified") : t("未安装", "Not installed");
    const label = retry ? t("再试一次", "Try again") : manual || ready ? t("重新检测", "Check again")
      : installed ? t("检测并引导授权", "Check and set up") : t("安装并设置", "Install and set up");
    let progress = "";
    if (job?.state === "legacy") {
      return `<article class="setup-card">
        <div class="row"><strong>${name}</strong><span class="badge neutral">${status}</span></div>
        <p class="muted">${t("当前版本需要手动安装或登录", "This version requires manual setup")}</p>
        <button class="btn sm mt-sm" data-action="show-office-commands">${t("在技术排查中查看步骤", "Show steps in Diagnostics")}</button>
      </article>`;
    }
    if (job?.state === "need_node") {
      const url = safeWebURL(job.download_url) || "https://nodejs.org/zh-cn/download";
      progress = `<div class="callout warn mt-sm">${t("需要先安装一个小组件（Node.js），", "Install Node.js first. ")}<a href="${esc(url)}" target="_blank" rel="noopener noreferrer">${t("点这里下载", "Download here")}</a></div>`;
    } else if (manual) {
      const hint = preset === "feishu_cli"
        ? t("首次使用且还没有飞书应用配置时才执行 config init。请在终端确认授权范围，完成后重新检测。", "Only use config init if no app is configured. Confirm the permissions in a terminal, then check again.")
        : t("请在终端执行下方命令。如出现二维码，请本人扫码后重新检测。", "Run the command in a terminal. Scan the QR code if shown, then check again.");
      progress = `<div class="callout warn mt-sm">${esc(hint)}<pre class="mono">${esc(job.manual_command || "")}</pre></div>`;
    } else if (retry) {
      progress = `<div class="callout err mt-sm">${errorHtml(job.error || { message: job.step_text, hint: job.hint }, t("设置失败", "Setup failed"))}</div>`;
    } else if (pending) {
      progress = `<div class="muted mt-sm" role="status"><span class="spinner"></span>${esc(humanText(job.step_text, t("正在设置…", "Setting up…")))}</div>`;
    }
    return `<article class="setup-card">
      <div class="row">
        <div class="actions"><strong>${name}</strong>
          <span class="badge ${ready ? "ok" : installed ? "warn" : "neutral"}">${status}</span>
        </div>
        <button class="btn sm ${ready ? "" : "soft"}" data-action="office-cli-setup" data-preset="${esc(preset)}" ${pending ? "disabled" : ""}>${label}</button>
      </div>
      <div class="subtle mt-xs">${c.server_bound ? t("团队已启用", "Enabled for this account") : t("可选本机工具", "Optional local tool")}${ready ? t(" · 具体业务权限待确认", " · Task permissions not checked") : ""}</div>
      ${!manual && c.verification === "inconclusive" ? `<div class="subtle mt-xs">${esc(t(c.detail, "Could not verify sign-in. Check in the official CLI."))}</div>` : ""}
      ${progress}${isTech() ? renderConnectorCommands(c) : ""}
    </article>`;
  }

  async function setupOffice(preset) {
    if (!Object.hasOwn(OFFICE_NAMES, preset)) return;
    const job = { state: "checking" };
    officeJobs.set(preset, job);
    renderPreserveScroll();
    let jobID;
    try {
      const res = await api("/api/office-cli/setup", "POST", { preset });
      jobID = res.job_id;
      if (!jobID) throw new Error(t("无法开始设置，请重试", "Could not start setup. Try again."));
      while (officeJobs.get(preset) === job) {
        await new Promise((resolve) => setTimeout(resolve, 1500));
        if (officeJobs.get(preset) !== job) return;
        const step = await api("/api/office-cli/setup?job=" + encodeURIComponent(jobID));
        if (officeJobs.get(preset) !== job) return;
        Object.assign(job, step);
        if (["failed", "need_node", "manual"].includes(step.state)) break;
        if (step.state === "done" || step.done) {
          officeJobs.delete(preset);
          toast(t("本机工具报告已授权", "The CLI reports an active sign-in"));
          await loadConnectorsStatus();
          const row = connectorsStatus?.items?.find((c) => c.preset === preset);
          if (row?.installed) {
            Object.assign(row, { status: "ready", auth_ready: true, auth_state: "authorized", verification: "local_cli" });
            renderPreserveScroll();
          }
          return;
        }
        if (!["checking", "installing", "authorizing"].includes(step.state)) {
          job.state = "failed";
          break;
        }
        if (activeTab === "diag") renderPreserveScroll();
      }
    } catch (e) {
      job.state = !jobID && [404, 405].includes(e.status) ? "legacy" : "failed";
      job.error = e;
    }
    if (activeTab === "diag" && officeJobs.get(preset) === job) renderPreserveScroll();
  }

  function renderConnectors() {
    const connItems = connectorsStatus?.items || [];
    const connBadgeFor = (st) => {
      switch (st) {
        case "ready":
          return `<span class="badge ok">✓ ${t("授权资料已接通", "Authorized & Ready")}</span>`;
        case "needs_auth":
          return `<span class="badge warn">${t("待完成个人授权", "Needs Auth")}</span>`;
        case "error":
          return `<span class="badge bad">${t("连接异常", "Error")}</span>`;
        case "not_installed":
          return `<span class="badge neutral">${t("本机未安装", "Not Installed")}</span>`;
        default:
          return `<span class="badge neutral">${t("未检测", "Unknown")}</span>`;
      }
    };

    function connectorDetail(c) {
      if (lang !== "en") return c.detail || "";
      const tool = c.command || "CLI";
      const missing = c.detail?.split("：")[1];
      switch (c.status) {
        case "ready":
          if (c.kind === "cli_tool") return `${tool} is installed and authorized.`;
          return c.command ? `${tool} is ready.` : "The MCP endpoint is configured.";
        case "needs_auth": return missing ? `Missing credentials · ${missing}` : `Sign in to ${tool} with your work account.`;
        case "not_installed": return `${tool} was not found on this device.`;
        case "error": return "Could not connect. Check the configuration and try again.";
        default: return "Connection has not been verified.";
      }
    }

    const connectorsHtml = connItems.length
      ? `<div class="setup-grid">${connItems.map((c) => {
          const job = officeJobs.get(c.preset);
          if (Object.hasOwn(OFFICE_NAMES, c.preset) && (!isTech() || job?.state !== "legacy")) return renderOffice(c, job);
          if (!isTech()) return `<article class="setup-card row"><strong>${esc(humanText(c.name, t("连接器", "Connector")))}</strong>${connBadgeFor(c.status)}</article>`;
          const docs = safeWebURL(c.docs_url);
          const name = c.name || c.slug;
          return `<article class="setup-card">
            <div class="row">
              <strong>${esc(t(name, OFFICE_NAMES[c.preset] || name))}</strong>
              <div class="actions actions-tight">
                ${c.server_synced ? `<span class="badge info">${t("已同步工作台", "Synced")}</span>` : ""}
                ${connBadgeFor(c.status)}
              </div>
            </div>
            <div class="subtle mt-xs">${esc(connectorDetail(c))}</div>
            ${renderConnectorCommands(c)}
            ${c.kind === "cli_tool" ? `<div class="actions mt-sm">
              <button class="btn sm" type="button" data-action="refresh-authorization" ${connectorsLoading ? "disabled" : ""}>${t("刷新授权状态", "Refresh Authorization")}</button>
              ${docs ? `<a class="btn sm" href="${esc(docs)}" target="_blank" rel="noopener noreferrer">${t("文档", "Docs")} ↗</a>` : ""}
            </div>` : ""}
          </article>`;
        }).join("")}</div>`
      : `<div class="empty-box mt-sm">${connectorsLoading ? t("正在检测办公工具…", "Checking office tools…") : t("点击「核验本机授权并同步状态」查看本机办公工具。", "Check sign-in and sync status to inspect local tools.")}</div>`;

    return `
        <section class="card">
          <div class="row">
            <div>
              <h2>${t("办公工具", "Office tools")}</h2>
            </div>
            <div class="actions">
              <button type="button" class="btn primary sm" data-action="sync-connectors-status" ${busyKey === "connectors:sync" ? "disabled" : ""}>${busyKey === "connectors:sync" ? t("检测同步中…", "Probing…") : t("核验本机授权并同步状态", "Check sign-in and sync status")}</button>
            </div>
          </div>
          ${connectorsHtml}
        </section>`;
  }

  function renderDiagTab() {
    if (!isTech()) {
      const status = probeLoading ? t("检测中…", "Checking…") : !probeResult ? t("待检测", "Not checked")
        : probeResult.ok ? t("连接正常", "Connected") : t("连接异常", "Connection failed");
      return `<div class="stack-md">
        <section class="card">
          <div class="row">
            <div><h2>${t("工作台连接", "Workspace connection")}</h2><p class="muted">${status}</p></div>
            <button class="btn sm" data-action="run-probe" ${probeLoading ? "disabled" : ""}>${t("重新检测", "Check again")}</button>
          </div>
          ${renderQuota()}
        </section>
        ${renderConnectors()}
      </div>`;
    }
    const sess = state.session || {};
    const gatewayURL = sess.gateway_url || portalLink(sess.portal_url, "/gateway/v1");
    const anthropicURL = state.clients?.anthropic_base_url || gatewayURL.replace(/\/v1$/, "");
    const quota = sess.quota || {};
    const targets = state.skill_targets || [];
    const models = sess.models || [];
    const bridge = state.bridge || {};

    let probeBox = `<p class="muted">${t("点击「测网关连通」对 ", "Click Test Gateway to probe ")}<code class="mono">${esc(gatewayURL)}/models</code>${t(" 发起真实请求测量延迟。", " with your API key.")}</p>`;
    if (probeLoading) {
      probeBox = `<div class="callout">${t("正在测试网关连通性…", "Probing gateway connectivity…")}</div>`;
    } else if (probeResult) {
      if (probeResult.ok) {
        probeBox = `<div class="callout"><strong>${t("连通正常", "Healthy")}</strong> · HTTP ${esc(probeResult.status_code ?? "—")} · ${t("延迟", "Latency")} <strong class="tabular">${esc(fmtLatency(probeResult.latency_ms))}</strong> · ${t("可用模型", "Models")} ${esc(probeResult.models_count ?? "—")}</div>`;
      } else {
        probeBox = `<div class="callout err"><strong>${t("连通异常", "Unreachable")}</strong>${probeResult.status_code ? ` (HTTP ${esc(probeResult.status_code ?? "—")})` : ""} · ${esc(fmtLatency(probeResult.latency_ms))} · ${esc(localizedError(probeResult.error, probeResult.status_code))}</div>`;
      }
    }

    const quotaSummary = quota.unlimited
      ? `${t("不限额（已用 ", "Unlimited (spent ")}${fmtCNY(quota.spent_micro_cny)}${t("）", ")")}`
      : `${t("剩余 ", "Remaining ")}${fmtCNY(quota.remaining_micro_cny)} / ${t("预算 ", "Budget ")}${fmtCNY(quota.budget_micro_cny)}（${t("已用 ", "Spent ")}${fmtCNY(quota.spent_micro_cny)}）`;

    const modelsListHtml = models.length
      ? `<div class="status-list">
          ${models
            .map((m) => {
              const healthy = m.healthy !== false;
              const badge = healthy
                ? `<span class="badge ok">${t("健康可用", "Healthy")}</span>`
                : `<span class="badge warn">${t("冷却中", "Cooldown")}</span>`;
              const sourcePill = m.source_label
                ? `<span class="badge info">${esc(m.source_label)}</span>`
                : m.provider_type
                  ? `<span class="badge neutral">${esc(m.provider_type)}</span>`
                  : "";
              const protoPill = m.protocol ? `<span class="chip">${esc(m.protocol)}</span>` : "";
              return `
            <div class="status-row">
              <div class="status-row-main">
                <div class="status-row-title">
                  <code class="mono">${esc(m.id)}</code>
                  ${m.display_name && m.display_name !== m.id ? `<span>${esc(m.display_name)}</span>` : ""}
                </div>
                <div class="meta-line">${sourcePill}${protoPill}</div>
              </div>
              ${badge}
            </div>`;
            })
            .join("")}
        </div>`
      : `<div class="empty-box mt-sm">${t("当前账号暂无已授权模型", "No authorized models for this account")}</div>`;

    const precheck = lang === "en" ? state.precheck_en || state.platform_os : state.precheck_summary;
    const bridgeBadge = bridge.listening
      ? `<span class="badge ok">${t("运行中", "Listening")}</span>`
      : bridge.enabled === false
        ? `<span class="badge neutral">${t("已禁用", "Disabled")}</span>`
        : `<span class="badge warn">${t("未监听（端口已占用或静态模式）", "Idle / Port busy")}</span>`;

    return `
      <div class="stack-md">
        <section class="card">
          <div class="row">
            <div>
              <h2>${t("网关连通与实时诊断", "Gateway Connectivity & Diagnostics")}</h2>
              <p class="muted">${t("直接调用企业模型网关，实时验证 API Key 与网络延迟。", "Probe the enterprise gateway directly to measure live latency.")}</p>
            </div>
            <div class="actions">
              <button type="button" class="btn primary" data-action="run-probe" ${probeLoading ? "disabled" : ""}>${probeLoading ? t("测速中…", "Probing…") : t("测网关连通", "Test Gateway")}</button>
              <a class="btn" href="${esc(safeWebURL(sess.portal_url))}" target="_blank" rel="noopener noreferrer">${t("打开 Web 工作台 ↗", "Open Web Portal ↗")}</a>
            </div>
          </div>
          <div class="mt-sm">${probeBox}</div>
          <div class="grid-2 mt-md">
            <div class="kv">
              <small>${t("OpenAI 兼容网关地址", "OpenAI-Compatible Gateway")}</small>
              <strong class="mono">${esc(gatewayURL)}</strong>
              <div class="actions mt-xs">
                <button type="button" class="btn sm" data-action="copy-text" data-copy="${esc(gatewayURL)}" data-label="${esc(t("OpenAI 网关地址", "OpenAI Gateway URL"))}">${t("复制地址", "Copy URL")}</button>
              </div>
            </div>
            <div class="kv">
              <small>${t("Anthropic 原生协议地址（Claude Code）", "Anthropic Protocol Endpoint (Claude Code)")}</small>
              <strong class="mono">${esc(anthropicURL)}</strong>
              <div class="actions mt-xs">
                <button type="button" class="btn sm" data-action="copy-text" data-copy="${esc(anthropicURL)}" data-label="${esc(t("Anthropic 网关地址", "Anthropic Gateway URL"))}">${t("复制地址", "Copy URL")}</button>
              </div>
            </div>
          </div>
        </section>

        <section class="card">
          <div class="row">
            <div>
              <h2>${t("已授权模型与渠道来源", "Authorized Models & Channel Provenance")}</h2>
              <p class="muted">${t("实时展示各模型的健康状态与上游官方/本地部署渠道来源。", "Live health status and upstream channel provenance for each model.")}</p>
            </div>
            <span class="badge info tabular">${models.filter((m) => m.healthy !== false).length}/${models.length} ${t("健康", "Healthy")}</span>
          </div>
          ${modelsListHtml}
        </section>

        ${renderConnectors()}

        <section class="card">
          <div class="row">
            <div>
              <h2>${t("Web ↔ 桌面一键安装桥接", "Web ↔ Desktop 1-Click Install Bridge")}</h2>
              <p class="muted">${t("仅监听本机回环地址，供已登录企业 Web 工作台触发一键安装技能到 ~/.codex/skills。", "Loopback-only listener enabling Web Portal 1-click skill installs directly into ~/.codex/skills.")}</p>
            </div>
            ${bridgeBadge}
          </div>
          <div class="grid-2 mt-sm">
            <div class="kv">
              <small>${t("本机桥接地址", "Local Bridge Endpoint")}</small>
              <strong class="mono">${esc(bridge.addr || bridge.url || "—")}</strong>
            </div>
            <div class="kv">
              <small>${t("安全策略", "Security Policy")}</small>
              <strong>${t("仅允许已绑定的工作台来源，安装时验证会话令牌", "Only the paired portal can request an install. Each request requires the session nonce.")}</strong>
            </div>
          </div>
        </section>

        <section class="card">
          <h2>${t("当前账号与凭据", "Account & Credentials")}</h2>
          <div class="grid-2 mt-sm">
            <div class="kv">
              <small>${t("企业与账号", "Organization & Member")}</small>
              <strong>${esc(sess.tenant?.name || "—")} · ${esc(sess.user?.display_name || sess.user?.username || "—")}</strong>
              <div class="subtle mt-xs">${esc(sess.user?.department_name || t("默认部门", "Default Department"))} · ${esc(sess.user?.email || sess.user?.username || "")}</div>
            </div>
            <div class="kv">
              <small>${t("API Key（已脱敏，明文安全存储在系统密钥链）", "API Key (masked; stored in OS keyring)")}</small>
              <strong class="mono">${esc(sess.key_prefix || sess.key?.prefix || "yue_sk_****")}</strong>
              <div class="subtle mt-xs tabular">${esc(sess.key?.name || t("YUE 本地助手", "YUE Desktop Helper"))} · ${esc(quotaSummary)}</div>
            </div>
          </div>
          <div class="actions mt-md">
            <button type="button" class="btn" data-action="refresh-all">${t("重新拉取企业配置", "Refresh Workspace Config")}</button>
            <button type="button" class="btn danger" data-action="logout">${t("退出登录 / 切换账号", "Sign Out / Switch Account")}</button>
            <button type="button" class="btn" data-action="shutdown-app">${t("关闭本地助手", "Quit Helper")}</button>
          </div>
        </section>

        <section class="card">
          <h2>${t("本机路径与环境", "Local Paths & Environment")}</h2>
          <div class="grid-2 mt-sm">
            <div class="kv">
              <small>${t("助手状态目录", "Helper State Directory")}</small>
              <strong class="mono">${esc(state.state_dir || "—")}</strong>
            </div>
            <div class="kv">
              <small>${t("受管技能目录", "Managed Skill Roots")}</small>
              <strong class="mono">${esc(targets.map((x) => x.abs_path).join("  |  ") || "~/.codex/skills | ~/.claude/skills")}</strong>
            </div>
          </div>
          ${renderMacTipDetails(state.platform_os)}
          <details class="mt-sm">
            <summary>${t("查看本机系统环境摘要", "View local system precheck summary")}</summary>
            <pre class="mono">${esc(precheck || "")}</pre>
          </details>
        </section>
      </div>`;
  }

  function renderMacTipDetails(osName) {
    const macCmd = 'xattr -cr "/Applications/YUE Workbench.app" "./YUE Workbench.app"';
    return `
      <details class="mt-sm" ${osName === "darwin" ? "open" : ""}>
        <summary>${t("macOS 首次打开提示「未验证开发者」快速解除", "macOS Gatekeeper quick unblock tip")}</summary>
        <p class="subtle mt-xs mb-xs">${t("若自部署包未经过 Apple 公证，在「终端」执行以下命令即可正常启动：", "If self-hosted build is unsigned, run in Terminal:")}</p>
        <pre class="mono">${esc(macCmd)}</pre>
        <div class="actions mt-xs">
          <button type="button" class="btn sm" data-action="copy-text" data-copy="${esc(macCmd)}" data-label="${esc(t("macOS 放行命令", "macOS command"))}">${t("复制命令", "Copy Command")}</button>
        </div>
      </details>`;
  }

  // =========================================================================
  // Actions and dialogs
  // =========================================================================

  function openModal() {
    modalBackdropEl.classList.add("open");
  }

  function closeModal() {
    modalBackdropEl.classList.remove("open");
    pendingConfirmAction = null;
  }

  function openConfirmModal({ title, message, confirmLabel, danger = false, onConfirm }) {
    pendingConfirmAction = onConfirm;
    modalTitleEl.textContent = title;
    modalBodyEl.innerHTML = `<p class="m-0">${esc(message)}</p>`;
    modalFootEl.innerHTML = `
      <span class="subtle">${t("个人技能会保留", "Personal skills are preserved")}</span>
      <div class="actions">
        <button type="button" class="btn sm" data-action="close-modal">${t("取消", "Cancel")}</button>
        <button type="button" class="btn sm ${danger ? "danger" : "primary"}" data-action="confirm-modal-ok">${esc(confirmLabel)}</button>
      </div>`;
    openModal();
  }

  function selectLocalSkillForUpload(item) {
    if (!item) return;
    uploadDraft = { ...emptyUpload, path: item.path || "" };
    uploadDraft.displayName = skillName(item);
    uploadDraft.summary = skillSummary(item);
    uploadDraft.connectors = Array.isArray(item.required_connectors) ? item.required_connectors.join(", ") : "";
    uploadResult = null;
    renderPreserveScroll();
  }

  async function importOnboardRaw(rawText, label) {
    const content = String(rawText || "").trim();
    if (!content) {
      loginError = t("请先选择 yue-onboard.json 文件或粘贴 yue1:... 接入码", "Choose yue-onboard.json or paste a yue1:... token");
      renderSignIn();
      return;
    }
    try {
      const res = await api("/api/direct/import-onboard", "POST", { content });
      if (res.profile) {
        loginDraft.portal = res.profile.portal_url || loginDraft.portal;
        loginDraft.allowHttp = Boolean(res.profile.allow_http);
      }
      loginDraft.onboardToken = "";
      if (res.state) applyState(res.state);
      loginError = "";
      toast(t("已自动识别企业配置", "Imported organization config"), false, res.profile?.tenant_name || res.profile?.portal_url || label);
      renderSignIn();
    } catch (e) {
      loginError = e;
      toastError(e);
      renderSignIn();
    }
  }

  async function submitPasswordLogin() {
    const portal_url = (document.getElementById("portalUrl")?.value || loginDraft.portal || "").trim();
    const allow_http = Boolean(document.getElementById("allowHttp")?.checked);
    const account = (document.getElementById("loginAccount")?.value || "").trim();
    const password = document.getElementById("loginPassword")?.value || "";
    const code = (document.getElementById("loginCode")?.value || "").trim();
    if (!portal_url) {
      loginError = t("请输入企业工作台地址", "Enter workspace portal URL");
      renderSignIn();
      return;
    }
    if (!account && !code) {
      loginError = t("请输入账号和密码", "Enter account and password");
      renderSignIn();
      return;
    }

    busyKey = "login";
    loginError = "";
    renderSignIn();
    try {
      const res = await api("/api/direct/login", "POST", { portal_url, allow_http, account, password, code });
      loginDraft.password = "";
      loginDraft.code = "";
      applyState(res.state);
      toast((isTech() && lang === "zh" && res.message) || t("登录成功", "Signed in"));
      render();
      void runGatewayProbe(true);
      void loadSkills(true);
      void loadConnectorsStatus(true);
    } catch (e) {
      loginError = e;
      toastError(e);
      renderSignIn();
    } finally {
      busyKey = "";
      if (!state?.logged_in) renderSignIn();
    }
  }

  async function submitKeyConnect() {
    const portal_url = (document.getElementById("portalUrl")?.value || loginDraft.portal || "").trim();
    const allow_http = Boolean(document.getElementById("allowHttp")?.checked);
    const api_key = (document.getElementById("connectApiKey")?.value || "").trim();
    if (!portal_url) {
      loginError = t("请输入企业工作台地址", "Enter workspace portal URL");
      renderSignIn();
      return;
    }
    if (!api_key) {
      loginError = t("请粘贴个人 API Key", "Paste your personal API Key");
      renderSignIn();
      return;
    }

    busyKey = "login";
    loginError = "";
    renderSignIn();
    try {
      const res = await api("/api/direct/connect-key", "POST", { portal_url, allow_http, api_key });
      loginDraft.apiKey = "";
      applyState(res.state);
      toast((isTech() && lang === "zh" && res.message) || t("API Key 直连成功", "Connected via API Key"));
      render();
      void runGatewayProbe(true);
      void loadSkills(true);
      void loadConnectorsStatus(true);
    } catch (e) {
      loginError = e;
      toastError(e);
      renderSignIn();
    } finally {
      busyKey = "";
      if (!state?.logged_in) renderSignIn();
    }
  }

  async function syncClients(ids, keyName) {
    if (ids.length === 0) {
      toast(t("请先勾选至少一个本地客户端", "Select at least one local client"), true);
      return;
    }
    busyKey = keyName;
    renderPreserveScroll();
    try {
      const res = await api("/api/direct/clients/sync", "POST", {
        clients: ids,
        model: selectedModel,
        include_mcp: includeMCP,
      });
      if (res.overview) state.clients = res.overview;
      if (state.session) {
        state.session.selected_model = selectedModel;
        state.session.include_mcp = includeMCP;
      }
      void loadSkills(true);
      toast((isTech() && lang === "zh" && res.message) || t("配置同步完成", "Client sync complete"));
    } catch (e) {
      toastError(e);
    } finally {
      busyKey = "";
      renderPreserveScroll();
    }
  }

  async function restoreSingleClient(clientId) {
    busyKey = "restore:" + clientId;
    renderPreserveScroll();
    try {
      const res = await api("/api/direct/clients/restore", "POST", { client_id: clientId });
      if (res.overview) state.clients = res.overview;
      void loadSkills(true);
      toast((isTech() && lang === "zh" && res.message) || t("已还原原始备份", "Restored original backup"));
    } catch (e) {
      toastError(e);
    } finally {
      busyKey = "";
      renderPreserveScroll();
    }
  }

  async function saveStdioEnv() {
    const env = {};
    for (const [slug, kv] of Object.entries(stdioDraft)) {
      env[slug] = {};
      for (const [k, v] of Object.entries(kv || {})) {
        const trimmed = String(v || "").trim();
        if (trimmed) env[slug][k] = trimmed;
      }
    }
    try {
      const res = await api("/api/connector-env", "POST", { connector_env: env });
      stdioDraft = {};
      applyState(await api("/api/state"));
      renderPreserveScroll();
      toast((isTech() && lang === "zh" && res.message) || t("已保存本地 MCP 环境变量", "Saved local MCP env vars"));
    } catch (e) {
      toastError(e);
    }
  }

  async function openClientPreview(clientId, includeKey = false) {
    previewState.clientId = clientId;
    previewState.includeKey = includeKey;
    try {
      const q = new URLSearchParams({
        model: selectedModel || "",
        include_mcp: includeMCP ? "1" : "0",
        include_key: includeKey ? "1" : "0",
      });
      const data = await api("/api/direct/clients/preview?" + q.toString(), "GET");
      if (!isTech()) return;
      previewState.data = data;
      const prof = data.clients?.[clientId];
      if (!prof) {
        toast(t("未找到该客户端的预览配置", "Preview config not found"), true);
        return;
      }

      const guides = {
        codex: "Merge gateway and MCP settings into config.toml. Skills go into the Codex skills directory.",
        claude_code: "Merge the Anthropic gateway into settings.json, MCP servers into ~/.claude.json and skills into ~/.claude/skills.",
        cursor: "Sync MCP servers, skills and rules. In Cursor Settings → Models, enter the gateway base URL and API key.",
        qwen_code: "Merge gateway credentials and MCP servers into settings.json. Skills go into ~/.qwen/skills.",
        gemini_cli: "Merge the gateway environment and MCP servers into settings.json. Skills go into ~/.gemini/skills.",
        opencode: "Merge the gateway provider, authorized models and MCP servers into opencode.json.",
        cherry_studio: "Import the JSON profile into Cherry Studio. Use the provider URL and API key for the model service and import MCP servers from JSON.",
      };
      modalTitleEl.textContent = `${prof.title} · ${t("配置预览", "Config Preview")}`;
      let bodyHtml = `
        <div class="kv mb-sm">
          <small>${t("写入路径", "Config Path")}</small>
          <strong class="mono">${esc(prof.config_path)}</strong>
        </div>
        ${prof.guide ? `<p class="muted mb-sm">${esc(t(prof.guide, guides[clientId]))}</p>` : ""}
        <pre class="mono">${esc(prof.config_snippet || "")}</pre>`;
      if (clientId === "claude_code" && prof.mcp_snippet) {
        bodyHtml += `<p class="muted mt-sm mb-xs">${t("MCP 配置（", "MCP Config (")}<code class="mono">~/.claude.json</code>${t("）：", "):")}</p><pre class="mono">${esc(prof.mcp_snippet)}</pre>`;
      }
      modalBodyEl.innerHTML = bodyHtml;

      const isCherry = clientId === "cherry_studio";
      modalFootEl.innerHTML = `
        <label class="check-row">
          <input type="checkbox" data-action="toggle-preview-key" data-id="${esc(clientId)}" ${includeKey ? "checked" : ""}>
          <span>${t("显示完整 API Key（默认脱敏）", "Show full API Key (masked by default)")}</span>
        </label>
        <div class="actions">
          <button type="button" class="btn sm" data-action="copy-preview-snippet">${t("复制配置", "Copy Config")}</button>
          ${isCherry ? `<button type="button" class="btn sm soft" data-action="download-preview-json">${t("下载 JSON", "Download JSON")}</button>` : ""}
          <button type="button" class="btn sm primary" data-action="sync-from-preview" data-id="${esc(clientId)}">${isCherry ? t("写入本地导出文件", "Write Export File") : t("立即写入本机", "Sync to Machine")}</button>
        </div>`;
      openModal();
    } catch (e) {
      toastError(e);
    }
  }

  async function installSkill(skillId) {
    const targets = Array.from(selectedSkillTargets);
    if (targets.length === 0) {
      toast(t("请先勾选至少一个安装目标目录", "Select at least one skill target"), true);
      return;
    }
    busyKey = "skill:" + skillId;
    renderPreserveScroll();
    try {
      const res = await api("/api/direct/skills/install", "POST", { skill_id: skillId, targets });
      if (res.skills) skillsCache = res.skills;
      if (skillSubTab === "installed") void loadLocalSkills(true);
      if (res.result?.conflicts?.length) {
        delete recentInstalled[skillId];
        toast(t("已保留本地修改，请选择如何处理", "Your edits are safe. Choose how to resolve the conflict."));
        applyState(await api("/api/state"));
      } else {
        recentInstalled[skillId] = { targets: res.result?.targets || targets };
        toast((isTech() && lang === "zh" && res.message) || t("技能安装成功", "Skill installed"));
      }
    } catch (e) {
      toastError(e);
    } finally {
      busyKey = "";
      renderPreserveScroll();
    }
  }

  async function syncAllSkills() {
    const targets = Array.from(selectedSkillTargets);
    if (targets.length === 0) {
      toast(t("请先勾选至少一个安装目标目录", "Select at least one skill target"), true);
      return;
    }
    busyKey = "skills:all";
    renderPreserveScroll();
    try {
      const res = await api("/api/direct/skills/sync-all", "POST", { targets });
      if (res.skills) skillsCache = res.skills;
      if (skillSubTab === "installed") void loadLocalSkills(true);
      const summary = res.summary || {};
      if (summary.failed || summary.errors?.length) {
        toast(t("部分技能同步失败，请查看同步提示", "Some skills failed to sync. Check the sync details."));
      } else if (summary.conflicts?.length) {
        toast(t("已保留本地修改，请选择如何处理", "Your edits are safe. Choose how to resolve the conflict."));
      } else {
        toast((isTech() && lang === "zh" && res.message) || t("技能同步完成", "Defaults and installed skills synced"));
      }
    } catch (e) {
      toastError(e);
    } finally {
      await api("/api/state").then(applyState).catch((e) => toastError(e));
      busyKey = "";
      renderPreserveScroll();
    }
  }

  async function removeSkill(slug) {
    busyKey = "remove:" + slug;
    renderPreserveScroll();
    try {
      const res = await api("/api/direct/skills/remove", "POST", { slug, targets: [] });
      if (res.skills) skillsCache = res.skills;
      for (const sk of skillsCache || []) if (sk.slug === slug) delete recentInstalled[sk.id];
      if (state.conflicts?.some((item) => item.slug === slug)) applyState(await api("/api/state"));
      if (skillSubTab === "installed") void loadLocalSkills(true);
      toast((isTech() && lang === "zh" && res.message) || t("已卸载团队技能", "Skill uninstalled"));
    } catch (e) {
      toastError(e);
    } finally {
      busyKey = "";
      renderPreserveScroll();
    }
  }

  async function pushLocalSkill() {
    const path = uploadDraft.path.trim();
    if (!path) {
      toast(t("请先选择本地技能目录", "Select a local skill folder first"), true);
      return;
    }
    busyKey = "skills:push";
    uploadResult = null;
    renderPreserveScroll();
    try {
      const connectors = uploadDraft.connectors
        .split(",")
        .map((s) => s.trim())
        .filter(Boolean);
      const res = await api("/api/skills/push", "POST", {
        path,
        display_name: uploadDraft.displayName.trim(),
        summary: uploadDraft.summary.trim(),
        scenario: uploadDraft.scenario.trim(),
        connectors,
        is_default: Boolean(uploadDraft.isDefault),
      });
      uploadResult = { ...res, ok: true };
      uploadDraft = { ...emptyUpload };
      if (res.skills) skillsCache = res.skills;
      toast((isTech() && lang === "zh" && res.message) || t("技能已上传到技能中心", "Skill uploaded to Skill Center"));
    } catch (e) {
      const findings = e.payload?.findings || e.payload?.details?.findings || [];
      uploadResult = { ok: false, error: e, findings };
      if (findings.length) {
        toastError({ ...e, hint: uploadRejectionHint(e.hint), message: t("上传已被安全扫描拦截，请查看下方原因", "Upload blocked. Review the findings below.") });
      } else toastError(e);
    } finally {
      busyKey = "";
      renderPreserveScroll();
      document.getElementById("uploadResult")?.scrollIntoView({ block: "nearest" });
    }
  }

  function viewSkillDoc(skillId) {
    const sk = (skillsCache || []).find((s) => s.id === skillId);
    if (!sk) return;
    if (!isTech()) {
      modalTitleEl.textContent = skillName(sk);
      modalBodyEl.innerHTML = `<p>${esc(skillSummary(sk) || t("暂无简介", "No summary yet"))}</p>
        <ol>${(sk.steps_preview || []).map((step) => `<li>${esc(humanText(step))}</li>`).join("")}</ol>`;
      modalFootEl.innerHTML = `<button class="btn primary" data-action="install-from-doc" data-id="${esc(sk.id)}">${t("一键安装", "Install")}</button>`;
      openModal();
      return;
    }
    currentDocSkill = sk;
    const title = skillName(sk);
    modalTitleEl.textContent = `${title} (v${sk.version}) · SKILL.md`;
    const md = sk.skill_md || t("（该技能包暂未提供 SKILL.md 文本预览）", "(SKILL.md preview unavailable)");
    const files = sk.files || [];
    modalBodyEl.innerHTML = `
      ${developerDetails(`<div class="meta-line mb-sm">
        <code class="mono">${esc(sk.slug)}</code>
        <span class="badge neutral">v${esc(sk.version)}</span>
        ${isTech() && sk.has_openai_yaml ? `<span class="badge info">agents/openai.yaml</span>` : ""}
        ${isTech() && sk.has_scripts ? `<span class="badge info">${t("含可执行脚本", "Includes scripts")}</span>` : ""}
        ${sk.sha256 ? `<span class="subtle">SHA-256: <code class="mono">${esc(sk.sha256.slice(0, 16))}…</code></span>` : ""}
      </div>
      ${files.length ? `<div class="chips mb-sm">${files.map((f) => `<span class="chip">${esc(f)}</span>`).join("")}</div>` : ""}`)}
      <pre class="mono">${esc(md)}</pre>`;
    modalFootEl.innerHTML = `
      <span class="subtle">${t("文件数：", "Files: ")}${files.length}</span>
      <div class="actions">
        <button type="button" class="btn sm" data-action="copy-current-skill-doc">${t("复制文档", "Copy SKILL.md")}</button>
        <button type="button" class="btn sm primary" data-action="install-from-doc" data-id="${esc(sk.id)}">${t("一键安装到已选目录", "Install to Selected")}</button>
      </div>`;
    openModal();
  }

  async function performLogout() {
    stopLiveStatePoll();
    try {
      const res = await api("/api/direct/logout", "POST", {});
      applyState(res.state);
      activeTab = "clients";
      pairing = false;
      stdioDraft = {};
      skillSubTab = "browse";
      loginError = "";
      toast(t("已退出登录", "Signed out"));
      render();
    } catch (e) {
      if (state?.logged_in) syncLiveStatePoll();
      toastError(e);
    }
  }

  async function shutdownApp() {
    stopLiveStatePoll();
    stopPair();
    officeJobs.clear();
    try {
      await api("/api/quit", "POST", {});
    } catch (_) {
      // ignore disconnect error
    }
    appEl.innerHTML = `<section class="card"><h2>${t("YUE 本地助手已关闭", "YUE Desktop Helper Closed")}</h2><p class="muted">${t("可以安全关闭此页面。需要调整客户端配置或更新企业技能时，重新打开应用即可。", "You can safely close this browser tab.")}</p></section>`;
    hdrRightEl.innerHTML = "";
  }

  async function refreshAll() {
    try {
      applyState(await api("/api/state"));
      renderPreserveScroll();
    } catch (e) {
      toastError(e);
      return;
    }
    if (!state.logged_in) return;
    await refreshBootstrapAndProbe(false);
    await loadSkills(true);
    if (skillSubTab !== "browse") await loadLocalSkills(true);
    await loadConnectorsStatus(true);
  }

  // =========================================================================
  // Delegated Event Listeners (Strict CSP: zero inline event attributes)
  // =========================================================================

  document.addEventListener("visibilitychange", () => {
    if (document.visibilityState === "visible" && state?.logged_in) void refreshLiveState({ throttleMs: 2000 });
  });

  document.addEventListener("click", (ev) => {
    const el = ev.target.closest("[data-action]");
    const action = el?.dataset.action;
    if (menuOpen && action !== "toggle-more" && (action || !ev.target.closest(".more-wrap"))) setMenuOpen(false);
    if (!action) return;
    // Only explicit user actions dismiss a previous failure. Background refreshes share the same loaders.
    if (errorToast && [
      "refresh-all", "run-probe", "reload-skills", "scan-local-skills", "refresh-authorization",
      "sync-connectors-status", "sync-selected-clients", "sync-client", "sync-from-preview", "restore-client",
      "save-stdio-env", "install-skill", "install-from-doc", "sync-all-skills", "office-cli-setup",
      "pair-start", "oidc-pair", "import-onboard-token", "resolve-conflict", "fork-local"
    ].includes(action)) clearErrorToast();

    switch (action) {
      case "toggle-view-mode":
        void toggleViewMode();
        break;
      case "toggle-more":
        setMenuOpen(!menuOpen);
        break;
      case "dismiss-toast":
        clearErrorToast();
        break;
      case "dismiss-uri-action":
        dismissedURIActionKey = uriActionKey(state?.uri_action);
        if (state) state.uri_action = null;
        renderPreserveScroll();
        void api("/api/uri-action/dismiss", "POST", {}).catch(() => {});
        break;
      case "close-modal-backdrop":
        if (ev.target === modalBackdropEl) closeModal();
        break;
      case "close-modal":
        closeModal();
        break;
      case "confirm-modal-ok": {
        const fn = pendingConfirmAction;
        closeModal();
        if (typeof fn === "function") void fn();
        break;
      }
      case "toggle-theme":
        applyTheme(theme === "dark" ? "light" : "dark");
        renderHeader();
        break;
      case "toggle-lang":
        loginError = "";
        lang = lang === "en" ? "zh" : "en";
        savePref("yue_gui_lang", lang);
        renderToast();
        renderPreserveScroll();
        break;
      case "shutdown-app":
        void shutdownApp();
        break;
      case "refresh-all":
        void refreshAll();
        break;
      case "run-probe":
        void runGatewayProbe(false);
        break;
      case "logout":
        openConfirmModal({
          title: t("确认退出登录", "Sign Out"),
          message: t(
            "确认退出当前账号？退出后可重新登录或切换其他账号，已写入的本地客户端配置不受影响。",
            "Sign out of the current account? Local client configs already synced will not be removed."
          ),
          confirmLabel: t("确认退出", "Sign Out"),
          danger: true,
          onConfirm: performLogout,
        });
        break;
      case "pair-start":
        ev.preventDefault();
        void startPair();
        break;
      case "cancel-pair":
        stopPair();
        renderSignIn();
        break;
      case "other-login":
        ev.preventDefault();
        otherLoginOpen[viewMode] = el.parentElement.open = !el.parentElement.open;
        break;
      case "oidc-pair":
        loginDraft.portal = document.getElementById("portalUrl").value.trim();
        browserSSO();
        break;
      case "switch-auth-tab":
        clearErrorToast();
        authTab = el.getAttribute("data-tab") || "password";
        loginError = "";
        renderSignIn();
        break;
      case "trigger-onboard-file": {
        const fi = document.getElementById("onboardFile");
        if (fi) fi.click();
        break;
      }
      case "import-onboard-token": {
        const raw = document.getElementById("onboardTokenInput")?.value || loginDraft.onboardToken || "";
        void importOnboardRaw(raw, "yue1 token");
        break;
      }
      case "uri-action-open-skills":
      case "goto-tab": {
        clearErrorToast();
        const fromNotice = action === "uri-action-open-skills";
        if (fromNotice) skillSubTab = state?.uri_action?.status === "conflict" ? "installed" : "browse";
        const tab = fromNotice ? "skills" : el.getAttribute("data-tab") || "clients";
        activeTab = tab;
        render();
        if (tab === "skills" || tab === "clients") void refreshLiveState();
        if (tab === "skills" && skillsCache === null && !skillsLoading) {
          void loadSkills(false);
        }
        if (tab === "skills" && skillSubTab !== "browse" && localSkillsCache === null && !localSkillsLoading) {
          void loadLocalSkills(true);
        }
        if (tab === "diag") {
          if (probeResult === null && !probeLoading) void runGatewayProbe(true);
          if (connectorsStatus === null && !connectorsLoading) void loadConnectorsStatus(true);
        }
        break;
      }
      case "select-all-clients": {
        const list = orderedClients();
        const allSelected = list.every((c) => selectedClients.has(c.id));
        selectedClients = new Set(allSelected ? [] : list.map((c) => c.id));
        updateClientSelectionDOM();
        break;
      }
      case "sync-selected-clients":
        void syncClients(Array.from(selectedClients), "sync:selected");
        break;
      case "sync-client": {
        const id = el.getAttribute("data-id");
        if (id) void syncClients([id], "sync:" + id);
        break;
      }
      case "restore-client": {
        const id = el.getAttribute("data-id");
        if (id) void restoreSingleClient(id);
        break;
      }
      case "preview-client": {
        const id = el.getAttribute("data-id");
        if (id) void openClientPreview(id, false);
        break;
      }
      case "save-stdio-env":
        void saveStdioEnv();
        break;
      case "copy-preview-snippet": {
        const prof = previewState.data?.clients?.[previewState.clientId];
        if (prof?.config_snippet) void copyText(prof.config_snippet, prof.title + t(" 配置", " config"));
        break;
      }
      case "download-preview-json": {
        const prof = previewState.data?.clients?.[previewState.clientId];
        if (prof?.config_snippet) downloadJSON("YUE-CherryStudio-Profile.json", prof.config_snippet);
        break;
      }
      case "sync-from-preview": {
        const id = el.getAttribute("data-id");
        closeModal();
        if (id) void syncClients([id], "sync:" + id);
        break;
      }
      case "set-skill-subtab": {
        clearErrorToast();
        const sub = el.getAttribute("data-subtab") || "browse";
        skillSubTab = sub;
        renderPreserveScroll();
        if (sub !== "browse" && !localSkillsLoading) {
          void loadLocalSkills(false);
        }
        break;
      }
      case "reload-skills":
        void loadSkills(false);
        if (skillSubTab !== "browse") void loadLocalSkills();
        break;
      case "sync-all-skills":
        void syncAllSkills();
        break;
      case "install-skill": {
        const id = el.getAttribute("data-id");
        if (id) void installSkill(id);
        break;
      }
      case "view-skill-doc": {
        const id = el.getAttribute("data-id");
        if (id) viewSkillDoc(id);
        break;
      }
      case "copy-current-skill-doc":
        if (currentDocSkill) void copyText(currentDocSkill.skill_md || "", " SKILL.md");
        break;
      case "install-from-doc": {
        const id = el.getAttribute("data-id");
        closeModal();
        if (id) void installSkill(id);
        break;
      }
      case "confirm-remove-skill": {
        const slug = el.getAttribute("data-slug") || "";
        const title = el.getAttribute("data-title") || slug;
        openConfirmModal({
          title: t("确认卸载团队技能", "Uninstall team skill"),
          message: t(
            `确认卸载「${title}」？只会移除团队同步版，并自动还原备份的个人技能。`,
            `Uninstall "${title}"? Your backed-up personal skills will be restored automatically.`
          ),
          confirmLabel: t("确认卸载", "Uninstall"),
          danger: true,
          onConfirm: () => removeSkill(slug),
        });
        break;
      }
      case "scan-local-skills":
        void loadLocalSkills(false);
        break;
      case "resolve-conflict":
      case "fork-local":
        void changeLocalSkill(el.dataset);
        break;
      case "upload-local":
      case "select-local-skill": {
        const found = localSkillsCache?.[Number(el.dataset.index)];
        if (action === "upload-local") skillSubTab = "upload";
        if (found) {
          selectLocalSkillForUpload(found);
          document.getElementById("uploadForm")?.scrollIntoView({ block: "nearest" });
        }
        break;
      }
      case "append-upload-connector": {
        const conn = el.getAttribute("data-connector") || "";
        if (!conn) break;
        const parts = uploadDraft.connectors
          .split(",")
          .map((s) => s.trim())
          .filter(Boolean);
        if (!parts.includes(conn)) {
          parts.push(conn);
          uploadDraft.connectors = parts.join(", ");
          renderPreserveScroll();
        }
        break;
      }
      case "office-cli-setup":
        void setupOffice(el.dataset.preset);
        break;
      case "show-office-commands":
        if (!isTech()) void toggleViewMode();
        break;
      case "refresh-authorization":
        void loadConnectorsStatus(false);
        break;
      case "sync-connectors-status":
        void syncConnectorsStatus();
        break;
      case "copy-text": {
        const text = el.getAttribute("data-copy") || "";
        const label = el.getAttribute("data-label") || "";
        if (text) void copyText(text, label);
        break;
      }
      default:
        break;
    }
  });

  document.addEventListener("change", (ev) => {
    const el = ev.target;
    if (!el || !el.getAttribute) return;
    const action = el.getAttribute("data-action");
    if (!action) return;

    switch (action) {
      case "toggle-allow-http":
        loginDraft.allowHttp = Boolean(el.checked);
        break;
      case "onboard-file-change": {
        const file = el.files?.[0];
        if (file) {
          void file.text().then((txt) => importOnboardRaw(txt, file.name));
        }
        break;
      }
      case "select-model":
        selectedModel = el.value;
        break;
      case "toggle-include-mcp":
        includeMCP = Boolean(el.checked);
        renderPreserveScroll();
        break;
      case "toggle-client": {
        const id = el.getAttribute("data-id");
        if (!id) break;
        if (el.checked) selectedClients.add(id);
        else selectedClients.delete(id);
        updateClientSelectionDOM();
        break;
      }
      case "toggle-preview-key": {
        const id = el.getAttribute("data-id");
        if (id) void openClientPreview(id, Boolean(el.checked));
        break;
      }
      case "toggle-skill-target": {
        const target = el.getAttribute("data-target");
        if (!target) break;
        if (el.checked) selectedSkillTargets.add(target);
        else selectedSkillTargets.delete(target);
        const syncBtn = document.getElementById("syncAllSkillsBtn");
        if (syncBtn) syncBtn.disabled = Boolean(busyKey) || selectedSkillTargets.size === 0;
        const box = document.getElementById("skillsListContainer");
        if (box) box.innerHTML = renderSkillsGridHtml();
        break;
      }
      case "toggle-upload-default":
        uploadDraft.isDefault = Boolean(el.checked);
        break;
      default:
        break;
    }
  });

  document.addEventListener("input", (ev) => {
    const el = ev.target;
    if (!el || !el.getAttribute) return;

    const field = el.getAttribute("data-field");
    if (field && Object.prototype.hasOwnProperty.call(loginDraft, field)) {
      loginDraft[field] = el.value;
      if (field === "portal" && state.discovered?.portal_url) {
        document.querySelector('[data-action="pair-start"]').textContent = pairLabel();
      }
      return;
    }

    const uploadField = el.getAttribute("data-upload-field");
    if (uploadField && Object.prototype.hasOwnProperty.call(uploadDraft, uploadField)) {
      uploadDraft[uploadField] = el.value;
      if (uploadField === "path") {
        const submitBtn = el.closest("form")?.querySelector('button[type="submit"]');
        if (submitBtn && busyKey !== "skills:push") {
          submitBtn.disabled = !uploadDraft.path.trim();
        }
      }
      return;
    }

    const action = el.getAttribute("data-action");
    if (action === "stdio-env-input") {
      const slug = el.getAttribute("data-conn-slug");
      const key = el.getAttribute("data-env-key");
      if (slug && key) {
        if (!stdioDraft[slug]) stdioDraft[slug] = {};
        stdioDraft[slug][key] = el.value;
      }
      return;
    }

    if (action === "skill-search") {
      skillSearch = el.value;
      const box = document.getElementById("skillsListContainer");
      if (box) box.innerHTML = renderSkillsGridHtml();
    }
  });

  document.addEventListener("submit", (ev) => {
    const form = ev.target.closest("form[data-action]");
    if (!form) return;
    ev.preventDefault();
    if (errorToast) clearErrorToast();
    const action = form.getAttribute("data-action");
    if (action === "submit-pair") void startPair();
    else if (action === "submit-password-login") void submitPasswordLogin();
    else if (action === "submit-key-connect") void submitKeyConnect();
    else if (action === "submit-skill-push") void pushLocalSkill();
  });

  document.addEventListener("dragover", (ev) => {
    const dz = ev.target.closest("#onboardDrop");
    if (!dz) return;
    ev.preventDefault();
    dz.classList.add("over");
  });

  document.addEventListener("dragleave", (ev) => {
    const dz = ev.target.closest("#onboardDrop");
    if (!dz) return;
    if (ev.relatedTarget && dz.contains(ev.relatedTarget)) return;
    dz.classList.remove("over");
  });

  document.addEventListener("drop", (ev) => {
    const dz = ev.target.closest("#onboardDrop");
    if (!dz) return;
    ev.preventDefault();
    dz.classList.remove("over");
    const file = ev.dataTransfer?.files?.[0];
    if (file) {
      void file.text().then((txt) => importOnboardRaw(txt, file.name));
    }
  });

  document.addEventListener("keydown", (ev) => {
    if (ev.key !== "Escape") return;
    if (menuOpen) {
      setMenuOpen(false);
      document.querySelector('[data-action="toggle-more"]')?.focus();
    } else closeModal();
  });

  initLoad().catch((e) => {
    renderHeader();
    toastError(e);
    appEl.innerHTML = `<section class="card"><div class="callout err">${t("无法连接 YUE 本地助手：", "Cannot connect to YUE Desktop Helper: ")}${errorHtml(e)}</div></section>`;
  });
})();
