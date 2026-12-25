package web

import (
	"os/exec"
	"strings"
	"testing"
)

func TestV104A11BrowserApprovalWithCSRF(t *testing.T) {
	app := uxSource(t, "assets/app.js")
	for _, anchor := range []string{"authorizeID()", "authorization_id: authorizeID()", "/api/v1/device-authorizations/", "/api/v1/device-authorizations/confirm", "member_api_key.client_login", "member_api_key.client_logout", "member_api_key.device_login", "get scope_mode()", "get scopes()"} {
		if !strings.Contains(app, anchor) {
			t.Errorf("missing %q", anchor)
		}
	}
	if out, err := exec.Command("node", "--check", "assets/app.js").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	var scripts strings.Builder
	for _, name := range []string{"i18n", "ops", "usage", "portal-biz", "playground", "app"} {
		scripts.WriteString(uxSource(t, "assets/"+name+".js") + "\n")
	}
	source := strings.TrimSuffix(strings.TrimSpace(scripts.String()), "initialize();")
	const checks = `
setLang("zh-CN");
const id = "ad43e5df-ad0c-4287-b776-10883cefe0e0";
location.pathname = "/";
location.search = "?authorize=" + id;
location.href = location.origin + "/" + location.search;
const replaced = [], calls = [];
history.replaceState = (...args) => replaced.push(args);
let redirect;
location.assign = url => redirect = url;
let request = {authorization_id:id,kind:"cli",client_name:"YUE <Work>",os:"linux",arch:"arm64",
  scopes:["profile:read","skills:read","skills:write","budget:read","usage:read","connectors:read","gateway:invoke","ops:read"],
  scopes_allowed:true,expires_at:"2026-12-25T08:00:00Z"};
const fetch = async (path,init) => {
  calls.push({path,init});
  const data = {
    "/auth/config":{oidc:true},
    "/auth/oidc/start":{authorization_url:"https://id.example.test/start"},
    "/api/v1/me":{member_id:"m",role:"admin",display_name:"<Me>",csrf_token:"session-csrf"},
    ["/api/v1/device-authorizations/"+id]:request,
    "/api/v1/device-authorizations/confirm":{status:"confirmed"}
  };
  assert.ok(path in data,path);
  return {ok:true,json:async()=>data[path]};
};
await beginOIDC();
assert.equal(JSON.parse(calls.pop().init.body).authorization_id,id);
assert.equal(redirect,"https://id.example.test/start");
await initialize();
assert.deepEqual(calls.map(c=>c.path),["/auth/config","/api/v1/me","/api/v1/device-authorizations/"+id]);
assert.equal(calls.at(-1).init.method,"GET");
for (const label of ["YUE &lt;Work&gt;","linux / arm64","查看本人身份","搜索与安装技能","上传技能","查看预算","查看用量",
  "查看办公工具","调用模型与 MCP","查看运维状态",'name="user_code"','value="approve">授权','value="deny">拒绝',request.expires_at]) {
  assert.ok(app.innerHTML.includes(label),label);
}
assert.doesNotMatch(app.innerHTML,/<Work>|<Me>/);
const form = {id:"authorize-client",dataset:{id},fields:{user_code:""}};
const submit = value => document.submit({...submitEvent(form),submitter:{value}});
await submit("approve");
assert.equal(calls.length,3);
form.fields.user_code = "ABCD1234";
for (const decision of ["approve","deny"]) {
  if (decision === "deny") {
    request.scopes_allowed = false;
    await render();
    assert.match(app.innerHTML,/超出当前角色/);
    assert.match(app.innerHTML,/value="approve" disabled/);
  }
  await submit(decision);
  const {path,init} = calls.at(-1);
  assert.equal(path,"/api/v1/device-authorizations/confirm");
  assert.equal(init.method,"POST");
  assert.equal(init.headers["X-CSRF-Token"],"session-csrf");
  assert.deepEqual(JSON.parse(init.body),{authorization_id:id,user_code:"ABCD1234",decision});
  assert.deepEqual(replaced.pop(),[null,"","/#home"]);
  assert.ok(app.innerHTML.includes(decision==="approve"?"已授权":"已拒绝登录"));
}
request = {authorization_id:id,device_alias:"Legacy",os:"macos",arch:"x64",expires_at:request.expires_at};
await render();
assert.match(app.innerHTML,/Legacy.*macos \/ x64/);
assert.match(app.innerHTML,/当前角色的全部权限/);
setLang("en-US");
request.scopes=["profile:read"];
await render();
assert.match(app.innerHTML,/View my profile/);
location.search="?authorize=../bad";
assert.equal(authorizeID(),"");
`
	cmd := exec.Command("node", "-")
	cmd.Stdin = strings.NewReader("(async()=>{\n\"use strict\";\n" + uxBrowser + source + "\n" + checks + "\n})().catch(err=>{console.error(err);process.exitCode=1;});")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}
