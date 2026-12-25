package management

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

var (
	// Always-blocked cloud metadata & link-local CIDRs (blocked even when allowLAN=true).
	alwaysBlockedPrefixes = mustParsePrefixes(
		"169.254.0.0/16",     // IPv4 link-local + AWS/GCP/Azure IMDS (169.254.169.254) + ECS (169.254.170.2)
		"fe80::/10",          // IPv6 link-local
		"fd00:ec2::254/128",  // AWS IPv6 IMDS
		"100.100.100.200/32", // Alibaba Cloud metadata endpoint
		"0.0.0.0/8",          // Unspecified / current network
	)

	// Private / loopback CIDRs blocked when allowLAN=false.
	lanBlockedPrefixes = mustParsePrefixes(
		"127.0.0.0/8",    // IPv4 loopback
		"::1/128",        // IPv6 loopback
		"10.0.0.0/8",     // RFC1918
		"172.16.0.0/12",  // RFC1918
		"192.168.0.0/16", // RFC1918
		"100.64.0.0/10",  // CGNAT / shared address space
		"fc00::/7",       // RFC4193 IPv6 ULA
	)

	blockedMetadataHosts = map[string]bool{
		"metadata.google.internal":   true,
		"metadata.goog":              true,
		"metadata":                   true,
		"instance-data":              true,
		"instance-data.ec2.internal": true,
		"169.254.169.254":            true,
		"169.254.170.2":              true,
		"100.100.100.200":            true,
		"fd00:ec2::254":              true,
	}
)

func mustParsePrefixes(cidrs ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, c := range cidrs {
		out = append(out, netip.MustParsePrefix(c))
	}
	return out
}

var errSSRFBlocked = errors.New("blocked by SSRF policy")

var ssrfLookupIPAddr = func(ctx context.Context, host string) ([]net.IPAddr, error) {
	return net.DefaultResolver.LookupIPAddr(ctx, host)
}

func parseOutboundIP(host string) (netip.Addr, bool) {
	h := strings.TrimSpace(host)
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	addr, err := netip.ParseAddr(h)
	if err != nil {
		if ip, _, ok := strings.Cut(h, "%"); ok {
			addr, err = netip.ParseAddr(ip)
		}
	}
	return addr.WithZone("").Unmap(), err == nil
}

func isBlockedOutboundIP(ip net.IP, allowLAN bool) bool {
	addr, ok := netip.AddrFromSlice(ip)
	return !ok || isBlockedOutboundAddr(addr, allowLAN)
}

func isBlockedOutboundAddr(addr netip.Addr, allowLAN bool) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.WithZone("").Unmap()
	if addr.IsUnspecified() || addr.IsMulticast() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() {
		return true
	}
	for _, p := range alwaysBlockedPrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	if !allowLAN {
		if addr.IsLoopback() || addr.IsPrivate() {
			return true
		}
		for _, p := range lanBlockedPrefixes {
			if p.Contains(addr) {
				return true
			}
		}
	}
	return false
}

// ValidateOutboundURL verifies that an admin-configured outbound URL (e.g. webhook
// or upstream endpoint) uses an allowed scheme and does not target cloud metadata,
// link-local, or (when allowLAN is false) private/loopback network destinations.
func ValidateOutboundURL(rawURL string, allowLAN bool) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" || len(trimmed) > 2048 {
		return errors.New("outbound URL is empty or too long")
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return errors.New("invalid outbound URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && !(scheme == "http" && allowLAN) {
		return errors.New("outbound URL requires HTTPS unless LAN/self-hosted HTTP is enabled")
	}

	return checkOutboundHost(u.Hostname(), allowLAN)
}

func cleanOutboundHost(host string) string {
	return strings.ToLower(strings.TrimSuffix(host, "."))
}

func checkOutboundHost(host string, allowLAN bool) error {
	host = cleanOutboundHost(host)
	if host == "" || blockedMetadataHosts[host] || (!allowLAN && (host == "localhost" || strings.HasSuffix(host, ".localhost") || host == "host.docker.internal")) {
		return fmt.Errorf("outbound host %q: %w", host, errSSRFBlocked)
	}
	if ip, ok := parseOutboundIP(host); ok && isBlockedOutboundAddr(ip, allowLAN) {
		return fmt.Errorf("outbound IP %s: %w", ip, errSSRFBlocked)
	}
	return nil
}

// Resolve once and check the entire answer before trying any address.
func resolveOutboundHost(ctx context.Context, host string, allowLAN bool) ([]net.IPAddr, error) {
	if err := checkOutboundHost(host, allowLAN); err != nil {
		return nil, err
	}
	host = cleanOutboundHost(host)
	if ip, ok := parseOutboundIP(host); ok {
		return []net.IPAddr{{IP: ip.AsSlice()}}, nil
	}
	ips, err := ssrfLookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, &net.DNSError{Name: host, Err: "no IP addresses resolved"}
	}
	for _, rec := range ips {
		if isBlockedOutboundIP(rec.IP, allowLAN) {
			return nil, fmt.Errorf("resolved IP %s for %q: %w", rec.IP, host, errSSRFBlocked)
		}
	}
	return ips, nil
}

func NewSafeDialContext(allowLAN bool) func(context.Context, string, string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		ips, err := resolveOutboundHost(ctx, host, allowLAN)
		if err != nil {
			return nil, err
		}
		var lastErr error
		for _, rec := range ips {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(rec.IP.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}
}

func NewSafeTransport(allowLAN bool, proxyURL *url.URL) *http.Transport {
	tr := &http.Transport{
		DialContext:         NewSafeDialContext(allowLAN),
		TLSHandshakeTimeout: 8 * time.Second,
		IdleConnTimeout:     30 * time.Second,
		MaxIdleConns:        16,
	}
	if proxyURL != nil {
		// Only the proxy is dialed locally. Check the destination separately.
		tr.Proxy = func(req *http.Request) (*url.URL, error) {
			if proxyURL.User != nil {
				return nil, fmt.Errorf("proxy credentials: %w", errSSRFBlocked)
			}
			if err := checkOutboundHost(proxyURL.Hostname(), allowLAN); err != nil {
				return nil, err
			}
			if _, err := resolveOutboundHost(req.Context(), req.URL.Hostname(), allowLAN); err != nil {
				return nil, err
			}
			return proxyURL, nil
		}
	}
	return tr
}

// SafeHTTPClient refuses redirects and never inherits environment proxies.
func SafeHTTPClient(timeout time.Duration, allowLAN bool) *http.Client {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	transport := NewSafeTransport(allowLAN, nil)
	transport.ResponseHeaderTimeout = timeout
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
