package agent

import (
	"net"
	"strconv"
	"strings"
)

func parseSCUtilProxy(raw string) systemProxySettings {
	values := map[string]string{}
	var bypass []string
	depth, exceptionsDepth := 0, 0
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "}" {
			if depth == exceptionsDepth {
				exceptionsDepth = 0
			}
			depth--
			continue
		}
		if strings.HasSuffix(line, "{") {
			depth++
			if depth == 2 && strings.HasPrefix(line, "ExceptionsList :") {
				exceptionsDepth = depth
			}
			continue
		}
		key, value, ok := strings.Cut(line, " : ")
		if !ok {
			continue
		}
		if depth == 1 {
			values[key] = value
		} else if exceptionsDepth != 0 && depth == exceptionsDepth {
			host, prefix, subnet := strings.Cut(value, "/")
			octets := strings.Split(host, ".")
			if subnet && len(octets) >= 2 && len(octets) < 4 && !strings.Contains(host, ":") {
				value = host + strings.Repeat(".0", 4-len(octets)) + "/" + prefix
			}
			bypass = append(bypass, value)
		}
	}
	settings := systemProxySettings{
		bypass:        strings.Join(bypass, ","),
		excludeSimple: values["ExcludeSimpleHostnames"] == "1",
		pac:           values["ProxyAutoConfigEnable"] == "1",
		invalid:       depth != 0 || !strings.HasPrefix(strings.TrimSpace(raw), "<dictionary>"),
	}
	address := func(prefix, scheme string) string {
		if values[prefix+"Enable"] != "1" {
			return ""
		}
		host, portString := values[prefix+"Proxy"], values[prefix+"Port"]
		port, err := strconv.Atoi(portString)
		if host == "" || err != nil || port < 1 || port > 65535 {
			settings.invalid = true
			return ""
		}
		return scheme + "://" + net.JoinHostPort(strings.Trim(host, "[]"), portString)
	}
	settings.http, settings.https = address("HTTP", "http"), address("HTTPS", "http")
	socks := address("SOCKS", "socks5")
	if settings.http == "" {
		settings.http = socks
	}
	if settings.https == "" {
		settings.https = socks
	}
	return settings
}
