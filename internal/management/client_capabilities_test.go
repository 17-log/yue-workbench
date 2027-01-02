package management

import (
	"fmt"
	"testing"

	"github.com/17-log/yue-workbench/protocol"
)

func TestV104A8CapabilitiesRoutesVisibilityAndRecentSkills(t *testing.T) {
	t.Setenv("YUE_SEED_SKILLS", "none")
	e := newCLIEnv(t)
	for n := 1; n <= 7; n++ {
		slug := fmt.Sprintf("report-%d", n)
		e.skill(slug, slug, "report", 100+n)
	}
	e.exec("UPDATE skills SET category='销售' WHERE tenant=$1", e.tenant)
	e.exec("UPDATE skills SET archived=1 WHERE slug='report-7'")
	e.call(e.admin, "POST", "/api/v1/tenant/connectors", connectorInput{Preset: "dingtalk_cli"}, 201, nil)
	e.call(e.admin, "POST", "/api/v1/tenant/connectors", connectorInput{Slug: "remote", Name: "Remote", EndpointURL: "https://example.test/tools"}, 201, nil)
	out := v104Get(e.a2Env, e.token, "capabilities")
	requireV104Keys(t, out, "ok api_version server_version deployment_protocol_version features scopes skills connectors cli endpoints")
	if out["ok"] != true || out["api_version"] != float64(1) || out["server_version"] != protocol.ProductVersion || out["deployment_protocol_version"] != protocol.Version || j(out["features"]) != `{"cli_release":true,"device_login":true,"scoped_tokens":true}` {
		t.Fatal(out)
	}
	scopes := out["scopes"].(map[string]any)
	requireV104Keys(t, scopes, "catalog effective role_ceiling scope_mode")
	if j(scopes["effective"]) != memberScopesJSON || j(scopes["role_ceiling"]) != memberScopesJSON || scopes["scope_mode"] != "full" || len(scopes["catalog"].([]any)) != 8 {
		t.Fatal(scopes)
	}
	for n, item := range scopes["catalog"].([]any) {
		entry := item.(map[string]any)
		requireV104Keys(t, entry, "name label")
		if entry["name"] != clientScopeCatalog[n].Name || entry["label"] != clientScopeCatalog[n].Label {
			t.Fatal(item)
		}
	}
	endpoints := out["endpoints"].([]any)
	if len(endpoints) != 19 || len(endpoints) != len(clientRoutes) {
		t.Fatal(endpoints)
	}
	for n, route := range clientRoutes {
		if j(endpoints[n]) != j(map[string]string{"method": route.Method, "path": route.Path, "scope": route.Scope}) {
			t.Fatalf("endpoint %d: %v", n, endpoints[n])
		}
	}
	if j(out["connectors"]) != `{"cli_tools":1,"mcp":1}` {
		t.Fatal(out["connectors"])
	}
	skills := out["skills"].(map[string]any)
	requireV104Keys(t, skills, "total categories recent")
	recent := skills["recent"].([]any)
	if skills["total"] != float64(6) || j(skills["categories"]) != `[{"count":6,"name":"销售"}]` || len(recent) != 5 {
		t.Fatal(skills)
	}
	for n, item := range recent {
		slug := fmt.Sprintf("report-%d", 6-n)
		if j(item) != j(map[string]string{"slug": slug, "display_name": slug, "version": "1.0", "updated_at": at(int64(106 - n))}) {
			t.Fatal(item)
		}
	}
	for _, scope := range []string{"skills:read", "connectors:read", "profile:read"} {
		k := v104Key(e.a2Env, e.user, scope)
		view := v104Get(e.a2Env, k.Token, "capabilities")
		_, skillsOK := view["skills"]
		_, connectorsOK := view["connectors"]
		if skillsOK != (scope == "skills:read") || connectorsOK != (scope == "connectors:read") {
			t.Fatal(scope, view)
		}
	}
}

func TestV104A8CapabilitiesSemverAndPlatform(t *testing.T) {
	e := newCLIEnv(t)
	cli := func(version, query string) map[string]any {
		out := v104JSON(e.a2Env, "", "GET", clientBase+"capabilities"+query, e.token, nil, 200, "", "X-YUE-Client-Version", version)
		return out["cli"].(map[string]any)
	}
	if got := cli("1.0.0", ""); j(got) != `{"current_version":"1.0.0"}` {
		t.Fatal(got)
	}
	setupV104Release(e)
	for version, available := range map[string]bool{"1.0.0": true, "1.0.4": false, "1.0.5": false, "1.0.10": false, "1.0.4-rc.1": true, "invalid": false} {
		for _, query := range []string{"", "?os=linux&arch=x64", "?os=windows&arch=arm64"} {
			got := cli(version, query)
			requireV104Keys(t, got, "current_version latest_version update_available")
			if got["current_version"] != version || got["latest_version"] != "1.0.4" || got["update_available"] != (available && query != "?os=windows&arch=arm64") {
				t.Fatal(got, query)
			}
		}
	}
}
