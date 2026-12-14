package cdp

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"testing"
	"time"
)

func withLookup(t *testing.T, fn func(ctx context.Context, host string) ([]netip.Addr, error)) {
	t.Helper()
	old := lookupIPs
	lookupIPs = fn
	t.Cleanup(func() { lookupIPs = old })
}

func TestResolvePublicIPsLiteralBlocked(t *testing.T) {
	for _, host := range []string{
		"127.0.0.1", "127.0.0.5", "10.0.0.9", "172.16.3.4", "192.168.1.1",
		"169.254.169.254", "100.64.1.1", "0.0.0.0", "::1", "fd00::1", "fe80::1",
		"::",               // unspecified v6: connects to loopback
		"::ffff:0.0.0.0",   // 4-in-6 unspecified must unmap before judging
		"::ffff:127.0.0.1", // 4-in-6 must unmap before judging
		"224.0.0.1",        // multicast v4
		"ff02::1",          // multicast v6
		"240.0.0.1",        // reserved 240/4
	} {
		if _, err := ResolvePublicIPs(context.Background(), host); !errors.Is(err, ErrBlockedDestination) {
			t.Errorf("ResolvePublicIPs(%q) err = %v, want ErrBlockedDestination", host, err)
		}
	}
}

func TestResolvePublicIPsLiteralPublic(t *testing.T) {
	ips, err := ResolvePublicIPs(context.Background(), "1.1.1.1")
	if err != nil || len(ips) != 1 || ips[0].String() != "1.1.1.1" {
		t.Fatalf("public literal: ips=%v err=%v", ips, err)
	}
}

func TestResolvePublicIPsLocalhostNames(t *testing.T) {
	for _, host := range []string{"localhost", "app.localhost", "metadata.google.internal", "metadata"} {
		withLookup(t, func(ctx context.Context, host string) ([]netip.Addr, error) {
			t.Fatalf("lookup called for %q; blocked names must not reach DNS", host)
			return nil, nil
		})
		if _, err := ResolvePublicIPs(context.Background(), host); !errors.Is(err, ErrBlockedDestination) {
			t.Errorf("ResolvePublicIPs(%q) err = %v, want blocked", host, err)
		}
	}
}

func TestResolvePublicIPsMixedAnswersBlocked(t *testing.T) {
	// A rebinding-style answer mixing public and private must fail whole.
	withLookup(t, func(ctx context.Context, host string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("127.0.0.1")}, nil
	})
	if _, err := ResolvePublicIPs(context.Background(), "rebind.example"); !errors.Is(err, ErrBlockedDestination) {
		t.Fatalf("mixed answer err = %v, want blocked", err)
	}
}

func TestResolvePublicIPsRebindingSequence(t *testing.T) {
	// First answer public, second (at dial time) private: the second
	// resolution — the one GuardedDialContext actually uses — is blocked.
	calls := 0
	withLookup(t, func(ctx context.Context, host string) ([]netip.Addr, error) {
		calls++
		if calls == 1 {
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		}
		return []netip.Addr{netip.MustParseAddr("10.1.2.3")}, nil
	})
	if _, err := ResolvePublicIPs(context.Background(), "sneaky.example"); err != nil {
		t.Fatalf("first resolve: %v", err)
	}
	if _, err := ResolvePublicIPs(context.Background(), "sneaky.example"); !errors.Is(err, ErrBlockedDestination) {
		t.Fatalf("second (dial-time) resolve err = %v, want blocked", err)
	}
}

// TestResolvePublicIPsUnspecifiedAnswersBlocked pins the rebinding-adjacent
// case: a perfectly public-looking hostname whose DNS answer is the
// unspecified address (:: AAAA or 0.0.0.0 A) must be rejected whole — a
// connect to either lands on loopback. Mixed public+unspecified answers
// fail too, per the any-blocked-answer rule.
func TestResolvePublicIPsUnspecifiedAnswersBlocked(t *testing.T) {
	cases := map[string][]string{
		"aaaa-unspec.example":  {"::"},
		"a-unspec.example":     {"0.0.0.0"},
		"mixed-unspec.example": {"93.184.216.34", "::"},
		"mixed-zero.example":   {"93.184.216.34", "0.0.0.0"},
	}
	for host, addrs := range cases {
		want := make([]netip.Addr, 0, len(addrs))
		for _, a := range addrs {
			want = append(want, netip.MustParseAddr(a))
		}
		withLookup(t, func(ctx context.Context, h string) ([]netip.Addr, error) {
			if h != host {
				t.Fatalf("lookup for %q, want %q", h, host)
			}
			return want, nil
		})
		if _, err := ResolvePublicIPs(context.Background(), host); !errors.Is(err, ErrBlockedDestination) {
			t.Errorf("ResolvePublicIPs(%q -> %v) err = %v, want blocked", host, addrs, err)
		}
		// The dial path judges the same answer and must refuse pre-dial.
		if _, err := GuardedDialContext(context.Background(), "tcp", net.JoinHostPort(host, "8080")); !errors.Is(err, ErrBlockedDestination) {
			t.Errorf("GuardedDialContext(%s:8080) err = %v, want blocked", host, err)
		}
	}
}

func TestGuardedDialBlocksBeforeDial(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:8080", "169.254.169.254:80", "[::1]:9222", "localhost:8081", "10.0.0.1:443", "[::]:8080", "0.0.0.0:8080", "[::ffff:0.0.0.0]:9222", "224.0.0.1:80", "[ff02::1]:80"} {
		_, err := GuardedDialContext(context.Background(), "tcp", addr)
		if !errors.Is(err, ErrBlockedDestination) {
			t.Errorf("GuardedDialContext(%q) err = %v, want blocked", addr, err)
		}
	}
}

func TestValidatePublicURL(t *testing.T) {
	ctx := context.Background()
	for _, raw := range []string{"file:///etc/passwd", "chrome://settings", "gopher://example.com/", "http://127.0.0.1/admin", "https://metadata.google.internal/", "http://[::]:8080/", "http://0.0.0.0/"} {
		u, _ := url.Parse(raw)
		if err := ValidatePublicURL(ctx, u); !errors.Is(err, ErrBlockedDestination) {
			t.Errorf("ValidatePublicURL(%q) err = %v, want blocked", raw, err)
		}
	}
	u, _ := url.Parse("https://1.1.1.1/path")
	if err := ValidatePublicURL(ctx, u); err != nil {
		t.Errorf("public literal rejected: %v", err)
	}
}

func TestFetchBlockedURL(t *testing.T) {
	cases := map[string]bool{
		"http://127.0.0.1:8080/x":            true,
		"https://169.254.169.254/":           true,
		"http://[::1]/":                      true,
		"http://[::]:8080/x":                 true,
		"http://0.0.0.0:8080/x":              true,
		"http://[::ffff:0.0.0.0]/x":          true,
		"http://localhost/x":                 true,
		"http://foo.localhost/x":             true,
		"file:///etc/passwd":                 true,
		"chrome://extensions":                true,
		"devtools://devtools/bundled/x.js":   true,
		"ws://10.0.0.5/socket":               true,
		"https://example.com/page":           false,
		"https://93.184.216.34/page":         false,
		"data:image/png;base64,iVBORw0KGgo=": false,
		"blob:https://example.com/uuid":      false,
		"about:blank":                        false,
	}
	for raw, want := range cases {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if got := fetchBlockedURL(u); got != want {
			t.Errorf("fetchBlockedURL(%q) = %v, want %v", raw, got, want)
		}
	}
}

// TestProxyBlocksPrivateDestinations drives the real proxy listener: every
// private/loopback destination must be refused before dialing, for both
// CONNECT and absolute-form requests.
func TestProxyBlocksPrivateDestinations(t *testing.T) {
	p, err := StartSSRFProxy()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	proxyURL := &url.URL{Scheme: "http", Host: p.Addr()}
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL), DialContext: (&net.Dialer{Timeout: 2 * time.Second}).DialContext}}

	targets := []string{
		"http://127.0.0.1:8080/",
		"http://127.0.0.1:9222/json/version",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/",
		"https://127.0.0.1:8443/",
		"http://localhost:8081/",
	}
	for _, target := range targets {
		resp, err := client.Get(target)
		if err != nil {
			continue // transport-level refusal is also a block
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("GET %s via proxy: status %d, want 403", target, resp.StatusCode)
		}
	}
}
