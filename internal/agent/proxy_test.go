package agent

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"golang.org/x/net/http/httpproxy"
)

func TestAgentProxyPrecedenceAndBypass(t *testing.T) {
	settings := systemProxySettings{
		http: "proxy-for-http.example:8080", https: "http://proxy-for-https.example:8081/",
		bypass: "*.corp.example,169.254.0.0/16", excludeSimple: true,
	}
	explicit := proxyPolicy(httpproxy.Config{HTTPSProxy: "http://explicit.example:8181"}, "socks5://all.example:1080", settings)
	mixed := proxyPolicy(httpproxy.Config{NoProxy: "example.org"}, "", settings)
	pac := proxyPolicy(httpproxy.Config{}, "", systemProxySettings{pac: true})
	invalid := proxyPolicy(httpproxy.Config{}, "", systemProxySettings{https: "http://proxy.example:70000"})
	for _, tc := range []struct {
		url, want string
		policy    agentProxyPolicy
		err       error
	}{
		{"https://external.example", "http://explicit.example:8181", explicit, nil},
		{"http://external.example", "socks5://all.example:1080", explicit, nil},
		{"https://external.example", "http://proxy-for-https.example:8081", mixed, nil},
		{"http://external.example", "http://proxy-for-http.example:8080", mixed, nil},
		{"https://apps.corp.example", "", mixed, nil},
		{"https://169.254.20.5", "", mixed, nil},
		{"https://example.org", "", mixed, nil},
		{"https://office", "", mixed, nil},
		{"http://127.0.0.1:8780", "", pac, nil},
		{"https://external.example", "", pac, errProxyAutoConfiguration},
		{"https://external.example", "", invalid, errProxyInvalidConfig},
	} {
		req := httptest.NewRequest("GET", tc.url, nil)
		proxy, err := tc.policy.httpProxy()(req)
		var selected string
		if proxy != nil {
			selected = proxy.String()
		}
		if selected != tc.want || !errors.Is(err, tc.err) {
			t.Fatalf("request %s selected %q, error %v; want %q, %v", tc.url, selected, err, tc.want, tc.err)
		}
	}
	proxyEnv := mixed.codexProxyEnv("https://office/gateway/v1")
	if proxyEnv["HTTPS_PROXY"] != "http://proxy-for-https.example:8081" ||
		!strings.Contains(proxyEnv["NO_PROXY"], "127.0.0.0/8") || !strings.HasSuffix(proxyEnv["NO_PROXY"], ",office") {
		t.Fatalf("Codex proxy environment lost supported system bypass: %+v", proxyEnv)
	}
	if explicit.codexProxyEnv("https://office") != nil {
		t.Fatal("system settings should not rewrite explicit Codex proxy environment")
	}
}

func TestSCUtilProxyUsesTopLevelSettingsAndBypass(t *testing.T) {
	raw := `<dictionary> {
	ExceptionsList : <array> {
		0 : *.local
		1 : 169.254/16
	}
	ExcludeSimpleHostnames : 1
	HTTPSEnable : 1
	HTTPSProxy : 2001:db8::30
	HTTPSPort : 8888
	SOCKSEnable : 1
	SOCKSProxy : socks.example
	SOCKSPort : 1080
	__SCOPED__ : <dictionary> {
		en0 : <dictionary> {
			HTTPSProxy : ignored.example
		}
	}
}`
	got := parseSCUtilProxy(raw)
	want := systemProxySettings{http: "socks5://socks.example:1080", https: "http://[2001:db8::30]:8888",
		bypass: "*.local,169.254.0.0/16", excludeSimple: true}
	if got != want {
		t.Fatalf("system proxy = %+v, want %+v", got, want)
	}
	if !parseSCUtilProxy(strings.Replace(raw, "HTTPSPort : 8888", "HTTPSPort : invalid", 1)).invalid {
		t.Fatal("enabled but unusable proxy address must be diagnosed")
	}
	if !parseSCUtilProxy("<dictionary> {\n  ProxyAutoConfigEnable : 1\n}\n").pac {
		t.Fatal("configured proxy script was not recognized")
	}
}

func TestDiagnosticUsesStaticProxyForHTTPS(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "CONNECT" || r.Host != "workbench.invalid:443" {
			t.Errorf("unexpected proxy request %s %s", r.Method, r.Host)
		}
		w.WriteHeader(http.StatusProxyAuthRequired)
	}))
	defer proxy.Close()
	p := proxyPolicy(httpproxy.Config{}, "", systemProxySettings{https: proxy.URL})
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = p.httpProxy()
	a := Agent{Client: &http.Client{Transport: transport}}
	result := a.probeEndpoint(t.Context(), "https://workbench.invalid/api/v1/health", "yue-management")
	if result.Route != "proxy" || result.Code != "PROXY_AUTH_REQUIRED" || strings.Contains(result.summary("工作台"), proxy.URL) {
		t.Fatalf("unexpected report: %+v", result)
	}
	socks := proxyPolicy(httpproxy.Config{}, "", systemProxySettings{https: "socks5://127.0.0.1:1"})
	transport.Proxy = socks.httpProxy()
	result = a.probeEndpoint(t.Context(), "https://gateway.invalid/health", protocol.GatewayService)
	if result.Route != "proxy" || result.Code != "PROXY_CODEX_HTTP_REQUIRED" {
		t.Fatalf("unsupported Codex proxy did not yield a transport diagnostic: %+v", result)
	}
}

func TestSystemHTTPProxyTunnelsTLS(t *testing.T) {
	gateway := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "gateway.example.com" || r.URL.Path != "/health" {
			t.Errorf("unexpected tunneled request %s %s", r.Host, r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"service":"yue-model-gateway","status":"ready"}`)
	}))
	defer gateway.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "gateway.example.com:443" {
			t.Errorf("unexpected proxy request %s %s", r.Method, r.Host)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		upstream, err := net.DialTimeout("tcp", gateway.Listener.Addr().String(), time.Second)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer upstream.Close()
		downstream, buffered, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer downstream.Close()
		_, _ = buffered.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
		if err = buffered.Flush(); err != nil {
			t.Error(err)
			return
		}
		go func() { _, _ = io.Copy(upstream, buffered) }()
		_, _ = io.Copy(downstream, upstream)
	}))
	defer proxy.Close()
	transport := gateway.Client().Transport.(*http.Transport).Clone()
	transport.Proxy = proxyPolicy(httpproxy.Config{}, "", systemProxySettings{https: proxy.URL}).httpProxy()
	a := Agent{Client: &http.Client{Transport: transport}}
	result := a.probeEndpoint(t.Context(), "https://gateway.example.com/health", protocol.GatewayService)
	if result.Status != "ready" || result.Route != "proxy" || result.Code != "" {
		t.Fatalf("TLS gateway did not verify through the selected proxy: %+v", result)
	}
}
