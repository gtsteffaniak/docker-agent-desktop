// Phase 1b concurrency split: the single exclusive session lease used to
// gate every mutating route, so passive desktop viewing blocked headless
// shell/file/browser work and vice versa. Split mode (DAD_CONCURRENCY=split)
// replaces that with four limiter categories (see internal/concurrency)
// plus the GUI session lease, which remains exclusive for real input and
// control: display input and app start/stop. Split is the default (clients
// migrated to the caller-attributed limiter contract); legacy mode keeps
// the old single-lease behaviour exactly and is available as an explicit
// opt-out via DAD_CONCURRENCY=legacy.
//
// Every category limit is configurable:
//
//	DAD_CONCURRENCY          split (default) | legacy
//	DAD_BROWSER_CONTEXT_MAX  Chromium contexts (default 2)
//	DAD_FETCH_MAX            reserved web-fetch slots (default 8)
//	DAD_FILE_READ_MAX        concurrent file reads (default 16)
//	DAD_SHELL_MAX            concurrent foreground shell execs (default 6)
//	DAD_SHELL_BG_MAX         concurrent background shell jobs (default 8)
//	DAD_CONCURRENCY_QUEUE_MS queue wait applied on top of each category's
//	                         default timeout (0/unset = category defaults)
//
// Callers may send X-Dad-Caller: <id> on any request. It is logged on the
// request line, recorded as the holder name for limiters the request
// acquires, and echoed in saturation/lease errors ("held by caller=X",
// "requested by caller=Y") so contention is attributable without log-diving.
package main

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/gtsteffaniak/docker-agent-desktop/internal/concurrency"
)

// CallerHeader is the optional attribution header clients may send on any
// dad request.
const CallerHeader = "X-Dad-Caller"

type callerCtxKey struct{}

// sanitizeCaller trims and bounds a caller id so it is safe to embed in log
// lines and error strings: at most 128 chars, control/non-printable runes
// become '-'.
func sanitizeCaller(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) > 128 {
		raw = raw[:128]
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return '-'
	}, raw)
}

// callerFromContext returns the sanitized X-Dad-Caller for this request, or
// "" when the caller sent none.
func callerFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(callerCtxKey{}).(string); ok {
		return v
	}
	return ""
}

// withCallerContext derives a context carrying the request's sanitized
// X-Dad-Caller, if any. The auth middleware applies it so every handler and
// service method (including MCP tool calls, which run on the request
// context) can attribute limiter slots and errors.
func withCallerContext(ctx context.Context, r *http.Request) context.Context {
	if c := sanitizeCaller(r.Header.Get(CallerHeader)); c != "" {
		return context.WithValue(ctx, callerCtxKey{}, c)
	}
	return ctx
}

// concurrencyMode returns the configured mode. Agents built without one
// (tests that construct an Agent literal directly) report legacy; the
// process default is split (see concurrency.ParseMode), and tests that
// exercise split mode set the field explicitly.
func (a *Agent) concurrencyMode() concurrency.Mode {
	if a.concMode == concurrency.ModeSplit {
		return concurrency.ModeSplit
	}
	return concurrency.ModeLegacy
}

// splitMode reports whether split concurrency is enforced.
func (a *Agent) splitMode() bool { return a.concurrencyMode() == concurrency.ModeSplit }

// acquireCategory takes one slot in cat for ctx's caller, queueing per the
// manager's timeouts. In legacy mode (or on a test Agent with no manager) it
// is a no-op so call sites stay unconditional.
func (a *Agent) acquireCategory(ctx context.Context, cat concurrency.Category) (func(), error) {
	if !a.splitMode() || a.conc == nil {
		return func() {}, nil
	}
	return a.conc.Acquire(ctx, cat, callerFromContext(ctx))
}

// writeSaturated writes a limiter saturation as 429 with the holder-attributed
// message in the body.
func writeSaturated(w http.ResponseWriter, err error) {
	http.Error(w, err.Error(), http.StatusTooManyRequests)
}

// browserErrStatus maps an ensureBrowser failure to an HTTP status: limiter
// saturation is the caller's problem to retry later (429, naming the slot
// holders), anything else means Chromium itself failed to start (503).
func browserErrStatus(err error) int {
	if concurrency.IsSaturated(err) {
		return http.StatusTooManyRequests
	}
	return http.StatusServiceUnavailable
}

// gateFileRead bounds fast file reads (list/read handlers) in split mode;
// legacy mode passes straight through. Saturation is a 429 naming the
// current holders' callers.
func (a *Agent) gateFileRead(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		release, err := a.acquireCategory(r.Context(), concurrency.CatFileRead)
		if err != nil {
			if concurrency.IsSaturated(err) {
				writeSaturated(w, err)
				return
			}
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer release()
		next(w, r)
	}
}

// routeGate declares which modes require the GUI session lease for a route.
// The route-matrix test pins one gate per route.
type routeGate struct {
	legacySession bool
	splitSession  bool
}

// gateOpen is a route that never needs the lease (reads, health, meta).
var gateOpen = routeGate{}

// gateLegacySession is a headless mutating route: lease-gated in legacy
// mode, open (limiter-bounded instead) in split mode.
var gateLegacySession = routeGate{legacySession: true}

// gateGUISession is the interactive-control category: lease-gated in both
// modes. Only real input/control belongs here.
var gateGUISession = routeGate{legacySession: true, splitSession: true}

// gate wraps next with the session requirement the current mode imposes.
func (a *Agent) gate(g routeGate, next http.HandlerFunc) http.HandlerFunc {
	if g.legacySession && !a.splitMode() {
		return a.requireSession(next)
	}
	if g.splitSession && a.splitMode() {
		return a.requireSession(next)
	}
	return next
}

// envLimit parses one positive-integer limit env var.
func envLimit(getenv func(string) string, name string, def int) (int, error) {
	raw := strings.TrimSpace(getenv(name))
	if raw == "" {
		return def, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > 4096 {
		return 0, fmt.Errorf("%s=%q: want an integer in [1, 4096]", name, raw)
	}
	return n, nil
}

// parseConcurrencyConfig reads DAD_CONCURRENCY and the per-category limit
// env vars. The default mode is split (see concurrency.ParseMode); legacy
// is an explicit opt-out. The manager is built either way so
// /v1/concurrency can report the would-be limits in legacy mode.
func parseConcurrencyConfig(getenv func(string) string) (concurrency.Mode, *concurrency.Manager, error) {
	mode, err := concurrency.ParseMode(getenv("DAD_CONCURRENCY"))
	if err != nil {
		return "", nil, err
	}
	def := concurrency.DefaultLimits()
	limits := concurrency.Limits{Browser: def.Browser, Fetch: def.Fetch, FileRead: def.FileRead, Shell: def.Shell, ShellBackground: def.ShellBackground}
	specs := []struct {
		name string
		def  int
		set  func(int)
	}{
		{"DAD_BROWSER_CONTEXT_MAX", def.Browser, func(n int) { limits.Browser = n }},
		{"DAD_FETCH_MAX", def.Fetch, func(n int) { limits.Fetch = n }},
		{"DAD_FILE_READ_MAX", def.FileRead, func(n int) { limits.FileRead = n }},
		{"DAD_SHELL_MAX", def.Shell, func(n int) { limits.Shell = n }},
		{"DAD_SHELL_BG_MAX", def.ShellBackground, func(n int) { limits.ShellBackground = n }},
	}
	for _, s := range specs {
		n, err := envLimit(getenv, s.name, s.def)
		if err != nil {
			return "", nil, err
		}
		s.set(n)
	}
	cfg := concurrency.Config{Limits: limits}
	if raw := strings.TrimSpace(getenv("DAD_CONCURRENCY_QUEUE_MS")); raw != "" {
		ms, err := strconv.Atoi(raw)
		if err != nil || ms < 0 || ms > 600_000 {
			return "", nil, fmt.Errorf("DAD_CONCURRENCY_QUEUE_MS=%q: want an integer in [0, 600000]", raw)
		}
		d := time.Duration(ms) * time.Millisecond
		// An explicit global override applies to every category that queues
		// by default; shell_background keeps its never-queue semantics
		// unless the operator sets 0 for everything anyway.
		cfg.QueueTimeouts = map[concurrency.Category]time.Duration{
			concurrency.CatBrowser:         d,
			concurrency.CatFetch:           d,
			concurrency.CatFileRead:        d,
			concurrency.CatShell:           d,
			concurrency.CatShellBackground: d,
		}
	}
	return mode, concurrency.NewManager(cfg), nil
}

// guiStatus is the interactive-session entry of the concurrency report: the
// exclusive lease, max 1 in both modes.
type guiStatus struct {
	Max     int            `json:"max" example:"1"`
	Holder  *SessionHolder `json:"holder,omitempty"`
	Paused  bool           `json:"paused,omitempty"`
	Expires string         `json:"expires_at,omitempty"`
}

// concurrencyOut is the GET /v1/concurrency body.
type concurrencyOut struct {
	Mode       string                       `json:"mode" example:"split"`
	Enforced   bool                         `json:"enforced"`
	GUI        guiStatus                    `json:"gui"`
	Categories []concurrency.CategoryStatus `json:"categories"`
}

// concurrencyStatus builds the status report. In legacy mode the limiter
// categories still report their configured limits (all in use 0, since
// nothing acquires them) and Enforced is false.
func (a *Agent) concurrencyStatus() concurrencyOut {
	out := concurrencyOut{
		Mode:     a.concurrencyMode().String(),
		Enforced: a.splitMode(),
		GUI:      guiStatus{Max: 1},
	}
	if s := a.sessionState(); s != nil {
		out.GUI.Holder = &s.Holder
		out.GUI.Paused = s.Paused
		out.GUI.Expires = s.ExpiresAt.Format(time.RFC3339)
	}
	if a.conc != nil {
		out.Categories = a.conc.Status().Categories
	}
	return out
}

// handleConcurrency reports the concurrency mode, the GUI lease state and
// every limiter category with its current holders' callers.
// @Summary Concurrency status
// @Description Reports the DAD_CONCURRENCY mode, whether split limiters are enforced, the GUI session lease holder, and each limiter category (browser, fetch, file_read, shell, shell_background) with its limit, in-use count, queue depth and holder callers.
// @Tags v1
// @Produce json
// @Param X-Dad-Token header string false "Agent token (or the dad_token cookie)"
// @Param X-Dad-Caller header string false "Optional caller attribution id, echoed in holder lists and errors"
// @Success 200 {object} concurrencyOut "Concurrency mode and limiter status"
// @Failure 401 {string} string "Missing or wrong token"
// @Security ApiKeyAuth
// @Router /v1/concurrency [get]
func (a *Agent) handleConcurrency(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, a.concurrencyStatus())
}
