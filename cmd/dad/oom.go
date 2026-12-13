package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Child-process OOM protection.
//
// dad itself must survive a runaway shell job or Chromium tab eating all
// container memory, so the kernel OOM killer should pick a child first.
// Lowering dad's own oom_score_adj would need CAP_SYS_RESOURCE and is not
// attempted. Instead, every child dad spawns gets its oom_score_adj raised
// by a delta (default +400): raising (making a process more killable) needs
// no extra capability from the same uid, so this works after the entrypoint
// has dropped all capabilities. Children forked after the adjustment
// (Chromium renderers, shell pipelines) inherit it.
//
// This is best-effort by design: a child that exits before the adjustment
// lands, or a kernel that refuses the write, must never fail the spawn that
// triggered it. Callers log a warning and carry on unprotected.
const (
	defaultChildOOMDelta = 400
	oomScoreAdjMin       = -1000
	oomScoreAdjMax       = 1000
)

// childOOMDelta returns the oom_score_adj delta applied to spawned children:
// DAD_CHILD_OOM_SCORE_ADJ when it parses, else the default. The result is
// clamped to the kernel's [-1000, 1000] range. A value of 0 disables the
// adjustment (the write still happens, as a no-op relative raise).
func childOOMDelta(getenv func(string) string) int {
	raw := strings.TrimSpace(getenv("DAD_CHILD_OOM_SCORE_ADJ"))
	if raw == "" {
		return defaultChildOOMDelta
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return defaultChildOOMDelta
	}
	return clampOOM(v)
}

func clampOOM(v int) int {
	return min(max(v, oomScoreAdjMin), oomScoreAdjMax)
}

// oomTarget is the oom_score_adj to write for a child currently at current:
// current+delta, clamped to the kernel range.
func oomTarget(current, delta int) int {
	return clampOOM(current + delta)
}

// raiseOOMScoreAdj raises pid's oom_score_adj by delta using the given
// read/write functions. A process that is already gone (read fails with
// os.ErrNotExist) is not an error: there is nothing left to protect.
func raiseOOMScoreAdj(pid, delta int, read func(int) (int, error), write func(int, int) error) error {
	current, err := read(pid)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read oom_score_adj for pid %d: %w", pid, err)
	}
	if err := write(pid, oomTarget(current, delta)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("write oom_score_adj for pid %d: %w", pid, err)
	}
	return nil
}

func readOOMScoreAdj(pid int) (int, error) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/oom_score_adj", pid))
	if err != nil {
		return 0, err
	}
	v, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return 0, fmt.Errorf("parse %q: %w", strings.TrimSpace(string(b)), err)
	}
	return v, nil
}

func writeOOMScoreAdj(pid, adj int) error {
	return os.WriteFile(fmt.Sprintf("/proc/%d/oom_score_adj", pid), []byte(strconv.Itoa(adj)), 0)
}

// protectChildProcess raises a spawned child's oom_score_adj by the
// configured delta. See the package comment above for why this is
// best-effort and needs no capability.
func protectChildProcess(pid int) error {
	return raiseOOMScoreAdj(pid, childOOMDelta(os.Getenv), readOOMScoreAdj, writeOOMScoreAdj)
}

// protectChildOOM applies protectChildProcess and logs (never returns) a
// failure, so spawn sites can call it without disturbing their error paths.
func (a *Agent) protectChildOOM(pid int) {
	if pid <= 0 {
		return
	}
	if err := protectChildProcess(pid); err != nil && a != nil && a.log != nil {
		a.log.Warn("oom_score_adj child protection unavailable", "pid", pid, "err", err)
	}
}
