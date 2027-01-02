package management

import (
	"context"
	"maps"
	"net/http"
	"slices"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/blang/semver/v4"
)

// Project the registered routes once, after all handlers have been initialized.
var clientEndpoints []map[string]string

func init() {
	for _, route := range clientRoutes {
		clientEndpoints = append(clientEndpoints, map[string]string{"method": route.Method, "path": route.Path, "scope": route.Scope})
	}
}

func (s *Server) clientCapabilities(w http.ResponseWriter, r *http.Request, ac clientAuthContext) error {
	out := map[string]any{
		"ok": true, "api_version": 1, "server_version": protocol.ProductVersion, "deployment_protocol_version": protocol.Version,
		"features":  map[string]bool{"scoped_tokens": true, "device_login": true, "cli_release": true},
		"scopes":    map[string]any{"catalog": clientScopeCatalog, "effective": ac.Scopes, "role_ceiling": scopeCeiling(ac.Role), "scope_mode": ac.ScopeMode},
		"endpoints": clientEndpoints, "cli": s.cliVersionInfo(r, ac.Identity),
	}
	if slices.Contains(ac.Scopes, "skills:read") {
		skills, err := s.clientSkillSummary(r.Context(), ac.Identity)
		if err != nil {
			return err
		}
		out["skills"] = skills
	}
	if slices.Contains(ac.Scopes, "connectors:read") {
		views, err := s.connectorViews(r, ac.Identity, false, gatewayToken(r))
		if err != nil {
			return err
		}
		out["connectors"] = map[string]int{"mcp": len(views.MCP), "cli_tools": len(views.CLI)}
	}
	respond(w, 200, out)
	return nil
}

func (s *Server) cliVersionInfo(r *http.Request, id Identity) map[string]any {
	current := clientVersionHeader(r)
	info := map[string]any{"current_version": current}
	root, m := s.openCLIRelease()
	if m == nil {
		return info
	}
	defer root.Close()
	installed, err := semver.Parse(current)
	latest, _ := semver.Parse(m.Version)
	available := err == nil && latest.GT(installed) && m.holdReason(id) == ""
	q := r.URL.Query()
	if q.Has("os") || q.Has("arch") {
		available = available && m.asset(root, q.Get("os"), q.Get("arch")) != nil
	}
	info["latest_version"], info["update_available"] = m.Version, available
	return info
}

func (s *Server) clientSkillSummary(ctx context.Context, i Identity) (map[string]any, error) {
	rows, err := s.readDB().QueryContext(ctx, `SELECT s.category,s.slug,s.name,v.version,`+skillPublishedAt+skillTileJoins+clientSkillVisible+`
 AND v.id=(SELECT newest.id FROM skill_versions newest WHERE newest.skill=s.id
 AND newest.state='published' ORDER BY newest.created DESC,newest.rowid DESC LIMIT 1)
 ORDER BY `+skillPublishedAt+` DESC,s.slug`, i.Tenant, i.Department)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]int{}
	recent := []map[string]string{}
	total := 0
	for rows.Next() {
		var category, slug, name, version string
		var published int64
		if err = rows.Scan(&category, &slug, &name, &version, &published); err != nil {
			return nil, err
		}
		counts[category]++
		total++
		if len(recent) < 5 {
			recent = append(recent, map[string]string{"slug": slug, "display_name": name, "version": version, "updated_at": at(published)})
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	categories := []map[string]any{}
	for _, name := range slices.Sorted(maps.Keys(counts)) {
		categories = append(categories, map[string]any{"name": name, "count": counts[name]})
	}
	return map[string]any{"total": total, "categories": categories, "recent": recent}, nil
}
