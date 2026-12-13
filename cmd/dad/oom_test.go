package main

import (
	"errors"
	"os"
	"os/exec"
	"testing"
)

func envFrom(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestChildOOMDelta(t *testing.T) {
	cases := []struct {
		raw  string
		want int
	}{
		{"", defaultChildOOMDelta},
		{"400", 400},
		{"0", 0},
		{" 250 ", 250},
		{"-300", -300},
		{"5000", oomScoreAdjMax},
		{"-5000", oomScoreAdjMin},
		{"abc", defaultChildOOMDelta},
		{"40x", defaultChildOOMDelta},
	}
	for _, c := range cases {
		got := childOOMDelta(envFrom(map[string]string{"DAD_CHILD_OOM_SCORE_ADJ": c.raw}))
		if got != c.want {
			t.Errorf("childOOMDelta(%q) = %d, want %d", c.raw, got, c.want)
		}
	}
}

func TestOOMTargetClamps(t *testing.T) {
	cases := []struct{ current, delta, want int }{
		{0, 400, 400},
		{-1000, 400, -600},
		{800, 400, 1000},
		{1000, 400, 1000},
		{-1000, -400, -1000},
		{200, -500, -300},
	}
	for _, c := range cases {
		if got := oomTarget(c.current, c.delta); got != c.want {
			t.Errorf("oomTarget(%d, %d) = %d, want %d", c.current, c.delta, got, c.want)
		}
	}
}

func TestRaiseOOMScoreAdj(t *testing.T) {
	var wrotePID, wroteAdj int
	read := func(int) (int, error) { return 100, nil }
	write := func(pid, adj int) error { wrotePID, wroteAdj = pid, adj; return nil }
	if err := raiseOOMScoreAdj(4242, 400, read, write); err != nil {
		t.Fatalf("raiseOOMScoreAdj: %v", err)
	}
	if wrotePID != 4242 || wroteAdj != 500 {
		t.Fatalf("wrote pid=%d adj=%d, want 4242/500", wrotePID, wroteAdj)
	}
}

func TestRaiseOOMScoreAdjErrors(t *testing.T) {
	okRead := func(int) (int, error) { return 0, nil }
	okWrite := func(int, int) error { return nil }
	boom := errors.New("boom")
	if err := raiseOOMScoreAdj(1, 400, func(int) (int, error) { return 0, boom }, okWrite); err == nil {
		t.Error("read error swallowed, want error")
	}
	if err := raiseOOMScoreAdj(1, 400, okRead, func(int, int) error { return boom }); err == nil {
		t.Error("write error swallowed, want error")
	}
	// A child that already exited is not an error: nothing left to protect.
	gone := func(int) (int, error) { return 0, os.ErrNotExist }
	if err := raiseOOMScoreAdj(1, 400, gone, okWrite); err != nil {
		t.Errorf("exited child read error = %v, want nil", err)
	}
	goneWrite := func(int, int) error { return os.ErrNotExist }
	if err := raiseOOMScoreAdj(1, 400, okRead, goneWrite); err != nil {
		t.Errorf("exited child write error = %v, want nil", err)
	}
}

// TestProtectChildProcessLive proves the mechanism against a real process:
// a same-uid parent can raise a child's oom_score_adj with no capability.
func TestProtectChildProcessLive(t *testing.T) {
	if _, err := os.ReadFile("/proc/self/oom_score_adj"); err != nil {
		t.Skipf("no /proc oom_score_adj: %v", err)
	}
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Skipf("cannot spawn sleep: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	pid := cmd.Process.Pid
	before, err := readOOMScoreAdj(pid)
	if err != nil {
		t.Fatalf("read before: %v", err)
	}
	if err := protectChildProcess(pid); err != nil {
		t.Fatalf("protectChildProcess: %v", err)
	}
	after, err := readOOMScoreAdj(pid)
	if err != nil {
		t.Fatalf("read after: %v", err)
	}
	want := oomTarget(before, childOOMDelta(os.Getenv))
	if after != want {
		t.Fatalf("oom_score_adj = %d after protect, want %d (before %d)", after, want, before)
	}
	if after <= before {
		t.Fatalf("oom_score_adj did not rise: before=%d after=%d", before, after)
	}
}
