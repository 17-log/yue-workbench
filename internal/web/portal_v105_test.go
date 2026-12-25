package web

import (
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func v105Block(t *testing.T, src, start, end string) string {
	t.Helper()
	_, rest, found := strings.Cut(src, start)
	block, _, ok := strings.Cut(rest, end)
	if !found || !ok {
		t.Fatalf("missing block from %q to %q", start, end)
	}
	return block
}

func v105Contains(t *testing.T, src string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(src, want) {
			t.Errorf("missing %q", want)
		}
	}
}

func v105Forbid(t *testing.T, glob, pattern string) {
	t.Helper()
	files, err := filepath.Glob(glob)
	if err != nil || len(files) == 0 {
		t.Fatalf("listing %s: %v", glob, err)
	}
	forbidden := regexp.MustCompile(pattern)
	for _, file := range files {
		if match := forbidden.FindString(uxSource(t, file)); match != "" {
			t.Errorf("%s contains forbidden %q", file, match)
		}
	}
}

// Run the portal's real actions and HTTP serialization with only the browser and network stubbed.
func v105Run(t *testing.T, checks string) {
	t.Helper()
	var scripts strings.Builder
	for _, name := range []string{"i18n", "ops", "usage", "portal-biz", "playground", "app"} {
		scripts.WriteString(uxSource(t, "assets/"+name+".js") + "\n")
	}
	web := strings.TrimSuffix(strings.TrimSpace(scripts.String()), "initialize();")
	const browser = `
const requests = [];
const fetch = async (path, init) => {
  requests.push({path, ...init});
  return {ok:true, json:async () => init.body ? JSON.parse(init.body) : {items:[]}};
};
state.me = {tenant_id:"t", member_id:"m", csrf_token:"session-csrf"};
const expectedPrompt = "帮我安装并配置公司 YUE 工作台 CLI: https://portal.test/cli-install.md";
`
	cmd := exec.Command("node", "-")
	cmd.Stdin = strings.NewReader("(async () => {\n\"use strict\";\n" + uxBrowser + web + browser + checks +
		"\n})().catch(err => { console.error(err); process.exitCode = 1; });")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestV105AgentInstallCardDefaultBothModes(t *testing.T) {
	biz := uxSource(t, "assets/portal-biz.js")
	v105Contains(t, biz, "function renderAgentInstallCardHTML()", `const activeMode = state.heroViewMode || "agent"`,
		"帮我安装并配置公司 YUE 工作台 CLI: ${location.origin}/cli-install.md")
	v105Contains(t, uxSource(t, "assets/app.js"), `heroViewMode: "agent"`, `state.heroViewMode = value || "agent"`)
	home := v105Block(t, biz, "async function renderQuickStartHome()", "\n}")
	v105Contains(t, home, "if (!isTech()) return hero + readiness + firstTask + renderAgentInstallCardHTML() + budgetCard + skillsStrip;")
	if strings.Count(home, "renderAgentInstallCardHTML()") != 2 {
		t.Error("both home branches must render the shared install card")
	}

	v105Run(t, `
assert.equal(state.heroViewMode, "agent");
const host = node("cc-hero-card");
const setupCalls = () => requests.filter(r => r.path.startsWith("/api/v1/me/client-setup")).map(r => [r.method,r.path]);
const post = ["POST","/api/v1/me/client-setup"];
for (const locale of ["zh-CN","en-US"]) {
  setLang(locale);
  const zh = locale === "zh-CN";
  const tabs = zh ? ["通过 AI Agent 安装","桌面助手客户端","手动配置"] : ["Install with an AI agent","Desktop helper","Manual setup"];
  const label = zh ? "通过 AI Agent 安装工作台 CLI" : "Install workbench CLI with an AI agent";
  const heading = zh ? "仅需一行指令，在 Codex / Claude Code / Cursor 中使用工作台" : "One prompt to use the workbench in Codex, Claude Code or Cursor";
  const subtitle = zh ? "将下方提示词复制给你的 AI 助手，它会自动完成安装与浏览器授权引导。" :
    "Copy this prompt into your AI assistant. It installs the CLI and guides you through browser sign-in.";
  const foot = zh ? "✓ 配置完成后，新开一个 AI Agent 会话即可使用" : "After setup, start a new agent session";
  for (const mode of ["simple","tech"]) {
    setViewMode(mode);
    requests.length = 0;
    const html = await renderQuickStartHome();
    const card = html.match(/<section class="cc-hero agent-install-card"[^>]*>[\s\S]*?<\/section>/)[0];
    assert.equal((html.match(/id="cc-hero-card"/g) || []).length,1);
    assert.ok(card.startsWith('<section class="cc-hero agent-install-card" id="cc-hero-card" aria-label="'+label+'">'));
    const onboarding = html.indexOf("onboarding-hero"), budget = html.indexOf('<article class="summary-card">');
    const slot = html.indexOf(card);
    assert.ok(onboarding >= 0 && onboarding < slot && budget > onboarding);
    if (mode === "simple") {
      assert.ok(slot < budget);
    } else {
      const summary = html.match(/<section class="summary-strip"[\s\S]*?<\/section>/)[0];
      assert.ok(html.indexOf(summary) < budget && budget < slot);
      assert.ok(html.slice(0,slot).trimEnd().endsWith(summary));
      assert.ok(html.slice(slot+card.length).trimStart().startsWith('<section class="panel"'));
    }
    assert.deepEqual([...card.matchAll(/class="sub-tab-btn( active)?" data-action="hero-view-mode" data-value="(\w+)">([^<]+)/g)]
      .map(([,active,id,text]) => [!!active,id,text]), [[true,"agent",tabs[0]],[false,"desktop",tabs[1]],[false,"developer",tabs[2]]]);
    for (const fragment of [
      '<h2>'+heading+'</h2>', '<p class="muted">'+subtitle+'</p>',
      '<div class="agent-prompt-box"><span class="agent-prompt-label">'+(zh?"提示词":"Prompt")+'</span><code class="mono">'+expectedPrompt+'</code></div>',
      '<div class="agent-install-actions"><button type="button" class="btn primary" data-action="copy-text" data-value="'+expectedPrompt+'">'+(zh?"复制提示词":"Copy prompt")+'</button></div>',
      '<div class="agent-install-foot">'+foot+' · <a href="/cli-guide.md" target="_blank" rel="noopener">'+(zh?"使用指南":"Guide")+'</a> · <a href="/cli-install.md" target="_blank" rel="noopener">'+(zh?"CLI 文档":"CLI docs")+'</a></div>'
    ]) assert.ok(card.includes(fragment),fragment);
    assert.deepEqual(setupCalls(),[]);
    await action("hero-view-mode","desktop");
    assert.match(host.innerHTML,/sub-tab-btn active" data-action="hero-view-mode" data-value="desktop"/);
    assert.match(host.innerHTML,/desktop-guide-grid/);
    await renderQuickStartHome();
    assert.deepEqual(setupCalls(),[]);
    await action("hero-view-mode","developer");
    assert.match(host.innerHTML,/sub-tab-btn active" data-action="hero-view-mode" data-value="developer"/);
    assert.match(host.innerHTML,/hero-model-select/);
    assert.deepEqual(setupCalls(),[post]);
    await renderQuickStartHome();
    assert.deepEqual(setupCalls(),[post,post]);
    assert.ok(copyCodeBank.length);
    await action("hero-view-mode","");
    assert.equal(state.heroViewMode,"agent");
    assert.ok(host.innerHTML.includes(expectedPrompt));
    assert.deepEqual(copyCodeBank,[]);
    assert.deepEqual(setupCalls(),[post,post]);
  }
}
`)
}

func TestV105NoTokenInClientSetupQuery(t *testing.T) {
	v105Forbid(t, "assets/*.js", `params\.set\s*\(\s*["']token["']|/api/v1/me/client-setup\?`)
	setup := v105Block(t, uxSource(t, "assets/portal-biz.js"), "async function fetchHeroSetupData(", "\n}")
	v105Contains(t, setup, `await send("/api/v1/me/client-setup", body, "POST")`)

	v105Run(t, `
const token = "yue_sk_secret_test_123", model = "test/model&v=2";
for (const body of [{model,token},{token},{model},{}]) {
  savePersonalKeyLocal(body.token);
  await fetchHeroSetupData(body.model);
  assert.equal(requests.length,1);
  const req = requests.pop();
  assert.equal(req.path,"/api/v1/me/client-setup");
  assert.equal(req.method,"POST");
  assert.equal(req.headers["X-CSRF-Token"],"session-csrf");
  assert.equal(req.headers["Content-Type"],"application/json");
  assert.deepEqual(JSON.parse(req.body),body);
}
`)
}

func TestV105PlainTextNotHTMLEscaped(t *testing.T) {
	biz := uxSource(t, "assets/portal-biz.js")
	escape := regexp.MustCompile(`\be\s*\(`)
	for name, block := range map[string]string{
		"bashWrite, psWrite and guides": v105Block(t, biz, "function buildLocalClientSetupFallback(", "\n}"),
		"mcpBash":                       v105Block(t, biz, "const mcpBash =", "const mcpPS ="),
		"skill markdown":                v105Block(t, biz, "function defaultSkillMarkdownTemplate(", "\n}"),
		"playground":                    v105Block(t, uxSource(t, "assets/playground.js"), "function launchSkillInPlayground(", "\n}"),
		"hero-mint-key":                 v105Block(t, uxSource(t, "assets/app.js"), `case "hero-mint-key":`, "expires_in_days:"),
	} {
		if escape.MatchString(block) {
			t.Errorf("%s escapes plain text", name)
		}
	}
	v105Forbid(t, "assets/*.js", `renderCodeCard\(\s*(?:\x60[^\x60]*|[^,\n]*)\be\s*\(`)

	v105Run(t, `
setLang("en-US");
// Include HTML-sensitive characters in translated fragments as well as user input.
const marker = "A&B <'sample'> \"quoted\"";
const translate = L;
L = (zh,en) => translate(zh,en) + marker;
function plain(text) {
  assert.ok(text.includes(marker),text);
  assert.doesNotMatch(text,/&(?:quot|amp|#39|lt|gt);/);
}
const setup = buildLocalClientSetupFallback("model","");
for (const c of Object.values(setup.clients)) {
  if (c.guide) plain(c.guide);
  else {
    plain(c.setup_bash);
    plain(c.setup_powershell);
  }
}
assert.ok(setup.clients.cursor.guide.includes("<YOUR_YUE_API_KEY>"));
plain(defaultSkillMarkdownTemplate("demo","Summary"));
state.heroViewMode = "developer";
state.heroSetup = setup;
state.heroClient = "cursor";
const card = renderHeroSetupInnerHTML();
assert.ok(card.includes("Setup steps"+e(marker)));
assert.doesNotMatch(card,/&amp;(?:amp|lt|gt|quot|#39);/);
plain(copyCodeBank.find(text => text.includes("YUE_EOF")));
launchSkillInPlayground({display_name:marker,summary:marker,steps_preview:[marker]});
const pg = getPlaygroundSession();
plain(pg.systemPrompt);
plain(pg.draftPrompt);
assert.ok(pg.systemPrompt.includes("1. "+marker));
await action("hero-mint-key");
const req = requests.find(r => r.path === "/api/v1/me/api-keys");
assert.equal(req.method,"POST");
const name = JSON.parse(req.body).name;
plain(name);
assert.equal(name,"Quick setup ("+marker+"Cursor)");
`)
}

func TestV105OpsProxyFailoverAdminOnly(t *testing.T) {
	ops := uxSource(t, "assets/ops.js")
	render := v105Block(t, ops, "function renderGuardrails(", "\n}")
	v105Contains(t, render, `const canEditSpend = currentRole() === "admin"`, `L("仅管理员可修改", "Admin only")`)
	callout := v105Block(t, render, `name="allow_proxy_failover"`, "</div>")
	v105Contains(t, callout, `${canEditSpend ? "" : "disabled"}`, `${spendHint}`)
	save := v105Block(t, ops, "async function saveGuardrails(", "\n}")
	v105Contains(t, save, `allow_proxy_failover: canEditSpend ? fields.allow_proxy_failover === "on" : Boolean(loaded.allow_proxy_failover)`)

	v105Run(t, `
setLang("zh-CN");
const form = node("guard");
for (const role of ["ops","admin"]) {
  state.me.role = role;
  for (const loaded of [false,true]) {
    for (const checked of [false,true]) {
      const html = renderGuardrails({allow_proxy_failover:loaded});
      const callout = html.match(/<div class="callout warn">([\s\S]*?)<\/div>/)[1];
      const input = callout.match(/<input type="checkbox" name="allow_proxy_failover"[^>]*>/)[0];
      assert.equal(input.includes("checked"),loaded);
      assert.equal(input.includes("disabled"),role === "ops");
      assert.equal(callout.includes("仅管理员可修改"),role === "ops");
      form.fields = {rpm_limit:"5",tpm_limit:"600",max_concurrency:"2"};
      if (checked) form.fields.allow_proxy_failover = "on";
      await saveGuardrails(form);
      const req = requests.pop();
      assert.equal(req.path,"/api/v1/tenant/guardrails");
      assert.equal(req.method,"PUT");
      assert.equal(JSON.parse(req.body).allow_proxy_failover, role === "ops" ? loaded : checked);
    }
  }
}
`)
}

func TestV105AgentCardCSPAndCSS(t *testing.T) {
	v105Forbid(t, "assets/*", `(?i)\b(?:on[a-z]+|style)\s*=\s*["'\x60]|<[a-z][^<>]*\s(?:on[a-z]+|style)\s*=|\.\s*style\s*\.`)
	css := uxSource(t, "assets/style.css")
	v105Contains(t, css, ".agent-install-card {", ".agent-prompt-box {", ".agent-prompt-label {",
		".agent-install-actions {", ".agent-install-foot {")
	code := v105Block(t, css, ".agent-prompt-box code {", "}")
	v105Contains(t, strings.ReplaceAll(code, " ", ""), "overflow-wrap:anywhere")
	button := v105Block(t, css, ".agent-install-actions .btn.primary {", "}")
	v105Contains(t, strings.ReplaceAll(button, " ", ""), "min-width:160px")

	v105Run(t, `
for (const mode of ["agent","desktop","developer","unknown"]) {
  state.heroViewMode = mode;
  const html = renderAgentInstallCardHTML();
  assert.doesNotMatch(html,/\s(?:style|on[a-z]+)\s*=/i);
  if (mode === "agent" || mode === "unknown") {
    assert.match(html,/class="agent-install-actions".*data-action="copy-text"/);
    assert.match(html,/class="sub-tab-btn active" data-action="hero-view-mode" data-value="agent"/);
  }
}
`)
}

func TestV105OnboardingAndOfflineCopy(t *testing.T) {
	biz := uxSource(t, "assets/portal-biz.js")
	if strings.Contains(biz, "yue-agent skills install") {
		t.Error("obsolete offline installation command")
	}
	v105Contains(t, biz, "yue skills install ${slug}")
	hero := v105Block(t, biz, "function onboardingHero(", "\n}")
	v105Contains(t, hero, `[L("连接 AI 助手", "Connect your AI assistant"), Boolean(b) || Boolean(ob.key_or_client_connected)]`,
		`if (next === 0) cta = button(L("复制提示词", "Copy prompt"), "copy-text", agentInstallPrompt(), "primary")`)

	v105Run(t, `
setViewMode("tech");
showOfflineInstallDialog("weekly-report","v1",["codex"],"Weekly");
assert.match(dialog.innerHTML,/<code>yue skills install weekly-report<\/code>/);
assert.equal(copyCodeBank.at(-1),"yue skills install weekly-report");
state.localBridge = null;
for (const locale of ["zh-CN","en-US"]) {
  setLang(locale);
  const first = onboardingHero();
  const label = locale === "zh-CN" ? "连接 AI 助手" : "Connect your AI assistant";
  assert.ok(first.includes('aria-current="step"><span>•</span> '+label+'</li>'));
  const copy = first.match(/class="btn primary" data-action="copy-text" data-value="([^"]+)">([^<]+)<\/button>/);
  assert.equal(copy[2],locale === "zh-CN" ? "复制提示词" : "Copy prompt");
  let copied;
  navigator.clipboard = {writeText:async text => { copied = text; }};
  await action("copy-text",copy[1]);
  assert.equal(copied,expectedPrompt);
  const connected = onboardingHero({key_or_client_connected:true});
  const steps = connected.match(/<li [^>]*>/g);
  assert.equal(steps.length,4);
  assert.match(steps[0],/class="complete"/);
  assert.match(steps[1],/class="complete"/);
  assert.match(steps[2],/aria-current="step"/);
  assert.doesNotMatch(connected,/data-action="copy-text"/);
}
`)
}
