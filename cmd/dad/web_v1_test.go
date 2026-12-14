package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gtsteffaniak/html-web-crawler/fetch"

	"github.com/gtsteffaniak/docker-agent-desktop/internal/cdp"
	"github.com/gtsteffaniak/docker-agent-desktop/internal/concurrency"
)

// fakeWebRenderer is a fetch.JSRenderer returning canned HTML.
type fakeWebRenderer struct {
	html  string
	err   error
	calls int
}

func (f *fakeWebRenderer) Render(_ context.Context, rawURL string, _ fetch.RenderOptions) (*fetch.RenderResult, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return &fetch.RenderResult{HTML: f.html, FinalURL: rawURL, StatusCode: 200}, nil
}

var webArticleHTML = `<!doctype html><html><head><title>Fixture Article</title></head><body><article>` +
	`<h1>Fixture Article</h1>` +
	strings.Repeat("<p>Some substantive paragraph text that readability can extract from this fixture page for the test.</p> ", 8) +
	`</article></body></html>`

const webSPAHTML = `<!doctype html><html><head><title>App</title>` +
	`<script src="/a.js"></script><script>var x=1;</script></head>` +
	`<body><div id="root"></div><noscript>Please enable JavaScript to continue.</noscript></body></html>`

// newWebTestAgent builds an Agent whose crawler clients talk to httptest
// fixtures (private IPs allowed at the lib layer, as in the lib's own
// tests). The production SSRF posture is covered separately with the
// guarded client (TestWebFetchSSRFBlocked).
func newWebTestAgent(t *testing.T, mode concurrency.Mode, cfg concurrency.Config, renderer *fakeWebRenderer) (*Agent, *bytes.Buffer) {
	t.Helper()
	buf := &bytes.Buffer{}
	a := &Agent{
		token:                testToken,
		log:                  slog.New(slog.NewJSONHandler(buf, nil)),
		startedAt:            time.Now(),
		concMode:             mode,
		conc:                 concurrency.NewManager(cfg),
		webEnsureBrowserFunc: func(context.Context) error { return nil },
	}
	common := []fetch.Option{
		fetch.WithAllowPrivateIPs(true),
		fetch.WithCache(0, 0, 0),
		fetch.WithIgnoreRobots(true),
	}
	a.webStaticClient = fetch.NewClient(common...)
	a.webRenderClient = fetch.NewClient(append(append([]fetch.Option{}, common...), fetch.WithJSRenderer(renderer))...)
	return a, buf
}

func webFixtureServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/article", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(webArticleHTML))
	})
	mux.HandleFunc("/spa", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(webSPAHTML))
	})
	mux.HandleFunc("/captcha", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><head><title>Attention Required</title></head><body>` +
			`<div class="cf-turnstile" data-sitekey="x"></div><p>Verify you are human to continue.</p></body></html>`))
	})
	mux.HandleFunc("/auth", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`<html><head><title>Sign in</title></head><body><form action="/login"><input name="u"><input name="p" type="password"></form></body></html>`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func postWebFetch(t *testing.T, srv *httptest.Server, body string, caller string) (int, http.Header, string) {
	t.Helper()
	hdr := map[string]string{}
	if caller != "" {
		hdr["X-Dad-Caller"] = caller
	}
	code, text := doReq(t, srv, http.MethodPost, "/v1/web/fetch", body, hdr)
	return code, nil, text
}

func decodeWebResult(t *testing.T, text string) webFetchResult {
	t.Helper()
	var res webFetchResult
	if err := json.Unmarshal([]byte(text), &res); err != nil {
		t.Fatalf("decode result: %v (%s)", err, text)
	}
	return res
}

func TestWebFetchStaticAndCallerRequired(t *testing.T) {
	fix := webFixtureServer(t)
	a, _ := newWebTestAgent(t, concurrency.ModeLegacy, concurrency.Config{}, &fakeWebRenderer{})
	srv := httptest.NewServer(a.handler())
	defer srv.Close()

	// Missing caller → 400 structured error.
	code, _, body := postWebFetch(t, srv, fmt.Sprintf(`{"url":%q}`, fix.URL+"/article"), "")
	if code != http.StatusBadRequest || !strings.Contains(body, "X-Dad-Caller") {
		t.Fatalf("no caller: %d %s", code, body)
	}

	code, _, body = postWebFetch(t, srv, fmt.Sprintf(`{"url":%q}`, fix.URL+"/article"), "tester-1")
	if code != http.StatusOK {
		t.Fatalf("static fetch: %d %s", code, body)
	}
	res := decodeWebResult(t, body)
	if res.RenderedJS || res.NeedsJS {
		t.Fatalf("static result misclassified: %+v", res)
	}
	if !strings.Contains(res.Content, "substantive paragraph") {
		t.Fatalf("content missing fixture text: %q", res.Content[:min(120, len(res.Content))])
	}
	if res.FinalURL != fix.URL+"/article" || res.ContentHash == "" || res.StatusCode != 200 {
		t.Fatalf("bad result envelope: %+v", res)
	}
	if res.BlockedReason != "" {
		t.Fatalf("blocked_reason = %q, want empty", res.BlockedReason)
	}
}

func TestWebFetchValidation(t *testing.T) {
	fix := webFixtureServer(t)
	a, _ := newWebTestAgent(t, concurrency.ModeLegacy, concurrency.Config{}, &fakeWebRenderer{})
	srv := httptest.NewServer(a.handler())
	defer srv.Close()

	cases := []string{
		`{"url":"file:///etc/passwd"}`,
		`{"url":"ftp://example.com/x"}`,
		`{"url":""}`,
		`{"url":"not a url"}`,
		fmt.Sprintf(`{"url":%q,"format":"pdf"}`, fix.URL+"/article"),
		fmt.Sprintf(`{"url":%q,"render":"sometimes"}`, fix.URL+"/article"),
		fmt.Sprintf(`{"url":%q,"max_chars":-5}`, fix.URL+"/article"),
	}
	for _, body := range cases {
		code, _, text := postWebFetch(t, srv, body, "tester")
		if code != http.StatusBadRequest {
			t.Errorf("body %s: status %d, want 400 (%s)", body, code, text)
		}
	}
}

func TestWebFetchSSRFBlockedProductionClient(t *testing.T) {
	a, _ := newWebTestAgent(t, concurrency.ModeLegacy, concurrency.Config{}, &fakeWebRenderer{})
	// Production posture: guarded dialer, no private allowance.
	renderer := &fakeWebRenderer{html: webArticleHTML}
	a.webStaticClient, a.webRenderClient = buildWebFetchClients(newGuardedHTTPClient(15*time.Second), renderer)
	srv := httptest.NewServer(a.handler())
	defer srv.Close()

	for _, raw := range []string{
		"http://127.0.0.1:8080/",
		"http://127.0.0.1:9222/json/version",
		"http://169.254.169.254/latest/meta-data/",
		"http://[::1]:8080/",
		"http://10.0.0.1/",
		// Unspecified addresses: on Linux a connect to :: or 0.0.0.0 lands
		// on loopback (dad's own API), so they are non-public even though
		// they are neither loopback-range nor "private".
		"http://[::]:1/",
		"http://0.0.0.0:1/",
		"http://[::ffff:0.0.0.0]:1/",
	} {
		code, _, body := postWebFetch(t, srv, fmt.Sprintf(`{"url":%q}`, raw), "tester")
		if code != http.StatusForbidden {
			t.Errorf("%s: status %d, want 403 (%s)", raw, code, body)
		}
		if !strings.Contains(body, `"category":3`) {
			t.Errorf("%s: body missing category 3: %s", raw, body)
		}
	}
	// The render phase refuses them too (403, category 2).
	for _, raw := range []string{"http://[::]:1/", "http://0.0.0.0:1/"} {
		code, _, body := postWebFetch(t, srv, fmt.Sprintf(`{"url":%q,"render":"always"}`, raw), "tester")
		if code != http.StatusForbidden {
			t.Errorf("render %s: status %d, want 403 (%s)", raw, code, body)
		}
		if !strings.Contains(body, `"category":2`) {
			t.Errorf("render %s: body missing category 2: %s", raw, body)
		}
	}
}

func TestGuardedClientRedirectCheck(t *testing.T) {
	hc := newGuardedHTTPClient(15 * time.Second)
	req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1:8080/secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := hc.CheckRedirect(req, []*http.Request{req}); err == nil {
		t.Fatal("redirect to loopback accepted by CheckRedirect")
	}
	pub, _ := http.NewRequest(http.MethodGet, "https://1.1.1.1/x", nil)
	if err := hc.CheckRedirect(pub, []*http.Request{pub}); err != nil {
		t.Fatalf("redirect to public literal rejected: %v", err)
	}
}

func TestWebFetchAutoEscalatesToRender(t *testing.T) {
	fix := webFixtureServer(t)
	renderer := &fakeWebRenderer{html: webArticleHTML}
	a, _ := newWebTestAgent(t, concurrency.ModeLegacy, concurrency.Config{}, renderer)
	srv := httptest.NewServer(a.handler())
	defer srv.Close()

	code, _, body := postWebFetch(t, srv, fmt.Sprintf(`{"url":%q,"render":"auto"}`, fix.URL+"/spa"), "tester")
	if code != http.StatusOK {
		t.Fatalf("auto escalate: %d %s", code, body)
	}
	if renderer.calls != 1 {
		t.Fatalf("renderer calls = %d, want 1", renderer.calls)
	}
	res := decodeWebResult(t, body)
	if !res.RenderedJS || res.NeedsJS {
		t.Fatalf("rendered result misclassified: %+v", res)
	}
	if !strings.Contains(res.Content, "substantive paragraph") {
		t.Fatalf("rendered content wrong: %q", res.Content[:min(120, len(res.Content))])
	}
}

func TestWebFetchRenderNeverSkipsRenderer(t *testing.T) {
	fix := webFixtureServer(t)
	renderer := &fakeWebRenderer{html: webArticleHTML}
	a, _ := newWebTestAgent(t, concurrency.ModeLegacy, concurrency.Config{}, renderer)
	srv := httptest.NewServer(a.handler())
	defer srv.Close()

	code, _, body := postWebFetch(t, srv, fmt.Sprintf(`{"url":%q,"render":"never"}`, fix.URL+"/spa"), "tester")
	if code != http.StatusOK {
		t.Fatalf("render never: %d %s", code, body)
	}
	if renderer.calls != 0 {
		t.Fatalf("renderer called %d times with render=never", renderer.calls)
	}
	res := decodeWebResult(t, body)
	if res.RenderedJS {
		t.Fatalf("render=never reported rendered_js: %+v", res)
	}
}

// TestWebFetchRenderBlockedIs403 pins the mapping for a render the CDP
// renderer refuses as blocked (e.g. a redirect to a private address):
// render=always surfaces it as 403 category 2, not a bare 502.
func TestWebFetchRenderBlockedIs403(t *testing.T) {
	fix := webFixtureServer(t)
	renderer := &fakeWebRenderer{err: fmt.Errorf("%w: rendered final URL http://169.254.169.254/ is a blocked destination", cdp.ErrRenderBlocked)}
	a, _ := newWebTestAgent(t, concurrency.ModeLegacy, concurrency.Config{}, renderer)
	srv := httptest.NewServer(a.handler())
	defer srv.Close()

	code, _, body := postWebFetch(t, srv, fmt.Sprintf(`{"url":%q,"render":"always"}`, fix.URL+"/article"), "tester")
	if code != http.StatusForbidden {
		t.Fatalf("render blocked: %d %s, want 403", code, body)
	}
	if !strings.Contains(body, `"category":2`) {
		t.Fatalf("body missing category 2: %s", body)
	}
}

func TestWebFetchRenderBusyAutoAndAlways(t *testing.T) {
	fix := webFixtureServer(t)
	cfg := concurrency.Config{
		Limits:        concurrency.Limits{Browser: 1},
		QueueTimeouts: map[concurrency.Category]time.Duration{concurrency.CatBrowser: time.Second},
	}
	renderer := &fakeWebRenderer{html: webArticleHTML}
	a, _ := newWebTestAgent(t, concurrency.ModeLegacy, cfg, renderer)
	a.webQueueConfigured = true
	a.webRenderQueueTimeout = 50 * time.Millisecond
	srv := httptest.NewServer(a.handler())
	defer srv.Close()

	rel, err := a.conc.Acquire(context.Background(), concurrency.CatBrowser, "page-holder")
	if err != nil {
		t.Fatal(err)
	}
	defer rel()

	// render=auto + busy → static result with blocked_reason render-busy.
	code, _, body := postWebFetch(t, srv, fmt.Sprintf(`{"url":%q,"render":"auto"}`, fix.URL+"/spa"), "tester")
	if code != http.StatusOK {
		t.Fatalf("auto busy: %d %s", code, body)
	}
	res := decodeWebResult(t, body)
	if res.BlockedReason != "render-busy" || !res.NeedsJS || res.RenderedJS {
		t.Fatalf("auto busy result: %+v", res)
	}

	// render=always + busy → 503 category 2.
	code, _, body = postWebFetch(t, srv, fmt.Sprintf(`{"url":%q,"render":"always"}`, fix.URL+"/spa"), "tester")
	if code != http.StatusServiceUnavailable {
		t.Fatalf("always busy: %d %s, want 503", code, body)
	}
	if !strings.Contains(body, `"category":2`) || !strings.Contains(body, "render slots busy") {
		t.Fatalf("always busy body: %s", body)
	}
	if renderer.calls != 0 {
		t.Fatalf("renderer called while pool busy: %d calls", renderer.calls)
	}
}

func TestWebFetchFetchPoolFull429(t *testing.T) {
	fix := webFixtureServer(t)
	cfg := concurrency.Config{Limits: concurrency.Limits{Fetch: 1}}
	a, _ := newWebTestAgent(t, concurrency.ModeSplit, cfg, &fakeWebRenderer{})
	a.webQueueConfigured = true
	a.webFetchQueueTimeout = 50 * time.Millisecond
	srv := httptest.NewServer(a.handler())
	defer srv.Close()

	rel, err := a.conc.Acquire(context.Background(), concurrency.CatFetch, "holder-x")
	if err != nil {
		t.Fatal(err)
	}
	defer rel()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/web/fetch",
		strings.NewReader(fmt.Sprintf(`{"url":%q}`, fix.URL+"/article")))
	req.Header.Set("X-Dad-Token", testToken)
	req.Header.Set("X-Dad-Caller", "req-y")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("pool full: status %d, want 429", resp.StatusCode)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Fatal("429 missing Retry-After header")
	}
	var e struct {
		Category int    `json:"category"`
		Error    string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&e); err != nil {
		t.Fatal(err)
	}
	if e.Category != 3 || e.Error != "http fetch pool full" {
		t.Fatalf("429 body = %+v", e)
	}
}

func TestWebFetchCaptchaAuthFixtures(t *testing.T) {
	fix := webFixtureServer(t)
	a, _ := newWebTestAgent(t, concurrency.ModeLegacy, concurrency.Config{}, &fakeWebRenderer{})
	srv := httptest.NewServer(a.handler())
	defer srv.Close()

	code, _, body := postWebFetch(t, srv, fmt.Sprintf(`{"url":%q}`, fix.URL+"/captcha"), "tester")
	if code != http.StatusOK {
		t.Fatalf("captcha fixture: %d %s", code, body)
	}
	if res := decodeWebResult(t, body); res.BlockedReason != "captcha" {
		t.Fatalf("captcha blocked_reason = %q: %+v", res.BlockedReason, res)
	}

	code, _, body = postWebFetch(t, srv, fmt.Sprintf(`{"url":%q}`, fix.URL+"/auth"), "tester")
	if code != http.StatusOK {
		t.Fatalf("auth fixture: %d %s", code, body)
	}
	res := decodeWebResult(t, body)
	if res.BlockedReason != "auth" || res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("auth result: %+v", res)
	}
}

func TestWebFetchSplitLeaseHeldStillWorks(t *testing.T) {
	fix := webFixtureServer(t)
	a, _ := newWebTestAgent(t, concurrency.ModeSplit, concurrency.Config{}, &fakeWebRenderer{})
	srv := httptest.NewServer(a.handler())
	defer srv.Close()

	acquire(t, srv, "gui-holder") // GUI lease held by someone else
	code, _, body := postWebFetch(t, srv, fmt.Sprintf(`{"url":%q}`, fix.URL+"/article"), "headless-worker")
	if code != http.StatusOK {
		t.Fatalf("fetch with GUI lease held: %d %s", code, body)
	}
}

func TestWebFetchAuditLog(t *testing.T) {
	fix := webFixtureServer(t)
	a, buf := newWebTestAgent(t, concurrency.ModeLegacy, concurrency.Config{}, &fakeWebRenderer{})
	srv := httptest.NewServer(a.handler())
	defer srv.Close()

	code, _, _ := postWebFetch(t, srv, fmt.Sprintf(`{"url":%q}`, fix.URL+"/article"), "audit-caller")
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	var line map[string]any
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(l), &m) == nil && m["msg"] == "web.fetch" {
			line = m
		}
	}
	if line == nil {
		t.Fatalf("no web.fetch audit line in log:\n%s", buf.String())
	}
	if line["caller"] != "audit-caller" || line["status"] != float64(200) {
		t.Fatalf("audit line attrs: caller=%v status=%v", line["caller"], line["status"])
	}
	if line["url"] != fix.URL+"/article" {
		t.Fatalf("audit url = %v", line["url"])
	}
}

func TestWebFetchMCPToolParity(t *testing.T) {
	fix := webFixtureServer(t)
	a, _ := newWebTestAgent(t, concurrency.ModeLegacy, concurrency.Config{}, &fakeWebRenderer{})
	srv := httptest.NewServer(a.handler())
	defer srv.Close()

	raw, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{"name": "web_fetch", "arguments": map[string]any{"url": fix.URL + "/article"}},
	})
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("X-Dad-Token", testToken)
	req.Header.Set("X-Dad-Caller", "mcp-web")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Result struct {
			StructuredContent webFetchResult `json:"structuredContent"`
			IsError           bool           `json:"isError"`
		} `json:"result"`
		Error any `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.Error != nil || out.Result.IsError {
		t.Fatalf("mcp web_fetch errored: %+v", out)
	}
	if !strings.Contains(out.Result.StructuredContent.Content, "substantive paragraph") {
		t.Fatalf("mcp content: %q", out.Result.StructuredContent.Content[:min(100, len(out.Result.StructuredContent.Content))])
	}
}

func TestIsJSChallengePage(t *testing.T) {
	cases := []struct {
		name string
		res  *fetch.FetchResult
		want bool
	}{
		{"interstitial", &fetch.FetchResult{RenderedJS: true, Title: "Just a moment...", Content: "Checking your browser"}, true},
		{"real content", &fetch.FetchResult{RenderedJS: true, Title: "News", Content: strings.Repeat("word ", 100)}, false},
		{"not rendered", &fetch.FetchResult{RenderedJS: false, Title: "Just a moment...", Content: "Checking"}, false},
		{"already classified", &fetch.FetchResult{RenderedJS: true, BlockedReason: fetch.BlockedCaptcha, Title: "Just a moment..."}, false},
		{"nil", nil, false},
	}
	for _, c := range cases {
		if got := isJSChallengePage(c.res); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestParseWebQueueEnv(t *testing.T) {
	get := func(env map[string]string) func(string) string { return func(k string) string { return env[k] } }
	fq, rq, err := parseWebQueueEnv(get(nil))
	if err != nil || fq != 2*time.Second || rq != 10*time.Second {
		t.Fatalf("defaults: %v %v %v", fq, rq, err)
	}
	fq, rq, err = parseWebQueueEnv(get(map[string]string{"DAD_WEB_FETCH_QUEUE_MS": "250", "DAD_WEB_RENDER_QUEUE_MS": "0"}))
	if err != nil || fq != 250*time.Millisecond || rq != 0 {
		t.Fatalf("explicit: %v %v %v", fq, rq, err)
	}
	if _, _, err := parseWebQueueEnv(get(map[string]string{"DAD_WEB_FETCH_QUEUE_MS": "soon"})); err == nil {
		t.Fatal("invalid value accepted")
	}
	if _, _, err := parseWebQueueEnv(get(map[string]string{"DAD_WEB_RENDER_QUEUE_MS": "-1"})); err == nil {
		t.Fatal("negative value accepted")
	}
}
