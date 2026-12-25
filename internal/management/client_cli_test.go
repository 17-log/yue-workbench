package management

import (
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/internal/skillpack"
)

type cliTestEnv struct {
	*a2Env
	department, user, token string
}

func newCLIEnv(t *testing.T) *cliTestEnv {
	t.Helper()
	e := newA2Env(t)
	dept := e.dept("研发部", 3000)
	member := e.member("小李", "member", dept)
	return &cliTestEnv{e, dept, member, e.key(member)}
}

func (e *cliTestEnv) get(path string, status int, out any) string {
	e.t.Helper()
	w := e.call("", "GET", "/api/v1/client/"+path, nil, status, out, "Authorization", "Bearer "+e.token)
	if status == 200 {
		var result struct{ OK bool }
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || !result.OK {
			e.t.Fatalf("%s: missing ok=true: %s", path, w.Body.String())
		}
	}
	return w.Body.String()
}

func (e *cliTestEnv) skill(slug, name, summary string, published int) {
	e.t.Helper()
	if err := e.s.ensureSkillPipelineSchema(e.t.Context()); err != nil {
		e.t.Fatal(err)
	}
	e.exec(`INSERT INTO skills(id,tenant,author,slug,name,summary) VALUES($1,$2,$3,$4,$5,$6)`,
		"id-"+slug, e.tenant, e.admin, slug, name, summary)
	e.exec(`INSERT INTO skill_versions(id,skill,author,version,state,manifest,archive,created,published_at)
		VALUES($1,$2,$3,'1.0','published',$4,$5,1,$6)`, "v-"+slug, "id-"+slug, e.admin, []byte("{}"), []byte{}, published)
}

func (e *cliTestEnv) install(slug, member string) {
	e.t.Helper()
	e.exec(`INSERT INTO member_skill_installs(tenant,member,skill,skill_version,slug) VALUES($1,$2,$3,$4,$5)`,
		e.tenant, member, "id-"+slug, "v-"+slug, slug)
}

func (e *cliTestEnv) search(params string, total int, want ...string) []clientSkillHit {
	e.t.Helper()
	before, enrich := skillArchiveReads.Load(), skillEnrichmentCalls.Load()
	var got struct {
		Query string
		Total int
		Items []clientSkillHit
	}
	e.get("skills/search?"+params, 200, &got)
	if skillArchiveReads.Load() != before || skillEnrichmentCalls.Load() != enrich {
		e.t.Fatal("search hydrated skill archives or enrichment")
	}
	q, err := url.ParseQuery(params)
	if err != nil {
		e.t.Fatal(err)
	}
	if got.Query != strings.TrimSpace(q.Get("q")) || got.Total != total || got.Items == nil {
		e.t.Fatalf("%s: %+v", params, got)
	}
	var slugs []string
	for _, item := range got.Items {
		if item.Tags == nil || item.RequiredConnectors == nil || item.RiskLevel == "" {
			e.t.Fatalf("missing metadata: %+v", item)
		}
		slugs = append(slugs, item.Slug)
	}
	if (want != nil || total == 0) && !slices.Equal(slugs, want) {
		e.t.Fatalf("%s: got %v, want %v", params, slugs, want)
	}
	return got.Items
}

func TestClientCLISearch(t *testing.T) {
	e := newCLIEnv(t)
	e.skill("report", "季度简报", "", 2)
	e.skill("named", "REPORT", "", 1)
	e.skill("report-kit", "汇总", "", 3)
	e.skill("summary", "总览", "Report builder", 4)
	e.skill("my-report", "库存", "", 5)
	e.skill("other", "其他", "My Report", 6)
	e.skill("split", "Report for teams", "Kit", 7)
	e.skill("phrase", "Tool", "Use report kit", 8)
	e.exec("INSERT INTO tenant_default_skills(tenant,skill_version,position) VALUES($1,'v-other',1)", e.tenant)
	e.install("summary", e.user)
	e.search("q=+RePoRT+", 8, "report", "named", "split", "report-kit", "summary", "my-report", "other", "phrase")
	e.search("q=report+kit", 3, "phrase", "split", "report-kit")
	var fallback struct {
		Match string
		Total int
		Items []clientSkillHit
	}
	e.get("skills/search?q=report+missing", 200, &fallback)
	if fallback.Match != "any" || fallback.Total != 8 || len(fallback.Items) != 8 {
		t.Fatalf("unexpected fallback: %+v", fallback)
	}
	e.search("q=missing+absent", 0)

	e.skill("margin", "利润助手", "统计SKU毛利", 9)
	e.exec(`UPDATE skills SET category='Finance财务',tags='["成本","Store","Été"]' WHERE slug='margin'`)
	e.exec("UPDATE skill_versions SET author=$1 WHERE id='v-margin'", e.user)
	e.exec("UPDATE members SET name='小李Alice' WHERE id=$1", e.user)
	e.exec(`INSERT INTO skill_pipeline_meta(skill_version,scenario,has_scripts,risk_level,required_connectors_json)
		VALUES('v-margin','月末Review',1,'medium','["erp"]')`)
	e.install("margin", e.user)
	for _, q := range []string{"利润", "MARGIN", "sku毛利", "月末REVIEW", "finance财务", "ÉTÉ", "小李ALICE", "成本 review"} {
		e.search("q="+url.QueryEscape(q), 1, "margin")
	}
	item := e.search("category=+FINANCE财务+&tags=成本,+store&tag=été&tags=", 1, "margin")[0]
	if item.SkillID != "id-margin" || item.VersionID != "v-margin" || item.Version != "1.0" || item.DisplayName != "利润助手" ||
		item.AuthorName != "小李Alice" || item.Scenario != "月末Review" || item.InstallCount != 1 || !item.InstalledByMe ||
		!item.HasScripts || item.RiskLevel != "medium" || !slices.Equal(item.RequiredConnectors, []string{"erp"}) {
		t.Fatal(item)
	}
	e.search("tags=成本&tags=missing", 0)
	e.search("category=Finance", 0)
	e.search("tags=Stor", 0)
	e.exec("UPDATE skill_pipeline_meta SET risk_level='' WHERE skill_version='v-margin'")
	if e.search("q=margin", 1, "margin")[0].RiskLevel != "low" {
		t.Fatal("empty risk should default to low")
	}
	e.exec("DELETE FROM skill_pipeline_meta")
	if h := e.search("q=margin", 1, "margin")[0]; h.RiskLevel != "low" || h.HasScripts || h.Scenario != "" {
		t.Fatal(h)
	}
	for _, params := range []string{"q=" + strings.Repeat("文", 201), "q=a%0Ab", "category=" + strings.Repeat("x", 81),
		"tags=" + strings.Repeat("a", 41), "tag=" + strings.Repeat("a,", 10) + "z", "limit=bad", "limit="} {
		e.get("skills/search?"+params, 400, nil)
	}
}

func TestClientCLISearchOrderAndLimit(t *testing.T) {
	e := newCLIEnv(t)
	e.exec("UPDATE skills SET archived=1")
	for i, slug := range []string{"top", "popular", "zulu", "alpha", "newer"} {
		e.skill(slug, "排序", "", min(i+1, 3))
	}
	e.exec("UPDATE skill_versions SET published_at=5 WHERE id='v-newer'")
	e.exec("INSERT INTO tenant_default_skills(tenant,skill_version,position) VALUES($1,'v-top',1)", e.tenant)
	e.install("popular", e.admin)
	e.install("popular", e.user)
	e.install("zulu", e.user)
	e.exec("UPDATE member_skill_installs SET installed=0 WHERE skill='id-zulu'")
	for _, params := range []string{"", "q=排序"} {
		got := e.search(params, 5, "top", "popular", "newer", "alpha", "zulu")
		if !got[0].IsDefault || got[1].InstallCount != 2 || !got[1].InstalledByMe || got[4].InstalledByMe {
			t.Fatal(got)
		}
	}
	for i := range 55 {
		e.skill(fmt.Sprintf("bulk-%02d", i), "排序", "", 10+i)
	}
	e.search("limit=-4", 60, "top")
	for params, n := range map[string]int{"": 20, "limit=500": 50, "limit=3": 3} {
		items := e.search(params, 60)
		if len(items) != n || items[0].Slug != "top" || items[1].Slug != "popular" || items[2].Slug != "bulk-54" {
			t.Fatal(params, items)
		}
	}
}

func TestClientCLISkillVisibility(t *testing.T) {
	e := newCLIEnv(t)
	for _, slug := range []string{"hidden", "draft", "revoked", "archived", "foreign", "granted", "local"} {
		e.skill(slug, "隔离", "", 1)
	}
	other := e.dept("销售部", 0)
	e.exec("UPDATE skills SET department=$1 WHERE slug IN ('hidden','granted')", other)
	e.exec("UPDATE skills SET department=$1 WHERE slug='local'", e.department)
	e.exec("INSERT INTO skill_department_grants(skill,department) VALUES('id-granted',$1)", e.department)
	e.exec("UPDATE skills SET archived=1 WHERE slug='archived'")
	e.exec("UPDATE skill_versions SET state='draft' WHERE id='v-draft'")
	e.exec("UPDATE skill_versions SET state='revoked' WHERE id='v-revoked'")
	e.exec("INSERT INTO tenants(id,name) VALUES('foreign','外部企业')")
	e.exec("INSERT INTO members(id,tenant,name,role) VALUES('outside','foreign','外部','admin')")
	e.exec("UPDATE skills SET tenant='foreign',author='outside' WHERE slug='foreign'")
	e.exec("UPDATE skill_versions SET author='outside' WHERE id='v-foreign'")
	e.search("q=隔离", 2, "granted", "local")
	for _, slug := range []string{"hidden", "draft", "revoked", "archived", "foreign"} {
		for _, ref := range []string{slug, "id-" + slug, "v-" + slug} {
			e.get("skills/"+ref+"/show", 404, nil)
		}
	}
	e.get("skills/granted/show", 200, nil)
}

func TestClientCLISkillShow(t *testing.T) {
	e := newCLIEnv(t)
	e.skill("daily", "日报", "生成日报", 1)
	legacy := "---\nname: daily\ndescription: 旧版\n---\n# 日报\n"
	e.exec("UPDATE skill_versions SET archive=$1 WHERE id='v-daily'", makeSkillZipBytes(t, map[string][]byte{"SKILL.md": []byte(legacy)}))
	clean := "# 日报\n1. 读取数据\n2. 生成报告\n"
	md := "<!-- yue:skill=daily@2.0 -->\n" + clean
	archive := makeSkillZipBytes(t, map[string][]byte{"SKILL.md": []byte(md), "scripts/read.py": []byte("import os\nprint(os.environ.get('LANG'))")})
	e.exec(`INSERT INTO skill_versions(id,skill,author,version,state,manifest,archive,created)
		VALUES('new','id-daily',$1,'2.0','published',$2,$3,1),('pending','id-daily',$1,'3.0','draft',$2,$3,2)`,
		e.admin, []byte("{}"), archive)
	meta := extractSkillPipelineMeta(nil, archive, "每天收工", nil, []string{"reports"})
	if err := saveSkillPipelineMeta(t.Context(), e.s.DB, "new", meta); err != nil {
		t.Fatal(err)
	}
	e.exec("INSERT INTO tenant_default_skills(tenant,skill_version,position) VALUES($1,'new',1)", e.tenant)
	e.install("daily", e.user)
	if item := e.search("q=daily", 1, "daily")[0]; item.VersionID != "new" || !item.IsDefault {
		t.Fatal(item)
	}
	type detail struct {
		clientCLISkill
		MD       string `json:"skill_md"`
		Clean    string `json:"skill_md_clean"`
		Install  string `json:"install_command"`
		Files    []string
		Steps    []string           `json:"steps_preview"`
		Findings []SkillRiskFinding `json:"risk_findings"`
	}
	for _, ref := range []string{"daily", "id-daily", "new", "%20daily%20"} {
		var got detail
		e.get("skills/"+ref+"/show", 200, &got)
		if got.VersionID != "new" || got.SkillID != "id-daily" || got.Version != "2.0" || got.MD != md || got.Clean != clean ||
			got.Install != "yue skills install daily" || got.Tags == nil || !got.IsDefault || !got.InstalledByMe || !got.HasScripts ||
			got.RiskLevel != "medium" || len(got.Findings) == 0 || got.Scenario != "每天收工" ||
			!slices.Equal(got.Files, []string{"SKILL.md", "scripts/read.py"}) || !slices.Equal(got.Steps, []string{"读取数据", "生成报告"}) ||
			!slices.Equal(got.RequiredConnectors, []string{"reports"}) {
			t.Fatalf("%s: %+v", ref, got)
		}
	}
	e.get("skills/pending/show", 404, nil)
	var count int
	if err := e.s.DB.QueryRow(`SELECT COUNT(*) FROM skill_activity WHERE tenant=$1 AND skill='id-daily' AND skill_version='new' AND kind='skill.cli_show'`, e.tenant).Scan(&count); err != nil || count != 4 {
		t.Fatal(count, err)
	}
	var old detail
	e.get("skills/v-daily/show", 200, &old)
	if old.VersionID != "v-daily" || old.IsDefault || old.MD != skillpack.InjectSkillMarker(legacy, "daily", "1.0") || old.Clean != legacy ||
		old.Steps == nil || old.Findings == nil || old.RequiredConnectors == nil || old.RiskLevel != "low" {
		t.Fatal(old)
	}
	e.skill("empty", "空模板", "", 1)
	var empty detail
	e.get("skills/empty/show", 200, &empty)
	if empty.MD != "" || empty.Clean != "" || empty.Tags == nil || empty.Steps == nil || empty.Findings == nil ||
		empty.RequiredConnectors == nil || empty.Files == nil {
		t.Fatal(empty)
	}
	e.exec("DROP TABLE skill_activity")
	e.get("skills/daily/show", 200, nil)
}

func TestClientCLIBudget(t *testing.T) {
	t.Setenv("YUE_FX_CNY_PER_USD", "7.81")
	e := newCLIEnv(t)
	now := time.Now().UTC()
	month := billingMonth(now, time.UTC)
	e.exec("UPDATE tenants SET billing_timezone='UTC',default_member_cap=6000 WHERE id=$1", e.tenant)
	e.exec("DELETE FROM member_caps WHERE member=$1", e.user)
	e.exec("INSERT INTO periods(tenant,subject,month,spent,reserved) VALUES($1,$2,$3,700,100)", e.tenant, e.user, month)
	e.configure(tenantGuardrails{RPMLimit: 30, TPMLimit: 1500, DailySpendMicro: 900, MaxSingleRequestMicro: 200, MaxConcurrency: 4, AllowProxyFailover: true})
	check := func(limit, spent, remaining int, pct float64, unlimited bool) map[string]any {
		t.Helper()
		var got map[string]any
		e.get("budget", 200, &got)
		for k, v := range map[string]any{"month": month, "currency": "CNY", "billing_mode": "prepaid_ledger", "fx_cny_per_usd": 7.81,
			"member_id": e.user, "limit_micro": float64(limit), "spent_micro": float64(spent), "reserved_micro": float64(100),
			"remaining_micro": float64(remaining), "usage_pct": pct, "unlimited": unlimited, "portal_budget_url": "/#keys?action=request-budget"} {
			if got[k] != v {
				t.Fatalf("%s want %v, got %+v", k, v, got)
			}
		}
		return got
	}
	check(3000, 700, 2200, 23.3, false)
	e.exec("UPDATE departments SET default_limit_micro=0 WHERE id=$1", e.department)
	check(6000, 700, 5200, 11.7, false)
	e.exec("UPDATE departments SET default_limit_micro=3000 WHERE id=$1", e.department)
	e.exec("INSERT INTO member_caps(tenant,member,cap) VALUES($1,$2,1200)", e.tenant, e.user)
	today := e.usage(e.user, e.department, "", now, 305)
	past := e.usage(e.user, e.department, "", now.Add(-25*time.Hour), 200)
	sample := e.usage(e.user, e.department, "", now.Add(-25*time.Hour), 999)
	old := e.usage(e.user, e.department, "", now.Add(-48*time.Hour), 999)
	held := e.usage(e.user, e.department, "", now, 50)
	e.usage(e.admin, "", "", now, 999)
	e.exec("UPDATE usage_requests SET month=$1 WHERE member=$2", month, e.user)
	e.exec("UPDATE usage_requests SET month='2000-01' WHERE id=$1", old)
	e.exec("UPDATE usage_requests SET sample_run='demo' WHERE id=$1", sample)
	e.exec("UPDATE usage_requests SET state='reserved' WHERE id=$1", held)
	got := check(1200, 505, 595, 42.1, false)
	if got["member_name"] != "小李" || got["department_name"] != "研发部" || got["can_request_budget"] != true {
		t.Fatal(got)
	}
	want := map[string]any{"rpm_limit": 30, "tpm_limit": 1500, "daily_spend_micro": 900, "daily_spent_micro": 355,
		"max_single_request_micro": 200, "max_concurrency": 4, "allow_proxy_failover": true}
	if j(got["guardrails"]) != j(want) {
		t.Fatal(got)
	}
	e.exec("INSERT INTO budget_rules(id,tenant,subject,effective_month,recurring,cap) VALUES('rule',$1,$2,$3,0,NULL)", e.tenant, e.user, month)
	check(0, 505, 0, 0, true)
	e.exec("UPDATE budget_rules SET cap=550 WHERE id='rule'")
	check(550, 505, 0, 91.8, false)
	e.exec("UPDATE budget_rules SET cap=0 WHERE id='rule'")
	check(0, 505, 0, 100, false)
	e.exec("UPDATE usage_requests SET amount=0 WHERE id IN ($1,$2)", today, past)
	e.exec("UPDATE members SET role='dept_admin',department='' WHERE id=$1", e.user)
	if got := check(0, 0, 0, 0, false); got["can_request_budget"] != false {
		t.Fatal(got)
	}
}

func TestClientCLIUsage(t *testing.T) {
	t.Setenv("YUE_FX_CNY_PER_USD", "7.91")
	e := newCLIEnv(t)
	type usage struct {
		Days     int
		Currency string
		FX       float64 `json:"fx_cny_per_usd"`
		Totals   clientUsageTotals
		Models   []clientUsageModel `json:"by_model"`
		Skills   []clientUsageSkill `json:"by_skill"`
		Recent   []clientUsageRequest
	}
	var empty usage
	e.get("usage", 200, &empty)
	if empty.Days != 7 || empty.Currency != "CNY" || empty.FX != 7.91 || empty.Totals != (clientUsageTotals{}) ||
		empty.Models == nil || empty.Skills == nil || empty.Recent == nil {
		t.Fatal(empty)
	}
	for _, q := range []string{"days=bad", "days=", "limit=1.5", "limit="} {
		e.get("usage?"+q, 400, nil)
	}
	e.skill("daily", "日报", "", 1)
	ch := e.channel("a2", "渠道甲", "official", 1)
	now := time.Now().UTC().Add(-time.Minute)
	record := func(user string, when time.Time, amount int64, slug, key string, latency int64) string {
		t.Helper()
		id := e.usage(user, e.department, ch.ID, when, amount)
		err := e.s.Ledger().RecordTelemetry(t.Context(), id, ledger.RequestTelemetry{ChannelID: ch.ID, HTTPStatus: 200, LatencyMS: latency,
			SkillSlug: slug, SkillVersion: "1.0", SkillInvocationKey: key})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	record(e.admin, now, 500, "daily", "other", 10)
	record(e.user, now.AddDate(0, 0, -91), 500, "daily", "outside", 10)
	record(e.user, now.Add(time.Hour), 500, "daily", "future", 10)
	sample := record(e.user, now, 500, "daily", "demo", 10)
	e.exec("UPDATE usage_requests SET sample_run='demo' WHERE id=$1", sample)
	first := record(e.user, now, 10, "daily", "one", 101)
	last := record(e.user, now, 20, "daily", "one", 102)
	e.exec("UPDATE usage_requests SET standard_micro=80,cached_tokens=31 WHERE id=$1", first)
	e.exec("UPDATE usage_requests SET endpoint='' WHERE id=$1", last)
	earlier := now.Add(-2 * time.Hour)
	modelB := e.usage(e.user, e.department, "", earlier, 45)
	e.exec("UPDATE usage_requests SET route='b',standard_micro=0,latency_ms=0 WHERE id=$1", modelB)
	for i, entry := range []struct {
		state  string
		status int
		code   string
	}{
		{"released", 500, ""}, {"released", 200, "upstream"}, {"released", 200, ""}, {"reconciliation_required", 200, ""},
	} {
		id := record(e.user, earlier, 900, "legacy", "", 500)
		e.exec("UPDATE usage_requests SET state=$1,http_status=$2,error_code=$3 WHERE id=$4", entry.state, entry.status, entry.code, id)
		if i >= 2 {
			e.exec("UPDATE usage_requests SET skill_slug='',skill_version='' WHERE id=$1", id)
		}
	}
	var got usage
	raw := e.get("usage", 200, &got)
	wantTotals := clientUsageTotals{Requests: 3, FailedRequests: 3, InputTokens: 300, OutputTokens: 60, TotalTokens: 360, CacheReadTokens: 91,
		CacheCreationTokens: 30, CacheHitRate: 30.33, ActualMicro: 75, StandardMicro: 145, AvgLatencyMS: 102}
	wantModels := []clientUsageModel{{"b", 1, 120, 45}, {"a2", 2, 240, 30}}
	wantSkills := []clientUsageSkill{{"legacy", "legacy", 2, 2, 240, 0, at(earlier.Unix())}, {"daily", "日报", 1, 2, 240, 30, at(now.Unix())}}
	if got.Totals != wantTotals || !slices.Equal(got.Models, wantModels) || !slices.Equal(got.Skills, wantSkills) {
		t.Fatal(raw)
	}
	wantLatest := clientUsageRequest{last, at(now.Unix()), "a2", "/v1/responses", "渠道甲", 200, 102, 120, 20, "daily", "1.0"}
	if len(got.Recent) != 7 || got.Recent[0] != wantLatest || got.Recent[1].ID != first || got.Recent[1].Endpoint != "/v1/chat/completions" ||
		got.Recent[2].ActualMicro != 0 || !strings.Contains(raw, `"skill_slug":""`) || !strings.Contains(raw, `"skill_version":""`) {
		t.Fatal(raw)
	}
	record(e.user, now.AddDate(0, 0, -8), 100, "daily", "old", 10)
	var short usage
	e.get("usage?days=-5&limit=0", 200, &short)
	if short.Days != 1 || len(short.Recent) != 1 || short.Recent[0] != wantLatest || short.Totals != wantTotals {
		t.Fatal(short)
	}
	for i := range 101 {
		record(e.user, now.AddDate(0, 0, -2), 1, fmt.Sprintf("tool-%03d", i), "", 0)
	}
	var wide usage
	e.get("usage?days=120&limit=101", 200, &wide)
	if wide.Days != 90 || len(wide.Recent) != 100 || len(wide.Skills) != 50 || wide.Totals.Requests != 105 || wide.Totals.ActualMicro != 276 ||
		wide.Skills[0].Slug != "daily" || wide.Skills[0].Invocations != 2 || wide.Skills[2].Slug != "tool-000" {
		t.Fatal(wide)
	}
	var defaults usage
	e.get("usage", 200, &defaults)
	if defaults.Days != 7 || len(defaults.Recent) != 20 || defaults.Totals.Requests != 104 {
		t.Fatal(defaults)
	}
}

func TestClientCLIConnectors(t *testing.T) {
	e := newCLIEnv(t)
	type connectors struct {
		CLI []connectorView             `json:"cli_tools"`
		MCP []clientDirectConnectorView `json:"mcp_connectors"`
	}
	var got connectors
	e.get("connectors", 200, &got)
	if got.CLI == nil || got.MCP == nil || len(got.CLI)+len(got.MCP) != 0 {
		t.Fatal(got)
	}
	create := func(in connectorInput) {
		t.Helper()
		e.call(e.admin, "POST", "/api/v1/tenant/connectors", in, 201, nil)
	}
	create(connectorInput{Preset: "dingtalk_cli"})
	const secret = "test-company-credential"
	other := e.dept("市场部", 0)
	for _, slug := range []string{"shared", "events", "disabled", "hidden"} {
		in := connectorInput{Slug: slug, Name: slug, Transport: "streamable_http", EndpointURL: "https://internal.example/secret",
			Headers: map[string]string{"Authorization": "Bearer " + secret, "X-Org": secret}}
		switch slug {
		case "events":
			in.Transport = "sse"
			in.Department = e.department
		case "disabled":
			in.Enabled = new(false)
		case "hidden":
			in.Department = other
		}
		create(in)
	}
	create(connectorInput{Slug: "personal", Name: "personal", AuthMode: "per_user", EndpointURL: "https://public.example/mcp"})
	body := e.get("connectors?scope=admin", 200, &got)
	if len(got.CLI) != 1 || got.CLI[0].Preset != "dingtalk_cli" || got.CLI[0].AuthCommand != "dws auth login" || got.CLI[0].Proxied ||
		len(got.MCP) != 3 || got.MCP[0].Slug != "events" || got.MCP[1].Slug != "personal" || got.MCP[2].Slug != "shared" {
		t.Fatal("unexpected connector separation or visibility")
	}
	for _, c := range got.MCP {
		if c.Kind != "mcp" || !c.Enabled {
			t.Fatal(c.Slug)
		}
		if c.Slug == "personal" {
			if c.Proxied || c.EndpointURL != "https://public.example/mcp" || len(c.Headers) != 0 {
				t.Fatal("personal MCP rewritten")
			}
			continue
		}
		want := e.s.Config.GatewayURL + "/gateway/mcp/" + c.Slug
		if !c.Proxied || c.Endpoint != want || c.EndpointURL != want || len(c.Headers) != 1 || c.Headers["Authorization"] != "Bearer "+e.token {
			t.Fatal("wrong proxy credentials", c.Slug)
		}
	}
	var bootstrap connectors
	e.call("", "GET", "/api/v1/client/bootstrap", nil, 200, &bootstrap, "Authorization", "Bearer "+e.token)
	if j(got) != j(bootstrap) {
		t.Fatal("connector list differs from client bootstrap")
	}
	var encrypted string
	if err := e.s.DB.QueryRow("SELECT headers_enc FROM enterprise_connectors WHERE slug='shared'").Scan(&encrypted); err != nil || encrypted == "" {
		t.Fatal("missing encrypted header fixture", err)
	}
	for _, value := range []string{secret, "headers_enc", encrypted, "internal.example", "X-Org", "disabled", "hidden"} {
		if strings.Contains(body, value) {
			t.Fatal("connector response exposed restricted data")
		}
	}
}

func TestClientCLIAuthentication(t *testing.T) {
	e := newCLIEnv(t)
	e.skill("daily", "日报", "", 1)
	check := func(status int) {
		t.Helper()
		for _, path := range []string{"skills/search", "skills/daily/show", "budget", "usage", "connectors"} {
			e.get(path, status, nil)
		}
	}
	check(200)
	e.exec("UPDATE members SET active=0 WHERE id=$1", e.user)
	check(401)
	e.exec("UPDATE members SET active=1 WHERE id=$1", e.user)
	e.exec("UPDATE member_api_keys SET revoked=1 WHERE member=$1", e.user)
	check(401)
	e.exec("UPDATE member_api_keys SET revoked=0,expires_at=1 WHERE member=$1", e.user)
	check(401)
	e.exec("UPDATE member_api_keys SET expires_at=0 WHERE member=$1", e.user)
	e.exec("UPDATE tenants SET allow_member_api_keys=0 WHERE id=$1", e.tenant)
	check(401)
	e.exec("UPDATE tenants SET allow_member_api_keys=1 WHERE id=$1", e.tenant)
	e.exec("UPDATE tenants SET status='suspended',active=0 WHERE id=$1", e.tenant)
	check(403)
	e.exec("UPDATE tenants SET status='active',active=1 WHERE id=$1", e.tenant)
	e.exec("UPDATE members SET role='finance' WHERE id=$1", e.user)
	check(403)
	e.token = ""
	check(401)
	e.s.Config.Mode = "gateway"
	e.h = e.s.Handler()
	check(404)
}
