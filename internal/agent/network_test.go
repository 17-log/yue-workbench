package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	syncatomic "sync/atomic"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

func TestNetworkReportFollowsSeparateServices(t *testing.T) {
	a := Agent{Dir: t.TempDir(), Client: &http.Client{}}
	if p := a.ProbeNetwork(context.Background()); p.Portal.Status != "unconfigured" || p.Gateway.Status != "unconfigured" {
		t.Fatalf("unbound device had service checks: %+v", p)
	}
	makeEndpoint := func(path, service string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != path || r.Header.Get("Authorization") != "" {
				t.Errorf("unexpected readiness request to %s", r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(protocol.EndpointHealth{Service: service, Status: "ready"})
		}))
	}
	portal := makeEndpoint(protocol.PortalHealthPath, protocol.PortalService)
	defer portal.Close()
	gateway := makeEndpoint("/gateway/v1/health", protocol.GatewayService)
	defer gateway.Close()
	a.State = State{Device: "test-device", Tenant: "test-tenant", Portal: portal.URL}
	config := Policy{RuntimePolicy: protocol.RuntimePolicy{Gateway: gateway.URL + "/gateway/v1", Model: "synthetic"}}
	if err := a.configure(config, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if p := a.ProbeNetwork(context.Background()); p.Portal.Status != "ready" || p.Gateway.Status != "ready" {
		t.Fatalf("separate readiness responses: %+v", p)
	}
	portal.Close()
	if p := a.ProbeNetwork(context.Background()); p.Portal.Status != "unavailable" || p.Gateway.Status != "ready" {
		t.Fatalf("management outage affected gateway status: %+v", p)
	}
	legacy := makeEndpoint("/gateway/v1/health", protocol.PortalService)
	defer legacy.Close()
	if p := a.probeEndpoint(context.Background(), legacy.URL+"/gateway/v1/health", protocol.GatewayService); p.Status != "unverified" {
		t.Fatalf("wrong role accepted as model gateway: %+v", p)
	}
}

func TestNetworkPreflightBlocksSkewBeforeAuthorizationOrLease(t *testing.T) {
	oldConfigDir := defaultConfigDir
	cfgRoot := t.TempDir()
	defaultConfigDir = func() (string, error) { return cfgRoot, nil }
	t.Cleanup(func() { defaultConfigDir = oldConfigDir })
	ctx := context.Background()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != protocol.PortalHealthPath || r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Date", time.Now().UTC().Format(http.TimeFormat))
		_ = json.NewEncoder(w).Encode(protocol.EndpointHealth{
			Service: protocol.PortalService, Status: "ready", Time: protocol.WireTime(time.Now().Add(5 * time.Minute)),
		})
	}))
	defer server.Close()
	dir := filepath.Join(t.TempDir(), "unused")
	report := InspectNetwork(ctx, dir, server.URL)
	if p := report.Portal; p.Status != "ready" || p.Code != "CLOCK_SKEW" || p.Clock == nil || p.Clock.Status != "skew" || p.Clock.OffsetSeconds < 299 || p.Clock.OffsetSeconds > 301 {
		t.Fatalf("incorrect service clock diagnosis: %+v", report)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("read-only network check wrote state: %v", err)
	}
	a := Agent{Client: server.Client(), Dir: dir, Output: io.Discard}
	if err := a.Bind(ctx, server.URL); err == nil || !strings.HasPrefix(err.Error(), "CLOCK_SKEW:") || a.State.Portal != "" {
		t.Fatalf("binding allowed during clock skew: %v", err)
	}
	a.State.Portal = server.URL
	if err := a.syncTasks(ctx, "fixture-token", true); err == nil || !strings.HasPrefix(err.Error(), "CLOCK_SKEW:") {
		t.Fatalf("sync allowed during clock skew: %v", err)
	}
	if p := InspectNetwork(ctx, dir, server.URL+"/unexpected").Portal; p.Code != "SERVER_URL_INVALID" {
		t.Fatalf("wrong entry point accepted: %+v", p)
	}
}

func TestNetworkClockAccountsForDelay(t *testing.T) {
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		offset time.Duration
		status string
	}{{2 * time.Second, "aligned"}, {2 * time.Minute, "aligned"}, {2*time.Minute + time.Second, "uncertain"}, {2*time.Minute + 3*time.Second, "skew"}, {-3 * time.Minute, "skew"}} {
		clock := endpointClock(protocol.WireTime(start.Add(tc.offset)), start, start.Add(2*time.Second))
		if clock == nil || clock.Status != tc.status {
			t.Errorf("offset %v: got %+v, want %s", tc.offset, clock, tc.status)
		}
	}
	if clock := endpointClock(start.Format(http.TimeFormat), start, start); clock != nil {
		t.Fatalf("HTTP Date accepted as the service's clock: %+v", clock)
	}
}

func TestNetworkReadinessErrors(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		code   string
	}{
		{http.StatusNotFound, "", "SERVICE_HEALTH_UNAVAILABLE"},
		{http.StatusForbidden, "", "SERVICE_ACCESS_DENIED"},
		{http.StatusServiceUnavailable, "", "SERVICE_UNAVAILABLE"},
		{http.StatusFound, "", "SERVICE_REDIRECTED"},
		{http.StatusOK, `{"service":"yue-management","status":"ready"} {}`, "SERVICE_NOT_VERIFIED"},
		{http.StatusOK, `{"service":"yue-management","status":"ready"}` + strings.Repeat(" ", 2048), "SERVICE_NOT_VERIFIED"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != protocol.PortalHealthPath {
					t.Errorf("followed redirect: %s", r.URL.Path)
					return
				}
				w.Header().Set("Location", "/must-not-follow")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			a := Agent{Client: server.Client()}
			if p := a.portalEndpoint(context.Background(), server.URL); p.Code != tc.code || p.deploymentError() == nil {
				t.Fatalf("wrong deployment result: %+v", p)
			}
		})
	}
}

func TestNetworkTLSAndProxyClassification(t *testing.T) {
	backend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != protocol.PortalHealthPath || r.Header.Get("Proxy-Authorization") != "" {
			t.Errorf("unexpected readiness request %s", r.URL.Path)
		}
		_ = json.NewEncoder(w).Encode(protocol.EndpointHealth{Service: protocol.PortalService, Status: "ready", Time: protocol.WireTime(time.Now())})
	}))
	defer backend.Close()
	backendAddress, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != backendAddress.Host {
			t.Errorf("unexpected proxy request: %s %s", r.Method, r.Host)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		auth := r.Header.Get("Proxy-Authorization")
		if auth == "" {
			w.Header().Set("Proxy-Authenticate", `Basic realm="fixture"`)
			w.WriteHeader(http.StatusProxyAuthRequired)
			return
		}
		if auth != "Basic "+base64.StdEncoding.EncodeToString([]byte("fixture:fixture-secret")) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		target, err := net.DialTimeout("tcp", backendAddress.Host, time.Second)
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer target.Close()
		client, buffer, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer client.Close()
		_, _ = buffer.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		if err = buffer.Flush(); err != nil {
			t.Error(err)
			return
		}
		copied := make(chan struct{})
		go func() {
			_, _ = io.Copy(target, buffer)
			_ = target.(*net.TCPConn).CloseWrite()
			close(copied)
		}()
		_, _ = io.Copy(client, target)
		_ = client.Close()
		<-copied
	}))
	defer proxy.Close()

	for _, tc := range []struct {
		name, viaProxy, secret, code string
	}{
		{"trusted tunnel", "proxy", "fixture-secret", ""},
		{"proxy requires auth", "proxy", "", "PROXY_AUTH_REQUIRED"},
		{"proxy rejects CONNECT", "proxy", "denied", "PROXY_CONNECT_DENIED"},
		{"unknown CA through tunnel", "proxy", "fixture-secret", "TLS_CA_UNTRUSTED"},
		{"wrong name", "direct", "", "TLS_HOSTNAME_MISMATCH"},
		{"expired", "direct", "", "TLS_CERTIFICATE_TIME"},
		{"resolver error", "direct", "", "NETWORK_DNS_FAILED"},
		{"proxy resolver error", "proxy", "fixture-secret", "PROXY_DNS_FAILED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport := backend.Client().Transport.(*http.Transport).Clone()
			defer transport.CloseIdleConnections()
			address := *backendAddress
			if tc.viaProxy == "proxy" {
				proxyAddress, err := url.Parse(proxy.URL)
				if err != nil {
					t.Fatal(err)
				}
				if tc.secret != "" {
					proxyAddress.User = url.UserPassword("fixture", tc.secret)
				}
				transport.Proxy = http.ProxyURL(proxyAddress)
			}
			switch tc.code {
			case "TLS_CA_UNTRUSTED":
				transport.TLSClientConfig.RootCAs = nil
			case "TLS_HOSTNAME_MISMATCH":
				address.Host = net.JoinHostPort("private-enterprise.invalid", address.Port())
				transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, network, backendAddress.Host)
				}
			case "TLS_CERTIFICATE_TIME":
				transport.TLSClientConfig.Time = func() time.Time { return backend.Certificate().NotAfter.Add(time.Second) }
			case "NETWORK_DNS_FAILED", "PROXY_DNS_FAILED":
				transport.DialContext = func(context.Context, string, string) (net.Conn, error) {
					return nil, &net.DNSError{Name: "private-enterprise.invalid", IsNotFound: true}
				}
			}
			a := Agent{Client: &http.Client{Transport: transport}}
			report := NetworkReport{Portal: a.portalEndpoint(context.Background(), address.String()), Gateway: unconfiguredEndpoint()}
			if p := report.Portal; p.Code != tc.code || p.Route != tc.viaProxy || (tc.code == "" && (p.Status != "ready" || p.Clock == nil || p.Clock.Status != "aligned")) {
				t.Fatalf("incorrect diagnosis: %+v", report)
			}
			raw, _ := json.Marshal(report)
			for _, private := range []string{backendAddress.Host, proxy.URL, "private-enterprise.invalid", "fixture-secret"} {
				if strings.Contains(report.Summary()+string(raw), private) {
					t.Fatalf("diagnosis exposed endpoint or credentials: %s", raw)
				}
			}
		})
	}
}

func TestNetworkTimeoutWhileReadingHealth(t *testing.T) {
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	a := Agent{Client: server.Client()}
	if p := a.portalEndpoint(ctx, server.URL); p.Code != "NETWORK_TIMEOUT" || p.Status != "unavailable" || !retrySync(p.deploymentError()) {
		t.Fatalf("incorrect timeout: %+v", p)
	}
	select {
	case <-started:
	default:
		t.Fatal("timed out before the server returned headers")
	}
}

func TestNetworkRetriesOneSocketTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(protocol.EndpointHealth{Service: protocol.PortalService, Status: "ready", Time: protocol.WireTime(time.Now())})
	}))
	defer server.Close()
	for _, recover := range []bool{true, false} {
		transport := server.Client().Transport
		if transport == nil {
			transport = http.DefaultTransport
		}
		testTransport := transport.(*http.Transport).Clone()
		defer testTransport.CloseIdleConnections()
		var calls syncatomic.Int32
		testTransport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			if calls.Add(1) == 1 || !recover {
				return nil, &net.OpError{Op: "dial", Net: network, Err: context.DeadlineExceeded}
			}
			return (&net.Dialer{}).DialContext(ctx, network, address)
		}
		a := Agent{Client: &http.Client{Transport: testTransport}}
		result := a.portalEndpoint(context.Background(), server.URL)
		if calls.Load() != 2 || (recover && (result.Status != "ready" || result.Code != "")) || (!recover && result.Code != "NETWORK_TIMEOUT") {
			t.Fatalf("recover=%t with %d attempts: %+v", recover, calls.Load(), result)
		}
	}
}

func TestInspectNetworkWithOptionsNonLoopbackHTTP(t *testing.T) {
	const remotePortal = "http://198.51.100.10:8780"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != protocol.PortalHealthPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(protocol.EndpointHealth{
			Service: protocol.PortalService,
			Status:  "ready",
			Time:    protocol.WireTime(time.Now()),
		})
	}))
	defer server.Close()

	prevFactory := makeAgentHTTPClient
	makeAgentHTTPClient = func() *http.Client {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.Proxy = nil
		tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		}
		return &http.Client{Timeout: 10 * time.Second, Transport: tr}
	}
	t.Cleanup(func() { makeAgentHTTPClient = prevFactory })

	dir := filepath.Join(t.TempDir(), "unused")
	if p := InspectNetwork(context.Background(), dir, remotePortal).Portal; p.Status != "configuration_invalid" || p.Code != "SERVER_URL_INVALID" {
		t.Fatalf("expected InspectNetwork to reject non-loopback HTTP by default, got %+v", p)
	}
	if p := InspectNetworkWithOptions(context.Background(), dir, remotePortal, false).Portal; p.Status != "configuration_invalid" || p.Code != "SERVER_URL_INVALID" {
		t.Fatalf("expected InspectNetworkWithOptions(allowHTTP=false) to reject non-loopback HTTP, got %+v", p)
	}
	if p := InspectNetworkWithOptions(context.Background(), dir, remotePortal, true).Portal; p.Status != "ready" || p.Code != "" {
		t.Fatalf("expected InspectNetworkWithOptions(allowHTTP=true) to succeed, got %+v", p)
	}
}
