package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gtsteffaniak/docker-agent-desktop/internal/concurrency"
)

// splitTestAgent builds an Agent in split mode with the given manager config
// (zero values fall back to category defaults).
func splitTestAgent(t *testing.T, cfg concurrency.Config) *Agent {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("DAD_BROWSER_START", "lazy")
	return &Agent{
		token:     testToken,
		log:       slog.New(slog.DiscardHandler),
		startedAt: time.Now(),
		concMode:  concurrency.ModeSplit,
		conc:      concurrency.NewManager(cfg),
	}
}

func legacyTestAgent(t *testing.T) *Agent {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("DAD_BROWSER_START", "lazy")
	return &Agent{
		token:     testToken,
		log:       slog.New(slog.DiscardHandler),
		startedAt: time.Now(),
		concMode:  concurrency.ModeLegacy,
		conc:      concurrency.NewManager(concurrency.Config{}),
	}
}

func doReq(t *testing.T, srv *httptest.Server, method, path, body string, headers map[string]string) (int, string) {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, srv.URL+path, rdr)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Dad-Token", testToken)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(raw)
}

func TestParseConcurrencyConfig(t *testing.T) {
	getenv := func(env map[string]string) func(string) string {
		return func(k string) string { return env[k] }
	}

	mode, mgr, err := parseConcurrencyConfig(getenv(nil))
	if err != nil {
		t.Fatal(err)
	}
	if mode != concurrency.ModeSplit {
		t.Fatalf("default mode = %v, want split", mode)
	}

	// Legacy remains available as an explicit opt-out.
	mode, _, err = parseConcurrencyConfig(getenv(map[string]string{"DAD_CONCURRENCY": "legacy"}))
	if err != nil {
		t.Fatal(err)
	}
	if mode != concurrency.ModeLegacy {
		t.Fatalf("explicit legacy mode = %v, want legacy", mode)
	}
	limits := map[concurrency.Category]int{}
	for _, c := range mgr.Status().Categories {
		limits[c.Category] = c.Limit
	}
	want := map[concurrency.Category]int{
		concurrency.CatBrowser: 2, concurrency.CatFetch: 8, concurrency.CatFileRead: 16,
		concurrency.CatShell: 6, concurrency.CatShellBackground: 8,
	}
	for cat, w := range want {
		if limits[cat] != w {
			t.Errorf("limit[%s] = %d, want %d", cat, limits[cat], w)
		}
	}

	mode, mgr, err = parseConcurrencyConfig(getenv(map[string]string{
		"DAD_CONCURRENCY":          "split",
		"DAD_BROWSER_CONTEXT_MAX":  "3",
		"DAD_SHELL_MAX":            "2",
		"DAD_CONCURRENCY_QUEUE_MS": "250",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if mode != concurrency.ModeSplit {
		t.Fatalf("mode = %v, want split", mode)
	}
	for _, c := range mgr.Status().Categories {
		if c.Category == concurrency.CatBrowser && c.Limit != 3 {
			t.Errorf("browser limit = %d, want 3", c.Limit)
		}
		if c.Category == concurrency.CatShell && c.Limit != 2 {
			t.Errorf("shell limit = %d, want 2", c.Limit)
		}
	}

	for _, env := range []map[string]string{
		{"DAD_CONCURRENCY": "bogus"},
		{"DAD_SHELL_MAX": "0"},
		{"DAD_FETCH_MAX": "abc"},
		{"DAD_FILE_READ_MAX": "99999"},
		{"DAD_CONCURRENCY_QUEUE_MS": "-1"},
	} {
		if _, _, err := parseConcurrencyConfig(getenv(env)); err == nil {
			t.Errorf("env %v: want error, got nil", env)
		}
	}
}

func TestSplitShellExecWithoutSession(t *testing.T) {
	a := splitTestAgent(t, concurrency.Config{})
	srv := httptest.NewServer(a.handler())
	defer srv.Close()

	code, body := doReq(t, srv, http.MethodPost, "/v1/shell/exec", `{"command":"echo hello-split"}`, nil)
	if code != http.StatusOK {
		t.Fatalf("split shell exec without session: %d %s", code, body)
	}
	if !strings.Contains(body, "hello-split") {
		t.Fatalf("body missing output: %s", body)
	}

	// Legacy mode keeps the old contract: same call without a lease is 409.
	la := legacyTestAgent(t)
	lsrv := httptest.NewServer(la.handler())
	defer lsrv.Close()
	code, _ = doReq(t, lsrv, http.MethodPost, "/v1/shell/exec", `{"command":"echo nope"}`, nil)
	if code != http.StatusConflict {
		t.Fatalf("legacy shell exec without session: %d, want 409", code)
	}
}

func TestSplitDisplayInputStillNeedsLease(t *testing.T) {
	a := splitTestAgent(t, concurrency.Config{})
	srv := httptest.NewServer(a.handler())
	defer srv.Close()

	code, body := doReq(t, srv, http.MethodPost, "/v1/display/click", `{"x":1,"y":2}`, nil)
	if code != http.StatusConflict {
		t.Fatalf("split display click without session: %d %s, want 409", code, body)
	}

	// Even with a lease held by someone else and our caller named, still 409.
	acquire(t, srv, "alice")
	code, body = doReq(t, srv, http.MethodPost, "/v1/apps/start", `{"id":"x"}`, map[string]string{"X-Dad-Caller": "bob"})
	if code != http.StatusConflict {
		t.Fatalf("split apps/start without lease: %d %s, want 409", code, body)
	}
	if !strings.Contains(body, "requested by caller=bob") {
		t.Fatalf("409 missing caller attribution: %s", body)
	}
}

func TestSplitFileReadSaturationNamesHolders(t *testing.T) {
	a := splitTestAgent(t, concurrency.Config{
		Limits:        concurrency.Limits{FileRead: 1},
		QueueTimeouts: map[concurrency.Category]time.Duration{concurrency.CatFileRead: 50 * time.Millisecond},
	})
	srv := httptest.NewServer(a.handler())
	defer srv.Close()

	rel, err := a.conc.Acquire(context.Background(), concurrency.CatFileRead, "holder-x")
	if err != nil {
		t.Fatal(err)
	}
	defer rel()

	code, body := doReq(t, srv, http.MethodGet, "/v1/files/read?path=/etc/hostname", "", map[string]string{"X-Dad-Caller": "req-caller"})
	if code != http.StatusTooManyRequests {
		t.Fatalf("saturated file read: %d %s, want 429", code, body)
	}
	for _, want := range []string{"file reads saturated", "caller=holder-x", "requested by caller=req-caller"} {
		if !strings.Contains(body, want) {
			t.Errorf("429 body %q missing %q", body, want)
		}
	}

	// The limiter is split-only: a legacy Agent with a full manager still reads.
	la := legacyTestAgent(t)
	if _, err := la.conc.Acquire(context.Background(), concurrency.CatFileRead, "holder-x"); err != nil {
		t.Fatal(err)
	}
	code, _ = doReq(t, httptest.NewServer(la.handler()), http.MethodGet, "/v1/files/list", "", nil)
	if code != http.StatusOK {
		t.Fatalf("legacy file list with full manager: %d, want 200", code)
	}
}

func TestSplitBrowserStartSaturation429(t *testing.T) {
	a := splitTestAgent(t, concurrency.Config{
		Limits:        concurrency.Limits{Browser: 1},
		QueueTimeouts: map[concurrency.Category]time.Duration{concurrency.CatBrowser: 50 * time.Millisecond},
	})
	srv := httptest.NewServer(a.handler())
	defer srv.Close()

	rel, err := a.conc.Acquire(context.Background(), concurrency.CatBrowser, "browser-holder")
	if err != nil {
		t.Fatal(err)
	}
	defer rel()

	code, body := doReq(t, srv, http.MethodPost, "/v1/browser/start", "", map[string]string{"X-Dad-Caller": "req-caller"})
	if code != http.StatusTooManyRequests {
		t.Fatalf("saturated browser start: %d %s, want 429", code, body)
	}
	if !strings.Contains(body, "browser contexts saturated") || !strings.Contains(body, "caller=browser-holder") {
		t.Fatalf("429 body missing holder attribution: %s", body)
	}
}

func TestSplitConcurrencyStatusEndpoint(t *testing.T) {
	a := splitTestAgent(t, concurrency.Config{})
	srv := httptest.NewServer(a.handler())
	defer srv.Close()

	code, body := doReq(t, srv, http.MethodGet, "/v1/concurrency", "", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /v1/concurrency: %d %s", code, body)
	}
	var out concurrencyOut
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	if out.Mode != "split" || !out.Enforced {
		t.Fatalf("status = %+v, want split/enforced", out)
	}
	if out.GUI.Max != 1 {
		t.Fatalf("gui max = %d, want 1", out.GUI.Max)
	}
	if len(out.Categories) != 5 {
		t.Fatalf("categories = %d, want 5", len(out.Categories))
	}

	// /v1/meta advertises the mode (additive field).
	code, body = doReq(t, srv, http.MethodGet, "/v1/meta", "", nil)
	if code != http.StatusOK || !strings.Contains(body, `"concurrency":"split"`) {
		t.Fatalf("meta: %d %s", code, body)
	}
}

func TestLegacyLeaseConflictNamesRequester(t *testing.T) {
	a := legacyTestAgent(t)
	srv := httptest.NewServer(a.handler())
	defer srv.Close()
	acquire(t, srv, "alice")

	code, body := doReq(t, srv, http.MethodPost, "/v1/shell/exec", `{"command":"true"}`,
		map[string]string{"X-Dad-Caller": "bob"})
	if code != http.StatusConflict {
		t.Fatalf("status = %d, want 409: %s", code, body)
	}
	if !strings.Contains(body, "session held by alice") || !strings.Contains(body, "requested by caller=bob") {
		t.Fatalf("409 missing attribution: %s", body)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	if _, ok := out["holder"]; !ok {
		t.Fatalf("409 body lost holder field (QB contract): %s", body)
	}
}

func TestStreamGateSplitMode(t *testing.T) {
	bound := ""
	legacy := &Agent{log: slog.New(slog.DiscardHandler)}
	if err := streamGate(legacy, &bound)(wsCommand{Type: "navigate"}); err == nil {
		t.Fatal("legacy gate accepted unbound control")
	}
	split := splitTestAgent(t, concurrency.Config{})
	if err := streamGate(split, &bound)(wsCommand{Type: "navigate"}); err != nil {
		t.Fatalf("split gate refused control: %v", err)
	}
}

func TestMCPHeadlessSessionGate(t *testing.T) {
	ctx := context.WithValue(context.Background(), callerCtxKey{}, "carol")
	split := splitTestAgent(t, concurrency.Config{})
	s, err := split.mcpHeadlessSession(ctx, "")
	if err != nil {
		t.Fatalf("split headless gate: %v", err)
	}
	if s.Holder.Name != "carol" {
		t.Fatalf("synthetic holder = %q, want caller carol", s.Holder.Name)
	}
	legacy := legacyTestAgent(t)
	if _, err := legacy.mcpHeadlessSession(ctx, ""); err == nil {
		t.Fatal("legacy headless gate accepted empty session")
	}
}

func TestSplitMCPShellExecWithoutSession(t *testing.T) {
	a := splitTestAgent(t, concurrency.Config{})
	srv := httptest.NewServer(a.handler())
	defer srv.Close()

	rpc := func(args map[string]any) map[string]any {
		t.Helper()
		raw, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "id": 7, "method": "tools/call",
			"params": map[string]any{"name": "shell_exec", "arguments": args},
		})
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/mcp", bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("X-Dad-Token", testToken)
		req.Header.Set("X-Dad-Caller", "mcp-caller")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		var out map[string]any
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("mcp response: %v (%s)", err, body)
		}
		return out
	}

	out := rpc(map[string]any{"command": "echo via-mcp-split"})
	resRaw, _ := json.Marshal(out["result"])
	var res struct {
		IsError bool `json:"isError"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(resRaw, &res); err != nil {
		t.Fatal(err)
	}
	if res.IsError || len(res.Content) == 0 || !strings.Contains(res.Content[0].Text, "via-mcp-split") {
		t.Fatalf("split MCP shell_exec failed: %s", resRaw)
	}

	// Caller attribution reached the tool: the activity event names it.
	found := false
	for _, ev := range a.eventsSince(0, 100) {
		if ev.Type == "shell.exec" && ev.Actor == "mcp-caller" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no shell.exec event attributed to mcp-caller; events=%+v", a.eventsSince(0, 100))
	}
}

func TestSanitizeCaller(t *testing.T) {
	if got := sanitizeCaller("  alice  "); got != "alice" {
		t.Fatalf("trim: %q", got)
	}
	if got := sanitizeCaller("a\nb\rc"); got != "a-b-c" {
		t.Fatalf("control chars: %q", got)
	}
	long := strings.Repeat("x", 300)
	if got := sanitizeCaller(long); len(got) != 128 {
		t.Fatalf("length = %d, want 128", len(got))
	}
	// The header value lands in the request context via auth.
	_ = legacyTestAgent(t)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(CallerHeader, fmt.Sprintf("  %s  ", "req-1"))
	ctx := withCallerContext(req.Context(), req)
	if got := callerFromContext(ctx); got != "req-1" {
		t.Fatalf("callerFromContext = %q, want req-1", got)
	}
}
