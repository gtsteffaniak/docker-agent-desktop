package cdp

import (
	"net/netip"
	"net/url"
	"strings"
)

// Egress destination classifier, proven by the Phase 1a CDP spike (see
// spike_test.go and docs/security.md) and wired into production since
// Phase 3: when Chromium runs under a browser-level proxy, a Fetch-domain
// handler refuses requests based on this classification before any socket
// is opened, and the pure-Go fetch dial guard (guard.go) judges dialed
// addresses with the same function. This is the single classification
// every dad-controlled egress path shares.

// blockedEgressPrefixes are the destinations a browser request must never
// reach directly: loopback, private RFC1918, link-local (including cloud
// metadata at 169.254.169.254), CGNAT, ULA, IPv6 link-local, the
// unspecified addresses, multicast and the reserved 240.0.0.0/4. The list
// mirrors the nftables public-mode drops in internal/egress. Entries the
// IsGlobalUnicast check in BlockedEgressIP already covers (loopback,
// private, link-local, ULA, unspecified, multicast) are kept so the ranges
// stay explicit — and for the ones Go still calls global unicast
// (240.0.0.0/4) the prefix is the only thing that blocks them.
var blockedEgressPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/128"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("ff00::/8"),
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

// BlockedEgressIP reports whether ip must never be dialed on behalf of a
// user-supplied URL, and is not exempted by allow.
//
// The address is IPv4-mapped-unwrapped first, so ::ffff:0.0.0.0 is judged
// as 0.0.0.0. Unspecified and multicast addresses are blocked
// unconditionally — no allow entry can exempt them, because on Linux a
// connect to :: or 0.0.0.0 lands on loopback (dad's own API) even though
// neither is a loopback-range address. (This first check mirrors the
// crawler library's isPublicIP in fetch/transport.go, which rejects
// IsMulticast() || IsUnspecified(); the remaining checks here are
// strictly stronger.) Next, allow-listed prefixes exempt
// an address (the DAD_EGRESS_ALLOW LAN use case). Everything that is not
// global unicast (loopback, RFC1918, link-local, CGNAT, ULA, …) is then
// blocked, and finally the explicit blockedEgressPrefixes — still needed
// for ranges Go calls global unicast but that must never be dialed, such
// as the reserved 240.0.0.0/4.
func BlockedEgressIP(ip netip.Addr, allow []netip.Prefix) bool {
	ip = ip.Unmap()
	if ip.IsUnspecified() || ip.IsMulticast() {
		return true
	}
	for _, p := range allow {
		if p.Contains(ip) {
			return false
		}
	}
	if !ip.IsGlobalUnicast() {
		return true
	}
	for _, p := range blockedEgressPrefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}
