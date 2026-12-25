package agent

import (
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/net/http/httpproxy"
)

type systemProxySettings struct {
	http, https, bypass string
	excludeSimple       bool
	pac                 bool
	invalid             bool
}

type agentProxyPolicy struct {
	rules         httpproxy.Config
	system        bool
	excludeSimple bool
	err           error
}

var (
	errProxyAutoConfiguration = errors.New("PROXY_AUTO_CONFIGURATION_REQUIRED")
	errProxyInvalidConfig     = errors.New("PROXY_CONFIGURATION_INVALID")
	errProxyCodexScheme       = errors.New("PROXY_CODEX_HTTP_REQUIRED")
)

var currentSystemProxy = sync.OnceValue(readSystemProxy)

func currentAgentProxy() agentProxyPolicy {
	env := httpproxy.FromEnvironment()
	all := os.Getenv("ALL_PROXY")
	if all == "" {
		all = os.Getenv("all_proxy")
	}
	if env.HTTPProxy != "" || env.HTTPSProxy != "" || all != "" {
		return proxyPolicy(*env, all, systemProxySettings{})
	}
	return proxyPolicy(*env, "", currentSystemProxy())
}

func proxyPolicy(env httpproxy.Config, all string, settings systemProxySettings) agentProxyPolicy {
	p := agentProxyPolicy{rules: env}
	if env.HTTPProxy != "" || env.HTTPSProxy != "" || all != "" {
		if p.rules.HTTPProxy == "" {
			p.rules.HTTPProxy = all
		}
		if p.rules.HTTPSProxy == "" {
			p.rules.HTTPSProxy = all
		}
		return p
	}
	p.system, p.excludeSimple = true, settings.excludeSimple
	p.rules.NoProxy = strings.Trim(p.rules.NoProxy+","+settings.bypass, ",")
	if settings.pac {
		p.err = errProxyAutoConfiguration
		return p
	}
	httpProxy, httpOK := systemProxyAddress(settings.http)
	httpsProxy, httpsOK := systemProxyAddress(settings.https)
	if settings.invalid || !httpOK || !httpsOK {
		p.err = errProxyInvalidConfig
		return p
	}
	p.rules.HTTPProxy, p.rules.HTTPSProxy = httpProxy, httpsProxy
	return p
}

func systemProxyAddress(value string) (string, bool) {
	raw := strings.TrimSpace(value)
	if raw == "" {
		return "", true
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	if v := u.Port(); v != "" {
		if port, err := strconv.Atoi(v); err != nil || port < 1 || port > 65535 {
			return "", false
		}
	}
	u.Path = ""
	switch u.Scheme {
	case "http", "https", "socks5", "socks5h":
		return u.String(), true
	default:
		return "", false
	}
}

func (p agentProxyPolicy) httpProxy() func(*http.Request) (*url.URL, error) {
	configured := p.rules.ProxyFunc()
	return func(r *http.Request) (*url.URL, error) {
		if p.bypassesHost(r.URL.Hostname()) {
			return nil, nil
		}
		if p.err != nil {
			return nil, p.err
		}
		return configured(r.URL)
	}
}

func (p agentProxyPolicy) bypassesHost(host string) bool {
	return strings.EqualFold(host, "localhost") || net.ParseIP(host).IsLoopback() || (p.excludeSimple && isSimpleHost(host))
}

func isSimpleHost(host string) bool {
	return host != "" && !strings.ContainsAny(host, ".:")
}

func (p agentProxyPolicy) codexProxyEnv(gateway string) map[string]string {
	if !p.system || (p.rules.HTTPProxy == "" && p.rules.HTTPSProxy == "") {
		return nil
	}
	bypass := strings.Trim(p.rules.NoProxy+",localhost,127.0.0.0/8,::1", ",")
	if target, err := url.Parse(gateway); err == nil && p.excludeSimple && isSimpleHost(target.Hostname()) {
		bypass += "," + target.Hostname()
	}
	return map[string]string{"HTTP_PROXY": p.rules.HTTPProxy, "HTTPS_PROXY": p.rules.HTTPSProxy, "NO_PROXY": bypass}
}

func checkCodexProxy(proxy *url.URL) error {
	if proxy != nil && proxy.Scheme != "http" && proxy.Scheme != "https" {
		return errProxyCodexScheme
	}
	return nil
}
