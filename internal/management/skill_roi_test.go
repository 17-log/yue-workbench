package management

import (
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
)

func TestSkillInvocationSchema(t *testing.T) {
	s := openTestServer(t, Config{Mode: "all", Demo: true, DataDir: t.TempDir()})
	rows, err := s.DB.Query("SELECT skill_slug,skill_version,skill_invocation_key FROM usage_requests WHERE 1=0")
	if err != nil {
		t.Fatal(err)
	}
	rows.Close()
}

func TestSkillROI(t *testing.T) {
	e := newA2Env(t)
	const path = "/api/v1/tenant/skills/roi"
	type result struct {
		Days     int `json:"window_days"`
		From, To time.Time
		Items    []skillROIItem
		Total    int `json:"total_invocations"`
		Active   int `json:"active_skills"`
	}
	var empty result
	e.call(e.admin, "GET", path, nil, 200, &empty)
	if empty.Items == nil || len(empty.Items) != 0 || empty.Days != 30 || empty.To.Sub(empty.From) != 30*24*time.Hour {
		t.Fatal(empty)
	}
	for _, days := range []string{"0", "366", "1.5", "bad", ""} {
		e.call(e.admin, "GET", path+"?days="+days, nil, 400, nil)
	}
	e.call(e.admin, "GET", path+"?days=365", nil, 200, nil)
	dept := e.dept("研发", 0)
	manager := e.member("主管", "dept_admin", dept)
	member := e.member("甲", "member", dept)
	ops := e.member("运维", "ops", "")
	finance := e.member("财务", "member", "")
	e.exec("UPDATE members SET role='finance' WHERE id=$1", finance)
	e.call(member, "GET", path, nil, 403, nil)
	e.call(e.member("审核", "reviewer", ""), "GET", path, nil, 403, nil)
	e.call(e.admin, "POST", "/api/v1/skills/quick-publish", map[string]string{"slug": "daily", "display_name": "日报"}, 200, nil)
	now := time.Now().Add(-time.Minute)
	record := func(user, department, slug, key string, when time.Time, amount int64) string {
		t.Helper()
		id := e.usage(user, department, "", when, amount)
		if err := e.s.Ledger().RecordTelemetry(t.Context(), id, ledger.RequestTelemetry{SkillSlug: slug, SkillVersion: "1.0", SkillInvocationKey: key}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	id := record(member, dept, "daily", "first", now, 10)
	if err := e.s.Ledger().RecordTelemetry(t.Context(), id, ledger.RequestTelemetry{}); err != nil {
		t.Fatal(err)
	}
	record(member, dept, "daily", "first", now, 20)
	record(ops, "", "daily", "second", now, 30)
	record(ops, "", "old-skill", "third", now, 100)
	released := record(ops, "", "released", "fourth", now, 200)
	e.exec("UPDATE usage_requests SET state='released' WHERE id=$1", released)
	record(member, dept, "daily", "outside", now.AddDate(0, 0, -31), 500)
	sample := record(member, dept, "daily", "sample", now, 500)
	e.exec("UPDATE usage_requests SET sample_run='demo' WHERE id=$1", sample)
	e.usage(member, dept, "", now, 500)
	for _, user := range []string{e.admin, ops, finance} {
		var out result
		e.call(user, "GET", path+"?days=30", nil, 200, &out)
		if out.Total != 4 || out.Active != 3 || len(out.Items) != 3 || out.Items[0] != (skillROIItem{
			Slug: "daily", DisplayName: "日报", Invocations: 2, UniqueUsers: 2, Requests: 3, TotalTokens: 360, ActualMicro: 60, LastUsedAt: at(now.Unix()),
		}) || out.Items[1].DisplayName != "old-skill" || out.Items[1].ActualMicro != 100 || out.Items[2].ActualMicro != 0 {
			t.Fatalf("%+v", out)
		}
	}
	var scoped result
	e.call(manager, "GET", path+"?days=1", nil, 200, &scoped)
	if scoped.Total != 1 || scoped.Active != 1 || len(scoped.Items) != 1 || scoped.Items[0].Requests != 2 || scoped.Items[0].UniqueUsers != 1 || scoped.Items[0].ActualMicro != 30 {
		t.Fatalf("%+v", scoped)
	}
}
