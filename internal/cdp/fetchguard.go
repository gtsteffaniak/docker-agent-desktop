package cdp

import (
	"net/netip"
	"net/url"
	"strings"
)

// Phase 3 groundwork, proven by the Phase 1a CDP spike (see
// spike_test.go and docs/security.md): when Chromium runs under a
// browser-level proxy, a Fetch-domain handler is the second line of defence
// that can refuse a request before any socket is opened. This file is the
// classifier that handler spikes against; it is not wired into production
// navigation yet.

// blockedEgressPrefixes are the destinations a browser request must never
// reach directly: loopback, private RFC1918, link-local (including cloud
// metadata at 169.254.169.254), CGNAT, ULA and IPv6 link-local. The list
// mirrors the nftables public-mode drops in internal/egress, minus the
// multicast/reserved ranges a browser cannot usefully dial anyway.
var blockedEgressPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
}

// BlockedEgressURL reports whether a browser network request to rawURL must
// be refused at the Fetch layer: http/https/ws/wss URLs whose host is
// loopback (including the ".localhost" names), a blocked-range IP literal,
// or the GCP metadata hostname. An IP literal contained in allow (the
// DAD_EGRESS_ALLOW CIDRs) is exempt. Non-network schemes (data:, blob:,
// about:) and unparsable URLs are not blocked here — they cannot open a
// socket, and Fetch patterns for the guard only match network requests.
//
// Known limit, by design: a public DNS name that resolves to a private
// address cannot be judged from the URL alone. That case is owned by the
// proxy and OS layers beneath Fetch, not by this classifier.
func BlockedEgressURL(rawURL string, allow []netip.Prefix) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "ws", "wss":
	default:
		return false
	}
	host := u.Hostname()
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "metadata.google.internal") {
		return true
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return BlockedEgressIP(ip.Unmap(), allow)
	}
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		// Localhost names resolve to loopback; judge them as 127.0.0.1 so
		// an explicit allow-list entry for loopback still exempts them.
		return BlockedEgressIP(netip.MustParseAddr("127.0.0.1"), allow)
	}
	return false
}

// BlockedEgressIP reports whether ip falls in a blocked range and is not
// exempted by allow.
func BlockedEgressIP(ip netip.Addr, allow []netip.Prefix) bool {
	for _, p := range allow {
		if p.Contains(ip) {
			return false
		}
	}
	for _, p := range blockedEgressPrefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}
