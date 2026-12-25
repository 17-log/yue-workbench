"use strict";

/*
 * YUE AI Workbench — Browser Streaming Chat Playground (#playground)
 * Uses personal API key (yue_sk_...) against /gateway/v1/chat/completions with SSE streaming.
 * Incremental per-message DOM updates during SSE (preserves selection & open reasoning blocks).
 * Zero server-side prompt persistence; strict CSP & XSS-safe Markdown/code renderer.
 */

let playgroundAbortController = null;
let playgroundCodeSnippets = [];

function getPlaygroundStarters() {
  return [
    {title: L("起草客户回信", "Reply to a customer"), prompt: L("客户希望提前一周收货。请写一封简短的回信，说明我们正在核查库存，明天下午三点前确认交期。", "A customer needs delivery a week early. Draft a short reply saying we are checking stock and will confirm by 3 pm tomorrow.")},
    {title: L("提炼周报要点", "Summarize a sales update"), prompt: L("把以下销售进展整理成成果、风险和下周计划。本周新增客户 12 家，两笔大单待签约，下周跟进试用反馈。", "Organize this update into results, risks and next steps. We added 12 customers, two large deals await signatures, and we will follow up on trial feedback next week.")},
    {title: L("优化 SQL 分页", "Optimize SQL pagination"), prompt: L("为 PostgreSQL 订单表设计基于时间与 ID 的分页查询，解释如何建立联合索引并验证执行计划。", "Design a time and ID based pagination query for a PostgreSQL orders table. Explain the composite index and how to check the query plan.")},
    {title: L("设计接口测试", "Test an API"), prompt: L("给一个支持幂等重试的订单创建接口设计测试用例，覆盖超时、并发和重复提交。", "Design tests for an idempotent order creation API covering timeouts, concurrent requests and duplicate submissions.")}
  ];
}

function playgroundDefaultPrompt() {
  return L("你是专业高效的 AI 办公与研发助手。回答请准确、结构清晰、重点突出。", "You help with business and engineering tasks. Be accurate, clear and concise.");
}

function playgroundStorageKey() {
  if (!state.me) return "yue-playground-session/anon";
  return `yue-playground-session/${state.me.tenant_id}/${state.me.member_id}`;
}

function getPlaygroundSession() {
  const key = playgroundStorageKey();
  if (state.playground && state.playground._key === key) return state.playground;
  let saved = null;
  try {
    saved = JSON.parse(sessionStorage.getItem(key) || "null");
  } catch {}
  state.playground = {
    _key: key,
    model: saved?.model || "",
    activeSkillName: saved?.activeSkillName || "",
    activeSkillVersionId: saved?.activeSkillVersionId || "",
    activeSkillSlug: saved?.activeSkillSlug || "",
    activeSkillNeedsTools: Boolean(saved?.activeSkillNeedsTools),
    activeSkillConnectors: saved?.activeSkillConnectors || [],
    draftPrompt: saved?.draftPrompt || "",
    systemPrompt: saved?.systemPrompt ?? playgroundDefaultPrompt(),
    messages: Array.isArray(saved?.messages) ? saved.messages : [],
    totalCostMicro: Number(saved?.totalCostMicro || 0),
    totalInputTokens: Number(saved?.totalInputTokens || 0),
    totalOutputTokens: Number(saved?.totalOutputTokens || 0),
    streaming: false
  };
  return state.playground;
}

function persistPlaygroundSession() {
  const pg = getPlaygroundSession();
  try {
    sessionStorage.setItem(pg._key, JSON.stringify({
      model: pg.model,
      activeSkillName: pg.activeSkillName,
      activeSkillVersionId: pg.activeSkillVersionId,
      activeSkillSlug: pg.activeSkillSlug,
      activeSkillNeedsTools: pg.activeSkillNeedsTools,
      activeSkillConnectors: pg.activeSkillConnectors,
      draftPrompt: pg.draftPrompt,
      systemPrompt: !pg.activeSkillName && pg.systemPrompt === playgroundDefaultPrompt() ? null : pg.systemPrompt,
      messages: pg.messages.slice(-40),
      totalCostMicro: pg.totalCostMicro,
      totalInputTokens: pg.totalInputTokens,
      totalOutputTokens: pg.totalOutputTokens
    }));
  } catch {}
}

function launchSkillInPlayground(skill, skillMD = "") {
  const pg = getPlaygroundSession();
  const displayName = skill?.display_name || skill?.name || (isTech() && skill?.slug) || L("技能", "Skill");
  const steps = Array.isArray(skill?.steps_preview) ? skill.steps_preview : [];
  const promptBody = String(skillMD || "").trim() || (
    `${L("你正在执行名为「", "Simulate the workflow “")}${displayName}${L("」的工作方法。", "”.")}\n` +
    (skill?.summary ? `${L("目标：", "Goal · ")}${skill.summary}\n` : "") +
    (steps.length ? `${L("步骤：", "Steps")}\n${steps.map((s, i) => `${i + 1}. ${s}`).join("\n")}\n` : "")
  );
  pg.activeSkillName = displayName;
  pg.activeSkillVersionId = skill?.skill_version_id || skill?.latest_version_id || skill?.id || "";
  pg.activeSkillSlug = skill?.slug || "";
  pg.activeSkillConnectors = skill?.required_connectors || [];
  pg.activeSkillNeedsTools = Boolean((skill?.required_connectors?.length > 0) || skillHasScripts(skill));
  pg.systemPrompt = promptBody.slice(0, 3800);
  pg.draftPrompt = `${L("用「", "Use the “")}${displayName}${L("」这个技能，请基于一组典型样例数据帮我跑通演示，并按规范输出结果。", "” skill with representative sample data and follow its output format.")}`;
  persistPlaygroundSession();
  if (dialog.open) dialog.close();
  location.hash = "#playground";
}

function formatInlineMarkdownSafe(escapedLine) {
  return escapedLine
    .replace(/`([^`]+)`/g, '<code class="pg-inline-code">$1</code>')
    .replace(/\*\*([^*]+)\*\*/g, "<strong>$1</strong>");
}

function renderPlaygroundMarkdown(rawText, allowCopy = true) {
  const source = String(rawText || "");
  if (!source) return "";
  const blocks = [];
  const withPlaceholders = source.replace(/```([a-zA-Z0-9_+-]*)\n?([\s\S]*?)```/g, (_, lang, code) => {
    const idx = playgroundCodeSnippets.length;
    const cleanCode = code.replace(/\n$/, "");
    playgroundCodeSnippets.push(cleanCode);
    const blockIdx = blocks.length;
    const copyBtn = allowCopy ? button(L("复制代码", "Copy code"), "playground-copy-code", String(idx), "sm") : "";
    blocks.push(`<div class="pg-code-block">
      <div class="pg-code-head"><span class="mono">${e(lang || "text")}</span>${copyBtn}</div>
      <pre class="pg-pre"><code class="mono">${e(cleanCode)}</code></pre>
    </div>`);
    return `\u0000CODEBLOCK_${blockIdx}\u0000`;
  });

  const lines = withPlaceholders.split("\n");
  const out = [];
  let inList = false;

  for (const line of lines) {
    const codeMatch = line.match(/^\u0000CODEBLOCK_(\d+)\u0000$/);
    if (codeMatch) {
      if (inList) { out.push("</ul>"); inList = false; }
      out.push(blocks[Number(codeMatch[1])]);
      continue;
    }
    const trimmed = line.trim();
    if (!trimmed) {
      if (inList) { out.push("</ul>"); inList = false; }
      continue;
    }
    const escLine = e(line);
    if (/^###\s+/.test(trimmed)) {
      if (inList) { out.push("</ul>"); inList = false; }
      out.push(`<h4>${formatInlineMarkdownSafe(e(trimmed.replace(/^###\s+/, "")))}</h4>`);
    } else if (/^##\s+/.test(trimmed)) {
      if (inList) { out.push("</ul>"); inList = false; }
      out.push(`<h3>${formatInlineMarkdownSafe(e(trimmed.replace(/^##\s+/, "")))}</h3>`);
    } else if (/^#\s+/.test(trimmed)) {
      if (inList) { out.push("</ul>"); inList = false; }
      out.push(`<h3>${formatInlineMarkdownSafe(e(trimmed.replace(/^#\s+/, "")))}</h3>`);
    } else if (/^[-*]\s+/.test(trimmed) || /^\d+\.\s+/.test(trimmed)) {
      if (!inList) { out.push('<ul class="pg-list">'); inList = true; }
      out.push(`<li>${formatInlineMarkdownSafe(e(trimmed.replace(/^([-*]|\d+\.)\s+/, "")))}</li>`);
    } else if (/^&gt;\s?/.test(escLine.trim())) {
      if (inList) { out.push("</ul>"); inList = false; }
      out.push(`<blockquote class="pg-quote">${formatInlineMarkdownSafe(escLine.trim().replace(/^&gt;\s?/, ""))}</blockquote>`);
    } else {
      if (inList) { out.push("</ul>"); inList = false; }
      out.push(`<p>${formatInlineMarkdownSafe(escLine)}</p>`);
    }
  }
  if (inList) out.push("</ul>");
  return out.join("");
}

function estimateCostMicro(modelObj, usage) {
  if (!usage) return 0;
  const p = modelObj?.current_price || {};
  const inRate = Number(p.input_uncached || 0);
  const cacheRate = Number(p.input_cached ?? inRate);
  const outRate = Number(p.output_total || 0);
  const promptTotal = Number(usage.prompt_tokens || usage.input_tokens || 0);
  const cached = Math.min(promptTotal, Number(usage.prompt_tokens_details?.cached_tokens || usage.cached_tokens || 0));
  const uncached = Math.max(0, promptTotal - cached);
  const completion = Number(usage.completion_tokens || usage.output_tokens || 0);
  return Math.round(uncached * inRate + cached * cacheRate + completion * outRate);
}

function renderMessageMetaHTML(msg) {
  if (!(msg.usage || msg.costMicro != null || msg.error)) return "";
  return `<div class="pg-msg-meta">
    ${msg.model ? `<span class="mono">${e(msg.model)}</span>` : ""}
    ${msg.usage ? `<span>${e(L("输入", "Input"))} ${e(fmtCompactTokens(msg.usage.prompt_tokens))} ${e(L("· 输出", "· Out"))} ${e(fmtCompactTokens(msg.usage.completion_tokens))} Token</span>` : ""}
    ${msg.costMicro != null ? `<span class="pg-cost-pill">${e(L("本轮", "Cost"))} ${e(fmtMoneyPrecise(msg.costMicro))}</span>` : ""}
    ${isTech() && msg.latencyMs ? `<span>${e(fmtLatency(msg.latencyMs))}</span>` : ""}
  </div>`;
}

function playgroundErrorHTML(msg) {
  const retry = msg.retryAfter ? L("请稍后重试，等待时间 ", "Retry after ") + msg.retryAfter + (/^\d+$/.test(msg.retryAfter) ? "s" : "") : "";
  const problem = {...msg.gatewayError, message: msg.error};
  const [error, hint] = errorAdvice(problem);
  return `<div class="callout warn compact-callout" role="alert"><div>${e(error)}</div>
    <small>${e(L("怎么办：", "Next step: ") + (retry || hint))}</small>
    ${msg.canRequestBudget ? button(L("立即申请提额", "Request Budget Increase"), "budget-ask", "", "primary sm") : ""}</div>`;
}

function renderPlaygroundMessagesHTML(pg) {
  playgroundCodeSnippets = [];
  if (!pg.messages.length) {
    return `<div class="pg-empty">
      <h3>${e(L("开始 AI 在线对话", "Start a conversation"))}</h3>
      <p class="muted">${e(L("直连统一模型网关，实时流式输出并透明计量 Token 与费用。对话正文仅保存在当前浏览器会话，服务端零落盘。", "Stream responses with live token and cost estimates. Messages stay in this browser session and are never stored on the server."))}</p>
      <div class="pg-starters">
        ${getPlaygroundStarters().map((s, idx) => `<button type="button" class="pg-starter-card" data-action="playground-starter" data-value="${e(idx)}">
          <strong>${e(s.title)}</strong>
          <small class="muted">${e(s.prompt.slice(0, 56))}…</small>
        </button>`).join("")}
      </div>
    </div>`;
  }
  return pg.messages.map((msg, idx) => {
    const isUser = msg.role === "user";
    const reasoningBlock = !isUser
      ? `<details class="pg-reasoning" ${msg.reasoning ? (msg.streaming && !msg.content ? "open" : "") : "hidden"}><summary>${e(L("深度思考过程", "Reasoning"))}</summary><div class="pg-reasoning-body">${e(msg.reasoning || "")}</div></details>`
      : "";
    const metaBadges = !isUser ? `<div class="pg-meta-slot">${renderMessageMetaHTML(msg)}</div>` : "";
    const bodyHTML = isUser
      ? `<div class="pg-user-text">${e(msg.content)}</div>`
      : msg.error
        ? playgroundErrorHTML(msg)
        : `<div class="pg-md">${renderPlaygroundMarkdown(msg.content || (msg.streaming ? L("正在思考…", "Thinking…") : ""))}</div>`;
    return `<article class="pg-msg ${isUser ? "user" : "assistant"}" data-msg-idx="${e(idx)}">
      <div class="pg-avatar" aria-hidden="true">${isUser ? e(Array.from(state.me?.display_name || L("我", "Me"))[0]) : "AI"}</div>
      <div class="pg-bubble">${reasoningBlock}${bodyHTML}${metaBadges}</div>
    </article>`;
  }).join("");
}

function updateStreamingAssistantNode(msgIdx, msg) {
  if (state.page !== "playground") return;
  const msgBox = document.getElementById("playground-messages");
  const art = msgBox?.querySelector(`article[data-msg-idx="${msgIdx}"]`);
  if (!art) return;

  const wasNearBottom = msgBox.scrollHeight - msgBox.scrollTop - msgBox.clientHeight < 90;
  const reasonDetails = art.querySelector(".pg-reasoning");
  const reasonBody = art.querySelector(".pg-reasoning-body");
  if (reasonDetails && reasonBody && msg.reasoning) {
    if (reasonDetails.hidden) {
      reasonDetails.hidden = false;
      if (!msg.content) reasonDetails.open = true;
    }
    reasonBody.textContent = msg.reasoning;
  }

  const mdHost = art.querySelector(".pg-md");
  if (mdHost) {
    if (msg.error) {
      mdHost.innerHTML = playgroundErrorHTML(msg);
    } else {
      mdHost.innerHTML = renderPlaygroundMarkdown(msg.content || (msg.streaming ? L("正在思考…", "Thinking…") : ""), !msg.streaming);
    }
  }

  const metaSlot = art.querySelector(".pg-meta-slot");
  if (metaSlot && !msg.streaming) {
    metaSlot.innerHTML = renderMessageMetaHTML(msg);
  }

  if (wasNearBottom) msgBox.scrollTop = msgBox.scrollHeight;
}

function playgroundPrice(name) {
  const price = state.playgroundModels.find(m => m.public_name === name)?.current_price;
  const rate = v => v == null ? "—" : fmtMoney(Number(v) * 1e6);
  return `${L("输入", "Input")} ${rate(price?.input_uncached)} / ${L("输出", "Output")} ${rate(price?.output_total)} · ${L("百万 Token", "1M tokens")}`;
}

function playgroundSkillBanner(pg) {
  if (!pg.activeSkillName) return "";
  const explanation = pg.activeSkillNeedsTools
    ? L("脱机文本模拟预览：当前网页未连接钉钉/飞书或本机脚本，仅用于核对提示词结构；请安装到 Codex 后连接真实业务数据运行",
        "Offline Text Simulation Preview: Web chat is not connected to DingTalk/Feishu or local scripts and only verifies prompt structure. Install to Codex to run with real workspace data.")
    : L("文本模拟预览，仅验证提示词。实际运行请安装到客户端。", "Text simulation only. Install in a client to run this skill.");
  return `<div class="callout warn" role="note"><div class="row">
    <strong>${e(pg.activeSkillName)}</strong><div class="actions">
      ${pg.activeSkillVersionId ? button(L("安装到 Codex", "Install to Codex"), "playground-install-codex", pg.activeSkillVersionId, "primary sm") : ""}
      ${button(L("清除技能上下文", "Clear skill"), "playground-clear-skill", "", "sm")}</div></div>
    <p>${e(explanation)}</p>${e(pg.activeSkillConnectors.map(slug => connectorLabel(slug)).join(" · "))}</div>`;
}

async function playgroundHTML() {
  const pg = getPlaygroundSession();
  const modelsRes = await api("/api/v1/models?limit=100").catch(() => ({items: []}));
  const enabledModels = (modelsRes.items || []).filter(m => m.enabled);
  state.playgroundModels = enabledModels;
  if (!pg.model || !enabledModels.some(m => m.public_name === pg.model)) {
    pg.model = enabledModels[0]?.public_name || "";
  }
  const savedKey = getSavedPersonalKey();

  if (!enabledModels.length) {
    return playgroundSkillBanner(pg) + renderAdminSetupBanner() + panel(L("暂无可用对话模型", "No models available"), `
      <p class="muted">${e(L("当前账号尚未分配可用模型，或工作区尚未接入模型渠道。", "Your account has no enabled models. Check model permissions and channel configuration."))}</p>
      <div class="actions">
        ${isOpsOrAdmin()
          ? `<a class="btn primary" href="#admin-channels">${e(L("前往配置模型渠道", "Configure channels"))}</a>${currentRole() === "admin" ? button(L("接入模型供应方", "Add provider"), "provider-wizard-open") : ""}`
          : `<a class="btn" href="#home">${e(L("返回快速接入", "Back to setup"))}</a>`}
      </div>`);
  }

  const modelOptions = enabledModels.map(m => billOption(m.public_name, m.public_name || m.display_name, pg.model)).join("");

  const keyStatus = savedKey
    ? `<span class="status good" title="${e(L("使用个人专属密钥调用网关", "Uses your personal key for gateway calls"))}">${e(L("密钥就绪 (", "Key ready ("))}${e(savedKey.slice(0, 10))}…)</span>`
    : `<span class="status">${e(L("首次发送自动签发个人密钥", "A personal key is created on first use"))}</span>`;

  const skillBanner = playgroundSkillBanner(pg);
  const draftVal = pg.draftPrompt || "";
  pg.draftPrompt = "";

  return `<section class="pg-shell">
    <header class="pg-toolbar panel">
      <div class="pg-toolbar-left">
        <label class="inline"><strong>${e(L("模型", "Model"))}</strong>
          <select id="playground-model">${modelOptions}</select>
        </label>
        <span id="playground-price" class="pg-price">${e(playgroundPrice(pg.model))}</span>
        ${isTech() ? keyStatus : ""}
        <a class="btn sm" href="#keys">${e(L("密钥与用量", "Keys & Usage"))}</a>
      </div>
      <div class="pg-toolbar-right">
        <span class="pg-session-cost" id="pg-session-cost-badge">
          ${e(L("会话累计：", "Session cost "))}<strong>${e(fmtMoney(pg.totalCostMicro))}</strong>
          <small class="muted">(${e(fmtCompactTokens(pg.totalInputTokens + pg.totalOutputTokens))} Token)</small>
        </span>
        ${button(L("清空会话", "Clear chat"), "playground-clear", "", "sm")}
      </div>
    </header>
    ${skillBanner}
    <details class="pg-system-box">
      <summary>${e(simpleTerm("role", L("系统提示词 (System Prompt) ·", "System Prompt ·")))} <span class="muted">${e(L("对话正文仅存浏览器本地，服务端零落盘", "Chat content stays in this browser session"))}</span></summary>
      <textarea id="playground-system" rows="3" maxlength="4000" placeholder="${e(L("设定 AI 角色与回复规范…", "Describe the role and response format…"))}">${e(isTech() ? pg.systemPrompt : stripSkillMarker(pg.systemPrompt))}</textarea>
    </details>

    <div class="pg-messages panel" id="playground-messages" aria-live="polite">
      ${renderPlaygroundMessagesHTML(pg)}
    </div>

    <form id="playground-form" class="pg-composer panel">
      <textarea id="playground-input" name="prompt" rows="3" maxlength="32000" required placeholder="${e(L("输入问题或粘贴文本（Enter 发送，Shift + Enter 换行）…", "Type a question or paste text. Enter sends, Shift + Enter adds a line…"))}">${e(draftVal)}</textarea>
      <div class="row pg-composer-foot">
        <small class="muted">${e(L("经工作台统一网关实时流式输出 · 对话正文零落盘", "Live streaming via the gateway · Chat content is never stored on the server"))}</small>
        <div class="actions">
          <button type="button" class="btn danger" id="playground-stop-btn" data-action="playground-stop" ${pg.streaming ? "" : "hidden"}>${e(L("停止生成", "Stop"))}</button>
          <button type="submit" class="btn primary" id="playground-send-btn" ${pg.streaming ? "disabled" : ""}>${e(L("发送消息", "Send"))}</button>
        </div>
      </div>
    </form>
  </section>`;
}

function updatePlaygroundControlsDOM(pg) {
  const badge = document.getElementById("pg-session-cost-badge");
  if (badge) {
    badge.innerHTML = `${e(L("会话累计：", "Session cost "))}<strong>${e(fmtMoney(pg.totalCostMicro))}</strong> <small class="muted">(${e(fmtCompactTokens(pg.totalInputTokens + pg.totalOutputTokens))} Token)</small>`;
  }
  const stopBtn = document.getElementById("playground-stop-btn");
  const sendBtn = document.getElementById("playground-send-btn");
  if (stopBtn) stopBtn.hidden = !pg.streaming;
  if (sendBtn) sendBtn.disabled = pg.streaming;
}

function refreshPlaygroundDOM() {
  if (state.page !== "playground") return;
  const pg = getPlaygroundSession();
  const msgBox = document.getElementById("playground-messages");
  if (msgBox) {
    msgBox.innerHTML = renderPlaygroundMessagesHTML(pg);
    msgBox.scrollTop = msgBox.scrollHeight;
  }
  updatePlaygroundControlsDOM(pg);
}

async function ensurePlaygroundPersonalKey(forceNew = false) {
  if (!forceNew) {
    const existing = getSavedPersonalKey();
    if (existing && existing.startsWith("yue_sk_")) return existing;
  }
  const created = await send("/api/v1/me/api-keys", {
    name: L("网页在线对话 (Playground)", "Playground"),
    expires_in_days: 90,
    allowed_models: []
  });
  if (!created?.token) throw new Error(L("无法自动签发个人对话密钥，请在「密钥与用量」手动生成", "Could not issue a key. Create one under Keys & Usage."));
  state.lastMintedToken = created.token;
  savePersonalKeyLocal(created.token);
  return created.token;
}

async function sendPlaygroundPrompt(promptText) {
  const pg = getPlaygroundSession();
  if (pg.streaming) return;
  const text = String(promptText || "").trim();
  if (!text) return;

  const modelSelect = document.getElementById("playground-model");
  if (modelSelect?.value) pg.model = modelSelect.value;
  const sysInput = document.getElementById("playground-system");
  if (sysInput) pg.systemPrompt = sysInput.value.trim();

  if (!pg.model) throw new Error(L("请先选择一个可用模型", "Choose an available model first"));
  const modelObj = (state.playgroundModels || []).find(m => m.public_name === pg.model);

  pg.messages.push({role: "user", content: text, ts: Date.now()});
  const assistantMsg = {role: "assistant", model: pg.model, content: "", reasoning: "", streaming: true, ts: Date.now()};
  pg.messages.push(assistantMsg);
  const assistantIdx = pg.messages.length - 1;
  pg.streaming = true;
  refreshPlaygroundDOM();

  const startedAt = performance.now();
  playgroundAbortController = new AbortController();

  try {
    let token = await ensurePlaygroundPersonalKey(false);
    const historyForAPI = [];
    if (pg.systemPrompt) historyForAPI.push({role: "system", content: pg.systemPrompt});
    for (const m of pg.messages.slice(0, -1).slice(-16)) {
      if ((m.role === "user" || m.role === "assistant") && m.content && !m.error) {
        historyForAPI.push({role: m.role, content: m.content});
      }
    }

    const doFetch = async bearerToken => fetch("/gateway/v1/chat/completions", {
      method: "POST",
      signal: playgroundAbortController.signal,
      headers: {
        "Authorization": `Bearer ${bearerToken}`,
        "Content-Type": "application/json",
        "Accept": "text/event-stream"
      },
      body: JSON.stringify({
        model: pg.model,
        messages: historyForAPI,
        stream: true,
        stream_options: {include_usage: true}
      })
    });

    let resp = await doFetch(token);
    if (resp.status === 401) {
      token = await ensurePlaygroundPersonalKey(true);
      resp = await doFetch(token);
    }
    const checkGatewayError = body => {
      const detail = body?.error || body || {};
      const canRequest = detail.can_request_budget === true || body?.can_request_budget === true;
      if (resp.ok && !body?.error && !canRequest) return;
      assistantMsg.canRequestBudget = [402, 429].includes(resp.status) || canRequest;
      assistantMsg.retryAfter = detail.retry_after_sec || body?.retry_after_sec || resp.headers.get("Retry-After");
      const reason = detail.message || body?.message || (typeof detail === "string" ? detail : "");
      const status = resp.ok ? (canRequest ? 402 : 502) : resp.status;
      const code = detail.code || body?.code;
      assistantMsg.gatewayError = {code, status, traceId: body?.trace_id};
      throw Object.assign(new Error(portalErrorMessage(reason, code, status)), {payload: body});
    };
    if (!resp.ok) checkGatewayError(await resp.json().catch(() => ({})));

    const contentType = resp.headers.get("content-type") || "";
    let usage = null;
    let rafPending = false;
    const schedulePatch = () => {
      if (rafPending) return;
      rafPending = true;
      requestAnimationFrame(() => {
        rafPending = false;
        updateStreamingAssistantNode(assistantIdx, assistantMsg);
      });
    };

    if (contentType.includes("application/json")) {
      const data = await resp.json();
      checkGatewayError(data);
      const choice = data.choices?.[0]?.message || {};
      assistantMsg.content = choice.content || "";
      assistantMsg.reasoning = choice.reasoning_content || "";
      usage = data.usage || null;
    } else if (resp.body) {
      const reader = resp.body.getReader();
      const decoder = new TextDecoder();
      let buffer = "";
      while (true) {
        const {value, done: streamDone} = await reader.read();
        if (streamDone) break;
        buffer += decoder.decode(value, {stream: true});
        const lines = buffer.split("\n");
        buffer = lines.pop() || "";
        for (const rawLine of lines) {
          const line = rawLine.trim();
          if (!line.startsWith("data:")) continue;
          const payload = line.slice(5).trim();
          if (!payload || payload === "[DONE]") continue;
          let parsed;
          try { parsed = JSON.parse(payload); } catch { continue; }
          checkGatewayError(parsed);
          const delta = parsed?.choices?.[0]?.delta;
          if (delta?.reasoning_content) assistantMsg.reasoning += delta.reasoning_content;
          if (delta?.content) assistantMsg.content += delta.content;
          if (parsed?.usage) usage = parsed.usage;
        }
        schedulePatch();
      }
    }

    if (!usage) {
      const estIn = Math.max(1, Math.ceil(JSON.stringify(historyForAPI).length / 3));
      const estOut = Math.max(1, Math.ceil((assistantMsg.content.length + assistantMsg.reasoning.length) / 3));
      usage = {prompt_tokens: estIn, completion_tokens: estOut};
    }

    const costMicro = estimateCostMicro(modelObj, usage);
    assistantMsg.usage = {
      prompt_tokens: Number(usage.prompt_tokens || usage.input_tokens || 0),
      completion_tokens: Number(usage.completion_tokens || usage.output_tokens || 0)
    };
    assistantMsg.costMicro = costMicro;
    assistantMsg.latencyMs = Math.round(performance.now() - startedAt);
    pg.totalCostMicro += costMicro;
    pg.totalInputTokens += assistantMsg.usage.prompt_tokens;
    pg.totalOutputTokens += assistantMsg.usage.completion_tokens;
  } catch (err) {
    if (err.name === "AbortError") {
      if (!assistantMsg.content) assistantMsg.content = L("（已手动停止生成）", "Generation stopped");
    } else {
      assistantMsg.canRequestBudget ||= err.canRequestBudget;
      assistantMsg.retryAfter ||= err.retryAfter;
      const issue = Object.assign(err, assistantMsg.gatewayError);
      assistantMsg.error = errorAdvice(issue)[0];
      message(issue, true);
    }
  } finally {
    assistantMsg.streaming = false;
    pg.streaming = false;
    playgroundAbortController = null;
    persistPlaygroundSession();
    updateStreamingAssistantNode(assistantIdx, assistantMsg);
    updatePlaygroundControlsDOM(pg);
  }
}

function wirePlaygroundEvents() {
  document.addEventListener("change", ev => {
    if (ev.target.id === "playground-model") {
      const pg = getPlaygroundSession();
      pg.model = ev.target.value;
      const priceEl = document.getElementById("playground-price");
      if (priceEl) priceEl.textContent = playgroundPrice(pg.model);
      persistPlaygroundSession();
    } else if (ev.target.id === "playground-system") {
      const pg = getPlaygroundSession();
      pg.systemPrompt = ev.target.value;
      persistPlaygroundSession();
    }
  });

  document.addEventListener("keydown", ev => {
    if (ev.target.id === "playground-input" && ev.key === "Enter" && !ev.shiftKey && !ev.isComposing) {
      ev.preventDefault();
      ev.target.form?.requestSubmit();
    }
  });
}

wirePlaygroundEvents();
