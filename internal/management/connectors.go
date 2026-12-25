package management

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

const connectorSchema = `
CREATE TABLE IF NOT EXISTS enterprise_connectors (
	id TEXT PRIMARY KEY,
	tenant TEXT NOT NULL REFERENCES tenants(id),
	slug TEXT NOT NULL,
	name TEXT NOT NULL,
	summary TEXT NOT NULL DEFAULT '',
	transport TEXT NOT NULL DEFAULT 'streamable_http',
	endpoint_url TEXT NOT NULL DEFAULT '',
	command TEXT NOT NULL DEFAULT '',
	args_json TEXT NOT NULL DEFAULT '[]',
	env_keys_json TEXT NOT NULL DEFAULT '[]',
	headers_enc TEXT NOT NULL DEFAULT '',
	department TEXT NOT NULL DEFAULT '',
	enabled INTEGER NOT NULL DEFAULT 1,
	created_at BIGINT NOT NULL,
	updated_at BIGINT NOT NULL,
	UNIQUE(tenant, slug)
);
CREATE INDEX IF NOT EXISTS enterprise_connectors_tenant ON enterprise_connectors(tenant, enabled, slug);
`

var connectorSlugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{1,63}$`)

type connectorView struct {
	Package     string            `json:"package,omitempty"`
	InstallHint string            `json:"install_hint,omitempty"`
	AuthCommand string            `json:"auth_command,omitempty"`
	DocsURL     string            `json:"docs_url,omitempty"`
	Proxied     bool              `json:"proxied,omitempty"`
	ID          string            `json:"id"`
	Slug        string            `json:"slug"`
	Name        string            `json:"name"`
	Summary     string            `json:"summary"`
	Kind        string            `json:"kind"`
	Preset      string            `json:"preset,omitempty"`
	AuthMode    string            `json:"auth_mode"`
	Transport   string            `json:"transport"`
	EndpointURL string            `json:"endpoint_url,omitempty"`
	Command     string            `json:"command,omitempty"`
	Args        []string          `json:"args,omitempty"`
	EnvKeys     []string          `json:"env_keys,omitempty"`
	HasHeaders  bool              `json:"has_headers"`
	Headers     map[string]string `json:"headers,omitempty"`
	Department  string            `json:"department_id,omitempty"`
	Enabled     bool              `json:"enabled"`
	CreatedAt   string            `json:"created_at"`
	UpdatedAt   string            `json:"updated_at"`
}

type connectorInput struct {
	Slug         string            `json:"slug"`
	Name         string            `json:"name"`
	DisplayName  string            `json:"display_name"`
	Summary      string            `json:"summary"`
	Kind         string            `json:"kind"`
	Preset       string            `json:"preset"`
	AuthMode     string            `json:"auth_mode"`
	Transport    string            `json:"transport"`
	EndpointURL  string            `json:"endpoint_url"`
	Command      string            `json:"command"`
	Args         []string          `json:"args"`
	EnvKeys      []string          `json:"env_keys"`
	Headers      map[string]string `json:"headers"`
	ClearHeaders bool              `json:"clear_headers"`
	Department   string            `json:"department_id"`
	Enabled      *bool             `json:"enabled"`
}

func applyConnectorPresetDefaults(in *connectorInput) {
	in.Preset = strings.ToLower(strings.TrimSpace(in.Preset))
	switch in.Preset {
	case "dingtalk_cli":
		if in.Kind == "" {
			in.Kind = "cli_tool"
		}
		if in.AuthMode == "" {
			in.AuthMode = "per_user"
		}
		if in.Transport == "" {
			in.Transport = "stdio"
		}
		if in.Slug == "" {
			in.Slug = "dingtalk-cli"
		}
		if in.Name == "" && in.DisplayName == "" {
			in.Name = "钉钉办公 CLI (dws)"
		}
		if in.Command == "" {
			in.Command = "dws"
		}
		if in.Summary == "" {
			in.Summary = "使用个人钉钉账号读写文档、日程、待办与群消息"
		}
	case "feishu_cli":
		if in.Kind == "" {
			in.Kind = "cli_tool"
		}
		if in.AuthMode == "" {
			in.AuthMode = "per_user"
		}
		if in.Transport == "" {
			in.Transport = "stdio"
		}
		if in.Slug == "" {
			in.Slug = "feishu-cli"
		}
		if in.Name == "" && in.DisplayName == "" {
			in.Name = "飞书办公 CLI"
		}
		if in.Command == "" {
			in.Command = "lark-cli"
		}
		if in.Summary == "" {
			in.Summary = "使用个人飞书身份操作云文档、多维表格与日程"
		}
	case "wecom_cli":
		if in.Kind == "" {
			in.Kind = "cli_tool"
		}
		if in.AuthMode == "" {
			in.AuthMode = "per_user"
		}
		if in.Transport == "" {
			in.Transport = "stdio"
		}
		if in.Slug == "" {
			in.Slug = "wecom-cli"
		}
		if in.Name == "" && in.DisplayName == "" {
			in.Name = "企业微信 CLI (wecom-cli)"
		}
		if in.Command == "" {
			in.Command = "wecom-cli"
		}
		if in.Summary == "" {
			in.Summary = "使用个人企微身份操作文档、智能表格、微盘与日程"
		}
	case "github_mcp":
		if in.Kind == "" {
			in.Kind = "mcp"
		}
		if in.AuthMode == "" {
			in.AuthMode = "per_user"
		}
		if in.Transport == "" {
			in.Transport = "streamable_http"
		}
		if in.Slug == "" {
			in.Slug = "github-mcp"
		}
		if in.Name == "" && in.DisplayName == "" {
			in.Name = "GitHub MCP"
		}
		if in.EndpointURL == "" {
			in.EndpointURL = "https://api.githubcopilot.com/mcp/"
		}
		if in.Summary == "" {
			in.Summary = "读写 GitHub 仓库、Issue 与 Pull Request"
		}
	}
}

func validateConnectorInput(s *Server, in *connectorInput) error {
	applyConnectorPresetDefaults(in)
	in.Slug = strings.ToLower(strings.TrimSpace(in.Slug))
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		in.Name = strings.TrimSpace(in.DisplayName)
	}
	in.Summary = strings.TrimSpace(in.Summary)
	in.Kind = strings.ToLower(strings.TrimSpace(in.Kind))
	if in.Kind == "" {
		in.Kind = "mcp"
	}
	switch in.Kind {
	case "mcp", "cli_tool":
	default:
		return fault{400, "INVALID_REQUEST", "连接器类型仅支持 mcp 或 cli_tool"}
	}
	switch in.Preset {
	case "", "dingtalk_cli", "feishu_cli", "wecom_cli", "github_mcp", "custom":
	default:
		return fault{400, "INVALID_REQUEST", "不支持的连接器预设类型"}
	}
	in.AuthMode = strings.ToLower(strings.TrimSpace(in.AuthMode))
	if in.AuthMode == "" {
		if in.Kind == "cli_tool" {
			in.AuthMode = "per_user"
		} else {
			in.AuthMode = "shared"
		}
	}
	switch in.AuthMode {
	case "shared", "per_user":
	default:
		return fault{400, "INVALID_REQUEST", "鉴权模式仅支持 shared 或 per_user"}
	}
	in.Transport = strings.TrimSpace(in.Transport)
	in.EndpointURL = strings.TrimSpace(in.EndpointURL)
	in.Command = strings.TrimSpace(in.Command)
	in.Department = strings.TrimSpace(in.Department)

	if !connectorSlugPattern.MatchString(in.Slug) {
		return fault{400, "INVALID_CONNECTOR_SLUG", "连接器标识仅支持小写字母、数字、下划线和短横线（2-64位）"}
	}
	if !validSkillText(in.Name, 128) {
		return fault{400, "INVALID_REQUEST", "连接器名称无效"}
	}
	if len(in.Summary) > 500 {
		return fault{400, "INVALID_REQUEST", "连接器描述过长"}
	}
	if in.Transport == "" {
		if in.Kind == "cli_tool" {
			in.Transport = "stdio"
		} else {
			in.Transport = "streamable_http"
		}
	}
	switch in.Transport {
	case "streamable_http", "sse":
		allowLAN := s.Config.SelfHosted || s.Config.AllowLANHTTP
		if err := ValidateOutboundURL(in.EndpointURL, allowLAN); err != nil {
			return fault{400, "INVALID_CONNECTOR_URL", "远程 MCP 地址无效或被安全策略拦截（须使用 HTTPS 且禁止云元数据/保留地址；自部署模式支持内网或本机 HTTP）"}
		}
		in.Command = ""
		in.Args = nil
	case "stdio":
		if in.Command == "" || len(in.Command) > 256 || strings.ContainsAny(in.Command, "\r\n\x00") {
			return fault{400, "INVALID_CONNECTOR_COMMAND", "stdio/CLI 连接器必须提供合法的可执行命令"}
		}
		if len(in.Args) > 32 {
			return fault{400, "INVALID_REQUEST", "参数数量超过上限"}
		}
		for _, a := range in.Args {
			if len(a) > 512 || strings.ContainsAny(a, "\r\n\x00") {
				return fault{400, "INVALID_REQUEST", "命令参数包含非法字符或超长"}
			}
		}
		in.EndpointURL = ""
	default:
		return fault{400, "INVALID_REQUEST", "传输协议仅支持 streamable_http、sse 或 stdio"}
	}
	if len(in.EnvKeys) > 32 {
		return fault{400, "INVALID_REQUEST", "环境变量名过多"}
	}
	for _, k := range in.EnvKeys {
		if !credentialEnvPattern.MatchString(k) {
			return fault{400, "INVALID_REQUEST", "环境变量名须为大写字母、数字与下划线"}
		}
	}
	if len(in.Headers) > 16 {
		return fault{400, "INVALID_REQUEST", "请求头数量超过上限"}
	}
	for k, v := range in.Headers {
		if strings.TrimSpace(k) == "" || len(k) > 128 || len(v) > 2048 || strings.ContainsAny(k+v, "\r\n\x00") {
			return fault{400, "INVALID_REQUEST", "请求头格式无效"}
		}
	}
	if in.Department != "" && !validUUID(in.Department) {
		return fault{400, "INVALID_REQUEST", "部门标识无效"}
	}
	return nil
}

func enrichConnectorView(c *connectorView) {
	if c.Preset == "feishu_cli" && c.Command == "lark" {
		c.Command = "lark-cli"
	}
	if c.Kind == "" {
		switch c.Preset {
		case "dingtalk_cli", "feishu_cli", "wecom_cli":
			c.Kind = "cli_tool"
		default:
			c.Kind = "mcp"
		}
	}
	if c.AuthMode == "" {
		c.AuthMode = "shared"
		if c.Kind == "cli_tool" {
			c.AuthMode = "per_user"
		}
	}
	c.Proxied = isProxiedSharedMCP(*c)
	if c.Kind != "cli_tool" {
		return
	}
	switch {
	case c.Preset == "dingtalk_cli" || c.Command == "dws":
		c.AuthCommand = "dws auth login"
		c.Package = "@dingtalk-real-ai/dws"
		c.InstallHint = "npm install -g " + c.Package
		c.DocsURL = "https://github.com/DingTalk-Real-AI/dingtalk-workspace-cli"
	case c.Preset == "feishu_cli" || c.Command == "lark" || c.Command == "lark-cli":
		c.AuthCommand = "lark-cli auth login"
		c.Package = "@larksuite/cli"
		c.InstallHint = "npm install -g " + c.Package
		c.DocsURL = "https://github.com/larksuite/cli"
	case c.Preset == "wecom_cli" || c.Command == "wecom-cli":
		c.AuthCommand = "wecom-cli auth login"
		c.Package = "@wecom/wecom-cli"
		c.InstallHint = "npm install -g " + c.Package
		c.DocsURL = "https://github.com/WecomTeam/wecom-cli"
	default:
		c.AuthCommand = c.Command + " auth login"
		c.InstallHint = "请在本机安装 " + c.Command + " 并加入 PATH"
	}
}

type connectorList struct {
	Items []connectorView `json:"items"`
	MCP   []connectorView `json:"mcp_connectors"`
	CLI   []connectorView `json:"cli_tools"`
}

// Never select credential material for a client view. Only an explicit setup
// token or the caller's own PAT may be placed in the exported proxy headers.
func (s *Server) connectorViews(r *http.Request, i Identity, adminScope bool, token string) (connectorList, error) {
	out := connectorList{Items: []connectorView{}, MCP: []connectorView{}, CLI: []connectorView{}}
	query := `SELECT id,slug,name,summary,kind,preset,auth_mode,transport,endpoint_url,command,args_json,env_keys_json,
		CASE WHEN headers_enc<>'' THEN 1 ELSE 0 END,department,enabled,created_at,updated_at
		FROM enterprise_connectors WHERE tenant=$1`
	args := []any{i.Tenant}
	if adminScope {
		query += " ORDER BY created_at DESC, slug"
	} else {
		query += " AND enabled=1 AND (department='' OR department=$2) ORDER BY slug"
		args = append(args, i.Department)
	}
	rows, err := s.DB.QueryContext(r.Context(), query, args...)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var c connectorView
		var argsRaw, envRaw string
		var created, updated int64
		if err := rows.Scan(&c.ID, &c.Slug, &c.Name, &c.Summary, &c.Kind, &c.Preset, &c.AuthMode, &c.Transport, &c.EndpointURL, &c.Command,
			&argsRaw, &envRaw, &c.HasHeaders, &c.Department, &c.Enabled, &created, &updated); err != nil {
			return out, err
		}
		c.Args = decodeStringSliceJSON(argsRaw, nil)
		c.EnvKeys = decodeStringSliceJSON(envRaw, nil)
		c.CreatedAt, c.UpdatedAt = at(created), at(updated)
		enrichConnectorView(&c)
		if c.Proxied && !adminScope {
			c.EndpointURL = s.gatewayMCPProxyURL(r, c.Slug)
			if token != "" {
				c.Headers = map[string]string{"Authorization": "Bearer " + token}
			}
		}
		out.Items = append(out.Items, c)
		switch c.Kind {
		case "mcp":
			out.MCP = append(out.MCP, c)
		case "cli_tool":
			out.CLI = append(out.CLI, c)
		}
	}
	return out, rows.Err()
}

func (s *Server) listConnectors(w http.ResponseWriter, r *http.Request, i Identity) error {
	adminScope := r.URL.Query().Get("scope") == "admin" && i.Ops()
	out, err := s.connectorViews(r, i, adminScope, "")
	if err != nil {
		return err
	}
	respond(w, http.StatusOK, out)
	return nil
}

func (s *Server) createConnector(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	var in connectorInput
	if err := decode(w, r, &in); err != nil {
		return err
	}
	if err := validateConnectorInput(s, &in); err != nil {
		return err
	}
	headersEnc := ""
	if len(in.Headers) > 0 {
		raw, err := json.Marshal(in.Headers)
		if err != nil {
			return err
		}
		headersEnc, err = s.encryptChannelKey(string(raw))
		if err != nil {
			return err
		}
	}
	enabled := 1
	if in.Enabled != nil && !*in.Enabled {
		enabled = 0
	}
	digestIn := in
	digestIn.Headers = nil
	return s.mutateStatus(w, r, i, digestIn, 201, func(tx *sql.Tx) (any, error) {
		if in.Department != "" {
			var dept string
			if err := tx.QueryRow("SELECT id FROM departments WHERE id=$1 AND tenant=$2", in.Department, i.Tenant).Scan(&dept); err != nil {
				return nil, fault{422, "DEPARTMENT_NOT_FOUND", "指定的部门不存在"}
			}
		}
		var dup int
		if err := tx.QueryRow("SELECT COUNT(*) FROM enterprise_connectors WHERE tenant=$1 AND slug=$2", i.Tenant, in.Slug).Scan(&dup); err != nil {
			return nil, err
		}
		if dup > 0 {
			return nil, fault{409, "CONNECTOR_SLUG_CONFLICT", "已存在相同标识的连接器"}
		}
		id := uuid.NewString()
		now := time.Now().Unix()
		argsJSON := j(in.Args)
		if in.Args == nil {
			argsJSON = "[]"
		}
		envJSON := j(in.EnvKeys)
		if in.EnvKeys == nil {
			envJSON = "[]"
		}
		if _, err := tx.Exec(`INSERT INTO enterprise_connectors
			(id,tenant,slug,name,summary,kind,preset,auth_mode,transport,endpoint_url,command,args_json,env_keys_json,headers_enc,department,enabled,created_at,updated_at)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$17)`,
			id, i.Tenant, in.Slug, in.Name, in.Summary, in.Kind, in.Preset, in.AuthMode, in.Transport, in.EndpointURL, in.Command,
			argsJSON, envJSON, headersEnc, in.Department, enabled, now); err != nil {
			return nil, err
		}
		if err := auditMutation(tx, w, i, "connector.create", "connector", id, in.Slug,
			auditField("transport", "", in.Transport), auditBool("enabled", false, enabled != 0)); err != nil {
			return nil, err
		}
		view := connectorView{
			ID: id, Slug: in.Slug, Name: in.Name, Summary: in.Summary, Kind: in.Kind, Preset: in.Preset, AuthMode: in.AuthMode,
			Transport: in.Transport, EndpointURL: in.EndpointURL, Command: in.Command, Args: in.Args, EnvKeys: in.EnvKeys,
			HasHeaders: headersEnc != "", Department: in.Department, Enabled: enabled != 0,
			CreatedAt: at(now), UpdatedAt: at(now),
		}
		enrichConnectorView(&view)
		return view, nil
	})
}

func (s *Server) updateConnector(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	id := r.PathValue("id")
	if !validUUID(id) {
		return notFound
	}
	var in connectorInput
	if err := decode(w, r, &in); err != nil {
		return err
	}
	if err := validateConnectorInput(s, &in); err != nil {
		return err
	}
	digestIn := in
	digestIn.Headers = nil
	return s.mutate(w, r, i, digestIn, func(tx *sql.Tx) (any, error) {
		var oldSlug, oldEnvJSON, oldHeadersEnc string
		var oldEnabled int
		var created int64
		err := tx.QueryRow("SELECT slug, env_keys_json, headers_enc, enabled, created_at FROM enterprise_connectors WHERE id=$1 AND tenant=$2", id, i.Tenant).
			Scan(&oldSlug, &oldEnvJSON, &oldHeadersEnc, &oldEnabled, &created)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, notFound
		}
		if err != nil {
			return nil, err
		}
		if in.Department != "" {
			var dept string
			if err := tx.QueryRow("SELECT id FROM departments WHERE id=$1 AND tenant=$2", in.Department, i.Tenant).Scan(&dept); err != nil {
				return nil, fault{422, "DEPARTMENT_NOT_FOUND", "指定的部门不存在"}
			}
		}
		if in.Slug != oldSlug {
			var dup int
			if err := tx.QueryRow("SELECT COUNT(*) FROM enterprise_connectors WHERE tenant=$1 AND slug=$2 AND id<>$3", i.Tenant, in.Slug, id).Scan(&dup); err != nil {
				return nil, err
			}
			if dup > 0 {
				return nil, fault{409, "CONNECTOR_SLUG_CONFLICT", "已存在相同标识的连接器"}
			}
		}
		headersEnc := oldHeadersEnc
		if in.ClearHeaders {
			headersEnc = ""
		} else if len(in.Headers) > 0 {
			raw, err := json.Marshal(in.Headers)
			if err != nil {
				return nil, err
			}
			headersEnc, err = s.encryptChannelKey(string(raw))
			if err != nil {
				return nil, err
			}
		}
		enabled := oldEnabled
		if in.Enabled != nil {
			if *in.Enabled {
				enabled = 1
			} else {
				enabled = 0
			}
		}
		argsJSON := j(in.Args)
		if in.Args == nil {
			argsJSON = "[]"
		}
		var outEnvKeys []string
		envJSON := oldEnvJSON
		if envJSON == "" {
			envJSON = "[]"
		}
		if in.EnvKeys != nil {
			envJSON = j(in.EnvKeys)
			outEnvKeys = in.EnvKeys
		} else {
			_ = json.Unmarshal([]byte(envJSON), &outEnvKeys)
		}
		now := time.Now().Unix()
		if _, err := tx.Exec(`UPDATE enterprise_connectors SET
			slug=$1,name=$2,summary=$3,kind=$4,preset=$5,auth_mode=$6,transport=$7,endpoint_url=$8,command=$9,args_json=$10,env_keys_json=$11,headers_enc=$12,department=$13,enabled=$14,updated_at=$15
			WHERE id=$16 AND tenant=$17`,
			in.Slug, in.Name, in.Summary, in.Kind, in.Preset, in.AuthMode, in.Transport, in.EndpointURL, in.Command, argsJSON, envJSON, headersEnc, in.Department, enabled, now, id, i.Tenant); err != nil {
			return nil, err
		}
		if err := auditMutation(tx, w, i, "connector.update", "connector", id, in.Slug,
			auditField("slug", oldSlug, in.Slug), auditBool("enabled", oldEnabled != 0, enabled != 0)); err != nil {
			return nil, err
		}
		view := connectorView{
			ID: id, Slug: in.Slug, Name: in.Name, Summary: in.Summary, Kind: in.Kind, Preset: in.Preset, AuthMode: in.AuthMode,
			Transport: in.Transport, EndpointURL: in.EndpointURL, Command: in.Command, Args: in.Args, EnvKeys: outEnvKeys,
			HasHeaders: headersEnc != "", Department: in.Department, Enabled: enabled != 0,
			CreatedAt: at(created), UpdatedAt: at(now),
		}
		enrichConnectorView(&view)
		return view, nil
	})
}

func (s *Server) deleteConnector(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	id := r.PathValue("id")
	if !validUUID(id) {
		return notFound
	}
	return s.mutate(w, r, i, map[string]string{"id": id}, func(tx *sql.Tx) (any, error) {
		var slug string
		err := tx.QueryRow("SELECT slug FROM enterprise_connectors WHERE id=$1 AND tenant=$2", id, i.Tenant).Scan(&slug)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, notFound
		}
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec("DELETE FROM enterprise_connectors WHERE id=$1 AND tenant=$2", id, i.Tenant); err != nil {
			return nil, err
		}
		if err := auditMutation(tx, w, i, "connector.delete", "connector", id, slug, auditField("slug", slug, "")); err != nil {
			return nil, err
		}
		return map[string]any{"deleted": true, "id": id}, nil
	})
}

// testConnector implements POST /api/v1/tenant/connectors/{id}/test.
func (s *Server) testConnector(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Ops() {
		return denied
	}
	id := r.PathValue("id")
	if !validUUID(id) {
		return notFound
	}
	var c connectorView
	var headersEnc string
	err := s.DB.QueryRowContext(r.Context(), `
		SELECT slug, kind, preset, auth_mode, transport, endpoint_url, command, headers_enc
		FROM enterprise_connectors WHERE id=$1 AND tenant=$2`, id, i.Tenant).
		Scan(&c.Slug, &c.Kind, &c.Preset, &c.AuthMode, &c.Transport, &c.EndpointURL, &c.Command, &headersEnc)
	if errors.Is(err, sql.ErrNoRows) {
		return notFound
	}
	if err != nil {
		return err
	}
	enrichConnectorView(&c)
	if c.Transport == "stdio" || c.Kind == "cli_tool" {
		ok := strings.TrimSpace(c.Command) != "" && !strings.ContainsAny(c.Command, ";|&$`<>\x00\r\n")
		mode, msg := "local_stdio", "Stdio 命令将在员工本机运行，请在本地助手中检测安装状态"
		if !ok {
			msg = "本地命令格式不安全或为空"
		}
		if c.Kind == "cli_tool" {
			mode, msg = "local_cli", "办公 CLI 运行在员工本机，请在本地助手中检测安装与授权登录状态"
			if !ok {
				msg = "本地 CLI 命令格式不安全或为空"
			}
		}
		respond(w, http.StatusOK, map[string]any{
			"ok": ok, "mode": mode, "id": id, "slug": c.Slug, "kind": c.Kind, "preset": c.Preset, "transport": c.Transport, "command": c.Command,
			"package": c.Package, "install_hint": c.InstallHint, "auth_command": c.AuthCommand, "docs_url": c.DocsURL, "http_status": 0, "latency_ms": 0, "message": msg,
		})
		return nil
	}
	slug, kind, authMode, transport, endpointURL := c.Slug, c.Kind, c.AuthMode, c.Transport, c.EndpointURL
	allowLAN := s.Config.SelfHosted || s.Config.AllowLANHTTP
	if err := ValidateOutboundURL(endpointURL, allowLAN); err != nil {
		respond(w, http.StatusOK, map[string]any{
			"mode": "remote_http",
			"ok":   false, "id": id, "slug": slug, "kind": kind, "transport": transport,
			"http_status": 0, "latency_ms": 0, "message": "连接器地址被安全策略拦截（禁止访问云元数据或未授权内网地址）",
		})
		return nil
	}

	probeCtx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	req, reqErr := http.NewRequestWithContext(probeCtx, http.MethodGet, endpointURL, nil)
	if reqErr != nil {
		respond(w, http.StatusOK, map[string]any{
			"mode": "remote_http",
			"ok":   false, "id": id, "slug": slug, "kind": kind, "transport": transport,
			"http_status": 0, "latency_ms": 0, "message": "连接器地址无效",
		})
		return nil
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	if hdrs := s.decryptCustomHeaders(headersEnc); len(hdrs) > 0 {
		applyChannelAuthAndHeaders(req, "", "none", hdrs, false)
	}
	started := time.Now()
	client := SafeHTTPClient(8*time.Second, allowLAN)
	resp, doErr := client.Do(req)
	latency := time.Since(started).Milliseconds()
	if doErr != nil {
		respond(w, http.StatusOK, map[string]any{
			"mode": "remote_http",
			"ok":   false, "id": id, "slug": slug, "kind": kind, "transport": transport,
			"http_status": 0, "latency_ms": latency, "message": "无法连接远程连接器：" + sanitizeUpstreamDiagnostic(doErr.Error()),
		})
		return nil
	}
	defer resp.Body.Close()

	// MCP Streamable HTTP often returns 200, 405 Method Not Allowed, or 406 on bare GET;
	// per_user connectors returning 401/403 prove network reachability awaiting user OAuth.
	ok := (resp.StatusCode >= 200 && resp.StatusCode < 300) || resp.StatusCode == 405 || resp.StatusCode == 406
	authRequired := resp.StatusCode == 401 || resp.StatusCode == 403
	if authRequired && authMode == "per_user" {
		ok = true
	}
	msg := fmt.Sprintf("连接器端点可达 (HTTP %d)", resp.StatusCode)
	if authRequired && authMode != "per_user" {
		msg = fmt.Sprintf("端点可达，但共享鉴权失败 (HTTP %d)", resp.StatusCode)
	} else if !ok {
		msg = fmt.Sprintf("连接器返回异常状态 (HTTP %d)", resp.StatusCode)
	}
	respond(w, http.StatusOK, map[string]any{
		"mode":          "remote_http",
		"ok":            ok,
		"auth_required": authRequired,
		"id":            id,
		"slug":          slug,
		"kind":          kind,
		"transport":     transport,
		"http_status":   resp.StatusCode,
		"latency_ms":    latency,
		"message":       msg,
	})
	return nil
}

// portalOrClientKey authenticates either a portal cookie session OR a personal API key / device bearer token,
// allowing both the Web Portal and Desktop/CLI Agent to read/update member connector status.
func (s *Server) portalOrClientKey(fn AuthHandler) http.HandlerFunc {
	portalHP := s.portal(fn)
	return func(w http.ResponseWriter, r *http.Request) {
		if _, err := r.Cookie("yue_session"); err == nil {
			portalHP(w, r)
			return
		}
		wrap(func(w http.ResponseWriter, r *http.Request) error {
			tok := gatewayToken(r)
			if tok == "" {
				return unauth
			}
			id, err := authDevice(r.Context(), s.DB, "model", tok)
			if errors.Is(err, sql.ErrNoRows) {
				return unauth
			}
			if err != nil {
				return err
			}
			if id.TenantStatus != "active" {
				return tenantUnavailable(id.TenantStatus)
			}
			return fn(w, r, id)
		})(w, r)
	}
}

type memberConnectorStatusItem struct {
	ConnectorID string `json:"connector_id"`
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Preset      string `json:"preset,omitempty"`
	AuthMode    string `json:"auth_mode"`
	Transport   string `json:"transport"`
	Command     string `json:"command,omitempty"`
	EndpointURL string `json:"endpoint_url,omitempty"`
	Status      string `json:"status"`
	Detail      string `json:"detail"`
	UpdatedAt   string `json:"updated_at,omitempty"`
}

func (s *Server) listMemberConnectorStatuses(r *http.Request, i Identity) ([]memberConnectorStatusItem, error) {
	rows, err := s.DB.QueryContext(r.Context(), `
		SELECT c.id, c.slug, c.name, c.kind, c.preset, c.auth_mode, c.transport, c.command, c.endpoint_url,
		       COALESCE(s.status, CASE WHEN c.auth_mode='shared' AND c.transport IN ('streamable_http','sse') THEN 'ready' ELSE 'unknown' END),
		       COALESCE(s.detail, ''), COALESCE(s.updated, 0)
		FROM enterprise_connectors c
		LEFT JOIN member_connector_status s
		       ON s.tenant=c.tenant AND s.connector_id=c.id AND s.member_id=$2
		WHERE c.tenant=$1 AND c.enabled=1 AND (c.department='' OR c.department=$3)
		ORDER BY c.slug ASC`, i.Tenant, i.Member, i.Department)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]memberConnectorStatusItem, 0)
	for rows.Next() {
		var it memberConnectorStatusItem
		var upd int64
		if err := rows.Scan(&it.ConnectorID, &it.Slug, &it.Name, &it.Kind, &it.Preset, &it.AuthMode, &it.Transport, &it.Command, &it.EndpointURL,
			&it.Status, &it.Detail, &upd); err != nil {
			return nil, err
		}
		c := connectorView{Kind: it.Kind, Preset: it.Preset, Transport: it.Transport, AuthMode: it.AuthMode}
		enrichConnectorView(&c)
		it.Kind, it.AuthMode = c.Kind, c.AuthMode
		if c.Proxied {
			it.EndpointURL = s.gatewayMCPProxyURL(r, it.Slug)
		}
		if upd > 0 {
			it.UpdatedAt = at(upd)
		}
		items = append(items, it)
	}
	return items, rows.Err()
}

// getClientConnectorStatus implements GET /api/v1/client/connector-status.
func (s *Server) getClientConnectorStatus(w http.ResponseWriter, r *http.Request, i Identity) error {
	items, err := s.listMemberConnectorStatuses(r, i)
	if err != nil {
		return err
	}
	respond(w, http.StatusOK, map[string]any{"items": items})
	return nil
}

// putClientConnectorStatus implements PUT /api/v1/client/connector-status.
func (s *Server) putClientConnectorStatus(w http.ResponseWriter, r *http.Request, i Identity) error {
	type statusUpdate struct {
		ConnectorID string `json:"connector_id"`
		Slug        string `json:"slug"`
		Status      string `json:"status"`
		Detail      string `json:"detail"`
	}
	var req struct {
		ConnectorID string         `json:"connector_id"`
		Slug        string         `json:"slug"`
		Status      string         `json:"status"`
		Detail      string         `json:"detail"`
		Items       []statusUpdate `json:"items"`
	}
	if err := decode(w, r, &req); err != nil {
		return err
	}
	updates := req.Items
	if len(updates) == 0 && (req.ConnectorID != "" || req.Slug != "") {
		updates = []statusUpdate{{
			ConnectorID: req.ConnectorID,
			Slug:        req.Slug,
			Status:      req.Status,
			Detail:      req.Detail,
		}}
	}
	if len(updates) == 0 || len(updates) > 64 {
		return invalid
	}

	ctx := r.Context()
	now := time.Now().Unix()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, u := range updates {
		st := strings.ToLower(strings.TrimSpace(u.Status))
		switch st {
		case "unknown", "not_installed", "needs_auth", "ready", "error":
		default:
			return fault{400, "INVALID_REQUEST", "连接器状态仅支持 unknown、not_installed、needs_auth、ready 或 error"}
		}
		detail := strings.TrimSpace(u.Detail)
		if len(detail) > 400 {
			detail = detail[:400]
		}
		var cid string
		lookup := strings.TrimSpace(u.ConnectorID)
		if lookup == "" {
			lookup = strings.TrimSpace(u.Slug)
		}
		if validUUID(lookup) {
			err = tx.QueryRowContext(ctx, `SELECT id FROM enterprise_connectors WHERE tenant=$1 AND id=$2 AND enabled=1 AND (department='' OR department=$3)`,
				i.Tenant, lookup, i.Department).Scan(&cid)
		} else {
			err = tx.QueryRowContext(ctx, `SELECT id FROM enterprise_connectors WHERE tenant=$1 AND slug=$2 AND enabled=1 AND (department='' OR department=$3)`,
				i.Tenant, strings.ToLower(lookup), i.Department).Scan(&cid)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return notFound
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO member_connector_status(tenant, member_id, connector_id, status, detail, updated)
			VALUES($1, $2, $3, $4, $5, $6)
			ON CONFLICT(tenant, member_id, connector_id) DO UPDATE SET
				status=excluded.status, detail=excluded.detail, updated=excluded.updated`,
			i.Tenant, i.Member, cid, st, detail, now); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	items, err := s.listMemberConnectorStatuses(r, i)
	if err != nil {
		return err
	}
	respond(w, http.StatusOK, map[string]any{"items": items})
	return nil
}
