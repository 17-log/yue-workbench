package management

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/google/uuid"
)

// The portal's GET / conflicts with method-neutral proxy patterns. Dispatch
// them separately and reject traversal before ServeMux can redirect a dirty path.
func routeMCPProxy(proxy, other http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/gateway/mcp/") {
			other.ServeHTTP(w, r)
			return
		}
		if strings.Contains(r.URL.Path+"/", "/../") {
			writeError(w, invalid)
			return
		}
		proxy.ServeHTTP(w, r)
	})
}

func isProxiedSharedMCP(c connectorView) bool {
	return c.Kind == "mcp" && (c.Transport == "streamable_http" || c.Transport == "sse") && c.AuthMode == "shared"
}

func (s *Server) gatewayMCPProxyURL(r *http.Request, slug string) string {
	base := strings.TrimRight(s.Config.GatewayURL, "/")
	if base == "" {
		base = strings.TrimRight(s.Config.PublicURL, "/")
	}
	if base == "" {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		base = scheme + "://" + r.Host
	}
	return base + "/gateway/mcp/" + slug
}

func (s *Server) gatewayMCPProxy(w http.ResponseWriter, r *http.Request) {
	if err := s.proxyMCP(w, r); err != nil {
		writeError(w, err)
	}
}

func (s *Server) proxyMCP(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	token := gatewayToken(r)
	if token == "" {
		return unauth
	}
	var id Identity
	var err error
	if strings.HasPrefix(token, personalKeyPrefix) {
		id, err = authMemberAPIKey(ctx, s.DB, token)
	} else {
		id, err = authDevice(ctx, s.DB, "model", token)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return unauth
	}
	if err != nil {
		return err
	}
	if id.TenantStatus != "active" {
		return tenantUnavailable(id.TenantStatus)
	}
	if !deploymentParticipant(id) {
		return denied
	}

	c := connectorView{Slug: strings.ToLower(strings.TrimSpace(r.PathValue("slug")))}
	if !connectorSlugPattern.MatchString(c.Slug) {
		return invalid
	}
	var headersEnc string
	err = s.DB.QueryRowContext(ctx, `SELECT id,kind,preset,auth_mode,transport,department,endpoint_url,headers_enc
		FROM enterprise_connectors WHERE tenant=$1 AND slug=$2 AND enabled=1`, id.Tenant, c.Slug).
		Scan(&c.ID, &c.Kind, &c.Preset, &c.AuthMode, &c.Transport, &c.Department, &c.EndpointURL, &headersEnc)
	if errors.Is(err, sql.ErrNoRows) {
		return notFound
	}
	if err != nil {
		return err
	}
	if c.Department != "" && c.Department != id.Department {
		return denied
	}
	enrichConnectorView(&c)
	if !c.Proxied {
		return fault{400, "MCP_PROXY_UNSUPPORTED", "仅支持共享鉴权的远程 MCP 服务"}
	}

	allowLAN := s.Config.SelfHosted || s.Config.AllowLANHTTP
	if err := ValidateOutboundURL(c.EndpointURL, allowLAN); err != nil {
		return fault{502, "MCP_UPSTREAM_BLOCKED", "上游 MCP 地址被安全策略拦截"}
	}
	target, err := url.Parse(c.EndpointURL)
	if err != nil {
		return invalid
	}
	if rest := r.PathValue("rest"); rest != "" {
		// PathValue is already unescaped. Reject second decoding and alternate
		// separators so path.Join cannot escape the configured endpoint.
		if strings.ContainsAny(rest, "%\\\x00") || strings.Contains("/"+rest+"/", "/../") {
			return invalid
		}
		target.Path = path.Join(target.Path, rest)
		if strings.HasSuffix(rest, "/") && !strings.HasSuffix(target.Path, "/") {
			target.Path += "/"
		}
		target.RawPath = ""
	}
	if r.URL.RawQuery != "" {
		if target.RawQuery != "" {
			target.RawQuery += "&"
		}
		target.RawQuery += r.URL.RawQuery
	}

	var body io.Reader
	if r.Method != http.MethodGet && r.Body != nil && r.Body != http.NoBody {
		const maxRequest = 16 << 20
		if r.ContentLength > maxRequest {
			return fault{413, "MCP_REQUEST_TOO_LARGE", "MCP 请求超过 16 MiB"}
		}
		body = http.MaxBytesReader(w, r.Body, maxRequest)
	}
	up, err := http.NewRequestWithContext(ctx, r.Method, target.String(), body)
	if err != nil {
		return invalid
	}
	if body != nil {
		up.ContentLength = r.ContentLength
	}
	copyMCPHeaders(up.Header, r.Header, false)
	headers := s.decryptCustomHeaders(headersEnc)
	if headersEnc != "" && headers == nil {
		return fault{502, "MCP_UPSTREAM_AUTH", "无法读取 MCP 共享鉴权配置"}
	}
	for k, v := range headers {
		up.Header.Set(k, v)
	}

	client := SafeHTTPClient(30*time.Second, allowLAN)
	// Validate the destination itself in DialContext, even on hosts with an
	// environment forward proxy. Only the response header wait is time-limited.
	client.Transport.(*http.Transport).Proxy = nil
	client.Timeout = 0
	defer client.CloseIdleConnections()
	start := time.Now()
	status := http.StatusBadGateway
	var sent int64
	defer func() {
		auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		detail := j(map[string]any{"slug": c.Slug, "method": r.Method, "status": status, "latency_ms": time.Since(start).Milliseconds(), "bytes_out": sent})
		_, err := s.DB.ExecContext(auditCtx, `INSERT INTO audit(id,tenant,actor,action,object_type,target,detail,created,actor_type)
			VALUES($1,$2,$3,'mcp.proxy.call','connector',$4,$5,$6,'user')`, uuid.NewString(), id.Tenant, id.Member, c.ID, detail, time.Now().Unix())
		if err != nil {
			slog.Error("MCP audit write failed", "connector_id", c.ID)
		}
	}()
	resp, err := client.Do(up)
	if err != nil {
		var sizeErr *http.MaxBytesError
		if errors.As(err, &sizeErr) {
			status = http.StatusRequestEntityTooLarge
			return fault{status, "MCP_REQUEST_TOO_LARGE", "MCP 请求超过 16 MiB"}
		}
		return fault{status, "MCP_UPSTREAM_UNAVAILABLE", "无法连接上游 MCP 服务"}
	}
	defer resp.Body.Close()
	copyMCPHeaders(w.Header(), resp.Header, true)
	sse := strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream")
	if sse {
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
	}
	status = resp.StatusCode
	w.WriteHeader(status)
	stream := sse || resp.ContentLength < 0
	controller := http.NewResponseController(w)
	if sse {
		_ = controller.Flush()
	}
	buf := make([]byte, 32<<10)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			written, writeErr := w.Write(buf[:n])
			sent += int64(written)
			if writeErr != nil {
				break
			}
			if stream {
				_ = controller.Flush()
			}
		}
		if readErr != nil {
			break
		}
	}
	return nil
}

// Forward only protocol headers. Neither side may send credentials, cookies
// or headers nominated as hop-by-hop in Connection through the gateway.
func copyMCPHeaders(dst, src http.Header, response bool) {
	hop := map[string]bool{}
	for _, value := range src.Values("Connection") {
		for key := range strings.SplitSeq(value, ",") {
			hop[http.CanonicalHeaderKey(strings.TrimSpace(key))] = true
		}
	}
	for key, values := range src {
		key = http.CanonicalHeaderKey(key)
		if hop[key] {
			continue
		}
		switch key {
		case "Content-Type", "Content-Encoding", "Mcp-Session-Id", "Mcp-Protocol-Version", "Cache-Control":
		case "Accept", "Accept-Language", "Last-Event-Id", "If-None-Match", "If-Modified-Since":
			if response {
				continue
			}
		case "Retry-After", "Etag", "Last-Modified", "Expires", "Vary", "Allow":
			if !response {
				continue
			}
		default:
			continue
		}
		dst[key] = values
	}
}
