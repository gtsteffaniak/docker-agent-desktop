package cdp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

// Phase 3 SSRF dial guard. Both the pure-Go web fetch (cmd/dad) and the
// in-process SSRF proxy that Chromium renders through (see proxy.go) dial
// only after resolving the destination and rejecting any non-public
// address. The check runs at dial time on the exact IPs about to be dialed
// (never on a hostname resolved earlier and cached by the caller), which is
// what makes it DNS-rebinding safe: a name that answers public first and
// private second is judged on the address actually dialed. The DAD_EGRESS
// nftables ruleset remains the OS backstop underneath all of this.

// ErrBlockedDestination is returned when a destination is not a public
// unicast address (loopback, private, link-local incl. cloud metadata,
// CGNAT, ULA, multicast, unspecified) or is a well-known local hostname.
var ErrBlockedDestination = errors.New("cdp: blocked non-public destination")

// lookupIPs resolves a hostname to its addresses. It is a package variable
// so tests can substitute a fake resolver (including rebinding sequences).
var lookupIPs = func(ctx context.Context, host string) ([]netip.Addr, error) {
	infos, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	out := make([]netip.Addr, 0, len(infos))
	for _, info := range infos {
		if ip, ok := netipxFromStd(info.IP); ok {
			out = append(out, ip)
		}
	}
	return out, nil
}

// netipxFromStd converts a stdlib IP to netip.Addr, unmapping 4-in-6.
func netipxFromStd(ip net.IP) (netip.Addr, bool) {
	a, ok := netip.AddrFromSlice(ip)
	if !ok {
		return netip.Addr{}, false
	}
	return a.Unmap(), true
}

// blockedHostname reports whether host is a local name that must never be
// dialed regardless of DNS answers: "localhost", any ".localhost" name, and
// the cloud metadata hostnames. IP literals are judged by BlockedEgressIP.
func blockedHostname(host string) bool {
	h := strings.ToLower(host)
	return h == "localhost" || strings.HasSuffix(h, ".localhost") ||
		h == "metadata.google.internal" || h == "metadata"
}

// ResolvePublicIPs resolves host and returns its addresses only if every
// one is public. Any blocked address in the answer fails the whole lookup
// (a name that mixes public and private answers is treated as hostile).
// IP literals skip DNS entirely.
func ResolvePublicIPs(ctx context.Context, host string) ([]netip.Addr, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		if BlockedEgressIP(ip, nil) {
			return nil, fmt.Errorf("%w: %s", ErrBlockedDestination, host)
		}
		return []netip.Addr{ip}, nil
	}
	if blockedHostname(host) {
		return nil, fmt.Errorf("%w: %s", ErrBlockedDestination, host)
	}
	ips, err := lookupIPs(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("cdp: dns lookup %s: %w", host, err)
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("cdp: dns lookup %s: no addresses", host)
	}
	for _, ip := range ips {
		if BlockedEgressIP(ip, nil) {
			return nil, fmt.Errorf("%w: %s resolves to %s", ErrBlockedDestination, host, ip)
		}
	}
	return ips, nil
}

// GuardedDialContext resolves address's host, rejects the connection when
// any resolved address is non-public, and dials a validated public IP
// directly. It matches the http.Transport DialContext signature so the
// pure-Go fetch client and the SSRF proxy share one implementation.
func GuardedDialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	ips, err := ResolvePublicIPs(ctx, host)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	var lastErr error
	for _, ip := range ips {
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("%w: %s", ErrBlockedDestination, host)
}

// ValidatePublicURL checks a URL for the web-fetch surfaces: scheme must be
// http or https and the host must resolve entirely to public addresses. It
// is the per-redirect-hop check for the pure-Go client (the dial guard
// re-checks at connect time regardless).
func ValidatePublicURL(ctx context.Context, u *url.URL) error {
	if u == nil {
		return fmt.Errorf("%w: missing url", ErrBlockedDestination)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return fmt.Errorf("%w: scheme %q", ErrBlockedDestination, u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("%w: missing host", ErrBlockedDestination)
	}
	_, err := ResolvePublicIPs(ctx, host)
	return err
}
