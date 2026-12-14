package main

import (
	"log/slog"
	"testing"
)

// routeExpectation is one row of the concurrency route matrix: which Phase 1b
// category a route belongs to, whether it requires the GUI session lease in
// each mode, and which limiter bounds it in split mode ("" = none).
type routeExpectation struct {
	pattern       string
	category      string
	legacySession bool
	splitSession  bool
	splitLimiter  string
}

// routeMatrix classifies EVERY route dad registers: all /v1/* and /mcp routes
// (Agent.routes) plus the portal/desktop mounts (Agent.mounts). Adding a
// route without a row here fails TestRouteMatrixCoversEveryRoute, and a stale
// row for a removed route fails it too. Categories:
//
//   - none:         reads, health/meta, session admin (auth only, no lease, no limiter)
//   - gui:          interactive input/control; GUI lease required in BOTH modes
//   - browser:      browser category; lease-gated in legacy, slot-bounded in split
//   - file_read:    file_read limiter in split mode
//   - fetch:        Phase 3 web fetch; fetch-pool bounded in both modes, never leased
//   - file_write:   lease-gated in legacy, lease-free (unbounded) in split
//   - shell:        shell/shell_background limiters in split mode
//   - session:      the lease administration routes themselves
//   - mcp:          tool-level gates (see mcpHeadlessSession)
//   - desktop:      portal/desktop UI mounts (portalAuth, no lease/limiter)
var routeMatrix = []routeExpectation{
	// Infrastructure.
	{"GET /healthz", "none", false, false, ""},
	{"GET /v1/meta", "none", false, false, ""},
	{"GET /v1/health", "none", false, false, ""},
	{"GET /v1/concurrency", "none", false, false, ""},
	{"GET /v1/session/events", "none", false, false, ""},

	// Session lease administration: auth only in both modes (the routes
	// that operate the lease cannot themselves require it).
	{"POST /v1/session/acquire", "session", false, false, ""},
	{"POST /v1/session/keepalive", "session", false, false, ""},
	{"POST /v1/session/release", "session", false, false, ""},
	{"POST /v1/session/pause", "session", false, false, ""},
	{"POST /v1/session/resume", "session", false, false, ""},
	{"GET /v1/session", "session", false, false, ""},
	{"POST /v1/session/wait", "session", false, false, ""},
	{"POST /v1/session/takeover", "session", false, false, ""},

	// Shell: foreground exec queues on the shell limiter, background jobs
	// fail fast on shell_background; kill is lease-only in legacy.
	{"POST /v1/shell/exec", "shell", true, false, "shell/shell_background"},
	{"GET /v1/shell/jobs", "none", false, false, ""},
	{"GET /v1/shell/jobs/{id}", "none", false, false, ""},
	{"POST /v1/shell/jobs/{id}/kill", "shell", true, false, ""},

	// Files: reads are limiter-bounded; writes are lease-free in split.
	{"GET /v1/files/list", "file_read", false, false, "file_read"},
	{"GET /v1/files/read", "file_read", false, false, "file_read"},
	{"POST /v1/files/write", "file_write", true, false, ""},
	{"POST /v1/files/upload", "file_write", true, false, ""},
	{"POST /v1/files/mkdir", "file_write", true, false, ""},
	{"POST /v1/files/move", "file_write", true, false, ""},
	{"DELETE /v1/files", "file_write", true, false, ""},

	// Browser: mutations are lease-gated in legacy and ride the
	// browser-context slot (taken by the supervisor on start) in split.
	// Reads need nothing; the stream socket gates control messages per
	// message in legacy only.
	{"POST /v1/browser/start", "browser", true, false, "browser"},
	{"POST /v1/browser/stop", "browser", true, false, ""},
	{"POST /v1/browser/evaluate", "browser", true, false, ""},
	{"POST /v1/browser/act", "browser", true, false, ""},
	{"GET /v1/browser/text", "browser", false, false, ""},
	{"GET /v1/browser/state", "browser", false, false, ""},
	{"POST /v1/browser/navigate", "browser", true, false, "browser"},
	{"POST /v1/browser/back", "browser", true, false, ""},
	{"POST /v1/browser/forward", "browser", true, false, ""},
	{"POST /v1/browser/reload", "browser", true, false, ""},
	{"POST /v1/browser/input", "browser", true, false, ""},
	{"POST /v1/browser/size", "browser", true, false, ""},
	{"GET /v1/browser/frame", "browser", false, false, ""},
	{"GET /v1/browser/stream", "browser", false, false, "browser"},

	// GUI category: the exclusive lease in both modes.
	{"POST /v1/display/click", "gui", true, true, ""},
	{"POST /v1/display/type", "gui", true, true, ""},
	{"POST /v1/display/key", "gui", true, true, ""},
	{"POST /v1/display/scroll", "gui", true, true, ""},
	{"POST /v1/display/drag", "gui", true, true, ""},
	{"GET /v1/display/screenshot", "none", false, false, ""},
	{"GET /v1/display/meta", "none", false, false, ""},
	{"POST /v1/apps/start", "gui", true, true, ""},
	{"POST /v1/apps/stop", "gui", true, true, ""},
	{"GET /v1/apps", "none", false, false, ""},

	// Web fetch (Phase 3): lease-free in BOTH modes; the category-3 fetch
	// pool bounds the static phase and category 2 bounds renders. The
	// endpoint requires X-Dad-Caller but never the GUI lease.
	{"POST /v1/web/fetch", "fetch", false, false, "fetch"},

	// MCP: gates are per-tool (mcpSession for GUI tools,
	// mcpHeadlessSession for headless tools).
	{"POST /mcp", "mcp", false, false, ""},

	// Portal/desktop UI mounts (portalAuth; deliberately not in OpenAPI).
	{"GET /portal", "desktop", false, false, ""},
	{"GET /portal/", "desktop", false, false, ""},
	{"GET /desktop", "desktop", false, false, ""},
	{"GET /desktop/", "desktop", false, false, ""},
	{"GET /apps/{id}/socket", "desktop", false, false, ""},
	{"GET /apps/{id}/", "desktop", false, false, ""},
}

// TestRouteMatrixCoversEveryRoute fails when a route is added, removed or
// renamed without updating the classification table above. That is the
// contract: a new endpoint must consciously pick a concurrency category
// before it can ship.
func TestRouteMatrixCoversEveryRoute(t *testing.T) {
	a := &Agent{log: slog.New(slog.DiscardHandler)}
	_ = a.handler()

	registered := map[string]bool{}
	for _, p := range append(append([]string{}, a.routes...), a.mounts...) {
		if registered[p] {
			t.Errorf("route %q registered twice", p)
		}
		registered[p] = true
	}

	classified := map[string]bool{}
	for _, row := range routeMatrix {
		if classified[row.pattern] {
			t.Errorf("route %q classified twice in routeMatrix", row.pattern)
		}
		classified[row.pattern] = true
		if !registered[row.pattern] {
			t.Errorf("routeMatrix row %q (%s) has no matching registered route; remove or fix the row", row.pattern, row.category)
		}
	}
	for p := range registered {
		if !classified[p] {
			t.Errorf("route %q is registered but not classified in routeMatrix; assign it a category (none/gui/browser/file_read/file_write/shell/session/mcp/desktop)", p)
		}
	}
}

// TestRouteMatrixSpotChecks pins the load-bearing rows so a careless edit to
// the table (not just to registrations) is caught too.
func TestRouteMatrixSpotChecks(t *testing.T) {
	byPattern := map[string]routeExpectation{}
	for _, row := range routeMatrix {
		byPattern[row.pattern] = row
	}
	checks := []routeExpectation{
		{"POST /v1/shell/exec", "shell", true, false, "shell/shell_background"},
		{"POST /v1/display/click", "gui", true, true, ""},
		{"POST /v1/apps/start", "gui", true, true, ""},
		{"GET /v1/files/read", "file_read", false, false, "file_read"},
		{"POST /v1/browser/navigate", "browser", true, false, "browser"},
		{"GET /v1/browser/stream", "browser", false, false, "browser"},
		{"POST /v1/web/fetch", "fetch", false, false, "fetch"},
		{"GET /v1/concurrency", "none", false, false, ""},
	}
	for _, want := range checks {
		got, ok := byPattern[want.pattern]
		if !ok {
			t.Fatalf("routeMatrix missing %q", want.pattern)
		}
		if got != want {
			t.Errorf("routeMatrix[%q] = %+v, want %+v", want.pattern, got, want)
		}
	}
}
