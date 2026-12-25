package agent

import (
	"strings"

	"github.com/mattn/go-ieproxy"
)

func readSystemProxy() systemProxySettings {
	return windowsProxySettings(ieproxy.GetConf())
}

func windowsProxySettings(config ieproxy.ProxyConf) systemProxySettings {
	result := systemProxySettings{pac: config.Automatic.Active && config.Automatic.PreConfiguredURL != ""}
	if !config.Static.Active {
		return result
	}
	protocols := make(map[string]string, len(config.Static.Protocols))
	for scheme, address := range config.Static.Protocols {
		protocols[strings.ToLower(strings.TrimSpace(scheme))] = strings.TrimSpace(address)
	}
	result.http, result.https = protocols["http"], protocols["https"]
	if result.http == "" {
		result.http = protocols[""]
	}
	if result.https == "" {
		result.https = protocols[""]
	}
	socks := protocols["socks"]
	if socks != "" && !strings.Contains(socks, "://") {
		socks = "socks5://" + socks
	}
	if result.http == "" {
		result.http = socks
	}
	if result.https == "" {
		result.https = socks
	}
	var patterns []string
	for _, pattern := range strings.Split(config.Static.NoProxy, ",") {
		pattern = strings.TrimSpace(pattern)
		if strings.EqualFold(pattern, "<local>") {
			result.excludeSimple = true
		} else if pattern != "" {
			patterns = append(patterns, pattern)
		}
	}
	result.bypass = strings.Join(patterns, ",")
	return result
}
