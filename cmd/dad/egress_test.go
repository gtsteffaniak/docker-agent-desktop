package main

import (
	"strings"
	"testing"
)

func TestRunEgressCommandUsage(t *testing.T) {
	for _, args := range [][]string{nil, {}, {"bogus"}, {"apply", "extra"}, {"print", "extra"}} {
		if err := runEgressCommand(args, &strings.Builder{}); err == nil {
			t.Errorf("runEgressCommand(%v) succeeded, want error", args)
		}
	}
}

func TestRunEgressCommandPrintOpenIsEmpty(t *testing.T) {
	t.Setenv("DAD_EGRESS", "open")
	var b strings.Builder
	if err := runEgressCommand([]string{"print"}, &b); err != nil {
		t.Fatalf("print with DAD_EGRESS=open: %v", err)
	}
	if b.String() != "" {
		t.Fatalf("open ruleset = %q, want empty", b.String())
	}
}

func TestRunEgressCommandPrintPublic(t *testing.T) {
	// The host resolv.conf varies, but the mode lines and drops must hold.
	t.Setenv("DAD_EGRESS", "public")
	t.Setenv("DAD_EGRESS_ALLOW", "192.168.1.0/24")
	var b strings.Builder
	if err := runEgressCommand([]string{"print"}, &b); err != nil {
		t.Fatalf("print: %v", err)
	}
	rs := b.String()
	for _, want := range []string{
		"table inet dad_egress",
		"policy accept;",
		"ip daddr 192.168.1.0/24 accept",
		"ip daddr 169.254.0.0/16 drop",
	} {
		if !strings.Contains(rs, want) {
			t.Errorf("printed ruleset missing %q\n%s", want, rs)
		}
	}
}

func TestRunEgressCommandPrintRejectsHostnameAllow(t *testing.T) {
	t.Setenv("DAD_EGRESS", "public")
	t.Setenv("DAD_EGRESS_ALLOW", "my-nas.lan")
	var b strings.Builder
	if err := runEgressCommand([]string{"print"}, &b); err == nil {
		t.Fatal("hostname in DAD_EGRESS_ALLOW accepted, want error")
	}
}
