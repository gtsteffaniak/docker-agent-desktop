package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// ErrRenderBlocked marks a render that was refused by the safety layers
// (SSRF proxy, Fetch guard, or the renderer's own URL validation) rather
// than by a browser failure. Callers map it to a clear client error.
var ErrRenderBlocked = errors.New("cdp: render blocked")

// ErrBrowserUnavailable marks a render that could not reach the Chromium
// debugging endpoint (browser stopped/off, or CDP not answering).
var ErrBrowserUnavailable = errors.New("cdp: browser unavailable")

// RenderedPage is the outcome of one isolated render: the post-JS document
// source plus the final URL and main-document status when observed.
type RenderedPage struct {
	HTML       string
	FinalURL   string
	StatusCode int
}

// CDPRenderer renders pages in isolated Chromium browser contexts owned by
// the visible browser's debugging endpoint. Each Render creates a fresh
// browser context whose traffic goes through dad's SSRF proxy, navigates a
// target inside that context only (never the visible page's context), and
// always disposes the context afterwards — on success, timeout, client
// cancel, and panic alike. The visible profile's cookies and history are
// therefore unreachable from a render, and a render leaves no target
// behind. The zero value is ready to use; the proxy starts lazily.
type CDPRenderer struct {
	// DebugHostPort is the Chromium debugging address (default 127.0.0.1:9222).
	DebugHostPort string

	proxyOnce sync.Once
	proxy     *SSRFProxy
	proxyErr  error
}

// NewCDPRenderer builds a renderer for the given debugging host:port
// (empty means the dad default, 127.0.0.1:9222).
func NewCDPRenderer(debugHostPort string) *CDPRenderer {
	if debugHostPort == "" {
		debugHostPort = "127.0.0.1:9222"
	}
	return &CDPRenderer{DebugHostPort: debugHostPort}
}

// ssrfProxyAddr returns (starting if needed) the SSRF proxy address handed
// to Chromium as the context's proxyServer.
func (r *CDPRenderer) ssrfProxyAddr() (string, error) {
	r.proxyOnce.Do(func() {
		r.proxy, r.proxyErr = StartSSRFProxy()
	})
	if r.proxyErr != nil {
		return "", r.proxyErr
	}
	return r.proxy.HTTPProxyURL(), nil
}

// Render navigates an isolated context to rawURL, waits for load + network
// idle (or ctx expiry), and returns the rendered outerHTML. ctx bounds the
// whole render including navigation; the caller applies the hard timeout.
// The browser context is disposed before Render returns in all paths.
func (r *CDPRenderer) Render(ctx context.Context, rawURL string) (*RenderedPage, error) {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, fmt.Errorf("%w: invalid render url %q", ErrRenderBlocked, rawURL)
	}
	proxyAddr, err := r.ssrfProxyAddr()
	if err != nil {
		return nil, err
	}
	conn, err := r.dialBrowser(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.close()
	return conn.render(ctx, rawURL, proxyAddr)
}

// dialBrowser resolves Chromium's browser-level websocket from
// /json/version and connects.
func (r *CDPRenderer) dialBrowser(ctx context.Context) (*renderConn, error) {
	wsURL, err := r.browserWSURL(ctx)
	if err != nil {
		return nil, err
	}
	ws, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBrowserUnavailable, err)
	}
	ws.SetReadLimit(32 << 20)
	rc := &renderConn{
		ws:      ws,
		pending: map[int64]chan callResult{},
		done:    make(chan struct{}),
	}
	go rc.readLoop()
	return rc, nil
}

// browserWSURL fetches the browser-level debugging websocket URL.
func (r *CDPRenderer) browserWSURL(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+r.DebugHostPort+"/json/version", nil)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrBrowserUnavailable, err)
	}
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DialContext: (&net.Dialer{Timeout: 3 * time.Second}).DialContext}}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrBrowserUnavailable, err)
	}
	defer resp.Body.Close()
	var v struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&v); err != nil || v.WebSocketDebuggerURL == "" {
		return "", fmt.Errorf("%w: bad /json/version response", ErrBrowserUnavailable)
	}
	return v.WebSocketDebuggerURL, nil
}

type callResult struct {
	raw json.RawMessage
	err error
}

type renderEvent struct {
	Method    string
	SessionID string
	Params    json.RawMessage
}

// renderConn is one browser-level CDP connection for a single render. The
// read loop dispatches responses by id and events to the render's handler.
type renderConn struct {
	ws      *websocket.Conn
	nextID  atomic.Int64
	writeMu sync.Mutex

	pendingMu sync.Mutex
	pending   map[int64]chan callResult
	done      chan struct{}
	closeOnce sync.Once

	handlerMu sync.RWMutex
	handler   func(renderEvent)
}

func (c *renderConn) close() {
	c.closeOnce.Do(func() {
		close(c.done)
		_ = c.ws.CloseNow()
	})
}

func (c *renderConn) setHandler(h func(renderEvent)) {
	c.handlerMu.Lock()
	c.handler = h
	c.handlerMu.Unlock()
}

func (c *renderConn) readLoop() {
	for {
		_, data, err := c.ws.Read(context.Background())
		if err != nil {
			c.failPending()
			return
		}
		var msg struct {
			ID        int64           `json:"id"`
			Method    string          `json:"method"`
			SessionID string          `json:"sessionId"`
			Result    json.RawMessage `json:"result"`
			Error     *struct {
				Message string `json:"message"`
			} `json:"error"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(data, &msg); err != nil {
			continue
		}
		if msg.ID != 0 {
			c.pendingMu.Lock()
			ch, ok := c.pending[msg.ID]
			delete(c.pending, msg.ID)
			c.pendingMu.Unlock()
			if !ok {
				continue
			}
			if msg.Error != nil {
				ch <- callResult{err: fmt.Errorf("cdp: %s", msg.Error.Message)}
			} else {
				ch <- callResult{raw: msg.Result}
			}
			continue
		}
		if msg.Method != "" {
			c.handlerMu.RLock()
			h := c.handler
			c.handlerMu.RUnlock()
			if h != nil {
				ev := renderEvent{Method: msg.Method, SessionID: msg.SessionID, Params: msg.Params}
				if strings.HasPrefix(ev.Method, "Fetch.") {
					// The guard answers by issuing its own CDP call and
					// waiting for the response — that response arrives on
					// this read loop, so the handler must not run inline.
					go h(ev)
				} else {
					h(ev)
				}
			}
		}
	}
}

func (c *renderConn) failPending() {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	for id, ch := range c.pending {
		ch <- callResult{err: ErrBrowserUnavailable}
		delete(c.pending, id)
	}
}

// call sends one CDP command (optionally scoped to a target session) and
// waits for its response or ctx expiry.
func (c *renderConn) call(ctx context.Context, sessionID, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	payload := map[string]any{"id": id, "method": method}
	if sessionID != "" {
		payload["sessionId"] = sessionID
	}
	if params != nil {
		payload["params"] = params
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	ch := make(chan callResult, 1)
	c.pendingMu.Lock()
	c.pending[id] = ch
	c.pendingMu.Unlock()
	c.writeMu.Lock()
	err = c.ws.Write(ctx, websocket.MessageText, data)
	c.writeMu.Unlock()
	if err != nil {
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return nil, err
	}
	select {
	case r := <-ch:
		return r.raw, r.err
	case <-ctx.Done():
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return nil, ctx.Err()
	case <-c.done:
		return nil, ErrBrowserUnavailable
	}
}

// netTracker follows Network events for one render: main-document status and
// in-flight request count for the network-idle wait.
type netTracker struct {
	mu       sync.Mutex
	pending  map[string]bool
	status   int
	finalURL string
	loaded   bool
}

func (t *netTracker) onEvent(ev renderEvent) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch ev.Method {
	case "Network.requestWillBeSent":
		var p struct {
			RequestID string `json:"requestId"`
			Type      string `json:"type"`
		}
		if json.Unmarshal(ev.Params, &p) == nil && p.RequestID != "" {
			t.pending[p.RequestID] = true
		}
	case "Network.responseReceived":
		var p struct {
			Type     string `json:"type"`
			Response struct {
				URL    string `json:"url"`
				Status int    `json:"status"`
			} `json:"response"`
		}
		if json.Unmarshal(ev.Params, &p) == nil && p.Type == "Document" {
			t.status = p.Response.Status
			if p.Response.URL != "" {
				t.finalURL = p.Response.URL
			}
		}
	case "Network.loadingFinished", "Network.loadingFailed":
		var p struct {
			RequestID string `json:"requestId"`
		}
		if json.Unmarshal(ev.Params, &p) == nil {
			delete(t.pending, p.RequestID)
		}
	case "Page.loadEventFired":
		t.loaded = true
	}
}

func (t *netTracker) snapshot() (status int, finalURL string, idle bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.status, t.finalURL, t.loaded && len(t.pending) == 0
}

// render runs one isolated render on an established browser connection.
func (c *renderConn) render(ctx context.Context, rawURL, proxyAddr string) (*RenderedPage, error) {
	// Browser context: the isolation boundary. Its proxy routes every
	// packet through the SSRF proxy, loopback included.
	raw, err := c.call(ctx, "", "Target.createBrowserContext", map[string]any{
		"proxyServer":     proxyAddr,
		"proxyBypassList": ProxyBypassList,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: createBrowserContext: %v", ErrBrowserUnavailable, err)
	}
	var ctxRes struct {
		BrowserContextID string `json:"browserContextId"`
	}
	if err := json.Unmarshal(raw, &ctxRes); err != nil || ctxRes.BrowserContextID == "" {
		return nil, fmt.Errorf("%w: createBrowserContext: bad response", ErrBrowserUnavailable)
	}
	browserContextID := ctxRes.BrowserContextID
	// Disposal runs on every return path — success, timeout, cancel, panic.
	// It deliberately uses a fresh context: the render ctx may already be
	// cancelled, and disposal must still land promptly.
	defer func() {
		dctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = c.call(dctx, "", "Target.disposeBrowserContext", map[string]any{"browserContextId": browserContextID})
	}()

	raw, err = c.call(ctx, "", "Target.createTarget", map[string]any{
		"url":              "about:blank",
		"browserContextId": browserContextID,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: createTarget: %v", ErrBrowserUnavailable, err)
	}
	var tgtRes struct {
		TargetID string `json:"targetId"`
	}
	if err := json.Unmarshal(raw, &tgtRes); err != nil || tgtRes.TargetID == "" {
		return nil, fmt.Errorf("%w: createTarget: bad response", ErrBrowserUnavailable)
	}
	targetID := tgtRes.TargetID
	defer func() {
		dctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = c.call(dctx, "", "Target.closeTarget", map[string]any{"targetId": targetID})
	}()

	raw, err = c.call(ctx, "", "Target.attachToTarget", map[string]any{"targetId": targetID, "flatten": true})
	if err != nil {
		return nil, fmt.Errorf("%w: attachToTarget: %v", ErrBrowserUnavailable, err)
	}
	var attRes struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &attRes); err != nil || attRes.SessionID == "" {
		return nil, fmt.Errorf("%w: attachToTarget: bad response", ErrBrowserUnavailable)
	}
	sessionID := attRes.SessionID

	tracker := &netTracker{pending: map[string]bool{}}
	guard := &fetchGuard{conn: c, sessionID: sessionID, tracker: tracker}
	c.setHandler(func(ev renderEvent) {
		if ev.SessionID != sessionID {
			return
		}
		switch {
		case strings.HasPrefix(ev.Method, "Fetch."):
			guard.onFetchEvent(ev)
		default:
			tracker.onEvent(ev)
		}
	})
	defer c.setHandler(nil)

	for _, step := range []struct {
		method string
		params any
	}{
		{"Page.enable", nil},
		{"Runtime.enable", nil},
		{"Network.enable", nil},
		{"Fetch.enable", map[string]any{"patterns": []map[string]any{
			{"urlPattern": "*", "requestStage": "Request"},
		}}},
	} {
		if _, err := c.call(ctx, sessionID, step.method, step.params); err != nil {
			return nil, fmt.Errorf("%w: %s: %v", ErrBrowserUnavailable, step.method, err)
		}
	}

	if _, err := c.call(ctx, sessionID, "Page.navigate", map[string]any{"url": rawURL}); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: navigate: %v", ErrBrowserUnavailable, err)
	}

	// Wait for load + network idle, bounded by ctx (the caller's hard
	// timeout). A blocked main navigation (proxy 403) surfaces as a failed
	// load with no document response; that is reported via the tracker:
	// no status and no final URL after load means nothing rendered.
	if err := waitNetworkIdle(ctx, tracker); err != nil {
		return nil, err
	}

	raw, err = c.call(ctx, sessionID, "Runtime.evaluate", map[string]any{
		"expression":    "document.documentElement ? document.documentElement.outerHTML.slice(0, 8388608) : ''",
		"returnByValue": true,
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: evaluate: %v", ErrBrowserUnavailable, err)
	}
	var evRes struct {
		Result struct {
			Type  string `json:"type"`
			Value string `json:"value"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &evRes); err != nil {
		return nil, fmt.Errorf("%w: evaluate: bad response", ErrBrowserUnavailable)
	}
	status, finalURL, _ := tracker.snapshot()
	if status == 0 {
		// No main-document response was observed: the navigation was
		// refused below the Fetch layer (SSRF proxy) or by the Fetch guard
		// itself, and what remains is Chromium's error page — never present
		// that as a successful render.
		return nil, fmt.Errorf("%w: navigation to %s produced no document (blocked=%v)", ErrRenderBlocked, rawURL, guard.blockedMain())
	}
	if finalURL == "" {
		finalURL = rawURL
	}
	if u, err := url.Parse(finalURL); err == nil && fetchBlockedURL(u) {
		// The navigation ended at a blocked destination (typically a
		// redirect to one): something answered anyway — e.g. the SSRF
		// proxy's own refusal body, rendered as if it were the page.
		// Never present that as a successful render of the target.
		return nil, fmt.Errorf("%w: rendered final URL %s is a blocked destination", ErrRenderBlocked, finalURL)
	}
	return &RenderedPage{HTML: evRes.Result.Value, FinalURL: finalURL, StatusCode: status}, nil
}

// waitNetworkIdle blocks until the page has loaded and no requests are in
// flight for a short quiet window, or ctx expires.
func waitNetworkIdle(ctx context.Context, t *netTracker) error {
	quiet := time.Duration(0)
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		_, _, idle := t.snapshot()
		if idle {
			quiet += 50 * time.Millisecond
			if quiet >= 300*time.Millisecond {
				return nil
			}
		} else {
			quiet = 0
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

// fetchGuard answers Fetch.requestPaused events: it refuses non-network
// schemes (file:, chrome:, devtools:, blob: navigations), destinations the
// egress classifier condemns (loopback names/IPs, private/link-local/CGNAT/
// ULA ranges, metadata host), and Image/Media/Font subresources (bandwidth
// and memory savings; the extracted text does not need them). Everything
// else continues; the SSRF proxy beneath re-judges public names by their
// resolved IPs at dial time, which the URL-only classifier cannot.
type fetchGuard struct {
	conn      *renderConn
	sessionID string
	tracker   *netTracker

	mu          sync.Mutex
	mainBlocked bool
	seenMain    bool
}

func (g *fetchGuard) blockedMain() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.mainBlocked
}

func (g *fetchGuard) onFetchEvent(ev renderEvent) {
	if ev.Method != "Fetch.requestPaused" {
		return
	}
	var p struct {
		RequestID    string `json:"requestId"`
		ResourceType string `json:"resourceType"`
		Request      struct {
			URL string `json:"url"`
		} `json:"request"`
	}
	if json.Unmarshal(ev.Params, &p) != nil || p.RequestID == "" {
		return
	}
	block := false
	u, err := url.Parse(p.Request.URL)
	switch {
	case err != nil:
		block = true
	case isMainResource(p.ResourceType):
		g.mu.Lock()
		first := !g.seenMain
		g.seenMain = true
		g.mu.Unlock()
		if first && fetchBlockedURL(u) {
			g.mu.Lock()
			g.mainBlocked = true
			g.mu.Unlock()
			block = true
		}
	case p.ResourceType == "Image" || p.ResourceType == "Media" || p.ResourceType == "Font":
		block = true
	default:
		if fetchBlockedURL(u) {
			block = true
		}
	}
	// Answer on a detached goroutine with its own short ctx: the handler
	// runs on the read loop, and call() must not block it for long — but
	// it also must not race the render's own shutdown. The write is tiny
	// and the connection close aborts it if the render is already over.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if block {
		_, _ = g.conn.call(ctx, g.sessionID, "Fetch.failRequest", map[string]any{
			"requestId":   p.RequestID,
			"errorReason": "BlockedByClient",
		})
	} else {
		_, _ = g.conn.call(ctx, g.sessionID, "Fetch.continueRequest", map[string]any{"requestId": p.RequestID})
	}
}

func isMainResource(resourceType string) bool {
	return resourceType == "Document"
}

// fetchBlockedURL applies the Fetch-layer policy to one request URL:
// network schemes (http/https/ws/wss) are judged by the egress classifier;
// data/blob/about pass (they cannot open sockets); every other scheme
// (file:, chrome:, devtools:, chrome-extension:, view-source:, ...) is
// refused.
func fetchBlockedURL(u *url.URL) bool {
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "ws", "wss":
		return BlockedEgressURL(u.String(), nil)
	case "data", "blob", "about":
		return false
	}
	return true
}
