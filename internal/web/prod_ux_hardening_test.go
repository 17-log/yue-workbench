package web

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const guiAssets = "../agent/gui_assets/"

func uxSource(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestProductionUXContracts(t *testing.T) {
	forbidden := regexp.MustCompile(`(?i)\s(?:on[a-z]+|style)\s*=\s*["']|\.\s*style\s*\.\s*\w`)
	for _, dir := range []string{"assets/", guiAssets} {
		files, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			switch filepath.Ext(file.Name()) {
			case ".js", ".html", ".svg":
				if match := forbidden.FindString(uxSource(t, dir+file.Name())); match != "" {
					t.Errorf("%s%s violates CSP: %q", dir, file.Name(), match)
				}
			}
		}
	}

	for path, wants := range map[string][]string{
		guiAssets + "gui.js": {
			"function humanText(", "Users|home|var|tmp|etc|opt|usr", "[0-9a-f]{32,}", "INVALID_CREDENTIALS",
			"function clearErrorToast()", "if (errorToast) clearErrorToast()",
			"function renderURIActionBanner()", "s?.uri_action ?? null", "[data-uri-action-ssr]",
			`id="uriActionBanner"`, "data-uri-action-status", `data-action="dismiss-uri-action"`,
			`data-action="uri-action-open-skills"`, `"/api/uri-action/dismiss"`,
		},
		"assets/i18n.js": {
			"INVALID_CREDENTIALS:", "账号或密码错误", "Incorrect account or password",
			"请核对账号与密码后重试", "Check your account and password and try again",
		},
		"assets/app.js": {
			"setTimeout(dismissToast, 3000)", "message(activeError, true)", "dismiss-minted-token",
			"getSavedPersonalKey() === state.lastMintedToken", "login-lang-btn", `L("EN", "中文")`,
			"else if (state.auth) renderLogin()", "Monthly limit: ", "pricing, credentials, providers, spend caps",
		},
		"assets/ops.js": {
			"!value || !isTech()", "Last probe: ", "opsState().guardrails = cfg",
			"loaded.daily_spend_micro", "loaded.max_single_request_micro", "仅管理员可修改",
		},
		"assets/portal-biz.js": {
			"本月已用费用", "Spent this month", "不限额", "Unlimited", "fmtMoney(budget.remaining_micro) : fmtMoney(used)",
			"仅管理员可管理", "channel-probe", "发布时自动做安全与密钥防泄漏检查",
			"Next month's default: ", "OpenAI endpoint: ", "· Anthropic endpoint: ",
			"scenario !== summaryText.trim()", "复制分享链接", "Copy share link", "#skills?install=",
		},
		"assets/usage.js": {
			"analytics-card-span-full", `renderTokenTrendCard(view.trendVisible, "admin", !isTech())`, "Reserved funds: ",
		},
		"assets/style.css": {
			".login-box .btn.login-lang-btn { width: auto; flex: none; white-space: nowrap;",
			".analytics-grid-2x2 > .analytics-card-span-full { grid-column: 1 / -1; }",
		},
	} {
		src := uxSource(t, path)
		for _, want := range wants {
			if !strings.Contains(src, want) {
				t.Errorf("%s missing %q", path, want)
			}
		}
	}
	biz := uxSource(t, "assets/portal-biz.js")
	if strings.Count(biz, `button(L("关闭", "Dismiss"), "dismiss-minted-token"`) != 2 {
		t.Error("both new-key banners need a dismiss button")
	}
	for _, path := range []string{"assets/app.js", "assets/portal-biz.js"} {
		src := uxSource(t, path)
		submits := regexp.MustCompile(`\.addEventListener\("submit", async \w+ => \{\s+\w+\.preventDefault\(\);\s+dismissToast\(\);`)
		if len(submits.FindAllString(src, -1)) != 3 {
			t.Errorf("%s: expected three direct form handlers clearing the toast before retry", path)
		}
	}
}

// Exercise the shipped scripts without starting network initialization. The small
// DOM stub records listeners so tests can drive the real submit and click handlers.
const uxBrowser = `
const assert = require("node:assert/strict");
const noop = () => {};
const timers = new Map();
const setTimeout = (fn, ms) => { timers.set(fn, ms); return fn; };
const clearTimeout = id => timers.delete(id);
const storage = () => {
  const m = new Map();
  return {getItem: k => m.get(k), setItem: (k,v) => m.set(k,v), removeItem: k => m.delete(k)};
};
const localStorage = storage(), sessionStorage = storage();
const navigator = {platform:"Linux"};
const location = {origin:"https://portal.test", hash:"", search:""};
const history = {replaceState:noop};
const nodes = new Map();
function node(id) {
  if (!nodes.has(id)) nodes.set(id, {
    id, dataset:{}, value:"", innerHTML:"", classList:{add:noop, remove:noop, toggle:noop},
    setAttribute:noop, replaceChildren(){ this.innerHTML=""; },
    showModal(){this.open=true;}, close(){this.open=false;},
    addEventListener(type, fn){ this[type]=fn; },
    querySelector:node, closest:node
  });
  return nodes.get(id);
}
const window = Object.assign(node("window"), {location});
const document = Object.assign(node("document"), {
  documentElement: node("html"), body:node("body"), getElementById:node
});
class FormData extends Map {
  constructor(form) { super(Object.entries(form.fields || {})); }
}
const submitEvent = form => ({preventDefault:noop, target:form, currentTarget:form, submitter:{}});
`

func TestProductionUXRuntime(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not on PATH")
	}
	run := func(name, src, checks string) {
		t.Run(name, func(t *testing.T) {
			cmd := exec.Command(node, "-")
			cmd.Stdin = strings.NewReader("(async () => {\n\"use strict\";\n" + uxBrowser + src + "\n" + checks + "\n})().catch(e => { console.error(e); process.exitCode = 1; });")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
		})
	}
	gui := strings.TrimPrefix(uxSource(t, guiAssets+"gui.js"), "(() => {")
	gui, _, _ = strings.Cut(gui, "  initLoad().catch(")
	run("Desktop", gui, `
window.scrollTo = noop;
const calls = [];
const fetch = async (path, init) => {
  calls.push([path, init.method]);
  return {ok:true, text:async () => "{}"};
};
const clickNotice = action => {
  assert.ok(appEl.innerHTML.includes('data-action="' + action + '"'));
  document.click({target:{closest:()=>({dataset:{action}})},preventDefault:noop});
};
function banner(status, role, tone) {
  render();
  const notices = appEl.innerHTML.match(/<aside id="uriActionBanner"[^>]*>[\s\S]*?<\/aside>/g) || [];
  assert.equal(notices.length, 1, status);
  const html = notices[0];
  assert.ok(html.includes('data-uri-action-status="' + status + '"'));
  assert.ok(html.includes('role="' + role + '"'));
  assert.ok(html.includes('class="' + tone + ' row mb-md"'));
  assert.match(html, /data-action="dismiss-uri-action"/);
  const anchor = state.logged_in ? 'class="readiness-strip"' : 'data-action="submit-pair"';
  assert.ok(appEl.innerHTML.indexOf(html) < appEl.innerHTML.indexOf(anchor));
  return html;
}
let fallback = true;
node("[data-uri-action-ssr]").remove = () => { fallback = false; };
render();
assert.ok(fallback);
const loginNotice = {status:"login_required",slug:"weekly",message:"请先登录企业工作台后再安装技能"};
state = {logged_in:false,uri_action:loginNotice};
assert.notEqual(stateFingerprint(state), stateFingerprint({logged_in:false}));
const signedOut = banner("login_required","status","callout warn");
assert.equal(fallback,false);
assert.match(signedOut,/请先登录企业工作台后再安装技能.*weekly/);
assert.doesNotMatch(signedOut,/uri-action-open-skills/);
lang = "en";
assert.match(banner("login_required","status","callout warn"),/Sign in to install weekly/);
state.logged_in = true;
assert.match(banner("login_required","status","callout warn"),/signed in.*install weekly[\s\S]*Open Skill Center/);
lang = "zh";
assert.match(banner("login_required","status","callout warn"),/已登录.*weekly[\s\S]*前往技能中心/);

state.uri_action = {status:"installed",name:"Weekly <Report>",version:"1.2",message:"已安装技能周报"};
assert.match(banner("installed","status","callout"),/已安装技能周报/);
lang = "en";
assert.match(banner("installed","status","callout"),/Installed skill Weekly &lt;Report&gt; \(1\.2\)/);
state.uri_action = {status:"conflict",slug:"weekly",message:"已保留本地修改"};
assert.match(banner("conflict","alert","callout warn"),/Kept local edits for weekly.*Resolve the conflict in Skill Center/);
lang = "zh";
assert.match(banner("conflict","alert","callout warn"),/已保留本地修改[\s\S]*前往处理冲突/);
clickNotice("uri-action-open-skills");
assert.equal(activeTab,"skills");
assert.equal(skillSubTab,"installed");
assert.deepEqual(calls.splice(0),[["/api/direct/skills","GET"],["/api/skills/local","GET"]]);
await new Promise(setImmediate);
state.uri_action = loginNotice;
render();
clickNotice("uri-action-open-skills");
assert.equal(skillSubTab,"browse");
assert.deepEqual(calls,[]);

const failedInstall = {status:"error",slug:"weekly",message:"安装失败",error:"raw-detail <weekly>"};
state.uri_action = failedInstall;
assert.match(banner("error","alert","callout err"),/安装失败/);
assert.doesNotMatch(appEl.innerHTML,/raw-detail/);
lang = "en";
viewMode = "tech";
const techError = banner("error","alert","callout err");
assert.match(techError,/Failed to install weekly/);
assert.match(techError,/<small class="tech-only">raw-detail &lt;weekly&gt;<\/small>/);
clickNotice("dismiss-uri-action");
assert.equal(state.uri_action,null);
assert.doesNotMatch(appEl.innerHTML,/uriActionBanner/);
assert.deepEqual(calls,[["/api/uri-action/dismiss","POST"]]);
state.uri_action = {...failedInstall};
render();
assert.doesNotMatch(appEl.innerHTML,/uriActionBanner/);
state.uri_action = {...failedInstall,slug:"daily"};
assert.match(banner("error","alert","callout err"),/Failed to install daily/);
viewMode = "simple";
lang = "zh";
activeTab = "clients";

for (const title of ["客户晨会 / Customer Morning Brief", "周报 / 日报", "资料摘要助手 / Document Digest",
                     "Sales / Marketing / Ops", "PDF/Word/Excel 总结", "PDF/Users/Word"]) {
  assert.equal(humanText(title, "hidden"), title);
}
for (const path of ["~/skills/demo", "~/.codex/config.toml", "./skills/demo", "../config.toml", "/.codex",
  "/Users/alice/skills", "/home/alice/.codex/skills", "/var/log/yue", "/tmp/skill-1", "/etc/hosts",
  "/opt/yue/bin", "/usr/local/bin", "C:\\Users\\alice\\.codex", "https://example.com/foo",
  "0123456789abcdef0123456789abcdef", "错误：/private/secret", "/Library/Preferences"]) {
  assert.equal(humanText(path, "hidden"), "hidden", path);
}
assert.equal(simpleError("INVALID_CREDENTIALS")[0], "账号或密码错误");
lang = "en";
assert.deepEqual(simpleError("INVALID_CREDENTIALS"), ["Incorrect account or password", "Check your account and password and try again"]);
const fail = () => toastError({code:"INVALID_CREDENTIALS"});
fail();
assert.match(toastEl.innerHTML,/toast-error/);
toast("saved");
assert.equal(errorToast,null);
assert.doesNotMatch(toastEl.innerHTML,/toast-error/);
assert.equal(timers.get(toastTimer),3000);
fail();
assert.equal(timers.size,0);
state = {logged_in:true};
livePollTimer = 1;
api = async () => state;
renderHeader = renderPreserveScroll = renderSignIn = render = noop;
await refreshLiveState();
await runGatewayProbe(true);
assert.ok(errorToast);
const retry = () => assert.equal(errorToast,null);
refreshAll = runGatewayProbe = loadSkills = loadLocalSkills = loadConnectorsStatus = syncConnectorsStatus = retry;
syncClients = restoreSingleClient = saveStdioEnv = installSkill = syncAllSkills = setupOffice = retry;
startPair = browserSSO = importOnboardRaw = changeLocalSkill = retry;
submitPasswordLogin = submitKeyConnect = pushLocalSkill = retry;
for (const action of ["refresh-all","run-probe","reload-skills","scan-local-skills","refresh-authorization",
  "sync-connectors-status","sync-selected-clients","sync-client","restore-client","save-stdio-env",
  "install-skill","sync-all-skills","office-cli-setup","pair-start","oidc-pair","import-onboard-token",
  "resolve-conflict","fork-local","goto-tab","set-skill-subtab","switch-auth-tab"]) {
  fail();
  const el = {dataset:{action},getAttribute:name=>name==="data-id" ? "id" : ""};
  document.click({preventDefault:noop,target:{closest:()=>el}});
  assert.equal(errorToast,null,action);
  assert.doesNotMatch(toastEl.innerHTML,/toast-error/);
}
for (const action of ["submit-pair","submit-password-login","submit-key-connect","submit-skill-push"]) {
  fail();
  document.submit({preventDefault:noop,target:{closest:()=>({getAttribute:()=>action})}});
  assert.equal(errorToast,null,action);
}
`)

	var assets strings.Builder
	for _, name := range []string{"i18n", "ops", "usage", "portal-biz", "playground", "app"} {
		assets.WriteString(uxSource(t, "assets/"+name+".js") + "\n")
	}
	web := strings.TrimSuffix(strings.TrimSpace(assets.String()), "initialize();")

	run("LoginAndNotices", web, `
const bad = {code:"INVALID_CREDENTIALS",status:401};
for (const [locale,title,hint,expired] of [
  ["zh-CN","账号或密码错误","请核对账号与密码后重试","登录已过期，请重新登录"],
  ["en-US","Incorrect account or password","Check your account and password and try again","Session expired. Sign in again."]
]) {
  setLang(locale);
  assert.deepEqual(errorAdvice(bad),[title,hint]);
  assert.equal(errorAdvice({code:"UNAUTHORIZED",status:401})[0],expired);
}
let requests = 0;
api = async () => { requests++; return {}; };
state.auth = {};
renderLogin();
assert.match(app.innerHTML,/login-lang-btn[^>]*>中文/);
message(bad,true);
await action("toggle-lang");
assert.equal(requests,0);
assert.match(app.innerHTML,/login-lang-btn[^>]*>EN/);
assert.equal(activeError,bad);
assert.equal(notice.className,"error");
assert.match(notice.innerHTML,/账号或密码错误/);
render = initialize = noop;
await action("toggle-view-mode");
assert.equal(activeError,bad);
message("success");
assert.equal(activeError,null);
assert.equal(notice.className,"");
assert.equal(notice.innerHTML,"<div>success</div>");
assert.equal(timers.get(noticeTimer),3000);
noticeTimer();
assert.equal(notice.innerHTML,"");
message("saved");
message(bad,true);
assert.equal(timers.size,0);
submitPortalLogin = async () => { assert.equal(activeError,null); };
await node("#login").submit(submitEvent(node("#login")));
assert.equal(activeError,null);
state.auth.oidc = true;
api = async path => {
  assert.equal(path,"/auth/oidc/tenants");
  return {items:[{tenant_id:"t",tenant_name:"Workspace"}]};
};
await action("toggle-lang");
assert.match(app.innerHTML,/id="tenant-choice"/);
for (const retry of [() => document.submit(submitEvent({id:"playground-form"})),
                     () => window.hashchange(), () => switchPortalTab("overview"), () => done()]) {
  message(bad,true);
  await retry();
  assert.equal(activeError,null);
  assert.doesNotMatch(notice.innerHTML,/toast-close/);
}
`)

	run("BudgetAndKeys", web, `
state.me = {tenant_id:"t", member_id:"m"};
let budget = {limit_micro:null, used_micro:2500000, remaining_micro:0};
const writes = [];
api = async (path,opts={}) => {
  if (opts.method) writes.push([path,opts.method]);
  return path.includes("/me/budget") ? budget : {items:[]};
};
for (const locale of ["zh-CN","en-US"]) {
  setLang(locale);
  const home = await renderQuickStartHome();
  assert.ok(home.includes(L("本月已用费用","Spent this month")));
  assert.ok(home.includes(L("不限额","Unlimited")));
  assert.ok(home.includes(fmtMoney(2500000)));
  assert.ok(!home.includes(L("本月剩余额度","Remaining this month")));
}
budget = {...budget, limit_micro:10000000, remaining_micro:7500000};
const capped = await renderQuickStartHome();
assert.match(capped,/Remaining this month/);
assert.ok(capped.includes(fmtMoney(7500000)));
state.heroViewMode = "developer";
state.lastMintedToken = "new-key";
assert.match(renderHeroSetupInnerHTML(),/dismiss-minted-token[^>]*>Dismiss/);
assert.match(await renderKeysAndUsagePage(),/dismiss-minted-token[^>]*>Dismiss/);
render = initialize = noop;
savePersonalKeyLocal("new-key",true);
await action("dismiss-minted-token");
assert.equal(state.lastMintedToken,"");
assert.equal(getSavedPersonalKey(),"new-key");
for (const saved of ["new-key","other"]) {
  state.lastMintedToken = "new-key";
  savePersonalKeyLocal(saved,true);
  await action("revoke-api-key","k");
  assert.equal(state.lastMintedToken,"new-key");
  await node("form").submit(submitEvent(node("form")));
  assert.deepEqual(writes.at(-1),["/api/v1/me/api-keys/k","DELETE"]);
  assert.equal(state.lastMintedToken,"");
  assert.equal(getSavedPersonalKey(),saved === "other" ? "other" : "");
}
assert.doesNotMatch(await renderKeysAndUsagePage(),/dismiss-minted-token/);
`)

	run("SkillsAndAnalytics", web, `
state.me = {role:"admin",tenant_id:"t",member_id:"m"};
state.departments = [{id:"d",name:"Operations"}];
const skill = {skill_version_id:"v", slug:"demo/test", department_id:"d", summary:"Daily notes",
               scenario:" Daily notes ", steps_preview:["First step"]};
state.skills = [skill];
api = async () => ({items:[],totals:{}});
const card = renderEmployeeSkillCard(skill);
assert.equal(card.split("Daily notes").length,2);
assert.match(card,/Operations/);
assert.match(renderEmployeeSkillCard({...skill,scenario:"Meetings"}),/Meetings/);
for (const mode of ["simple","tech"]) {
  setViewMode(mode);
  const tech = mode === "tech";
  const usage = await renderAdminUsagePage();
  assert.equal(usage.includes("analytics-card-span-full"),!tech);
  assert.equal((usage.match(/<article class="analytics-card/g)||[]).length,tech ? 4 : 3);
  assert.equal(upstreamDetails('{"message":"raw"}',new Set()).includes("<pre>"),tech);
  openPublishSkillModal();
  assert.equal(dialog.innerHTML.includes("Gitleaks"),tech);
  await openSkillDocModal("v");
  assert.match(dialog.innerHTML,/data-action="copy-text" data-value="https:\/\/portal\.test\/#skills\?install=demo%2Ftest">复制分享链接/);
}
state.skillDrafts = [skill];
await openSkillDocModal("v");
assert.doesNotMatch(dialog.innerHTML,/复制分享链接/);
`)

	run("OpsAndAdmin", web, `
state.me = {role:"ops",member_id:"m"};
setLang("en-US");
const channel = {id:"ch",public_name:"model",display_name:"Route",provider_type:"openai",
  upstream_base_url:"https://upstream.test",protocol:"responses",enabled:true,has_api_key:true,circuit_state:"open"};
const caps = {daily_spend_micro:9876543,max_single_request_micro:123456,allow_proxy_failover:false};
const provider = {id:"p",name:"Provider"};
const writes = [];
let emptyPage = true;
api = async (path,opts={}) => {
  if (opts.method) {
    writes.push([path,opts.method,opts.data]);
    return {...opts.data,ok:true};
  }
  if (path === tenantModelGrant) return {effective_model_ids:[]};
  if (path === "/api/v1/ops/channels/status") return {items:[channel],groups:[{channels:[channel]}],summary:{total_channels:1,open_circuit_channels:1}};
  if (path === "/api/v1/tenant/guardrails") return caps;
  if (path.endsWith("/model-providers")) return {items:emptyPage ? [] : [provider]};
  return {items:path === modelChannelsPath && !emptyPage ? [channel] : []};
};
const first = await renderAdminChannelsPage();
assert.match(first,/Ask an admin/);
assert.doesNotMatch(await playgroundHTML(),/provider-wizard-open/);
assert.doesNotMatch(first,/provider-wizard-open|provider-preset-tile/);
emptyPage = false;
const page = await renderAdminChannelsPage();
assert.match(page,/Admin only/);
for (const actionName of ["channel-test","channel-toggle","channel-edit"]) assert.ok(page.includes(actionName));
const adminActions = ["provider-wizard-open","provider-edit","provider-sync-open","provider-sync-submit",
  "provider-delete","channel-quick-sub2api","channel-new","channel-add-backup","channel-delete",
  "channel-discover-wizard","discover-fetch","discover-import-submit","tenant-model-settings"];
for (const name of adminActions) {
  assert.ok(!page.includes('data-action="'+name+'"'),name);
  await action(name,"ch");
}
await openModelChannelDialogV080();
assert.equal(dialog.innerHTML,"");
assert.equal(writes.length,0);
const monitor = await renderAdminOpsPage();
for (const name of ["ops-probe-one","ops-reset-cooldown","ops-toggle-drain","channel-toggle",
                    "ops-probe-unhealthy","ops-reset-all-circuits"]) assert.ok(monitor.includes(name), name);
const disabled = (html,name) => new RegExp('name="'+name+'"[^>]*disabled').test(html);
for (const name of ["daily_spend_cny","max_single_request_cny","allow_proxy_failover"]) assert.ok(disabled(monitor,name));
for (const name of ["rpm_limit","tpm_limit","max_concurrency"]) assert.ok(!disabled(monitor,name));
const guard = node("guard");
guard.fields = {daily_spend_cny:"0",max_single_request_cny:"500",rpm_limit:"5",tpm_limit:"600",max_concurrency:"2",allow_proxy_failover:"on"};
await saveGuardrails(guard);
assert.deepEqual(writes.pop(),["/api/v1/tenant/guardrails","PUT",{...caps,rpm_limit:5,tpm_limit:600,max_concurrency:2}]);

const form = node("#model-channel-form");
form.elements = {output_cny_per_million:node("out"),wholesale_output_cny_per_1m:node("wholesale")};
form.querySelector = sel => /calc-|catalog-select/.test(sel) ? null : node(sel);
form.fields = {display_name:" New ",channel_group:" Team ",priority:"2",weight:"50",api_key:"ignored",
               custom_headers:"ignored",upstream_base_url:"ignored",input_cny_per_million:"100"};
initialize = noop;
for (const mode of ["simple","tech"]) {
  setViewMode(mode);
  await action("channel-edit","ch");
  const html = dialog.innerHTML;
  assert.match(html,/channel-probe/);
  assert.match(html,/Configured/);
  assert.doesNotMatch(html,/channel-catalog-select|channel-preset|discount-quick|calc-ws-pct|calc-rt-pct|name="api_key"|custom_headers/);
  for (const name of ["public_name","provider_type","protocol","upstream_base_url","upstream_model","source_kind",
    "input_limit","output_limit","price_version","input_cny_per_million","cached_input_cny_per_million","output_cny_per_million",
    "wholesale_input_cny_per_1m","wholesale_cached_cny_per_1m","wholesale_output_cny_per_1m"]) assert.ok(disabled(html,name),name);
  for (const name of ["display_name","channel_group","priority","weight","enabled"]) assert.ok(!disabled(html,name),name);
  await action("channel-probe","ch");
  assert.deepEqual(writes.pop(),[modelChannelsPath+"/probe","POST",{channel_id:"ch",provider:"openai",
    protocol:"responses",upstream_url:channel.upstream_base_url,upstream_model:"model"}]);
  await form.submit(submitEvent(form));
  assert.deepEqual(writes.pop(),[modelChannelsPath+"/ch","PATCH",{
    display_name:"New",channel_group:"Team",priority:2,weight:50,enabled:false}]);
}
state.me.role = "admin";
const admin = await renderAdminChannelsPage();
assert.match(await playgroundHTML(),/provider-wizard-open/);
for (const name of ["provider-wizard-open","provider-sync-open","provider-edit","provider-delete","channel-delete","channel-add-backup"]) {
  assert.ok(admin.includes(name),name);
}
await action("channel-edit","ch");
assert.match(dialog.innerHTML,/name="api_key" type="password"/);
assert.match(dialog.innerHTML,/channel-catalog-select/);
assert.ok(!disabled(dialog.innerHTML,"input_cny_per_million"));
const adminGuardrails = renderGuardrails(caps);
for (const name of ["daily_spend_cny","allow_proxy_failover"]) assert.ok(!disabled(adminGuardrails,name));
await saveGuardrails(guard);
assert.equal(writes.pop()[2].allow_proxy_failover,true);
delete guard.fields.allow_proxy_failover;
await saveGuardrails(guard);
assert.equal(writes.pop()[2].max_single_request_micro,500000000);
`)
}
