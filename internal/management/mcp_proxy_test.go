package management

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func (a skillTestAPI) connector(t *testing.T, input connectorInput) connectorView {
	t.Helper()
	var view connectorView
	requestPreview(t, a.admin, a.origin, "POST", "/api/v1/tenant/connectors", "", input, 201, &view)
	return view
}

func TestConnectorCLIHealthAndSafeExports(t *testing.T) {
	a := newSkillTestAPI(t)
	presets := map[string]string{"dingtalk_cli": "dws auth login", "feishu_cli": "lark-cli auth login", "wecom_cli": "wecom-cli auth login"}
	for preset, auth := range presets {
		c := a.connector(t, connectorInput{Preset: preset})
		var health map[string]any
		requestPreview(t, a.admin, a.origin, "POST", "/api/v1/tenant/connectors/"+c.ID+"/test", "", nil, 200, &health)
		if health["ok"] != true || health["mode"] != "local_cli" || health["http_status"] != float64(0) || health["auth_command"] != auth || health["install_hint"] == "" || health["message"] != "办公 CLI 运行在员工本机，请在本地助手中检测安装与授权登录状态" {
			t.Fatal(health)
		}
		if strings.Contains(formatCodexTOML("", "", "", "", []connectorView{c}), c.Slug) || strings.Contains(formatMCPServersJSON([]connectorView{c}, "http"), c.Slug) {
			t.Fatal("CLI exported as MCP")
		}
	}
	const secret = "corporate-secret-fixture"
	headers := map[string]string{"Authorization": "Bearer " + secret, "X-Org": secret}
	for _, transport := range []string{"streamable_http", "sse"} {
		a.connector(t, connectorInput{Slug: transport, Name: transport, Transport: transport, EndpointURL: "https://internal.example/secret-mcp", Headers: headers})
	}
	a.connector(t, connectorInput{Slug: "personal", Name: "personal", AuthMode: "per_user", EndpointURL: "https://public.example/mcp", Headers: headers})
	stdio := a.connector(t, connectorInput{Slug: "local", Name: "stdio", Transport: "stdio", Command: "local-mcp", Headers: headers})
	var health map[string]any
	requestPreview(t, a.admin, a.origin, "POST", "/api/v1/tenant/connectors/"+stdio.ID+"/test", "", nil, 200, &health)
	if health["mode"] != "local_stdio" || health["ok"] != true {
		t.Fatal(health)
	}

	for _, endpoint := range []string{"/api/v1/client/bootstrap", "/api/v1/me/client-setup", "POST /api/v1/me/client-setup", "/api/v1/client-setup", "/api/v1/me/mcp-config", "/api/v1/connectors", "/api/v1/connectors?scope=admin"} {
		t.Run(endpoint, func(t *testing.T) {
			var got struct {
				connectorList
				Clients map[string]map[string]any `json:"clients"`
				JSON    string                    `json:"mcp_json"`
				Servers map[string]any            `json:"mcpServers"`
			}
			method, path, client, token := "GET", endpoint, a.member, ""
			var payload any
			wantToken := a.token
			if trimmed, ok := strings.CutPrefix(endpoint, "POST "); ok {
				method, path = "POST", trimmed
				payload = map[string]string{"token": a.token}
			}
			isAdmin := strings.Contains(path, "scope=admin")
			list := strings.HasPrefix(path, "/api/v1/connectors")
			if isAdmin {
				client = a.admin
			}
			queryToken := false
			if !list && method == "GET" {
				if strings.HasSuffix(path, "bootstrap") {
					client, token = a.client, a.token
				} else {
					path += "?token=yue_sk_x"
					wantToken = "<YOUR_YUE_API_KEY>"
					queryToken = true
				}
			}
			body := requestPreview(t, client, a.origin, method, path, token, payload, 200, &got)
			if strings.Contains(body, secret) || !isAdmin && strings.Contains(body, "internal.example") {
				t.Fatal("sensitive connector data leaked")
			}
			if queryToken && strings.Contains(body, "yue_sk_x") {
				t.Fatal("query token reflected in GET response")
			}
			if strings.HasSuffix(endpoint, "mcp-config") {
				got.MCP = got.Items
			}
			if len(got.CLI) != 3 || len(got.MCP) != 4 || list && len(got.Items) != 7 {
				t.Fatal("wrong connector list sizes")
			}
			for _, cli := range got.CLI {
				if cli.Kind != "cli_tool" || cli.AuthCommand != presets[cli.Preset] || cli.InstallHint == "" || cli.DocsURL == "" || cli.Proxied {
					t.Fatal(cli)
				}
				if strings.Contains(got.JSON, cli.Slug) || strings.Contains(j(got.Clients), "mcp_servers."+cli.Slug) || got.Servers[cli.Slug] != nil {
					t.Fatal("CLI in MCP config", cli.Slug)
				}
			}
			for _, mcp := range got.MCP {
				if mcp.Kind != "mcp" {
					t.Fatal("non-MCP entry")
				}
				switch mcp.Slug {
				case "personal", "local":
					if mcp.Proxied || len(mcp.Headers) != 0 || mcp.Slug == "personal" && mcp.EndpointURL != "https://public.example/mcp" || mcp.Slug == "local" && mcp.Command != "local-mcp" {
						t.Fatal("per-user/local connector rewritten")
					}
				default:
					want := a.origin + "/gateway/mcp/" + mcp.Slug
					if isAdmin {
						want = "https://internal.example/secret-mcp"
					}
					if !mcp.Proxied || mcp.EndpointURL != want || list && len(mcp.Headers) != 0 || !list && mcp.Headers["Authorization"] != "Bearer "+wantToken {
						t.Fatal("incorrect proxy settings")
					}
					wantJSONToken := wantToken
					if wantToken == "<YOUR_YUE_API_KEY>" {
						wantJSONToken = `\u003cYOUR_YUE_API_KEY\u003e`
					}
					if got.JSON != "" && (!strings.Contains(got.JSON, want) || !strings.Contains(got.JSON, wantJSONToken)) {
						t.Fatal("missing proxy URL or authorization in MCP config")
					}
				}
			}
		})
	}
	var cfg struct {
		Items []connectorView `json:"items"`
	}
	requestPreview(t, a.member, a.origin, "GET", "/api/v1/me/mcp-config", "", nil, 200, &cfg)
	for _, item := range cfg.Items {
		if item.Proxied && item.Headers["Authorization"] != "Bearer <YOUR_YUE_API_KEY>" {
			t.Fatal("missing PAT placeholder")
		}
	}
}

func TestMCPProxyRejectsUnauthorizedAndUnsafeRequests(t *testing.T) {
	a := newSkillTestAPI(t)
	shared := a.connector(t, connectorInput{Slug: "reports", Name: "报表", EndpointURL: "https://reports.example/mcp"})
	a.connector(t, connectorInput{Slug: "personal", Name: "个人", AuthMode: "per_user", EndpointURL: "https://personal.example/mcp"})
	a.connector(t, connectorInput{Preset: "wecom_cli"})
	const route = "/gateway/mcp/reports"
	get := func(path, token string, want int) string {
		t.Helper()
		return requestPreview(t, a.client, a.origin, "GET", path, token, nil, want, nil)
	}
	for _, token := range []string{"", "yue_sk_" + protocol.Token(), protocol.Token()} {
		get(route, token, 401)
	}
	get("/gateway/mcp/missing", a.token, 404)
	get("/gateway/mcp/personal", a.token, 400)
	get("/gateway/mcp/wecom-cli", a.token, 400)
	get(route+"/../private", a.token, 400)
	get(route+"/%2e%2e/private", a.token, 400)
	get(route+"/a%2F..%2Fb", a.token, 400)
	update := func(query string, args ...any) {
		t.Helper()
		if _, err := a.server.DB.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	update("UPDATE enterprise_connectors SET department=$1 WHERE id=$2", uuid.NewString(), shared.ID)
	get(route, a.token, 403)
	update("UPDATE enterprise_connectors SET department='',enabled=0 WHERE id=$1", shared.ID)
	get(route, a.token, 404)
	update("UPDATE enterprise_connectors SET enabled=1,endpoint_url='http://169.254.169.254/latest' WHERE id=$1", shared.ID)
	if !strings.Contains(get(route, a.token, 502), "MCP_UPSTREAM_BLOCKED") {
		t.Fatal("metadata endpoint was not blocked")
	}
	update("UPDATE tenants SET allow_member_api_keys=0 WHERE id=$1", a.tenant)
	get(route, a.token, 401)
	update("UPDATE tenants SET allow_member_api_keys=1 WHERE id=$1", a.tenant)
	update("UPDATE members SET active=0 WHERE id=$1", a.memberID)
	get(route, a.token, 401)
}

func TestMCPProxyJSONAndSSE(t *testing.T) {
	s, h, code := openSkillBridgeTestServer(t, "none")
	admin, csrf := loginPortal(t, h.URL, code)
	var key memberAPIKeyView
	portalJSON(t, admin, h.URL, csrf, "POST", "/api/v1/me/api-keys", map[string]string{"name": "proxy"}, 201, &key)
	_, device := enrollTestDevice(t, s, h.URL, admin, csrf)
	const secret = "upstream-private-value"
	const post = `{"jsonrpc":"2.0","method":"tools/list","id":42}`
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(j(r.Header), key.Token) || strings.Contains(j(r.Header), device) || r.Header.Get("Authorization") != "Bearer "+secret || r.Header.Get("X-Org") != secret || r.Header.Get("Cookie") != "" || r.Header.Get("X-Api-Key") != "" || r.Header.Get("X-Hop") != "" {
			t.Error("proxy leaked caller credentials or failed to inject shared headers")
		}
		w.Header().Set("Set-Cookie", "no=leak")
		w.Header().Set("Authorization", secret)
		w.Header().Set("Mcp-Session-Id", "upstream-session")
		switch r.URL.Path {
		case "/tools":
			data, _ := io.ReadAll(r.Body)
			if r.Method != "POST" || string(data) != post || r.URL.RawQuery != "configured=1&filter=a%2Fb" || r.Header.Get("Mcp-Session-Id") != "session" || r.Header.Get("Mcp-Protocol-Version") != "2025-06-18" || r.Header.Get("Content-Type") != "application/json" {
				t.Error("unexpected JSON-RPC request")
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(201)
			io.WriteString(w, `{"result":"ok"}`)
		case "/tools/events":
			if r.Method != "GET" || r.Header.Get("Last-Event-ID") != "1" || r.Header.Get("Accept") != "text/event-stream" {
				t.Error("SSE header loss")
			}
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			io.WriteString(w, "data: first\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-release:
			case <-time.After(4 * time.Second):
				t.Error("first event was buffered")
			}
			io.WriteString(w, "data: second\n\n")
		default:
			t.Error("unexpected target", r.URL.Path)
		}
	}))
	defer upstream.Close()
	var conn connectorView
	portalJSON(t, admin, h.URL, csrf, "POST", "/api/v1/tenant/connectors", connectorInput{Slug: "remote", Name: "Remote", EndpointURL: upstream.URL + "/tools?configured=1", Headers: map[string]string{"Authorization": "Bearer " + secret, "X-Org": secret}}, 201, &conn)
	client := &http.Client{Timeout: 6 * time.Second}
	do := func(method, rest, body, token string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(method, h.URL+"/gateway/mcp/remote"+rest, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Cookie", "session=private")
		req.Header.Set("X-Api-Key", token)
		req.Header.Set("Connection", "X-Hop")
		req.Header.Set("X-Hop", "must drop")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Mcp-Session-Id", "session")
		req.Header.Set("Mcp-Protocol-Version", "2025-06-18")
		req.Header.Set("Last-Event-ID", "1")
		req.Header.Set("Accept", "text/event-stream")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.Header.Get("Mcp-Session-Id") != "upstream-session" || resp.Header.Get("Set-Cookie") != "" || strings.Contains(j(resp.Header), secret) {
			t.Fatal("unsafe or missing response headers")
		}
		return resp
	}
	res := do("POST", "?filter=a%2Fb", post, key.Token)
	raw, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil || res.StatusCode != 201 || string(raw) != `{"result":"ok"}` {
		t.Fatal(res.StatusCode, string(raw), err)
	}
	res = do("GET", "/events", "", device)
	defer res.Body.Close()
	if res.StatusCode != 200 || res.Header.Get("Cache-Control") != "no-cache" || res.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatal(res.StatusCode)
	}
	stream := bufio.NewReader(res.Body)
	first, err := stream.ReadString('\n')
	close(release)
	if err != nil || first != "data: first\n" {
		t.Fatal(first, err)
	}
	rest, err := io.ReadAll(stream)
	if err != nil || string(rest) != "\ndata: second\n\n" {
		t.Fatal(string(rest), err)
	}
	rows, err := s.DB.Query("SELECT detail FROM audit WHERE target=$1 AND object_type='connector' AND action='mcp.proxy.call'", conn.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var detail string
		var fields map[string]any
		if err := rows.Scan(&detail); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(detail, secret) || strings.Contains(detail, key.Token) || strings.Contains(detail, device) || json.Unmarshal([]byte(detail), &fields) != nil || fields["slug"] != "remote" || fields["latency_ms"] == nil || fields["bytes_out"] == float64(0) {
			t.Fatal("unsafe or incomplete audit")
		}
		seen[fields["method"].(string)] = true
	}
	if rows.Err() != nil || !seen["POST"] || !seen["GET"] {
		t.Fatal(seen, rows.Err())
	}
}
