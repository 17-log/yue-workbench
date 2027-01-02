package web

import "testing"

func TestV106OfficeCLIPresetsUnifiedWeb(t *testing.T) {
	v105Run(t, `
for (const [key, command, pkg, auth] of [
  ["dingtalk_cli","dws","dingtalk-workspace-cli","dws auth login"],
  ["feishu_cli","lark-cli","@larksuite/cli","lark-cli auth login"],
  ["wecom_cli","wecom-cli","@wecom/cli","wecom-cli auth init"]
]) {
  const p = OFFICE_CONNECTOR_PRESETS[key];
  assert.deepEqual([p.command,p.package,p.install_hint,p.auth_command],
    [command,pkg,"npm install -g "+pkg,auth]);
}
`)
}

func TestV106SimpleModeHomeReadinessAndFirstTask(t *testing.T) {
	v105Run(t, `
api = async path => path === "/api/v1/models?limit=100"
  ? {items:[{enabled:true,display_name:"A&B"},{enabled:false}]} : {items:[]};
state.localBridge = {logged_in:true,conflicts:[],sync_errors:[],installed_skills:["a","b"]};
for (const lang of ["zh-CN","en-US"]) {
  localStorage.setItem(YUE_PREF_KEYS.lang,lang);
  for (const mode of ["simple","tech"]) {
    document.documentElement.dataset.viewMode = mode;
    const home = await renderQuickStartHome();
    assert.doesNotMatch(home,/\s(?:style|on\w+)\s*=/i);
    const start = home.indexOf('class="readiness-strip"');
    const end = home.indexOf("</details>",start);
    assert.ok(start >= 0 && end > start && home.indexOf("agent-install-card") > end);
    const guide = home.slice(start,end);
    assert.equal(guide.match(/class="readiness-node\b/g).length,4);
    assert.equal(guide.match(/class="first-task-step\b/g).length,3);
    for (const label of lang === "zh-CN"
      ? ["模型入口","模型渠道","办公工具","已装技能","一起完成第一项任务","1 个可用 · A&amp;B","已安装 2 个"]
      : ["Model access","Model channels","Office tools","Skills","Complete your first task","1 available · A&amp;B","Installed 2 skills"])
      assert.ok(guide.includes(label),label);
    assert.ok(home.includes(L("通过 AI Agent 安装","Install with an AI agent")));
    assert.ok(guide.includes("2 / 3"));
    if (mode === "simple") {
      assert.doesNotMatch(guide,/API key|网关|签发密钥|gateway|key needed|Codex|Claude Code/i);
      assert.ok(guide.includes(L("连接你的 AI 助手","Connect your AI assistant")));
      state.localBridge.pair_pending = true;
      const pending = await renderQuickStartHome();
      assert.ok(pending.includes(L("待连接","Not connected")) && pending.includes("1 / 3"));
      state.localBridge.pair_pending = false;
    }
  }
}
`)
}

func TestV106ModelCatalogSyncAndNoCatalogZeroFallback(t *testing.T) {
	v105Run(t, `
const src = require("node:fs").readFileSync("../management/model_catalog.go","utf8");
const builtin = src.split("var builtinModelCatalog =")[1].split("\n}")[0];
const catalog = new Map();
for (const [,model,fields] of builtin.matchAll(/\{Model:\s*"([^"]+)"([^}]+)}/g)) {
  catalog.set(model, ["OfficialInputCNY1M","OfficialCachedCNY1M","OfficialOutputCNY1M","InputLimit","OutputLimit"]
    .map(key => Number(fields.split(key+":")[1].split(",")[0])));
}
assert.deepEqual(catalog.get("gpt-5.2-codex"),[12.69,1.27,101.5,272000,65536]);
assert.ok(FALLBACK_MODEL_CATALOG.length >= 8);
for (const p of FALLBACK_MODEL_CATALOG)
  assert.deepEqual([p.official_input_cny_1m,p.official_cached_cny_1m,p.official_output_cny_1m,p.input_limit,p.output_limit],catalog.get(p.model),p.model);
for (const p of UNIFIED_PROVIDER_PRESETS) {
  if (!catalog.has(p.model)) {
    assert.ok(["vllm","openai_compatible"].includes(p.id),p.id);
    continue;
  }
  assert.deepEqual([Number(p.ip),Number(p.cp),Number(p.op),p.input_limit,p.output_limit],catalog.get(p.model),p.id);
}
state.me.role = "admin";
let body;
showDialog = (_,html) => { body = html; };
node("#model-channel-form").elements = new Proxy({}, {get:(_,key)=>node(key)});
await openModelChannelDialogV080({public_name:"unknown",display_name:"Custom",
  input_cny_per_million:17,cached_input_cny_per_million:3,output_cny_per_million:49});
assert.match(body,/data-off-in="17" data-off-cache="3" data-off-out="49"/);
assert.match(body,/id="channel-official-bench"[^>]*>当前费率基准：输入 ¥17/);
`)
}

func TestV106HideWholesaleAndMarginWhenOmitted(t *testing.T) {
	v105Run(t, `
document.documentElement.dataset.viewMode = "tech";
usageWallet = async () => ({available_micro_cny:9e6,limit_micro_cny:20e6,reserved_micro_cny:1e6});
let drawer;
showDialog = (_,html) => { drawer = html; };
const row = {day:"2026-01-01",model:"test",model_name:"test",public_name:"test",retail_micro:8e6,
  settled_micro:8e6,standard_micro:8e6,reserved_micro:9e6,adjustment_micro:1e6,state:"settled",requests:1};
const cost = {wholesale_micro:3e6,margin_micro:4e6};
for (const lang of ["zh-CN","en-US"]) {
  localStorage.setItem(YUE_PREF_KEYS.lang,lang);
  for (const role of ["admin","ops","finance","dept_admin"]) {
    state.me.role = role;
    const fallback = buildFallbackSub2Analytics({},"30d","day");
    const allowed = ["admin","finance"].includes(role);
    assert.equal(fallback.wholesale_visible,allowed);
    for (const field of Object.keys(cost)) assert.equal(field in fallback.totals,allowed);
    for (const fields of [{...cost,wholesale_visible:false},{},{wholesale_micro:null},
      {wholesale_micro:""},{wholesale_micro:"invalid"},{...cost,wholesale_visible:true}]) {
      const sample = {...row,...fields};
      const a = {wholesale_visible:fields.wholesale_visible,totals:{...sample,total_members:2,active_members:1},
        by_model:[sample],by_channel:[sample],daily_series:[sample]};
      api = async path => path.includes("/analytics") ? a : sample;
      drawer = "";
      await showUsageDetail("id");
      assert.ok(drawer.includes("test"));
      const roi = await renderFinOpsROITab({finopsBreakdown:"by_model"});
      const model = renderFinOpsBreakdown(a,"by_model");
      const channel = renderFinOpsBreakdown(a,"by_channel");
      const chart = renderDailyTrendSVG(a.daily_series,fields.wholesale_visible !== false);
      for (const html of [roi,model,channel,chart,drawer]) {
        assert.doesNotMatch(html,/undefined|NaN|¥0\.00/);
        if (!fields.wholesale_visible)
          assert.doesNotMatch(html,/上游成本|采购|毛利|wholesale|margin|gross profit|upstream cost/i);
      }
      if (fields.wholesale_visible) {
        assert.match(roi,/零售与采购毛利|Gross profit/);
        assert.match(chart,/chart-bar-wholesale/);
        assert.match(model,/采购成本 \/ 毛利|Wholesale \/ Margin/);
        assert.ok(model.includes(fmtMoney(cost.margin_micro)));
        for (const html of [channel,drawer]) assert.match(html,/采购成本|Wholesale cost/);
        for (const tab of ["by_model","by_channel"]) {
          const mixed = renderFinOpsBreakdown({...a,[tab]:[sample,row]},tab);
          assert.match(mixed,/<td[^>]*>—<\/td>/);
          assert.doesNotMatch(mixed,/NaN|undefined|¥0\.00/);
        }
      }
    }
  }
}
assert.equal(isWholesaleVisible({totals:{wholesale_micro:1}}),false);
assert.equal(isWholesaleVisible({totals:{wholesale_micro:0,margin_micro:0}}),true);
`)
}
