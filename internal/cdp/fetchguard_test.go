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
	if !BlockedEgressIP(netip.MustParseAddr("169.254.169.254"), nil) {
		t.Error("metadata IP not blocked")
	}
	if BlockedEgressIP(netip.MustParseAddr("1.1.1.1"), nil) {
		t.Error("public IP blocked")
	}
}
