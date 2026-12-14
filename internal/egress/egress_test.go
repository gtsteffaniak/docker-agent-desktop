package egress

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mustPrefix(t *testing.T, s string) netip.Prefix {
	t.Helper()
	p, err := netip.ParsePrefix(s)
	if err != nil {
		t.Fatalf("ParsePrefix(%q): %v", s, err)
	}
	return p
}

func mustAddr(t *testing.T, s string) netip.Addr {
	t.Helper()
	a, err := netip.ParseAddr(s)
	if err != nil {
		t.Fatalf("ParseAddr(%q): %v", s, err)
	}
	return a
}

func TestParseMode(t *testing.T) {
	good := map[string]Mode{
		"":         ModePublic,
		"public":   ModePublic,
		" Public ": ModePublic,
		"web-only": ModeWebOnly,
		"WEB-ONLY": ModeWebOnly,
		"open":     ModeOpen,
	}
	for raw, want := range good {
		got, err := ParseMode(raw)
		if err != nil || got != want {
			t.Errorf("ParseMode(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
	for _, raw := range []string{"private", "closed", "web_only", "1", "public,open"} {
		if _, err := ParseMode(raw); err == nil {
			t.Errorf("ParseMode(%q) succeeded, want error", raw)
		}
	}
}

func TestParseAllowListAcceptsIPsAndCIDRs(t *testing.T) {
	got, err := ParseAllowList("192.168.1.10, 172.16.0.0/12 ,100.64.0.0/10,2001:db8::1,fd00::/8")
	if err != nil {
		t.Fatalf("ParseAllowList: %v", err)
	}
	want := []string{"192.168.1.10/32", "172.16.0.0/12", "100.64.0.0/10", "2001:db8::1/128", "fd00::/8"}
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for i := range want {
		if got[i].String() != want[i] {
			t.Errorf("entry %d = %s want %s", i, got[i], want[i])
		}
	}
}

func TestParseAllowListMasksHostBits(t *testing.T) {
	got, err := ParseAllowList("192.168.1.10/24")
	if err != nil {
		t.Fatalf("ParseAllowList: %v", err)
	}
	if len(got) != 1 || got[0].String() != "192.168.1.0/24" {
		t.Fatalf("got %v want [192.168.1.0/24]", got)
	}
}

func TestParseAllowListRejectsHostnamesAndJunk(t *testing.T) {
	for _, raw := range []string{
		"nas.local",
		"example.com",
		"192.168.1.0/33",
		"999.1.1.1",
		"192.168.1.0/24,backup.lan",
		"fe80::1%eth0",
		"10.0.0.0/8; rm -rf /",
		"1.2.3.4 5.6.7.8",
	} {
		_, err := ParseAllowList(raw)
		if err == nil {
			t.Errorf("ParseAllowList(%q) succeeded, want error", raw)
			continue
		}
		if !strings.Contains(err.Error(), "DAD_EGRESS_ALLOW") {
			t.Errorf("ParseAllowList(%q) error %q does not name DAD_EGRESS_ALLOW", raw, err)
		}
	}
}

func TestParseAllowListEmpty(t *testing.T) {
	for _, raw := range []string{"", "  ", ","} {
		got, err := ParseAllowList(raw)
		if err != nil || len(got) != 0 {
			t.Errorf("ParseAllowList(%q) = %v, %v; want empty", raw, got, err)
		}
	}
}

func TestParseResolvers(t *testing.T) {
	content := "# resolver config\n" +
		"search example.com\n" +
		"nameserver 8.8.8.8 # cloudflare-ish\n" +
		"nameserver 2001:4860:4860::8888\n" +
		"nameserver 8.8.8.8\n" +
		"nameserver not-an-ip\n" +
		"options ndots:5\n" +
		"; nameserver 1.1.1.1\n" +
		"nameserver 127.0.0.11\n"
	got := ParseResolvers(content)
	want := []string{"8.8.8.8", "2001:4860:4860::8888", "127.0.0.11"}
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for i := range want {
		if got[i].String() != want[i] {
			t.Errorf("resolver %d = %s want %s", i, got[i], want[i])
		}
	}
}

func TestBuildRulesetPublic(t *testing.T) {
	cfg := Config{
		Mode:      ModePublic,
		Resolvers: []netip.Addr{mustAddr(t, "8.8.8.8"), mustAddr(t, "2001:4860:4860::8888")},
		Allow:     []netip.Prefix{mustPrefix(t, "192.168.1.0/24"), mustPrefix(t, "100.64.0.0/10")},
	}
	rs, err := BuildRuleset(cfg)
	if err != nil {
		t.Fatalf("BuildRuleset: %v", err)
	}
	for _, want := range []string{
		"table inet dad_egress",
		"type filter hook output priority 0; policy accept;",
		`oifname "lo" accept`,
		"ip daddr 127.0.0.0/8 accept",
		"ip6 daddr ::1/128 accept",
		"ct state established,related accept",
		"ip daddr 8.8.8.8 udp dport 53 accept",
		"ip daddr 8.8.8.8 tcp dport 53 accept",
		"ip6 daddr 2001:4860:4860::8888 udp dport 53 accept",
		"ip daddr 192.168.1.0/24 accept",
		"ip daddr 100.64.0.0/10 accept",
		"ip daddr 10.0.0.0/8 drop",
		"ip daddr 172.16.0.0/12 drop",
		"ip daddr 192.168.0.0/16 drop",
		"ip daddr 169.254.0.0/16 drop",
		"ip daddr 100.64.0.0/10 drop",
		"ip daddr 0.0.0.0/8 drop",
		"ip daddr 224.0.0.0/4 drop",
		"ip daddr 240.0.0.0/4 drop",
		"ip6 daddr ::/128 drop",
		"ip6 daddr fc00::/7 drop",
		"ip6 daddr fe80::/10 drop",
		"ip6 daddr ff00::/8 drop",
		"ip6 daddr 2001:db8::/32 drop",
	} {
		if !strings.Contains(rs, want) {
			t.Errorf("ruleset missing %q\n%s", want, rs)
		}
	}
	// Ordering: the never-legitimate drops (unspecified, multicast,
	// reserved) must precede the loopback accept — a connect to :: or
	// 0.0.0.0 lands on lo, so a drop after `oifname "lo" accept` would
	// never be evaluated for it. Each such range appears exactly once.
	loAt := strings.Index(rs, `oifname "lo" accept`)
	for _, pre := range []string{"ip daddr 0.0.0.0/8 drop", "ip daddr 224.0.0.0/4 drop", "ip daddr 240.0.0.0/4 drop", "ip6 daddr ::/128 drop", "ip6 daddr ff00::/8 drop"} {
		if at := strings.Index(rs, pre); at < 0 || at > loAt {
			t.Errorf("pre-loopback drop %q at %d, lo accept at %d\n%s", pre, at, loAt, rs)
		}
		if n := strings.Count(rs, pre); n != 1 {
			t.Errorf("pre-loopback drop %q appears %d times, want 1\n%s", pre, n, rs)
		}
	}
	// Ordering: DNS and allow-list exceptions must precede the drops that
	// would otherwise swallow them (resolver/LAN addresses are private).
	dnsAt := strings.Index(rs, "8.8.8.8 udp dport 53")
	allowAt := strings.Index(rs, "192.168.1.0/24 accept")
	dropAt := strings.Index(rs, "192.168.0.0/16 drop")
	if dnsAt < 0 || allowAt <= dnsAt || dropAt <= allowAt {
		t.Errorf("rule order wrong: dns=%d allow=%d drop=%d\n%s", dnsAt, allowAt, dropAt, rs)
	}
	if strings.Contains(rs, "tcp dport { 80, 443 }") {
		t.Errorf("public mode must not restrict ports\n%s", rs)
	}
}

func TestBuildRulesetWebOnly(t *testing.T) {
	cfg := Config{
		Mode:      ModeWebOnly,
		Resolvers: []netip.Addr{mustAddr(t, "1.1.1.1")},
		Allow:     []netip.Prefix{mustPrefix(t, "192.168.1.0/24")},
	}
	rs, err := BuildRuleset(cfg)
	if err != nil {
		t.Fatalf("BuildRuleset: %v", err)
	}
	for _, want := range []string{
		"type filter hook output priority 0; policy drop;",
		`oifname "lo" accept`,
		"ct state established,related accept",
		"ip daddr 1.1.1.1 udp dport 53 accept",
		"ip daddr 192.168.1.0/24 accept",
		"tcp dport { 80, 443 } accept",
	} {
		if !strings.Contains(rs, want) {
			t.Errorf("ruleset missing %q\n%s", want, rs)
		}
	}
	// Beyond the pre-loopback never-legitimate drops, default-deny needs no
	// explicit per-range drops, and no non-web port pinholes beyond DNS.
	for _, pre := range []string{"ip daddr 0.0.0.0/8 drop", "ip6 daddr ::/128 drop"} {
		if at, loAt := strings.Index(rs, pre), strings.Index(rs, `oifname "lo" accept`); at < 0 || at > loAt {
			t.Errorf("web-only pre-loopback drop %q at %d, lo accept at %d\n%s", pre, at, loAt, rs)
		}
	}
	for _, banned := range []string{"192.168.0.0/16 drop", "udp dport 443", "tcp dport 22", "tcp dport 53 } accept\n        tcp"} {
		if strings.Contains(rs, banned) {
			t.Errorf("web-only ruleset contains %q\n%s", banned, rs)
		}
	}
	// The port allow must come after loopback/DNS/allow-list so exceptions
	// stay reachable on any port, and must be the last accept.
	portAt := strings.Index(rs, "tcp dport { 80, 443 }")
	if portAt < strings.Index(rs, "192.168.1.0/24 accept") {
		t.Errorf("web port rule before allow-list exception\n%s", rs)
	}
}

func TestBuildRulesetOpenIsEmpty(t *testing.T) {
	rs, err := BuildRuleset(Config{Mode: ModeOpen})
	if err != nil || rs != "" {
		t.Fatalf("open ruleset = %q, %v; want empty", rs, err)
	}
	if _, err := BuildRuleset(Config{Mode: "bogus"}); err == nil {
		t.Fatal("bogus mode succeeded, want error")
	}
}

func TestBuildRulesetNoResolvers(t *testing.T) {
	rs, err := BuildRuleset(Config{Mode: ModePublic})
	if err != nil {
		t.Fatalf("BuildRuleset: %v", err)
	}
	if strings.Contains(rs, "dport 53") {
		t.Errorf("ruleset has DNS rules with no resolvers\n%s", rs)
	}
}

func TestLoadConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "resolv.conf")
	if err := os.WriteFile(path, []byte("nameserver 9.9.9.9\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"DAD_EGRESS": "web-only", "DAD_EGRESS_ALLOW": "10.1.0.0/16"}
	cfg, err := LoadConfig(func(k string) string { return env[k] }, path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.Mode != ModeWebOnly || len(cfg.Allow) != 1 || len(cfg.Resolvers) != 1 || cfg.Resolvers[0].String() != "9.9.9.9" {
		t.Fatalf("cfg = %+v", cfg)
	}
	// Missing resolv.conf is tolerated (loopback DNS needs no rule).
	cfg, err = LoadConfig(func(string) string { return "" }, filepath.Join(t.TempDir(), "absent"))
	if err != nil || cfg.Mode != ModePublic || len(cfg.Resolvers) != 0 {
		t.Fatalf("missing resolv.conf: cfg=%+v err=%v", cfg, err)
	}
	if _, err := LoadConfig(func(k string) string {
		return map[string]string{"DAD_EGRESS_ALLOW": "nas.lan"}[k]
	}, path); err == nil {
		t.Fatal("hostname allow-list succeeded, want error")
	}
}

func TestParseCapEff(t *testing.T) {
	v, err := parseCapEff("Name:\tdad\nCapEff:\t0000000000001000\nCapBnd:\t000001ffffffffff\n")
	if err != nil {
		t.Fatalf("parseCapEff: %v", err)
	}
	if !HasNetAdmin(v) {
		t.Fatalf("CapEff 0x%x should hold CAP_NET_ADMIN (bit 12)", v)
	}
	for _, eff := range []uint64{0, 1 << 10, 1 << 13, 0xffffffffffffefff} {
		if HasNetAdmin(eff) {
			t.Errorf("CapEff 0x%x wrongly has CAP_NET_ADMIN", eff)
		}
	}
	if _, err := parseCapEff("Name:\tdad\n"); err == nil {
		t.Error("status without CapEff parsed, want error")
	}
	if _, err := parseCapEff("CapEff:\tnothex\n"); err == nil {
		t.Error("status with bad CapEff parsed, want error")
	}
}

// fakeRun records nft invocations and can be told to fail specific ones.
type fakeRun struct {
	calls  []string
	failOn string // substring of the joined args that should fail
}

func (f *fakeRun) run(_ context.Context, name, stdin string, args ...string) (string, error) {
	joined := strings.Join(args, " ")
	f.calls = append(f.calls, name+" "+joined)
	if f.failOn != "" && strings.Contains(joined, f.failOn) {
		return "syntax error, unexpected end of file", errors.New("exit status 1")
	}
	return "", nil
}

func testDeps(run *fakeRun) Deps {
	return Deps{
		EUID:           func() int { return 0 },
		ReadCapEff:     func() (uint64, error) { return 1 << capNetAdmin, nil },
		LookPath:       func(s string) (string, error) { return "/usr/sbin/" + s, nil },
		Run:            run.run,
		Getenv:         func(string) string { return "" },
		ResolvConfPath: filepath.Join(os.TempDir(), "dad-egress-test-absent-resolv.conf"),
		NftBinary:      "nft",
	}
}

func assertFailClosed(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("Apply succeeded, want fail-closed error")
	}
	if !errors.Is(err, ErrFailClosed) {
		t.Errorf("error %v does not wrap ErrFailClosed", err)
	}
	for _, want := range []string{"--cap-add=NET_ADMIN", "recreate", "DAD_EGRESS=open", "root"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("fail-closed error missing %q: %v", want, err)
		}
	}
}

func TestApplySuccessRunsCheckDeleteLoad(t *testing.T) {
	fr := &fakeRun{}
	if err := Apply(context.Background(), testDeps(fr)); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	want := []string{
		"/usr/sbin/nft -c -f -",
		"/usr/sbin/nft delete table inet dad_egress",
		"/usr/sbin/nft -f -",
	}
	if len(fr.calls) != len(want) {
		t.Fatalf("calls = %v want %v", fr.calls, want)
	}
	for i := range want {
		if fr.calls[i] != want[i] {
			t.Errorf("call %d = %q want %q", i, fr.calls[i], want[i])
		}
	}
}

func TestApplyOpenIsNoOpEvenUnprivileged(t *testing.T) {
	fr := &fakeRun{}
	d := testDeps(fr)
	d.EUID = func() int { return 1000 }
	d.Getenv = func(k string) string {
		if k == "DAD_EGRESS" {
			return "open"
		}
		return ""
	}
	if err := Apply(context.Background(), d); err != nil {
		t.Fatalf("Apply(open): %v", err)
	}
	if len(fr.calls) != 0 {
		t.Fatalf("open mode ran nft: %v", fr.calls)
	}
}

func TestApplyFailsClosedWhenNotRoot(t *testing.T) {
	fr := &fakeRun{}
	d := testDeps(fr)
	d.EUID = func() int { return 1000 }
	err := Apply(context.Background(), d)
	assertFailClosed(t, err)
	if len(fr.calls) != 0 {
		t.Errorf("nft ran despite non-root euid: %v", fr.calls)
	}
}

func TestApplyFailsClosedWithoutNetAdmin(t *testing.T) {
	fr := &fakeRun{}
	d := testDeps(fr)
	d.ReadCapEff = func() (uint64, error) { return 1 << 10, nil } // NET_BIND_SERVICE only
	err := Apply(context.Background(), d)
	assertFailClosed(t, err)
	if !strings.Contains(err.Error(), "CAP_NET_ADMIN") {
		t.Errorf("error should explain the missing capability: %v", err)
	}
	if len(fr.calls) != 0 {
		t.Errorf("nft ran without CAP_NET_ADMIN: %v", fr.calls)
	}
}

func TestApplyFailsClosedWhenNftMissing(t *testing.T) {
	d := testDeps(&fakeRun{})
	d.LookPath = func(string) (string, error) { return "", errors.New("executable file not found") }
	assertFailClosed(t, Apply(context.Background(), d))
}

func TestApplyFailsClosedWhenNftRejectsRuleset(t *testing.T) {
	fr := &fakeRun{failOn: "-c"}
	err := Apply(context.Background(), testDeps(fr))
	assertFailClosed(t, err)
	if !strings.Contains(err.Error(), "syntax error") {
		t.Errorf("error should carry nft output: %v", err)
	}
	if len(fr.calls) != 1 {
		t.Errorf("load attempted after failed check: %v", fr.calls)
	}
}

func TestApplyFailsClosedWhenNftLoadFails(t *testing.T) {
	// The syntax check passes; only the real load (plain -f -) fails.
	err := Apply(context.Background(), func() Deps {
		d := testDeps(&fakeRun{})
		d.Run = (&loadFailRun{}).run
		return d
	}())
	assertFailClosed(t, err)
	if !strings.Contains(err.Error(), "failed to load") {
		t.Errorf("error should name the load failure: %v", err)
	}
}

type loadFailRun struct{ loads int }

func (l *loadFailRun) run(_ context.Context, name, stdin string, args ...string) (string, error) {
	joined := strings.Join(args, " ")
	if joined == "-f -" {
		l.loads++
		return "Operation not permitted", errors.New("exit status 1")
	}
	return "", nil
}

func TestApplyFailsClosedOnInvalidConfig(t *testing.T) {
	d := testDeps(&fakeRun{})
	d.Getenv = func(k string) string {
		return map[string]string{"DAD_EGRESS": "open-sez-me"}[k]
	}
	assertFailClosed(t, Apply(context.Background(), d))

	d = testDeps(&fakeRun{})
	d.Getenv = func(k string) string {
		return map[string]string{"DAD_EGRESS_ALLOW": "my-nas.lan"}[k]
	}
	err := Apply(context.Background(), d)
	assertFailClosed(t, err)
	if !strings.Contains(err.Error(), "DAD_EGRESS_ALLOW") {
		t.Errorf("error should name the bad allow entry: %v", err)
	}
}

func TestApplyFailsClosedWhenCapEffUnreadable(t *testing.T) {
	d := testDeps(&fakeRun{})
	d.ReadCapEff = func() (uint64, error) { return 0, errors.New("no /proc") }
	assertFailClosed(t, Apply(context.Background(), d))
}
