package concurrency

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func mustAcquire(t *testing.T, m *Manager, cat Category, caller string) func() {
	t.Helper()
	rel, err := m.Acquire(context.Background(), cat, caller)
	if err != nil {
		t.Fatalf("Acquire(%s, %q): %v", cat, caller, err)
	}
	return rel
}

func TestParseMode(t *testing.T) {
	for raw, want := range map[string]Mode{"": ModeSplit, "legacy": ModeLegacy, " LEGACY ": ModeLegacy, "split": ModeSplit, " SPLIT ": ModeSplit} {
		got, err := ParseMode(raw)
		if err != nil || got != want {
			t.Fatalf("ParseMode(%q) = %v, %v; want %v", raw, got, err, want)
		}
	}
	if _, err := ParseMode("bogus"); err == nil {
		t.Fatal("ParseMode(bogus) accepted")
	}
	if ModeSplit.String() != "split" || ModeLegacy.String() != "legacy" || Mode("x").String() != "legacy" {
		t.Fatal("Mode.String mismatch")
	}
}

func TestDefaultsAndFallback(t *testing.T) {
	m := NewManager(Config{})
	st := m.Status()
	if len(st.Categories) != 5 {
		t.Fatalf("categories = %d, want 5", len(st.Categories))
	}
	want := map[Category]int{CatBrowser: 2, CatFetch: 8, CatFileRead: 16, CatShell: 6, CatShellBackground: 8}
	for _, c := range st.Categories {
		if c.Limit != want[c.Category] {
			t.Errorf("%s limit = %d, want %d", c.Category, c.Limit, want[c.Category])
		}
	}
}

func TestAcquireReleaseStatus(t *testing.T) {
	m := NewManager(Config{Limits: Limits{Shell: 1}})
	rel := mustAcquire(t, m, CatShell, "alice")
	if got := m.InUse(CatShell); got != 1 {
		t.Fatalf("InUse = %d, want 1", got)
	}
	st := m.Status()
	for _, c := range st.Categories {
		if c.Category == CatShell {
			if len(c.Holders) != 1 || c.Holders[0].Caller != "alice" || c.Holders[0].Since.IsZero() {
				t.Fatalf("shell holders = %+v", c.Holders)
			}
		}
	}
	rel()
	rel() // idempotent
	if got := m.InUse(CatShell); got != 0 {
		t.Fatalf("InUse after release = %d, want 0", got)
	}
}

func TestTryAcquireSaturatedErrorNamesHolders(t *testing.T) {
	m := NewManager(Config{Limits: Limits{Browser: 1}})
	rel := mustAcquire(t, m, CatBrowser, "bob")
	defer rel()
	_, err := m.TryAcquire(CatBrowser, "carol")
	if !errors.Is(err, ErrSaturated) {
		t.Fatalf("err = %v, want ErrSaturated", err)
	}
	msg := err.Error()
	for _, want := range []string{"browser contexts saturated", "1/1", "caller=bob", "requested by caller=carol"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q missing %q", msg, want)
		}
	}
}

func TestQueueGrantsFIFOOnRelease(t *testing.T) {
	m := NewManager(Config{
		Limits:        Limits{FileRead: 1},
		QueueTimeouts: map[Category]time.Duration{CatFileRead: 5 * time.Second},
	})
	rel := mustAcquire(t, m, CatFileRead, "first")
	granted := make(chan string, 2)
	for _, caller := range []string{"second", "third"} {
		go func(c string) {
			r, err := m.Acquire(context.Background(), CatFileRead, c)
			if err != nil {
				granted <- "err:" + err.Error()
				return
			}
			granted <- c
			r()
		}(caller)
		// Let each waiter enqueue in order.
		time.Sleep(50 * time.Millisecond)
	}
	rel()
	if got := <-granted; got != "second" {
		t.Fatalf("first grant after release = %q, want second", got)
	}
	if got := <-granted; got != "third" {
		t.Fatalf("second grant = %q, want third", got)
	}
	if n := m.InUse(CatFileRead); n != 0 {
		t.Fatalf("InUse at end = %d, want 0", n)
	}
}

func TestQueueTimeoutSaturates(t *testing.T) {
	m := NewManager(Config{
		Limits:        Limits{Fetch: 1},
		QueueTimeouts: map[Category]time.Duration{CatFetch: 60 * time.Millisecond},
	})
	rel := mustAcquire(t, m, CatFetch, "holder")
	defer rel()
	start := time.Now()
	_, err := m.Acquire(context.Background(), CatFetch, "waiter")
	if !errors.Is(err, ErrSaturated) {
		t.Fatalf("err = %v, want ErrSaturated", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("queue wait took %v, timeout not honoured", elapsed)
	}
	st := m.Status()
	for _, c := range st.Categories {
		if c.Category == CatFetch && c.Queued != 0 {
			t.Fatalf("timed-out waiter still queued: %+v", c)
		}
	}
}

func TestContextCancelDequeues(t *testing.T) {
	m := NewManager(Config{
		Limits:        Limits{Shell: 1},
		QueueTimeouts: map[Category]time.Duration{CatShell: 30 * time.Second},
	})
	rel := mustAcquire(t, m, CatShell, "holder")
	defer rel()
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := m.Acquire(ctx, CatShell, "waiter")
		errCh <- err
	}()
	time.Sleep(80 * time.Millisecond)
	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("waiter err = %v, want context.Canceled", err)
	}
	// The cancelled waiter must not consume the next freed slot.
	rel()
	if n := m.InUse(CatShell); n != 0 {
		t.Fatalf("InUse = %d after cancelled waiter, want 0", n)
	}
	r2 := mustAcquire(t, m, CatShell, "next")
	r2()
}

func TestBackgroundCategoryNeverQueues(t *testing.T) {
	m := NewManager(Config{Limits: Limits{ShellBackground: 1}})
	rel := mustAcquire(t, m, CatShellBackground, "job-a")
	defer rel()
	start := time.Now()
	_, err := m.Acquire(context.Background(), CatShellBackground, "job-b")
	if !errors.Is(err, ErrSaturated) {
		t.Fatalf("err = %v, want ErrSaturated", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("background category queued despite zero timeout")
	}
}

func TestUnknownCategory(t *testing.T) {
	m := NewManager(Config{})
	if _, err := m.Acquire(context.Background(), Category("nope"), "x"); err == nil {
		t.Fatal("Acquire accepted unknown category")
	}
	if _, err := m.TryAcquire(Category("nope"), "x"); err == nil {
		t.Fatal("TryAcquire accepted unknown category")
	}
	if got := m.InUse(Category("nope")); got != 0 {
		t.Fatalf("InUse(unknown) = %d, want 0", got)
	}
}
