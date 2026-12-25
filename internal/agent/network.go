package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
	"github.com/pelletier/go-toml/v2"
)

type EndpointReport struct {
	Status string
	Route  string
	Code   string       `json:",omitempty"`
	Clock  *ClockReport `json:",omitempty"`
}

type ClockReport struct {
	Status        string
	OffsetSeconds int64
}

type NetworkReport struct {
	Portal  EndpointReport
	Gateway EndpointReport
}

var endpointStatuses = map[string]string{
	"ready": "可访问", "unavailable": "不可用", "unverified": "未能确认服务",
	"unconfigured": "未配置", "configuration_invalid": "本机配置需要修复",
}
var networkRoutes = map[string]string{"direct": "直连", "proxy": "代理", "unknown": "路径未知"}

func (p EndpointReport) summary(name string) string {
	text := fmt.Sprintf("%s %s · %s", name, endpointStatuses[p.Status], networkRoutes[p.Route])
	if p.Code != "" {
		text += " · " + protocol.NetworkIssue(p.Code) + " · " + p.Code
	}
	if p.Clock != nil {
		text += fmt.Sprintf(" · 服务时钟相对本机约 %+d 秒", p.Clock.OffsetSeconds)
		if p.Clock.Status == "uncertain" {
			text += " · 时差待核对"
		}
	} else if p.Status == "ready" {
		text += " · 时钟未核对"
	}
	return text + "\n"
}

func (r NetworkReport) Summary() string {
	return r.Portal.summary("企业工作台") + r.Gateway.summary("模型网关")
}

var errGatewayUnconfigured = errors.New("MODEL_GATEWAY_UNCONFIGURED: 请先安装并应用企业配置")
var errGatewayUnavailable = errors.New("MODEL_GATEWAY_UNAVAILABLE: 模型网关暂不可用，请检查企业网络或联系企业 IT")

func (a *Agent) configuredGateway() (string, error) {
	_, gateway, err := a.configuredModel()
	return gateway, err
}

func (a *Agent) configuredModel() (string, string, error) {
	raw, err := atomRead(filepath.Join(a.codexHome(), "config.toml"))
	if err != nil {
		return "", "", errors.New("CFG_MODEL_INVALID: 无法读取本机企业模型配置")
	}
	if raw == nil {
		return "", "", errGatewayUnconfigured
	}
	var cfg struct {
		Model     string `toml:"model"`
		Provider  string `toml:"model_provider"`
		Providers map[string]struct {
			Base string `toml:"base_url"`
			Env  string `toml:"env_key"`
		} `toml:"model_providers"`
	}
	if err = toml.Unmarshal(raw, &cfg); err != nil {
		return "", "", errors.New("CFG_MODEL_INVALID: 本机企业模型配置无法解析")
	}
	provider := cfg.Providers["yue_enterprise"]
	gateway, err := allowedURLWithHTTP(provider.Base, true, a.State.AllowHTTP)
	if err != nil || cfg.Provider != "yue_enterprise" || provider.Env != modelEnv {
		return "", "", errors.New("CFG_MODEL_INVALID: 请修复本机企业模型配置")
	}
	return cfg.Model, gateway, nil
}

func unconfiguredEndpoint() EndpointReport {
	return EndpointReport{Status: "unconfigured", Route: "unknown"}
}

func invalidEndpoint() EndpointReport {
	return EndpointReport{Status: "configuration_invalid", Route: "unknown"}
}

// InspectNetwork uses the normal HTTP client without opening the state for
// writes, so it can also check a workbench address before device binding.
func InspectNetwork(ctx context.Context, dir, address string) NetworkReport {
	return InspectNetworkWithOptions(ctx, dir, address, false)
}

func InspectNetworkWithOptions(ctx context.Context, dir, address string, allowHTTP bool) NetworkReport {
	out := NetworkReport{Portal: unconfiguredEndpoint(), Gateway: unconfiguredEndpoint()}
	if address != "" {
		a := Agent{Client: makeAgentHTTPClient(), State: State{AllowHTTP: allowHTTP}}
		out.Portal = a.portalEndpoint(ctx, address)
		return out
	}
	abs, _, err := stateDirectory(dir)
	if err != nil {
		out.Portal = invalidEndpoint()
		return out
	}
	a := Agent{Dir: abs, Client: makeAgentHTTPClient()}
	if err = readJSON(a.stateFile(), &a.State); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			out.Portal = invalidEndpoint()
		}
		return out
	}
	if allowHTTP {
		a.State.AllowHTTP = true
	}
	if a.State.Device != "" {
		id, err := uuid.Parse(a.State.Tenant)
		if err != nil || id.String() != a.State.Tenant {
			out.Portal, out.Gateway = invalidEndpoint(), invalidEndpoint()
			return out
		}
	}
	return a.ProbeNetwork(ctx)
}

func (a *Agent) ProbeNetwork(ctx context.Context) NetworkReport {
	out := NetworkReport{Portal: unconfiguredEndpoint(), Gateway: unconfiguredEndpoint()}
	if a.State.Device == "" {
		return out
	}
	gateway, err := a.configuredGateway()
	out = a.probeRoutes(ctx, a.State.Portal, gateway)
	if err != nil && !errors.Is(err, errGatewayUnconfigured) {
		out.Gateway = invalidEndpoint()
	}
	return out
}

func (a *Agent) portalEndpoint(ctx context.Context, address string) EndpointReport {
	portal, err := allowedURLWithHTTP(address, false, a.State.AllowHTTP)
	if err != nil {
		p := invalidEndpoint()
		if address != "" {
			p.Code = "SERVER_URL_INVALID"
		}
		return p
	}
	return a.probeEndpoint(ctx, portal+protocol.PortalHealthPath, protocol.PortalService)
}

func (a *Agent) probeRoutes(ctx context.Context, portal, gateway string) NetworkReport {
	result := make(chan EndpointReport, 1)
	go func() { result <- a.portalEndpoint(ctx, portal) }()
	out := NetworkReport{Gateway: unconfiguredEndpoint()}
	if gateway != "" {
		value, err := allowedURLWithHTTP(gateway, true, a.State.AllowHTTP)
		if err != nil {
			out.Gateway = invalidEndpoint()
		} else {
			out.Gateway = a.probeEndpoint(ctx, value+"/health", protocol.GatewayService)
		}
	}
	out.Portal = <-result
	return out
}

const maxClockSkew = 2 * time.Minute

func endpointClock(raw string, started, received time.Time) *ClockReport {
	server, valid := protocol.ParseWireTime(raw)
	elapsed := received.Sub(started)
	if !valid || elapsed < 0 {
		return nil
	}
	offset := server.Sub(started.Add(elapsed / 2))
	report := &ClockReport{Status: "uncertain", OffsetSeconds: int64(offset.Round(time.Second) / time.Second)}
	magnitude := offset.Abs()
	switch {
	case magnitude-elapsed/2 > maxClockSkew:
		report.Status = "skew"
	case magnitude+elapsed/2 <= maxClockSkew:
		report.Status = "aligned"
	}
	return report
}

type networkDiagnosticError struct{ Code string }

func (e networkDiagnosticError) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, protocol.NetworkIssue(e.Code))
}

func (p EndpointReport) deploymentError() error {
	if p.Status == "ready" && p.Code == "" {
		return nil
	}
	code := p.Code
	if code == "" {
		code = "SERVICE_NOT_VERIFIED"
	}
	return networkDiagnosticError{Code: code}
}

var errProxyAuthentication = errors.New("proxy authentication")
var errProxyDenied = errors.New("proxy connection denied")
var errProxyFailed = errors.New("proxy connection failed")

func networkTransportCode(err error, route string) string {
	var authority x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var invalid x509.CertificateInvalidError
	var certificate *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	var alert tls.AlertError
	var dns *net.DNSError
	var op *net.OpError
	var netErr net.Error
	switch {
	case errors.Is(err, errProxyAuthentication):
		return "PROXY_AUTH_REQUIRED"
	case errors.Is(err, errProxyDenied):
		return "PROXY_CONNECT_DENIED"
	case errors.Is(err, errProxyFailed):
		return "PROXY_CONNECT_FAILED"
	case errors.Is(err, errProxyAutoConfiguration):
		return "PROXY_AUTO_CONFIGURATION_REQUIRED"
	case errors.Is(err, errProxyInvalidConfig):
		return "PROXY_CONFIGURATION_INVALID"
	case errors.Is(err, errProxyCodexScheme):
		return "PROXY_CODEX_HTTP_REQUIRED"
	case errors.Is(err, context.Canceled):
		return "NETWORK_CANCELED"
	case errors.As(err, &authority):
		return "TLS_CA_UNTRUSTED"
	case errors.As(err, &hostname):
		return "TLS_HOSTNAME_MISMATCH"
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		return "TLS_CERTIFICATE_TIME"
	case errors.As(err, &certificate), errors.As(err, &invalid), errors.As(err, &record), errors.As(err, &alert), errors.Is(err, http.ErrSchemeMismatch):
		return "TLS_HANDSHAKE_FAILED"
	case errors.As(err, &dns):
		if route == "proxy" {
			return "PROXY_DNS_FAILED"
		}
		return "NETWORK_DNS_FAILED"
	case errors.Is(err, context.DeadlineExceeded), socketTimedOut(err), errors.As(err, &netErr) && netErr.Timeout():
		return "NETWORK_TIMEOUT"
	case errors.As(err, &op) && op.Op == "proxyconnect":
		return "PROXY_CONNECT_FAILED"
	}
	return "NETWORK_UNREACHABLE"
}

func (a *Agent) diagnosticClient(req *http.Request, service string) (*http.Client, string, func()) {
	source := a.Client
	if source == nil {
		source = newAgentHTTPClient()
	}
	client := *source
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	base := source.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	transport, ok := base.(*http.Transport)
	if !ok {
		return &client, "unknown", func() {}
	}
	clone := transport.Clone()
	route := "direct"
	if clone.Proxy != nil {
		selected, err := clone.Proxy(req)
		switch {
		case err != nil:
			route = "unknown"
		case selected != nil:
			route = "proxy"
		}
		if err == nil && service == protocol.GatewayService {
			err = checkCodexProxy(selected)
		}
		clone.Proxy = func(*http.Request) (*url.URL, error) { return selected, err }
	}
	onConnect := clone.OnProxyConnectResponse
	clone.OnProxyConnectResponse = func(ctx context.Context, address *url.URL, req *http.Request, res *http.Response) error {
		switch res.StatusCode {
		case http.StatusProxyAuthRequired:
			return errProxyAuthentication
		case http.StatusForbidden:
			return errProxyDenied
		case http.StatusOK:
			if onConnect != nil {
				return onConnect(ctx, address, req, res)
			}
			return nil
		default:
			return errProxyFailed
		}
	}
	client.Transport = clone
	return &client, route, clone.CloseIdleConnections
}

func (a *Agent) probeEndpoint(ctx context.Context, endpoint, service string) EndpointReport {
	p := EndpointReport{Status: "unverified", Route: "unknown", Code: "SERVICE_NOT_VERIFIED"}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return p
	}
	client, route, closeConnections := a.diagnosticClient(req, service)
	p.Route = route
	defer closeConnections()
	sent := time.Now()
	resp, err := client.Do(req)
	if err != nil && ctx.Err() == nil && networkTransportCode(err, p.Route) == "NETWORK_TIMEOUT" {
		// This is an unauthenticated GET. Reuse the original deadline when retrying a transient socket timeout.
		sent = time.Now()
		resp, err = client.Do(req)
	}
	if err != nil {
		p.Status, p.Code = "unavailable", networkTransportCode(err, p.Route)
		return p
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusOK:
		var body protocol.EndpointHealth
		const maxResponse = 2048
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
		if ctx.Err() != nil {
			p.Status, p.Code = "unavailable", networkTransportCode(ctx.Err(), p.Route)
		} else if err == nil && len(raw) <= maxResponse && json.Unmarshal(raw, &body) == nil && body.Service == service && body.Status == "ready" {
			p.Status, p.Code = "ready", ""
			p.Clock = endpointClock(body.Time, sent, time.Now())
			if p.Clock != nil && p.Clock.Status == "skew" {
				p.Code = "CLOCK_SKEW"
			}
		}
	case resp.StatusCode == http.StatusProxyAuthRequired:
		p.Status, p.Code = "unavailable", "PROXY_AUTH_REQUIRED"
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		p.Status, p.Code = "unavailable", "SERVICE_UNAVAILABLE"
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		p.Code = "SERVICE_REDIRECTED"
	case resp.StatusCode == http.StatusNotFound:
		p.Code = "SERVICE_HEALTH_UNAVAILABLE"
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		p.Status, p.Code = "unavailable", "SERVICE_ACCESS_DENIED"
	}
	return p
}
