package cdp

import (
	"net/netip"
	"testing"
)

func TestBlockedEgressURL(t *testing.T) {
	blocked := []string{
		"http://127.0.0.1:8080/",           // dad API
		"http://127.0.0.1:8081/",           // unauthenticated Broadway
		"ws://127.0.0.1:8081/",             // Broadway WebSocket
		"https://127.0.0.1/admin",          //
		"http://localhost:8080/healthz",    //
		"http://app.localhost:3000/",       //
		"http://169.254.169.254/latest/",   // cloud metadata
		"http://[fe80::1]/",                // IPv6 link-local
		"http://192.168.1.10/status",       // RFC1918
		"http://10.0.0.9/",                 //
		"http://172.31.255.1/",             //
		"http://100.64.1.1/",               // CGNAT (Tailscale range)
		"http://[fd00::1]/",                // ULA
		"http://[::1]:9222/",               // CDP itself
		"http://[::]:8080/",                // unspecified IPv6: connects to loopback on Linux
		"http://[::]:9222/",                // unspecified IPv6 -> CDP
		"http://0.0.0.0:8080/",             // unspecified IPv4: connects to loopback on Linux
		"http://[::ffff:0.0.0.0]:8080/",    // IPv4-mapped unspecified
		"http://0.1.2.3/",                  // 0.0.0.0/8 "this network" also lands local
		"http://224.0.0.1/",                // IPv4 multicast
		"http://[ff02::1]/",                // IPv6 multicast
		"http://240.0.0.1/",                // reserved 240/4 (Go IsGlobalUnicast says true)
		"http://metadata.google.internal/", //
		"ws://127.0.0.1:8081/",             //
	}
	for _, u := range blocked {
		if !BlockedEgressURL(u, nil) {
			t.Errorf("BlockedEgressURL(%q) = false, want blocked", u)
		}
	}

	allowed := []string{
		"https://example.com/",
		"http://8.8.8.8/resolve",
		"https://sub.example.co.uk:8443/a?b=c",
		"about:blank",
		"data:text/html,hi",
		"blob:https://example.com/1234",
		"chrome://settings",
		"not a url",
		"",
		"https://notlocalhost.example.com/", // name merely containing localhost
		"http://localhost.example.com/",     // not a .localhost name
	}
	for _, u := range allowed {
		if BlockedEgressURL(u, nil) {
			t.Errorf("BlockedEgressURL(%q) = true, want allowed", u)
		}
	}
}

func TestBlockedEgressURLAllowExemptions(t *testing.T) {
	lan := []netip.Prefix{netip.MustParsePrefix("192.168.1.0/24")}
	if BlockedEgressURL("http://192.168.1.10/status", lan) {
		t.Error("allow-listed LAN address still blocked")
	}
	if !BlockedEgressURL("http://192.168.2.10/status", lan) {
		t.Error("address outside the allow CIDR was unblocked")
	}
	loop := []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}
	if BlockedEgressURL("http://localhost:8080/", loop) {
		t.Error("localhost blocked despite loopback allow entry")
	}
	if BlockedEgressURL("http://127.0.0.1:8080/", loop) {
		t.Error("127.0.0.1 blocked despite /32 allow entry")
	}
	if !BlockedEgressURL("http://127.0.0.2:8080/", loop) {
		t.Error("127.0.0.2 unblocked by a 127.0.0.1/32 entry")
	}
}

func TestBlockedEgressIP(t *testing.T) {
	blocked := []string{
		"169.254.169.254", // cloud metadata, link-local
		"::",              // unspecified IPv6 (connect lands on loopback)
		"0.0.0.0",         // unspecified IPv4 (connect lands on loopback)
		"::ffff:0.0.0.0",  // IPv4-mapped unspecified: must unwrap inside BlockedEgressIP
		"::ffff:127.0.0.1",
		"224.0.0.1",  // IPv4 multicast
		"ff02::1",    // IPv6 multicast
		"240.0.0.1",  // reserved 240/4
		"127.0.0.1",  // loopback
		"::1",        // loopback v6
		"10.1.2.3",   // RFC1918
		"fd00::1",    // ULA
		"fe80::1",    // link-local v6
		"100.64.0.1", // CGNAT
	}
	for _, s := range blocked {
		if !BlockedEgressIP(netip.MustParseAddr(s), nil) {
			t.Errorf("BlockedEgressIP(%s) = false, want blocked", s)
		}
	}
	for _, s := range []string{"1.1.1.1", "8.8.8.8", "2606:4700:4700::1111"} {
		if BlockedEgressIP(netip.MustParseAddr(s), nil) {
			t.Errorf("BlockedEgressIP(%s) = true, want allowed", s)
		}
	}
	// Unspecified and multicast are never exemptible, not even by an
	// explicit allow entry: they reach loopback/local delivery regardless
	// of what an operator allow-listed. Private/loopback exemptions (the
	// DAD_EGRESS_ALLOW LAN use case) still work.
	neverExempt := []netip.Prefix{
		netip.MustParsePrefix("::/128"),
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("224.0.0.0/4"),
		netip.MustParsePrefix("ff00::/8"),
	}
	for _, s := range []string{"::", "0.0.0.0", "224.0.0.1", "ff02::1"} {
		if !BlockedEgressIP(netip.MustParseAddr(s), neverExempt) {
			t.Errorf("BlockedEgressIP(%s, allow covering it) = false, want blocked (never exemptible)", s)
		}
	}
	lan := []netip.Prefix{netip.MustParsePrefix("192.168.1.0/24")}
	if BlockedEgressIP(netip.MustParseAddr("192.168.1.10"), lan) {
		t.Error("allow-listed LAN address blocked")
	}
}
