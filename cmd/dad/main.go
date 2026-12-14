// dad serves the web desktop, proxies each GTK app's Broadway display, and streams the browser.
package main

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gtsteffaniak/docker-agent-desktop/internal/apps"
	"github.com/gtsteffaniak/docker-agent-desktop/internal/background"
	"github.com/gtsteffaniak/docker-agent-desktop/internal/broadway"
	"github.com/gtsteffaniak/docker-agent-desktop/internal/cdp"
	"github.com/gtsteffaniak/docker-agent-desktop/internal/concurrency"
	"github.com/gtsteffaniak/docker-agent-desktop/internal/logging"
	"github.com/gtsteffaniak/html-web-crawler/fetch"
)

const cookieName = "dad_token"

// Agent wires Broadway and optional Chromium CDP into the HTTP handlers.
type Agent struct {
	token    string
	log      *slog.Logger
	broadway *broadway.Client
	bg       *background.Spec

	mu  sync.Mutex
	cdp *cdp.Screencast

	// root is the process context. Chromium's supervisor runs under it, not under a request.
	root      context.Context
	browserMu sync.Mutex
	browser   *browserRun // the running Chromium supervisor, nil when none is running
	// lastActivity is the last time a client sent a command or opened the browser window. It drives
	// the idle shutdown in browser_idle.go.
	lastActivity atomic.Int64

	// startedAt is when this agent process started, for uptime in health/session state.
	startedAt time.Time
	// sessions is the single live session lease, if any (see session.go).
	sessions sessionStore
	// events is the in-memory activity log (see events.go).
	events eventLog
	// healthDegraded remembers the last /v1/health status so a transition into
	// degraded is logged once instead of on every poll. It is atomic because
	// concurrent health polls read and flip it.
	healthDegraded atomic.Bool
	// routes records every API route registered by handler, in registration
	// order. The OpenAPI contract test asserts the generated spec covers
	// exactly these routes.
	routes []string
	// mounts records the portal/desktop mounts registered directly on the
	// mux (see portal.go). They are deliberately outside the OpenAPI spec;
	// the route-matrix test accounts for them separately.
	mounts []string
	// concMode and conc are the Phase 1b concurrency split configuration:
	// the mode (split by default; DAD_CONCURRENCY=legacy opts out) and the
	// category limiter manager. conc may be nil on test Agents; helpers
	// treat a zero-value mode as legacy.
	concMode concurrency.Mode
	conc     *concurrency.Manager
	// Web fetch (Phase 3, web_v1.go): the static and render crawler
	// clients, the category queue waits, and the browser-start seam.
	// webQueueConfigured distinguishes "env said 0" from "unset".
	webStaticClient       *fetch.Client
	webRenderClient       *fetch.Client
	webFetchQueueTimeout  time.Duration
	webRenderQueueTimeout time.Duration
	webQueueConfigured    bool
	webEnsureBrowserFunc  func(context.Context) error
}

// Docker Agent Desktop API.
//
// The stable /v1 API: the only agent surface. One session lease gates all
// mutations; reads are open to any authed caller. Auth is the X-Dad-Token
// header (or the dad_token portal cookie as an alternative). /healthz is a
// bare 200 for container liveness and /v1/meta is unauthenticated; everything
// else requires the token.
//
// @title Docker Agent Desktop API
// @version 1
// @description The stable /v1 API of docker-agent-desktop: shell, files, browser, display, apps, sessions, health and the activity log, plus the MCP Streamable HTTP endpoint. There is no unversioned /api surface: it was removed in the initial release, together with the pre-rename auth names, rather than deprecated.
// @license.name Apache-2.0
// @license.url https://www.apache.org/licenses/LICENSE-2.0
// @securityDefinitions.apikey ApiKeyAuth
// @in header
// @name X-Dad-Token
// @description Agent token, set from DAD_TOKEN. The dad_token portal cookie is accepted as an alternative.
func main() {
	// Boot-time egress setup runs as the root entrypoint phase, before any
	// serving and before the privilege drop. See egress.go.
	if len(os.Args) > 1 && os.Args[1] == "egress" {
		if err := runEgressCommand(os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "dad egress:", err)
			os.Exit(1)
		}
		return
	}
	token := tokenFromEnv(os.Getenv)
	if token == "" {
		fmt.Fprintln(os.Stderr, "DAD_TOKEN is required")
		os.Exit(2)
	}
	log, err := logging.New(logging.FromEnv())
	if err != nil {
		fmt.Fprintf(os.Stderr, "logging: %v\n", err)
		os.Exit(2)
	}
	if err := run(token, log); err != nil {
		log.Error("agent stopped", "err", err)
		os.Exit(1)
	}
}

// handler builds the HTTP mux: every API route plus the portal/desktop
// mounts. It is a method (not inline in run) so the OpenAPI contract test
// can build the same mux and read a.routes.
func (a *Agent) handler() *http.ServeMux {
	mux := http.NewServeMux()
	a.handle(mux, "GET /healthz", a.handleHealthz)
	// /v1/health is the real session health check, registered by registerV1 below.
	// /healthz above stays a bare 200: container liveness only.
	a.handle(mux, "GET /v1/meta", a.handleAPIMeta)
	a.registerV1(mux, a.auth)
	a.registerMCP(mux, a.auth)
	a.mountPortal(mux)
	return mux
}

// handleHealthz is the container liveness probe: a bare 200, nothing more.
// @Summary Container liveness
// @Description Bare 200. Container liveness only, not session health: use GET /v1/health for whether the session is actually usable.
// @Tags meta
// @Produce plain
// @Success 200 "Alive"
// @Router /healthz [get]
func (a *Agent) handleHealthz(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }

// handleAPIMeta returns the API version.
// @Summary API version
// @Description Unauthenticated. Returns the API version ("1").
// @Tags meta
// @Produce json
// @Success 200 {object} apiVersionResponse "API version"
// @Router /v1/meta [get]
func (a *Agent) handleAPIMeta(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, apiVersionResponse{APIVersion: "1", Concurrency: a.concurrencyMode().String()})
}

// handle registers one API route and records its pattern, so the OpenAPI
// contract test can assert the generated spec covers exactly the routes the
// server registers. Non-API mounts (portal, desktop, app proxy) use
// mux.HandleFunc directly and are not in the spec.
func (a *Agent) handle(mux *http.ServeMux, pattern string, h http.HandlerFunc) {
	a.routes = append(a.routes, pattern)
	mux.HandleFunc(pattern, h)
}

func run(token string, log *slog.Logger) error {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	host := envOr("BROADWAY_HOST", "127.0.0.1:8081")
	w, _ := strconv.Atoi(envOr("DESKTOP_WIDTH", "1280"))
	h, _ := strconv.Atoi(envOr("DESKTOP_HEIGHT", "800"))
	bg, err := background.Parse(os.Getenv("DAD_BACKGROUND"))
	if err != nil {
		return fmt.Errorf("DAD_BACKGROUND: %w", err)
	}
	concMode, concMgr, err := parseConcurrencyConfig(os.Getenv)
	if err != nil {
		return err
	}
	webFetchQueue, webRenderQueue, err := parseWebQueueEnv(os.Getenv)
	if err != nil {
		return err
	}
	client := broadway.NewClient(broadway.Config{HostPort: host, Width: w, Height: h, Backdrop: bg}, log)
	go func() { _ = client.Run(ctx) }()
	defer client.Close()

	webStatic, webRender := buildWebFetchClients(
		newGuardedHTTPClient(webStaticTimeout),
		webJSRenderer{r: cdp.NewCDPRenderer("127.0.0.1:9222")},
	)
	a := &Agent{
		token: token, log: log, broadway: client, bg: bg, root: ctx, startedAt: time.Now(),
		concMode: concMode, conc: concMgr,
		webStaticClient: webStatic, webRenderClient: webRender,
		webFetchQueueTimeout: webFetchQueue, webRenderQueueTimeout: webRenderQueue, webQueueConfigured: true,
	}
	go a.watchBrowserIdle(ctx)
	go a.maybeStartChromium(ctx)
	go a.autostartApps()
	go a.reapSessions(ctx)

	addr := envOr("DAD_ADDR", "0.0.0.0:8080")
	srv := &http.Server{
		Addr:              addr,
		Handler:           a.logRequests(a.handler()),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdown, c := context.WithTimeout(context.Background(), 3*time.Second)
		defer c()
		_ = srv.Shutdown(shutdown)
	}()
	log.Info("listening", "addr", addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

const (
	tokenHeader = "X-Dad-Token"
)

// tokenFromEnv reads DAD_TOKEN. There are no fallback names: the pre-rename
// COMPUTER_AGENT_TOKEN was removed with the legacy /api routes, not deprecated.
func tokenFromEnv(getenv func(string) string) string {
	return getenv("DAD_TOKEN")
}

// tokenFrom returns the request's token: the X-Dad-Token header, then the
// portal cookie.
func tokenFrom(r *http.Request) string {
	if v := r.Header.Get(tokenHeader); v != "" {
		return v
	}
	if c, err := r.Cookie(cookieName); err == nil {
		return c.Value
	}
	return ""
}

// validToken compares in constant time so timing cannot reveal the token.
func (a *Agent) validToken(got string) bool {
	return got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(a.token)) == 1
}

func (a *Agent) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.validToken(tokenFrom(r)) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		// Carry the optional X-Dad-Caller attribution into the request
		// context so handlers, limiters and MCP tools can name the caller
		// in holder lists and errors.
		next(w, r.WithContext(withCallerContext(r.Context(), r)))
	}
}

// logRequests logs method, path, status and duration. It never logs headers, query strings
// or cookies, so tokens stay out of the log.
func (a *Agent) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		if r.URL.Path == "/healthz" {
			return
		}
		// The browser window polls frames and state, and sends input on every pointer move and key.
		// Keep those high-frequency routes out of the info log.
		attrs := []any{"method", r.Method, "path", r.URL.Path, "status", rec.status}
		// The caller id is attribution metadata, not a secret: log it when
		// present so limiter/lease contention can be traced to its owner.
		if c := sanitizeCaller(r.Header.Get(CallerHeader)); c != "" {
			attrs = append(attrs, "caller", c)
		}
		if quietRoute(r.URL.Path) {
			a.log.Debug("request", attrs...)
			return
		}
		attrs = append(attrs, "duration_ms", time.Since(start).Milliseconds())
		a.log.Info("request", attrs...)
	})
}

// quietRoute reports routes that the browser window calls many times a second.
func quietRoute(path string) bool {
	switch path {
	case "/v1/browser/frame", "/v1/browser/state", "/v1/browser/input", "/v1/browser/stream":
		return true
	}
	return false
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

// WriteHeader records the status code and passes it on.
func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// Hijack keeps WebSocket upgrades working through the recorder.
func (s *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := s.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("response writer does not support hijacking")
	}
	return h.Hijack()
}

// apiVersionResponse is the GET /v1/meta body.
type apiVersionResponse struct {
	APIVersion string `json:"api_version" example:"1"`
	// Concurrency is the DAD_CONCURRENCY mode ("legacy" or "split"). Clients
	// (notably the web desktop) read it to decide whether opening the
	// browser window needs the GUI session lease. Additive: older clients
	// ignore it.
	Concurrency string `json:"concurrency,omitempty" example:"split"`
}

// appStartResponse is the POST /v1/apps/start body.
type appStartResponse struct {
	ID      string `json:"id"`
	Running bool   `json:"running"`
}

// handleBroadwayMeta returns the Broadway display's debug state as raw JSON.
// @Summary Display debug state
// @Description Raw Broadway debug JSON (display size, connection state). Free-form: the shape is Broadway's, not this API's.
// @Tags display
// @Produce json
// @Param X-Dad-Token header string false "Agent token (or the dad_token cookie)"
// @Success 200 {object} map[string]any "Broadway debug state"
// @Failure 401 {string} string "Missing or wrong token"
// @Security ApiKeyAuth
// @Router /v1/display/meta [get]
func (a *Agent) handleBroadwayMeta(w http.ResponseWriter, _ *http.Request) {
	b, _ := a.broadway.MarshalDebug()
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(b)
}

// handleScreenshot returns the current display frame as a PNG. With ?wait=1 it waits up to
// 15 s for a fresh frame first.
// @Summary Display screenshot
// @Description The current display frame as a PNG. With ?wait=1 it waits up to 15 s for a fresh frame first.
// @Tags display
// @Produce png
// @Param X-Dad-Token header string false "Agent token (or the dad_token cookie)"
// @Param wait query string false "Wait for a fresh frame first" Enums(1)
// @Success 200 {file} string "PNG image"
// @Failure 401 {string} string "Missing or wrong token"
// @Failure 500 {string} string "Screenshot failed"
// @Failure 504 {string} string "No frame within the wait"
// @Security ApiKeyAuth
// @Router /v1/display/screenshot [get]
func (a *Agent) handleScreenshot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("wait") == "1" {
		c, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		if err := a.broadway.WaitFrame(c, 100*time.Millisecond); err != nil {
			http.Error(w, "no frame yet: "+err.Error(), http.StatusGatewayTimeout)
			return
		}
	}
	png, err := a.broadway.ScreenshotPNG()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	_, _ = w.Write(png)
}

// appDirs lists the registry directories, system first so user entries override it.
func appDirs() []string {
	def := "/etc/dad/apps.d:" + filepath.Join(envOr("HOME", "/home/bot"), ".config/dad/apps.d")
	return filepath.SplitList(envOr("DAD_APPS_DIRS", def))
}

// loadApps reads the registry on every call so edits apply without a restart.
func (a *Agent) loadApps() []apps.App {
	list, errs := apps.Load(appDirs()...)
	for _, err := range errs {
		a.log.Warn("skipped app entry", "err", err)
	}
	return list
}

// handleAppStart starts one registry app: its Broadway display first, then the app. Starting an
// app that is already running does nothing. The browser has no process to start here; Chromium
// is started by maybeStartChromium.
func (a *Agent) handleAppStart(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	app, ok := apps.Find(a.loadApps(), id)
	if !ok {
		http.Error(w, "unknown app", http.StatusBadRequest)
		return
	}
	if app.Port == 0 {
		writeJSON(w, appStartResponse{ID: id, Running: a.screencast() != nil})
		return
	}
	if err := a.startApp(app); err != nil {
		a.log.Warn("app start failed", "app", id, "err", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, appStartResponse{ID: id, Running: true})
}

// browserMode reads DAD_BROWSER_START. "boot" starts Chromium with the agent. "off" disables the
// browser. Anything else, including unset, starts Chromium the first time the browser window needs
// it, so an idle desktop does not pay for a browser process.
func browserMode() string {
	return envOr("DAD_BROWSER_START", "lazy")
}

// maybeStartChromium starts the Chromium supervisor at boot when DAD_BROWSER_START=boot.
func (a *Agent) maybeStartChromium(ctx context.Context) {
	if browserMode() == "boot" {
		a.touch()
		if err := a.startBrowserLoop(ctx); err != nil {
			a.log.Warn("chromium supervisor not started", "err", err)
		}
	}
}

// startBrowserLoop starts the Chromium supervisor unless one is running. It keeps a screencast
// attached and reattaches if Chromium exits. stopBrowser ends it.
//
// In split mode the supervisor owns one browser-context limiter slot for its
// whole lifetime (the visible page is one of the budgeted contexts; headless
// renders will share the same budget). Acquiring may queue up to the
// category timeout, and saturation is returned as a *concurrency.SaturatedError
// so HTTP handlers can answer 429. Legacy mode takes no slot.
func (a *Agent) startBrowserLoop(ctx context.Context) error {
	a.browserMu.Lock()
	if a.browser != nil {
		a.browserMu.Unlock()
		return nil
	}
	a.browserMu.Unlock()

	var release func()
	if a.splitMode() {
		rel, err := a.acquireCategory(ctx, concurrency.CatBrowser)
		if err != nil {
			return err
		}
		release = rel
	}
	parent := a.root
	if parent == nil {
		parent = ctx
	}
	sctx, cancel := context.WithCancel(parent)

	a.browserMu.Lock()
	if a.browser != nil {
		// Another goroutine started a supervisor while we queued.
		a.browserMu.Unlock()
		cancel()
		if release != nil {
			release()
		}
		return nil
	}
	run := &browserRun{stop: cancel, slotRelease: release}
	a.browser = run
	a.browserMu.Unlock()
	go a.chromiumLoop(sctx, run)
	return nil
}

func (a *Agent) chromiumLoop(ctx context.Context, run *browserRun) {
	if run != nil && run.slotRelease != nil {
		defer run.slotRelease()
	}
	for ctx.Err() == nil {
		if err := a.startChromiumOnce(ctx); err != nil {
			a.log.Warn("chromium not available", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

// ensureBrowser starts Chromium on first use and waits until its screencast is attached.
func (a *Agent) ensureBrowser(ctx context.Context) (*cdp.Screencast, error) {
	if browserMode() == "off" {
		return nil, errors.New("browser is disabled (DAD_BROWSER_START=off)")
	}
	a.touch()
	if sc := a.screencast(); sc != nil {
		return sc, nil
	}
	// Start (or join) the supervisor under the request context: in split
	// mode this is also where the browser-context slot is acquired and
	// attributed to the caller. Saturation surfaces immediately instead of
	// after the 20s start deadline.
	if err := a.startBrowserLoop(ctx); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if sc := a.screencast(); sc != nil {
			return sc, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return nil, errors.New("chromium did not start")
}

// chromiumLaunchArgs are the flags Chromium is started with. --disable-quic
// and the WebRTC policy flag stop the browser from opening direct UDP paths
// (HTTP/3 and ICE) that would bypass both the nftables egress rules for private
// destinations and any future CDP-level proxy: with QUIC off, pages fall
// back to TCP; with disable_non_proxied_udp, ICE can only gather candidates
// through a proxy, so local addresses cannot leak into SDP offers. The
// trade-off is that WebRTC media itself cannot flow until a UDP-relaying
// proxy exists (Phase 3); page loads, screencast and input are unaffected.
func chromiumLaunchArgs() []string {
	return []string{
		"--headless=new", "--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage",
		"--disable-quic",
		"--force-webrtc-ip-handling-policy=disable_non_proxied_udp",
		"--remote-debugging-address=127.0.0.1", "--remote-debugging-port=9222",
		"about:blank",
	}
}

func (a *Agent) startChromiumOnce(ctx context.Context) error {
	args := chromiumLaunchArgs()
	chrome := "chromium"
	if _, err := exec.LookPath(chrome); err != nil {
		chrome = "/usr/bin/chromium"
	}
	cmd := exec.CommandContext(ctx, chrome, args...)
	// Chromium forks renderer and utility processes. Give it its own process group, and kill the
	// whole group when the context ends, so none of them outlive the browser.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	if err := cmd.Start(); err != nil {
		return err
	}
	// Raise the browser process's oom_score_adj so dad wins an OOM race
	// against it. Chromium sets its own per-process-type scores during
	// startup (measured on Debian Chromium 156: browser 0, zygote 0,
	// utility 200, renderer 300), which overwrites this first write, so it
	// is applied again once the screencast attaches below and startup has
	// settled. Renderers keep Chromium's own elevated scores either way.
	a.protectChildOOM(cmd.Process.Pid)
	a.log.Info("chromium started", "pid", cmd.Process.Pid)
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		ws, err := cdp.DiscoverWS(ctx, "127.0.0.1:9222")
		if err == nil {
			sc, err := cdp.Connect(ctx, ws)
			if err == nil {
				a.mu.Lock()
				a.cdp = sc
				a.openHome(ctx, sc)
				a.mu.Unlock()
				a.log.Info("screencast attached")
				// Startup settled (see the note at spawn): re-raise now
				// that Chromium's own score writes are done.
				a.protectChildOOM(cmd.Process.Pid)
				select {
				case <-sc.Done():
				case <-exited:
				case <-ctx.Done():
				}
				a.mu.Lock()
				a.cdp = nil
				a.mu.Unlock()
				_ = sc.Close()
				a.log.Warn("screencast detached")
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-exited:
			return errors.New("chromium exited before CDP was ready")
		case <-time.After(200 * time.Millisecond):
		}
	}
	return errors.New("chromium CDP not ready")
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
