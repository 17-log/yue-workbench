package management

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
)

const clientScopesSchema = `
ALTER TABLE member_api_keys ADD COLUMN scopes_json TEXT NOT NULL DEFAULT '';
ALTER TABLE authorizations ADD COLUMN kind TEXT NOT NULL DEFAULT 'device';
ALTER TABLE authorizations ADD COLUMN scopes_json TEXT NOT NULL DEFAULT '';
`

type clientScope struct {
	Name  string `json:"name"`
	Label string `json:"label"`
}

var clientScopeCatalog = []clientScope{
	{"profile:read", "查看本人身份"},
	{"skills:read", "搜索与安装技能"},
	{"skills:write", "上传技能"},
	{"budget:read", "查看预算"},
	{"usage:read", "查看用量"},
	{"connectors:read", "查看办公工具"},
	{"gateway:invoke", "调用模型与 MCP"},
	{"ops:read", "查看运维状态"},
}

func scopeCeiling(role string) []string {
	scopes := []string{}
	if deploymentParticipant(Identity{Role: role}) {
		for _, entry := range clientScopeCatalog {
			if entry.Name != "ops:read" || role == "admin" || role == "ops" {
				scopes = append(scopes, entry.Name)
			}
		}
	}
	slices.Sort(scopes)
	return scopes
}

func sortedScopes(scopes []string) []string {
	out := append([]string{}, scopes...)
	slices.Sort(out)
	return slices.Compact(out)
}

func missingScopes(requested, allowed []string) []string {
	var missing []string
	for _, name := range requested {
		if !slices.Contains(allowed, name) {
			missing = append(missing, name)
		}
	}
	return sortedScopes(missing)
}

// Exact catalog membership also enforces the domain:action syntax.
func normalizeClientScopes(requested []string) ([]string, error) {
	if len(requested) == 0 {
		return []string{}, nil
	}
	var unknown []string
	for _, name := range requested {
		if !slices.ContainsFunc(clientScopeCatalog, func(entry clientScope) bool { return entry.Name == name }) {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		return nil, detailedFault{fault{400, "INVALID_SCOPE", "请求包含未知权限"}, map[string]any{"unknown": sortedScopes(unknown)}}
	}
	return sortedScopes(append(slices.Clone(requested), "profile:read")), nil
}

func storedClientScopes(scopes []string) string {
	if len(scopes) == 0 {
		return ""
	}
	return j(scopes)
}

func checkScopeCeiling(role string, scopes []string) error {
	allowed := scopeCeiling(role)
	if missing := missingScopes(scopes, allowed); len(missing) > 0 {
		return detailedFault{fault{403, "SCOPE_EXCEEDS_ROLE", "请求权限超出当前角色"}, map[string]any{"not_allowed": missing, "allowed": allowed}}
	}
	return nil
}

func grantClientScopes(role string, requested []string) (string, error) {
	scopes, err := normalizeClientScopes(requested)
	if err != nil {
		return "", err
	}
	if err = checkScopeCeiling(role, scopes); err != nil {
		return "", err
	}
	return storedClientScopes(scopes), nil
}

func scopeMode(raw string) string {
	if raw == "" {
		return "full"
	}
	return "scoped"
}

func effectiveScopes(role, raw string) []string {
	allowed := scopeCeiling(role)
	if raw == "" {
		return allowed
	}
	var stored []string
	if json.Unmarshal([]byte(raw), &stored) != nil {
		return []string{}
	}
	return slices.DeleteFunc(allowed, func(name string) bool { return !slices.Contains(stored, name) })
}

func requireClientScope(ac clientAuthContext, required string) error {
	if slices.Contains(ac.Scopes, required) {
		return nil
	}
	roleAllows := slices.Contains(scopeCeiling(ac.Role), required)
	hint := "该权限超出当前角色，请联系企业管理员"
	if roleAllows {
		hint = "yue auth login --scopes " + strings.Join(sortedScopes(append(slices.Clone(ac.Scopes), required)), ",")
	}
	return detailedFault{fault{403, "INSUFFICIENT_SCOPE", "当前令牌缺少权限 " + required}, map[string]any{
		"required_scope": required, "granted_scopes": ac.Scopes, "role_allows": roleAllows, "hint": hint,
	}}
}

type clientRouteHandler func(*Server, *rateGate, string) http.HandlerFunc

type clientRoute struct {
	Method, Path, Scope string
	Handler             clientRouteHandler
}

func publicClient(group string, limit int, fn func(*Server, http.ResponseWriter, *http.Request) error) clientRouteHandler {
	return func(s *Server, gate *rateGate, _ string) http.HandlerFunc {
		return wrap(gate.limit(group, limit, func(w http.ResponseWriter, r *http.Request) error { return fn(s, w, r) }))
	}
}

func clientAPIKeyScope(fn func(*Server, http.ResponseWriter, *http.Request, clientAuthContext) error) clientRouteHandler {
	return func(s *Server, _ *rateGate, scope string) http.HandlerFunc {
		return s.clientAPIKey(scope, fn)
	}
}

func clientConnectorStatus(fn func(*Server, http.ResponseWriter, *http.Request, Identity) error) clientRouteHandler {
	return func(s *Server, _ *rateGate, _ string) http.HandlerFunc {
		return s.portalOrClientKey(func(w http.ResponseWriter, r *http.Request, i Identity) error { return fn(s, w, r, i) })
	}
}

var clientRoutes = []clientRoute{
	{"POST", "/api/v1/client/login", "", publicClient("client-login", 12, (*Server).clientDirectLogin)},
	{"POST", "/api/v1/client/device-login", "", publicClient("client-login", 12, (*Server).clientDeviceLogin)},
	{"POST", "/api/v1/client/device-login/token", "", publicClient("poll", 120, (*Server).clientDeviceToken)},
	{"POST", "/api/v1/client/logout", "profile:read", clientAPIKeyScope((*Server).clientLogout)},
	{"GET", "/api/v1/client/bootstrap", "profile:read", clientAPIKeyScope((*Server).clientDirectBootstrap)},
	{"GET", "/api/v1/client/capabilities", "profile:read", clientAPIKeyScope((*Server).clientCapabilities)},
	{"GET", "/api/v1/client/cli-release", "profile:read", clientAPIKeyScope((*Server).clientCLIRelease)},
	{"GET", "/api/v1/client/cli-release/download", "profile:read", clientAPIKeyScope((*Server).clientCLIReleaseDownload)},
	{"GET", "/api/v1/client/skills", "skills:read", clientAPIKeyScope((*Server).clientDirectSkills)},
	{"GET", "/api/v1/client/skills/search", "skills:read", clientAPIKeyScope((*Server).clientSkillsSearch)},
	{"GET", "/api/v1/client/skills/{slug}/show", "skills:read", clientAPIKeyScope((*Server).clientSkillShow)},
	{"GET", "/api/v1/client/skills/{id}/bundle.zip", "skills:read", clientAPIKeyScope((*Server).clientDirectSkillBundle)},
	{"POST", "/api/v1/client/skills/activity", "skills:read", clientAPIKeyScope((*Server).clientSkillActivity)},
	{"POST", "/api/v1/client/skills/push", "skills:write", clientAPIKeyScope((*Server).clientPushSkill)},
	{"GET", "/api/v1/client/budget", "budget:read", clientAPIKeyScope((*Server).clientBudget)},
	{"GET", "/api/v1/client/usage", "usage:read", clientAPIKeyScope((*Server).clientUsage)},
	{"GET", "/api/v1/client/connectors", "connectors:read", clientAPIKeyScope((*Server).clientConnectors)},
	{"GET", "/api/v1/client/connector-status", "gateway:invoke", clientConnectorStatus((*Server).getClientConnectorStatus)},
	{"PUT", "/api/v1/client/connector-status", "gateway:invoke", clientConnectorStatus((*Server).putClientConnectorStatus)},
}
