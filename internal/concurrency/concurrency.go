// Package concurrency implements dad's Phase 1b concurrency categories:
// bounded semaphore groups with FIFO queueing, per-category queue timeouts,
// and caller attribution for whoever holds each slot.
//
// The four categories are: Chromium browser contexts (the visible page plus
// headless renders), pure-Go web fetch (Phase 3's /v1/web/fetch, lease-free),
// fast file reads, and CLI work split into foreground shell exec
// and background shell jobs. The interactive GUI session is deliberately not
// here: it stays the single exclusive lease in cmd/dad's session store.
//
// Enforcement happens only in split mode (DAD_CONCURRENCY=split); the manager
// itself is mode-agnostic and always tracks holders when asked to acquire.
package concurrency

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Mode is the DAD_CONCURRENCY operating mode.
type Mode string

const (
	// ModeLegacy is the pre-1b behaviour: one exclusive session lease gates
	// every mutating route, and the limiters are not enforced.
	ModeLegacy Mode = "legacy"
	// ModeSplit is the 1b behaviour: headless categories (browser, files,
	// shell) run lease-free under their limiters, and only the GUI category
	// (display input, app start/stop) still requires the session lease.
	ModeSplit Mode = "split"
)

// ParseMode parses a DAD_CONCURRENCY value. Empty means the default, split:
// the limiter-based contract is what current clients (the web desktop,
// quantum-bots) are built for, and legacy is an explicit opt-out for
// operators who still want the single-lease behaviour.
func ParseMode(raw string) (Mode, error) {
	switch Mode(strings.ToLower(strings.TrimSpace(raw))) {
	case "", ModeSplit:
		return ModeSplit, nil
	case ModeLegacy:
		return ModeLegacy, nil
	}
	return "", fmt.Errorf("invalid DAD_CONCURRENCY %q: want %q or %q", raw, ModeLegacy, ModeSplit)
}

// String returns the mode's wire name ("legacy" or "split").
func (m Mode) String() string {
	if m == ModeSplit {
		return string(ModeSplit)
	}
	return string(ModeLegacy)
}

// Category is one limiter group.
type Category string

const (
	// CatBrowser bounds Chromium contexts: the visible page and any future
	// headless JS renders share this budget.
	CatBrowser Category = "browser"
	// CatFetch reserves the pure-Go HTTP fetch budget for Phase 3's
	// /v1/web/fetch. No endpoint uses it yet; the limiter exists so Phase 3
	// plugs in without new accounting.
	CatFetch Category = "fetch"
	// CatFileRead bounds concurrent fast file reads (list/read).
	CatFileRead Category = "file_read"
	// CatShell bounds concurrent foreground shell executions.
	CatShell Category = "shell"
	// CatShellBackground bounds concurrently running background shell jobs.
	CatShellBackground Category = "shell_background"
)

// displayName is the human label used in saturation errors.
func (c Category) displayName() string {
	switch c {
	case CatBrowser:
		return "browser contexts"
	case CatFetch:
		return "web fetch"
	case CatFileRead:
		return "file reads"
	case CatShell:
		return "shell exec"
	case CatShellBackground:
		return "background jobs"
	}
	return string(c)
}

// Limits are the per-category slot counts. A zero or negative field falls
// back to the category default in NewManager.
type Limits struct {
	Browser         int
	Fetch           int
	FileRead        int
	Shell           int
	ShellBackground int
}

// DefaultLimits returns the Phase 1b default slot counts: 2 browser
// contexts, 8 fetches, 16 file reads, 6 foreground shells, 8 background jobs.
func DefaultLimits() Limits {
	return Limits{Browser: 2, Fetch: 8, FileRead: 16, Shell: 6, ShellBackground: 8}
}

// DefaultQueueTimeout is how long an Acquire waits for a slot when its
// category has no explicit timeout configured.
const DefaultQueueTimeout = 10 * time.Second

// Config configures a Manager.
type Config struct {
	// Limits are the slot counts; unset fields take DefaultLimits values.
	Limits Limits
	// QueueTimeouts overrides the per-category wait for a slot. An explicit
	// zero means "never queue: fail immediately when saturated". Categories
	// absent from the map take the defaults (browser 20s, shell 15s,
	// file_read/fetch 10s, shell_background immediate).
	QueueTimeouts map[Category]time.Duration
}

// Holder identifies one held slot: who acquired it (the X-Dad-Caller value,
// possibly empty) and when.
type Holder struct {
	Caller string    `json:"caller,omitempty"`
	Since  time.Time `json:"since"`
}

// CategoryStatus is a point-in-time view of one category for status reports.
type CategoryStatus struct {
	Category Category `json:"category"`
	Limit    int      `json:"limit"`
	InUse    int      `json:"in_use"`
	Queued   int      `json:"queued"`
	Holders  []Holder `json:"holders"`
}

// Status is a snapshot of every category, in a stable order.
type Status struct {
	Categories []CategoryStatus `json:"categories"`
}

// ErrSaturated marks a SaturatedError: the category is full and the queue
// wait (if any) ran out.
var ErrSaturated = errors.New("concurrency category saturated")

// SaturatedError reports that no slot could be granted. It names the current
// holders (with their callers) and the requester, so an operator can see who
// to wait for without reading logs.
type SaturatedError struct {
	Category  Category
	Limit     int
	Holders   []Holder
	Requester string
}

// Error renders the saturation with holder attribution.
func (e *SaturatedError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s saturated: %d/%d held by ", e.Category.displayName(), len(e.Holders), e.Limit)
	if len(e.Holders) == 0 {
		b.WriteString("unknown holders")
	}
	for i, h := range e.Holders {
		if i > 0 {
			b.WriteString(", ")
		}
		caller := h.Caller
		if caller == "" {
			caller = "anonymous"
		}
		fmt.Fprintf(&b, "caller=%s since %s", caller, h.Since.Format("15:04:05"))
	}
	if e.Requester != "" {
		fmt.Fprintf(&b, "; requested by caller=%s", e.Requester)
	}
	return b.String()
}

// Unwrap returns ErrSaturated so errors.Is matches.
func (e *SaturatedError) Unwrap() error { return ErrSaturated }

// IsSaturated reports whether err is (or wraps) a SaturatedError.
func IsSaturated(err error) bool { return errors.Is(err, ErrSaturated) }

type waiter struct {
	id     uint64
	caller string
	ch     chan uint64
}

type categoryState struct {
	limit   int
	timeout time.Duration
	holders map[uint64]Holder
	queue   []*waiter
	nextID  uint64
}

// Manager owns every category's slots, queues and holder records. It is safe
// for concurrent use.
type Manager struct {
	mu    sync.Mutex
	cats  map[Category]*categoryState
	order []Category
}

// NewManager builds a Manager from cfg, applying defaults for unset limits
// and queue timeouts.
func NewManager(cfg Config) *Manager {
	def := DefaultLimits()
	lim := func(v, d int) int {
		if v < 1 {
			return d
		}
		return v
	}
	timeouts := map[Category]time.Duration{
		CatBrowser:         20 * time.Second,
		CatFetch:           10 * time.Second,
		CatFileRead:        10 * time.Second,
		CatShell:           15 * time.Second,
		CatShellBackground: 0,
	}
	for c, d := range cfg.QueueTimeouts {
		timeouts[c] = d
	}
	m := &Manager{cats: map[Category]*categoryState{}}
	add := func(cat Category, limit int) {
		m.cats[cat] = &categoryState{
			limit:   limit,
			timeout: timeouts[cat],
			holders: map[uint64]Holder{},
		}
		m.order = append(m.order, cat)
	}
	add(CatBrowser, lim(cfg.Limits.Browser, def.Browser))
	add(CatFetch, lim(cfg.Limits.Fetch, def.Fetch))
	add(CatFileRead, lim(cfg.Limits.FileRead, def.FileRead))
	add(CatShell, lim(cfg.Limits.Shell, def.Shell))
	add(CatShellBackground, lim(cfg.Limits.ShellBackground, def.ShellBackground))
	return m
}

// releaseLocked frees id's slot and grants it to the oldest waiter, if any.
// The caller must hold m.mu.
func (m *Manager) releaseLocked(st *categoryState, id uint64) {
	delete(st.holders, id)
	if len(st.queue) == 0 {
		return
	}
	w := st.queue[0]
	st.queue = st.queue[1:]
	st.holders[w.id] = Holder{Caller: w.caller, Since: time.Now()}
	w.ch <- w.id
}

func (m *Manager) releaseFunc(cat Category, id uint64) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			if st, ok := m.cats[cat]; ok {
				m.releaseLocked(st, id)
			}
		})
	}
}

func saturatedErr(cat Category, st *categoryState, requester string) *SaturatedError {
	holders := make([]Holder, 0, len(st.holders))
	for _, h := range st.holders {
		holders = append(holders, h)
	}
	sortHolders(holders)
	return &SaturatedError{Category: cat, Limit: st.limit, Holders: holders, Requester: requester}
}

func sortHolders(h []Holder) {
	// Insertion sort by Since: holder counts are tiny (<= limit).
	for i := 1; i < len(h); i++ {
		for j := i; j > 0 && h[j].Since.Before(h[j-1].Since); j-- {
			h[j], h[j-1] = h[j-1], h[j]
		}
	}
}

// Acquire grants one slot in cat to caller, queueing FIFO when the category
// is full. The wait is bounded by the category's queue timeout and by ctx;
// on expiry it returns a *SaturatedError naming the holders. The returned
// release func frees the slot (idempotent) and hands it to the next waiter.
func (m *Manager) Acquire(ctx context.Context, cat Category, caller string) (func(), error) {
	st, ok := m.cats[cat]
	if !ok {
		return nil, fmt.Errorf("concurrency: unknown category %q", cat)
	}
	m.mu.Lock()
	if len(st.holders) < st.limit && len(st.queue) == 0 {
		st.nextID++
		id := st.nextID
		st.holders[id] = Holder{Caller: caller, Since: time.Now()}
		m.mu.Unlock()
		return m.releaseFunc(cat, id), nil
	}
	if st.timeout <= 0 {
		err := saturatedErr(cat, st, caller)
		m.mu.Unlock()
		return nil, err
	}
	st.nextID++
	id := st.nextID
	w := &waiter{id: id, caller: caller, ch: make(chan uint64, 1)}
	st.queue = append(st.queue, w)
	m.mu.Unlock()

	qctx, cancel := context.WithTimeout(ctx, st.timeout)
	defer cancel()
	select {
	case got := <-w.ch:
		return m.releaseFunc(cat, got), nil
	case <-qctx.Done():
		m.mu.Lock()
		defer m.mu.Unlock()
		if _, held := st.holders[id]; held {
			// Granted concurrently with the timeout: hand the slot on
			// instead of leaking it, then report saturation below.
			m.releaseLocked(st, id)
		} else {
			for i, qw := range st.queue {
				if qw.id == id {
					st.queue = append(st.queue[:i], st.queue[i+1:]...)
					break
				}
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, saturatedErr(cat, st, caller)
	}
}

// TryAcquire is Acquire without queueing: it grants a slot only if one is
// free right now, and otherwise returns a *SaturatedError immediately.
func (m *Manager) TryAcquire(cat Category, caller string) (func(), error) {
	st, ok := m.cats[cat]
	if !ok {
		return nil, fmt.Errorf("concurrency: unknown category %q", cat)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(st.holders) >= st.limit || len(st.queue) > 0 {
		return nil, saturatedErr(cat, st, caller)
	}
	st.nextID++
	id := st.nextID
	st.holders[id] = Holder{Caller: caller, Since: time.Now()}
	return m.releaseFunc(cat, id), nil
}

// InUse reports how many slots of cat are currently held (0 for unknown
// categories).
func (m *Manager) InUse(cat Category) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if st, ok := m.cats[cat]; ok {
		return len(st.holders)
	}
	return 0
}

// Status snapshots every category with its holders, oldest first.
func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := Status{Categories: make([]CategoryStatus, 0, len(m.order))}
	for _, cat := range m.order {
		st := m.cats[cat]
		holders := make([]Holder, 0, len(st.holders))
		for _, h := range st.holders {
			holders = append(holders, h)
		}
		sortHolders(holders)
		out.Categories = append(out.Categories, CategoryStatus{
			Category: cat,
			Limit:    st.limit,
			InUse:    len(st.holders),
			Queued:   len(st.queue),
			Holders:  holders,
		})
	}
	return out
}
