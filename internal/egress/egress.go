// Package egress builds and applies the container's nftables OUTPUT ruleset.
//
// The ruleset lives in the container network namespace only (table inet
// dad_egress), so it never touches the host's firewall. It is installed once
// by the root entrypoint process before privileges are dropped to uid 1000;
// after the drop, neither dad nor anything it spawns can alter it.
//
// Applying is fail-closed: when DAD_EGRESS is not "open", any failure (not
// root, no CAP_NET_ADMIN, missing nft, rejected ruleset) is a startup error.
// The egress package never silently downgrades to unfiltered egress.
package egress

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// TableName is the nftables table this package owns.
const TableName = "dad_egress"

// DefaultResolvConf is where DNS resolvers are read from.
const DefaultResolvConf = "/etc/resolv.conf"

// capNetAdmin is CAP_NET_ADMIN in the Linux capability bit numbering.
const capNetAdmin = 12

// Mode is a DAD_EGRESS mode.
type Mode string

const (
	// ModePublic drops private, link-local, CGNAT, multicast and reserved
	// destinations but otherwise allows egress.
	ModePublic Mode = "public"
	// ModeWebOnly is default-deny: only TCP 80/443, DNS to configured
	// resolvers, loopback and allow-listed CIDRs may leave.
	ModeWebOnly Mode = "web-only"
	// ModeOpen installs nothing. This is the explicit escape hatch for
	// rootless Docker, Podman and kernels without nftables.
	ModeOpen Mode = "open"
)

// ErrFailClosed marks errors that must stop startup rather than degrade to
// unfiltered egress.
var ErrFailClosed = errors.New("egress: refusing to start")

// remediation is appended to every fail-closed error so an operator hitting
// one in a container log knows the three ways out.
const remediation = "fix: run the container entrypoint as root with CAP_NET_ADMIN granted " +
	"(--cap-add=NET_ADMIN, or cap_add: [NET_ADMIN] in compose) and recreate existing containers " +
	"so they gain the root entrypoint and the capability; or explicitly set DAD_EGRESS=open to run " +
	"without nftables egress filtering (private/metadata egress protection disabled)"

// ParseMode parses a DAD_EGRESS value. Empty means the default, public.
func ParseMode(raw string) (Mode, error) {
	switch Mode(strings.ToLower(strings.TrimSpace(raw))) {
	case "", ModePublic:
		return ModePublic, nil
	case ModeWebOnly:
		return ModeWebOnly, nil
	case ModeOpen:
		return ModeOpen, nil
	}
	return "", fmt.Errorf("invalid DAD_EGRESS %q: want %q, %q or %q", raw, ModePublic, ModeWebOnly, ModeOpen)
}

// ParseAllowList parses DAD_EGRESS_ALLOW: a comma-separated list of IP
// addresses or CIDR prefixes. Hostnames are rejected rather than resolved
// once at boot, because a name can later point anywhere and a boot-time
// answer would silently go stale. Prefixes are canonicalised (host bits
// masked off), so 192.168.1.10/24 means 192.168.1.0/24.
func ParseAllowList(raw string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		p, err := parseAllowEntry(part)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

func parseAllowEntry(part string) (netip.Prefix, error) {
	if p, err := netip.ParsePrefix(part); err == nil {
		if p.Addr().Zone() != "" {
			return netip.Prefix{}, allowErr(part)
		}
		return p.Masked(), nil
	}
	if a, err := netip.ParseAddr(part); err == nil && a.Zone() == "" {
		a = a.Unmap()
		return netip.PrefixFrom(a, a.BitLen()), nil
	}
	return netip.Prefix{}, allowErr(part)
}

func allowErr(part string) error {
	return fmt.Errorf("DAD_EGRESS_ALLOW: %q is not an IP address or CIDR prefix "+
		"(hostnames are not resolved; use CIDRs such as 192.168.1.0/24 or 100.64.0.0/10)", part)
}

// ParseResolvers extracts nameserver addresses from resolv.conf content, in
// order, de-duplicated. Non-nameserver lines and unparsable values are
// skipped: resolv.conf is written by the container runtime, not by dad, and
// a stray line should not stop the container.
func ParseResolvers(content string) []netip.Addr {
	var out []netip.Addr
	seen := map[netip.Addr]bool{}
	for _, line := range strings.Split(content, "\n") {
		if i := strings.IndexAny(line, "#;"); i >= 0 {
			line = line[:i]
		}
		f := strings.Fields(line)
		if len(f) != 2 || f[0] != "nameserver" {
			continue
		}
		a, err := netip.ParseAddr(f[1])
		if err != nil || a.Zone() != "" {
			continue
		}
		a = a.Unmap()
		if !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	return out
}

// Config is everything a ruleset is built from.
type Config struct {
	Mode      Mode
	Resolvers []netip.Addr
	Allow     []netip.Prefix
}

// LoadConfig reads DAD_EGRESS, DAD_EGRESS_ALLOW and the resolvers from
// resolvConfPath (a missing file yields no resolvers, not an error: loopback
// DNS such as Docker's embedded resolver needs no explicit rule).
func LoadConfig(getenv func(string) string, resolvConfPath string) (Config, error) {
	mode, err := ParseMode(getenv("DAD_EGRESS"))
	if err != nil {
		return Config{}, err
	}
	allow, err := ParseAllowList(getenv("DAD_EGRESS_ALLOW"))
	if err != nil {
		return Config{}, err
	}
	cfg := Config{Mode: mode, Allow: allow}
	if b, err := os.ReadFile(resolvConfPath); err == nil {
		cfg.Resolvers = ParseResolvers(string(b))
	} else if !errors.Is(err, os.ErrNotExist) {
		return Config{}, fmt.Errorf("read %s: %w", resolvConfPath, err)
	}
	return cfg, nil
}

// publicDropV4 are the IPv4 ranges dropped in public mode on top of the
// spec-named private/link-local/CGNAT ranges: "this network", the IETF
// special-purpose blocks, documentation/benchmark ranges, multicast and the
// reserved 240/4 (which includes the limited broadcast address).
var publicDropV4 = []string{
	"0.0.0.0/8",
	"10.0.0.0/8",
	"100.64.0.0/10",
	"169.254.0.0/16",
	"172.16.0.0/12",
	"192.0.0.0/24",
	"192.0.2.0/24",
	"192.88.99.0/24",
	"192.168.0.0/16",
	"198.18.0.0/15",
	"198.51.100.0/24",
	"203.0.113.0/24",
	"224.0.0.0/4",
	"240.0.0.0/4",
}

// publicDropV6 mirrors the IPv4 policy for IPv6: the unspecified address,
// the local-use NAT64 range, discard-only, documentation, unique-local
// (ULA), link-local and multicast.
var publicDropV6 = []string{
	"::/128",
	"64:ff9b:1::/48",
	"100::/64",
	"2001:db8::/32",
	"fc00::/7",
	"fe80::/10",
	"ff00::/8",
}

// preLoopbackDropV4/V6 are destinations that are never legitimate dial
// targets — "this network", multicast and the reserved 240/4 (v4), the
// unspecified address and multicast (v6) — dropped before even the
// loopback accept. Placement matters: on Linux a connect to 0.0.0.0 or ::
// lands on loopback, so the generic drops further down the chain (after
// `oifname "lo" accept`) would never be evaluated for them; these must
// precede it. Nothing dad, Chromium or Broadway dials legitimately uses
// these destinations (control-plane traffic is 127.0.0.1/::1).
var preLoopbackDropV4 = []string{"0.0.0.0/8", "224.0.0.0/4", "240.0.0.0/4"}
var preLoopbackDropV6 = []string{"::/128", "ff00::/8"}

// BuildRuleset renders the nftables ruleset for cfg. ModeOpen renders
// nothing. The output is deterministic for a given config.
//
// Rule order matters and is deliberate, in every mode:
//  0. never-legitimate destinations (unspecified, multicast, reserved)
//     drop first — even on loopback, where ::/0.0.0.0 connects would
//     otherwise land (see preLoopbackDropV4/V6);
//  1. loopback and established/related traffic always pass (dad's own
//     control plane, replies to published ports);
//  2. DNS to the configured resolvers passes next, even when a resolver is
//     itself a private address (Docker's bridge DNS, a LAN resolver) —
//     otherwise public mode would break name resolution entirely;
//  3. DAD_EGRESS_ALLOW exceptions pass before the drops, because their
//     typical values (a LAN subnet, a Tailscale 100.x CIDR) are exactly
//     what the drops would otherwise block;
//  4. public mode drops the private/reserved ranges; web-only instead
//     allows TCP 80/443 and lets the chain policy drop everything else.
func BuildRuleset(cfg Config) (string, error) {
	if cfg.Mode == ModeOpen {
		return "", nil
	}
	if cfg.Mode != ModePublic && cfg.Mode != ModeWebOnly {
		return "", fmt.Errorf("invalid DAD_EGRESS %q: want %q, %q or %q", cfg.Mode, ModePublic, ModeWebOnly, ModeOpen)
	}
	policy := "accept"
	if cfg.Mode == ModeWebOnly {
		policy = "drop"
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# Generated by dad egress (DAD_EGRESS=%s). Apply with: nft -f -\n", cfg.Mode)
	fmt.Fprintf(&b, "table inet %s {\n", TableName)
	b.WriteString("    chain output {\n")
	fmt.Fprintf(&b, "        type filter hook output priority 0; policy %s;\n", policy)
	b.WriteString("        # Never-legitimate destinations drop before loopback: a connect\n")
	b.WriteString("        # to 0.0.0.0 or :: lands on lo, so the lo accept below must not\n")
	b.WriteString("        # precede these drops.\n")
	for _, p := range preLoopbackDropV4 {
		fmt.Fprintf(&b, "        ip daddr %s drop\n", p)
	}
	for _, p := range preLoopbackDropV6 {
		fmt.Fprintf(&b, "        ip6 daddr %s drop\n", p)
	}
	b.WriteString("        # Loopback: dad, broadwayd and Chromium CDP all live here.\n")
	b.WriteString("        oifname \"lo\" accept\n")
	b.WriteString("        ip daddr 127.0.0.0/8 accept\n")
	b.WriteString("        ip6 daddr ::1/128 accept\n")
	b.WriteString("        # Replies (inbound connections to published ports, DNS answers).\n")
	b.WriteString("        ct state established,related accept\n")
	if len(cfg.Resolvers) > 0 {
		b.WriteString("        # DNS to the resolvers from " + DefaultResolvConf + ".\n")
		for _, r := range cfg.Resolvers {
			fam := "ip6"
			if r.Is4() {
				fam = "ip"
			}
			fmt.Fprintf(&b, "        %s daddr %s udp dport 53 accept\n", fam, r)
			fmt.Fprintf(&b, "        %s daddr %s tcp dport 53 accept\n", fam, r)
		}
	}
	if len(cfg.Allow) > 0 {
		b.WriteString("        # Explicit exceptions from DAD_EGRESS_ALLOW.\n")
		for _, p := range cfg.Allow {
			fam := "ip6"
			if p.Addr().Is4() {
				fam = "ip"
			}
			fmt.Fprintf(&b, "        %s daddr %s accept\n", fam, p)
		}
	}
	if cfg.Mode == ModeWebOnly {
		b.WriteString("        # Web only: HTTP/HTTPS. QUIC is disabled at the Chromium layer,\n")
		b.WriteString("        # so UDP 443 gets no pinhole here.\n")
		b.WriteString("        tcp dport { 80, 443 } accept\n")
		b.WriteString("        # Everything else falls to the chain policy (drop).\n")
	} else {
		b.WriteString("        # Private, link-local/metadata, CGNAT, multicast and reserved\n")
		b.WriteString("        # destinations are unreachable from inside the container.\n")
		// The pre-loopback drops above already cover their ranges; skip
		// them here so each range appears once.
		already := make(map[string]bool, len(preLoopbackDropV4)+len(preLoopbackDropV6))
		for _, p := range preLoopbackDropV4 {
			already[p] = true
		}
		for _, p := range preLoopbackDropV6 {
			already[p] = true
		}
		for _, p := range publicDropV4 {
			if !already[p] {
				fmt.Fprintf(&b, "        ip daddr %s drop\n", p)
			}
		}
		for _, p := range publicDropV6 {
			if !already[p] {
				fmt.Fprintf(&b, "        ip6 daddr %s drop\n", p)
			}
		}
	}
	b.WriteString("    }\n")
	b.WriteString("}\n")
	return b.String(), nil
}

// Deps are the system interactions Apply needs, separated so tests can fake
// the privilege checks and the nft invocation. Zero-value funcs fall back to
// the real implementations; see DefaultDeps.
type Deps struct {
	EUID           func() int
	ReadCapEff     func() (uint64, error)
	LookPath       func(string) (string, error)
	Run            func(ctx context.Context, name, stdin string, args ...string) (string, error)
	Getenv         func(string) string
	ResolvConfPath string
	NftBinary      string
}

// DefaultDeps returns Deps backed by the real process state.
func DefaultDeps() Deps {
	return Deps{
		EUID:           os.Geteuid,
		ReadCapEff:     func() (uint64, error) { return readCapEff("/proc/self/status") },
		LookPath:       exec.LookPath,
		Run:            runCommand,
		Getenv:         os.Getenv,
		ResolvConfPath: DefaultResolvConf,
		NftBinary:      "nft",
	}
}

func runCommand(ctx context.Context, name, stdin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader(stdin)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return strings.TrimSpace(out.String()), err
}

// readCapEff parses the CapEff line of /proc/self/status content.
func readCapEff(path string) (uint64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return parseCapEff(string(b))
}

func parseCapEff(status string) (uint64, error) {
	for _, line := range strings.Split(status, "\n") {
		if strings.HasPrefix(line, "CapEff:") {
			v, err := strconv.ParseUint(strings.Join(strings.Fields(line)[1:], ""), 16, 64)
			if err != nil {
				return 0, fmt.Errorf("parse CapEff %q: %w", line, err)
			}
			return v, nil
		}
	}
	return 0, errors.New("no CapEff line in process status")
}

// HasNetAdmin reports whether capEff holds CAP_NET_ADMIN.
func HasNetAdmin(capEff uint64) bool {
	return capEff&(1<<capNetAdmin) != 0
}

func failClosed(mode Mode, cause string) error {
	return fmt.Errorf("%w with DAD_EGRESS=%s: %s; %s", ErrFailClosed, mode, cause, remediation)
}

func failClosedErr(mode Mode, cause error) error {
	return fmt.Errorf("%w with DAD_EGRESS=%s: %v; %s", ErrFailClosed, mode, cause, remediation)
}

// Apply installs the ruleset for the configured mode. ModeOpen is a no-op.
// Every other mode is fail-closed: it returns an error wrapping
// ErrFailClosed (with operator remediation) if the process is not root,
// lacks CAP_NET_ADMIN, cannot find nft, or nft rejects or fails to load the
// ruleset. Apply runs the delete-then-load sequence so re-applying inside
// one container replaces the previous ruleset; a failed load after the
// delete still fails closed, because Apply's caller refuses to serve.
func Apply(ctx context.Context, d Deps) error {
	if d.Getenv == nil {
		d.Getenv = os.Getenv
	}
	rawMode := d.Getenv("DAD_EGRESS")
	mode, err := ParseMode(rawMode)
	if err != nil {
		return failClosedErr(Mode(strings.TrimSpace(rawMode)), err)
	}
	if mode == ModeOpen {
		return nil
	}
	if d.EUID == nil {
		d.EUID = os.Geteuid
	}
	if d.ReadCapEff == nil {
		d.ReadCapEff = func() (uint64, error) { return readCapEff("/proc/self/status") }
	}
	if d.LookPath == nil {
		d.LookPath = exec.LookPath
	}
	if d.Run == nil {
		d.Run = runCommand
	}
	if d.ResolvConfPath == "" {
		d.ResolvConfPath = DefaultResolvConf
	}
	if d.NftBinary == "" {
		d.NftBinary = "nft"
	}

	cfg, err := LoadConfig(d.Getenv, d.ResolvConfPath)
	if err != nil {
		return failClosedErr(mode, err)
	}
	if euid := d.EUID(); euid != 0 {
		return failClosed(mode, fmt.Sprintf("entrypoint is not running as root (euid=%d)", euid))
	}
	capEff, err := d.ReadCapEff()
	if err != nil {
		return failClosed(mode, fmt.Sprintf("cannot determine process capabilities: %v", err))
	}
	if !HasNetAdmin(capEff) {
		return failClosed(mode, fmt.Sprintf("entrypoint lacks CAP_NET_ADMIN (CapEff=0x%x)", capEff))
	}
	nftPath, err := d.LookPath(d.NftBinary)
	if err != nil {
		return failClosed(mode, fmt.Sprintf("nftables binary %q not found: %v", d.NftBinary, err))
	}
	ruleset, err := BuildRuleset(cfg)
	if err != nil {
		return failClosedErr(mode, err)
	}
	// Syntax-check first so a bad ruleset never leaves the namespace with
	// no rules at all midway through a failed load.
	if out, err := d.Run(ctx, nftPath, ruleset, "-c", "-f", "-"); err != nil {
		return failClosed(mode, fmt.Sprintf("nft rejected the generated ruleset (-c): %v %s", err, out))
	}
	// Best-effort: on a fresh container network namespace the table cannot
	// exist yet, and a failed delete must not mask the real load result.
	_, _ = d.Run(ctx, nftPath, "", "delete", "table", "inet", TableName)
	if out, err := d.Run(ctx, nftPath, ruleset, "-f", "-"); err != nil {
		return failClosed(mode, fmt.Sprintf("nft failed to load the egress ruleset: %v %s", err, out))
	}
	return nil
}
