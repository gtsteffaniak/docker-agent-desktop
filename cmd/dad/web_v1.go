package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gtsteffaniak/html-web-crawler/fetch"

	"github.com/gtsteffaniak/docker-agent-desktop/internal/cdp"
	"github.com/gtsteffaniak/docker-agent-desktop/internal/concurrency"
)

// Phase 3 web fetch: POST /v1/web/fetch renders/fetches a URL for agent
// consumption without involving the GUI lease in either concurrency mode.
// The pipeline honours the Phase 1b categories end to end:
//
//	category 3 (fetch, queue 2s) → static fetch (15s, SSRF-dialed) →
//	release cat 3 → category 2 (render, queue 10s) → JS render (20s)
//
// with a ~47s overall deadline so a lost client cannot pin a slot, and
// client cancellation propagating into every phase. Saturation answers are
// the structured dad errors below; a successful upstream response (even a
// 403 challenge page) is a 200 carrying the FetchResult-shaped body.

// Web fetch timeout budget (defaults; queue waits are env-overridable).
const (
	webStaticTimeout  = 15 * time.Second
	webRenderTimeout  = 20 * time.Second
	webOverallTimeout = 47 * time.Second

	webFetchQueueDefault  = 2 * time.Second
	webRenderQueueDefault = 10 * time.Second
)

// webFetchRequest is the POST /v1/web/fetch body.
type webFetchRequest struct {
	URL      string `json:"url" example:"https://example.com"`
	Format   string `json:"format,omitempty" example:"auto"` // auto|markdown|text|html
	Render   string `json:"render,omitempty" example:"auto"` // auto|never|always
	MaxChars int    `json:"max_chars,omitempty" example:"10000"`
}

// webFetchResult is the 200 body: the crawler FetchResult in snake_case.
// blocked_reason is the crawler's value (captcha/auth/waf/rate_limited) or
// a dad extension: "render-busy" (auto mode, render slots full), or
// "render-failed", "js-challenge" (rendered page is a JS interstitial).
type webFetchResult struct {
	FinalURL      string   `json:"final_url"`
	StatusCode    int      `json:"status_code"`
	ContentType   string   `json:"content_type"`
	FetchedAt     string   `json:"fetched_at"`
	ContentHash   string   `json:"content_hash"`
	Title         string   `json:"title"`
	Content       string   `json:"content"`
	Links         []string `json:"links"`
	Truncated     bool     `json:"truncated"`
	RenderedJS    bool     `json:"rendered_js"`
	NeedsJS       bool     `json:"needs_js"`
	BlockedReason string   `json:"blocked_reason"`
	Skipped       bool     `json:"skipped"`
	ContentLength int64    `json:"content_length"`
	Note          string   `json:"note,omitempty"`
}

// webFetchError is the structured dad error body for fetch failures.
// Category is the Phase 1b category number (3 = fetch pool, 2 = render).
type webFetchError struct {
	Category int    `json:"category" example:"3"`
	Error    string `json:"error" example:"http fetch pool full"`
}

// webFetchOutcome is the service-level result the HTTP handler and the MCP
// tool both render: exactly one of Result or Error is set.
type webFetchOutcome struct {
	Result     *webFetchResult
	Status     int // HTTP status when Error is set (499 = client cancelled)
	Category   int
	Error      string
	RetryAfter int // seconds, 0 = no Retry-After header
}

// webJSRenderer adapts cdp.CDPRenderer to the crawler's JSRenderer
// interface. Slot accounting and browser startup live in the endpoint
// pipeline (webFetch), not here.
type webJSRenderer struct {
	r *cdp.CDPRenderer
}

// Render implements fetch.JSRenderer.
func (w webJSRenderer) Render(ctx context.Context, rawURL string, _ fetch.RenderOptions) (*fetch.RenderResult, error) {
	page, err := w.r.Render(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	return &fetch.RenderResult{HTML: page.HTML, FinalURL: page.FinalURL, StatusCode: page.StatusCode}, nil
}

// newGuardedHTTPClient builds the pure-Go fetch client: every dial goes
// through the cdp SSRF guard (resolved-IP check at dial time), and every
// redirect hop re-validates scheme + resolved addresses.
func newGuardedHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext:         cdp.GuardedDialContext,
			TLSHandshakeTimeout: 10 * time.Second,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fetch.ErrTooManyRedirects
			}
			return cdp.ValidatePublicURL(req.Context(), req.URL)
		},
	}
}

// buildWebFetchClients builds the static and render crawler clients over
// one guarded HTTP client. The static client has no renderer (RenderAuto
// returns the static result with NeedsJS intact); the render client is
// only ever called with RenderAlways by the pipeline.
func buildWebFetchClients(httpClient *http.Client, renderer fetch.JSRenderer) (static, render *fetch.Client) {
	base := []fetch.Option{
		fetch.WithHTTPClient(httpClient),
		fetch.WithTimeout(webStaticTimeout),
		fetch.WithCache(0, 0, 0), // no result cache: slot accounting must be real
		fetch.WithIgnoreRobots(true),
		fetch.WithUserAgent("dad-web-fetch/1.0"),
	}
	static = fetch.NewClient(base...)
	render = fetch.NewClient(append(append([]fetch.Option{}, base...), fetch.WithJSRenderer(renderer))...)
	return static, render
}

// parseWebQueueEnv reads the two queue-wait overrides.
func parseWebQueueEnv(getenv func(string) string) (fetchQueue, renderQueue time.Duration, err error) {
	fetchQueue, renderQueue = webFetchQueueDefault, webRenderQueueDefault
	specs := []struct {
		name string
		set  func(time.Duration)
	}{
		{"DAD_WEB_FETCH_QUEUE_MS", func(d time.Duration) { fetchQueue = d }},
		{"DAD_WEB_RENDER_QUEUE_MS", func(d time.Duration) { renderQueue = d }},
	}
	for _, s := range specs {
		raw := strings.TrimSpace(getenv(s.name))
		if raw == "" {
			continue
		}
		ms, perr := strconv.Atoi(raw)
		if perr != nil || ms < 0 || ms > 120_000 {
			return 0, 0, fmt.Errorf("%s=%q: want an integer in [0, 120000]", s.name, raw)
		}
		s.set(time.Duration(ms) * time.Millisecond)
	}
	return fetchQueue, renderQueue, nil
}

// (a *Agent) webFetchQueue returns the category-3 queue wait.
func (a *Agent) webFetchQueue() time.Duration {
	if a.webQueueConfigured {
		return a.webFetchQueueTimeout
	}
	return webFetchQueueDefault
}

// (a *Agent) webRenderQueue returns the category-2 queue wait for renders.
func (a *Agent) webRenderQueue() time.Duration {
	if a.webQueueConfigured {
		return a.webRenderQueueTimeout
	}
	return webRenderQueueDefault
}

// acquireWebSlot takes one slot in cat, waiting at most queue. busy means
// the queue wait ran out while the client is still there (saturation);
// err is the client/parent context error when the caller went away.
func (a *Agent) acquireWebSlot(ctx context.Context, cat concurrency.Category, queue time.Duration, caller string) (release func(), busy bool, err error) {
	if a.conc == nil {
		return func() {}, false, nil
	}
	qctx, cancel := context.WithTimeout(ctx, queue)
	defer cancel()
	rel, aerr := a.conc.Acquire(qctx, cat, caller)
	if aerr == nil {
		return rel, false, nil
	}
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	return nil, true, nil
}

func webErr(status, category int, format string, args ...any) webFetchOutcome {
	return webFetchOutcome{Status: status, Category: category, Error: fmt.Sprintf(format, args...)}
}

// fromFetchResult converts a crawler result to the wire DTO. blockedOverride
// (when non-empty) replaces the crawler's blocked_reason.
func fromFetchResult(res *fetch.FetchResult, blockedOverride string) *webFetchResult {
	blocked := string(res.BlockedReason)
	if blockedOverride != "" {
		blocked = blockedOverride
	}
	links := res.Links
	if links == nil {
		links = []string{}
	}
	return &webFetchResult{
		FinalURL:      res.FinalURL,
		StatusCode:    res.StatusCode,
		ContentType:   res.ContentType,
		FetchedAt:     res.FetchedAt.UTC().Format(time.RFC3339),
		ContentHash:   res.ContentHash,
		Title:         res.Title,
		Content:       res.Content,
		Links:         links,
		Truncated:     res.Truncated,
		RenderedJS:    res.RenderedJS,
		NeedsJS:       res.NeedsJS,
		BlockedReason: blocked,
		Skipped:       res.Skipped,
		ContentLength: res.ContentLength,
		Note:          res.Note,
	}
}

var jsChallengeMarkers = []string{
	"just a moment",
	"checking your browser",
	"enable javascript",
	"javascript is required",
	"please enable javascript",
	"verify you are human",
	"are you a robot",
	"unusual traffic",
}

// isJSChallengePage reports whether a rendered result is still a JS
// interstitial (javascript challenge wall) rather than the target content:
// rendered, unclassified by the crawler, and nearly empty of text with a
// challenge marker in title or content.
func isJSChallengePage(res *fetch.FetchResult) bool {
	if res == nil || !res.RenderedJS || res.BlockedReason != "" {
		return false
	}
	if len(strings.TrimSpace(res.Content)) >= 200 {
		return false
	}
	hay := strings.ToLower(res.Title + "\n" + res.Content)
	for _, m := range jsChallengeMarkers {
		if strings.Contains(hay, m) {
			return true
		}
	}
	return false
}

// webFetch is the shared service behind POST /v1/web/fetch and the
// web_fetch MCP tool. caller is the X-Dad-Caller attribution (required).
func (a *Agent) webFetch(ctx context.Context, caller string, req webFetchRequest) webFetchOutcome {
	start := time.Now()
	out := a.webFetchInner(ctx, caller, req)
	a.auditWebFetch(caller, req, out, time.Since(start))
	return out
}

// auditWebFetch writes the structured audit log line for one fetch.
func (a *Agent) auditWebFetch(caller string, req webFetchRequest, out webFetchOutcome, d time.Duration) {
	attrs := []any{
		"caller", caller,
		"url", req.URL,
		"format", req.Format,
		"render", req.Render,
		"duration_ms", d.Milliseconds(),
	}
	if out.Result != nil {
		attrs = append(attrs,
			"status", http.StatusOK,
			"upstream_status", out.Result.StatusCode,
			"final_url", out.Result.FinalURL,
			"bytes", out.Result.ContentLength,
			"content_bytes", len(out.Result.Content),
			"rendered_js", out.Result.RenderedJS,
			"needs_js", out.Result.NeedsJS,
			"blocked_reason", out.Result.BlockedReason,
		)
	} else {
		attrs = append(attrs, "status", out.Status, "category", out.Category, "error", out.Error)
	}
	a.log.Info("web.fetch", attrs...)
}

func (a *Agent) webFetchInner(ctx context.Context, caller string, req webFetchRequest) webFetchOutcome {
	if caller == "" {
		return webErr(http.StatusBadRequest, 3, "X-Dad-Caller header required")
	}
	rawURL := strings.TrimSpace(req.URL)
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return webErr(http.StatusBadRequest, 3, "invalid url: must be an absolute http(s) URL")
	}
	format, ok := parseWebFormat(req.Format)
	if !ok {
		return webErr(http.StatusBadRequest, 3, "invalid format %q: want auto, markdown, text or html", req.Format)
	}
	renderMode, ok := parseWebRender(req.Render)
	if !ok {
		return webErr(http.StatusBadRequest, 3, "invalid render %q: want auto, never or always", req.Render)
	}
	if req.MaxChars < 0 {
		return webErr(http.StatusBadRequest, 3, "invalid max_chars %d", req.MaxChars)
	}
	maxChars := req.MaxChars
	if maxChars == 0 {
		maxChars = 10_000
	}
	if maxChars > 1_000_000 {
		maxChars = 1_000_000
	}
	if a.webStaticClient == nil {
		return webErr(http.StatusServiceUnavailable, 3, "web fetch not configured")
	}

	ctx, cancel := context.WithTimeout(ctx, webOverallTimeout)
	defer cancel()

	// Category 3: fetch pool. Always enforced for this endpoint (both
	// concurrency modes); queue 2s by default.
	releaseFetch, busy, serr := a.acquireWebSlot(ctx, concurrency.CatFetch, a.webFetchQueue(), caller)
	if serr != nil {
		return webErr(499, 3, "client cancelled")
	}
	if busy {
		out := webErr(http.StatusTooManyRequests, 3, "http fetch pool full")
		out.RetryAfter = retryAfterSeconds(a.webFetchQueue())
		return out
	}
	fetchReleased := false
	releaseFetchNow := func() {
		if !fetchReleased {
			fetchReleased = true
			releaseFetch()
		}
	}
	defer releaseFetchNow()

	common := fetch.FetchOptions{Format: format, MaxChars: maxChars, IgnoreRobots: true}

	var staticRes *fetch.FetchResult
	if renderMode != fetch.RenderAlways {
		sctx, scancel := context.WithTimeout(ctx, webStaticTimeout)
		res, ferr := a.webStaticClient.Fetch(sctx, rawURL, common)
		timedOut := errors.Is(sctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
		scancel()
		if res == nil {
			releaseFetchNow()
			return a.mapStaticError(ctx, ferr, timedOut || isTimeoutErr(ferr))
		}
		// A result with an accompanying error (upstream HTTP status, body
		// read hiccup) still proceeds: the result is the product.
		staticRes = res
		if renderMode == fetch.RenderNever || !res.NeedsJS {
			releaseFetchNow()
			return webFetchOutcome{Result: fromFetchResult(res, "")}
		}
	}

	// Render phase: release the fetch slot first, then queue for a render
	// slot (category 2, shared with the visible page's accounting).
	targetURL := rawURL
	if staticRes != nil && staticRes.FinalURL != "" {
		targetURL = staticRes.FinalURL
	}
	releaseFetchNow()

	if err := a.ensureWebBrowser(ctx); err != nil {
		if ctx.Err() != nil {
			return webErr(499, 2, "client cancelled")
		}
		if concurrency.IsSaturated(err) {
			return a.renderBusyOutcome(renderMode, staticRes)
		}
		return a.renderFailedOutcome(renderMode, staticRes, fmt.Errorf("browser unavailable: %v", err))
	}
	releaseRender, busy, rerr := a.acquireWebSlot(ctx, concurrency.CatBrowser, a.webRenderQueue(), caller)
	if rerr != nil {
		return webErr(499, 2, "client cancelled")
	}
	if busy {
		return a.renderBusyOutcome(renderMode, staticRes)
	}
	defer releaseRender()

	rctx, rcancel := context.WithTimeout(ctx, webRenderTimeout)
	renderOpts := common
	renderOpts.Render = fetch.RenderAlways
	res, rferr := a.webRenderClient.Fetch(rctx, targetURL, renderOpts)
	timeout := (rctx.Err() != nil || isTimeoutErr(rferr)) && ctx.Err() == nil
	rcancel()
	if res == nil {
		if errors.Is(rferr, fetch.ErrSSRFBlocked) || errors.Is(rferr, cdp.ErrBlockedDestination) || errors.Is(rferr, cdp.ErrRenderBlocked) {
			return webErr(http.StatusForbidden, 2, "blocked non-public destination")
		}
		if timeout {
			if renderMode == fetch.RenderAlways {
				return webErr(http.StatusGatewayTimeout, 2, "render timed out")
			}
			return a.renderFailedOutcome(renderMode, staticRes, fmt.Errorf("render timed out"))
		}
		if ctx.Err() != nil {
			return webErr(499, 2, "client cancelled")
		}
		return a.renderFailedOutcome(renderMode, staticRes, rferr)
	}
	override := ""
	if isJSChallengePage(res) {
		override = "js-challenge"
	}
	return webFetchOutcome{Result: fromFetchResult(res, override)}
}

// renderBusyOutcome maps a full render pool: render=always is a 503;
// render=auto falls back to the static result flagged render-busy.
func (a *Agent) renderBusyOutcome(mode fetch.RenderMode, staticRes *fetch.FetchResult) webFetchOutcome {
	if mode == fetch.RenderAlways || staticRes == nil {
		return webErr(http.StatusServiceUnavailable, 2, "render slots busy")
	}
	return webFetchOutcome{Result: fromFetchResult(staticRes, "render-busy")}
}

// renderFailedOutcome maps a failed render: always → 502; auto → the static
// result flagged render-failed with the cause in the note.
func (a *Agent) renderFailedOutcome(mode fetch.RenderMode, staticRes *fetch.FetchResult, cause error) webFetchOutcome {
	if mode == fetch.RenderAlways || staticRes == nil {
		return webErr(http.StatusBadGateway, 2, "render failed: %v", cause)
	}
	dto := fromFetchResult(staticRes, "render-failed")
	dto.Note = strings.TrimSpace(dto.Note + " render failed: " + cause.Error())
	return webFetchOutcome{Result: dto}
}

// isTimeoutErr reports whether err is a network timeout.
func isTimeoutErr(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// mapStaticError converts a nil-result static fetch failure into the dad
// error contract. timedOut is the phase-deadline verdict from the caller
// (client.Timeout errors do not always wrap DeadlineExceeded).
func (a *Agent) mapStaticError(ctx context.Context, ferr error, timedOut bool) webFetchOutcome {
	switch {
	case ctx.Err() != nil:
		return webErr(499, 3, "client cancelled")
	case errors.Is(ferr, fetch.ErrSSRFBlocked) || errors.Is(ferr, cdp.ErrBlockedDestination):
		return webErr(http.StatusForbidden, 3, "blocked non-public destination")
	case errors.Is(ferr, fetch.ErrInvalidURL):
		return webErr(http.StatusBadRequest, 3, "invalid url")
	case timedOut:
		return webErr(http.StatusGatewayTimeout, 3, "static fetch timed out")
	default:
		return webErr(http.StatusBadGateway, 3, "static fetch failed: %v", ferr)
	}
}

// ensureWebBrowser starts (or joins) the Chromium supervisor so renders
// have a debugging endpoint. It is a field seam for tests.
func (a *Agent) ensureWebBrowser(ctx context.Context) error {
	if a.webEnsureBrowserFunc != nil {
		return a.webEnsureBrowserFunc(ctx)
	}
	_, err := a.ensureBrowser(ctx)
	return err
}

func parseWebFormat(raw string) (fetch.OutputFormat, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto", "markdown":
		return fetch.FormatMarkdown, true
	case "text":
		return fetch.FormatText, true
	case "html":
		return fetch.FormatHTML, true
	}
	return "", false
}

func parseWebRender(raw string) (fetch.RenderMode, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "auto":
		return fetch.RenderAuto, true
	case "never":
		return fetch.RenderNever, true
	case "always":
		return fetch.RenderAlways, true
	}
	return 0, false
}

func retryAfterSeconds(d time.Duration) int {
	s := int(d.Seconds())
	if time.Duration(s)*time.Second < d {
		s++
	}
	if s < 1 {
		s = 1
	}
	return s
}

// handleWebFetch serves POST /v1/web/fetch. It is deliberately not
// lease-gated: auth (token) and caller attribution are required, the fetch
// and render limiters bound the work, in both concurrency modes.
// @Summary Fetch a web page (static, optionally JS-rendered)
// @Description Fetches a URL over pure-Go HTTP with SSRF-guarded dialing; escalates to an isolated Chromium context when the page needs JavaScript (render=auto) or on request (render=always). Lease-free in both concurrency modes; requires X-Dad-Token and X-Dad-Caller. Bounded by the category-3 fetch pool (429) and category-2 render pool (503 for render=always, blocked_reason=render-busy for render=auto).
// @Tags v1
// @Accept json
// @Produce json
// @Param X-Dad-Token header string false "Agent token (or the dad_token cookie)"
// @Param X-Dad-Caller header string true "Caller attribution id (required)"
// @Param body body webFetchRequest true "URL, format, render mode and size budget"
// @Success 200 {object} webFetchResult "Fetch result (also for upstream 4xx/challenge pages)"
// @Failure 400 {object} webFetchError "Missing caller, invalid URL/format/render/max_chars"
// @Failure 401 {string} string "Missing or wrong token"
// @Failure 403 {object} webFetchError "Blocked non-public destination"
// @Failure 429 {object} webFetchError "Fetch pool full (category 3); Retry-After set"
// @Failure 499 {object} webFetchError "Client cancelled"
// @Failure 502 {object} webFetchError "Static fetch or render failed"
// @Failure 503 {object} webFetchError "Render slots busy (category 2, render=always)"
// @Failure 504 {object} webFetchError "Static fetch or render timed out"
// @Security ApiKeyAuth
// @Router /v1/web/fetch [post]
func (a *Agent) handleWebFetch(w http.ResponseWriter, r *http.Request) {
	var req webFetchRequest
	if !decodeJSON(w, r, 16<<10, &req) {
		return
	}
	out := a.webFetch(r.Context(), callerFromContext(r.Context()), req)
	writeWebFetchOutcome(w, out)
}

// writeWebFetchOutcome renders a webFetchOutcome as the HTTP response.
func writeWebFetchOutcome(w http.ResponseWriter, out webFetchOutcome) {
	if out.Result != nil {
		writeJSON(w, out.Result)
		return
	}
	if out.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(out.RetryAfter))
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(out.Status)
	_ = json.NewEncoder(w).Encode(webFetchError{Category: out.Category, Error: out.Error})
}

// registerWebV1Routes mounts the web fetch endpoint. No lease in either
// mode: the category limiters are the gate (see webFetchInner).
func (a *Agent) registerWebV1Routes(mux *http.ServeMux, auth func(http.HandlerFunc) http.HandlerFunc) {
	a.handle(mux, "POST /v1/web/fetch", auth(a.handleWebFetch))
}
