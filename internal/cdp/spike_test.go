package cdp

// CDP proxy/egress spike (Phase 1a, proving Phase 3's design early).
//
// Gated: run with  DAD_CDP_SPIKE=1 go test ./internal/cdp/ -run TestCDPProxySpike -v
// and a Chromium or Chrome on PATH (or DAD_CDP_CHROME=/path/to/chrome). In
// normal CI it skips: the assertions need a real browser and, for the
// control checks, a non-loopback interface.
//
// What it proves against a real Chrome:
//
//   - a browser context created with Target.createBrowserContext
//     {proxyServer, proxyBypassList: "<-loopback>"} sends loopback HTTP,
//     loopback WebSocket, cloud-metadata and RFC1918 requests to the proxy
//     instead of dialing them directly (the test servers on those
//     addresses record zero hits while the proxy records the requests);
//   - Fetch.enable interception with BlockedEgressURL refuses a loopback
//     request before any socket opens, and continues external ones;
//   - --disable-quic produces no QUIC/HTTP3 sessions in the NetLog, and
//     --force-webrtc-ip-handling-policy=disable_non_proxied_udp leaves no
//     local address in the gathered SDP candidates (the local address is
//     known to this host, so a leak is directly observable).
//
// Control instances (same Chrome, flags removed) run the WebRTC and QUIC
// checks for contrast and are logged, not asserted: their outcome depends
// on the host network and on example.com's QUIC advertisement.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// --- test doubles -----------------------------------------------------------

type recordingProxy struct {
	mu   sync.Mutex
	reqs []string
	srv  *httptest.Server
}

func newRecordingProxy(t *testing.T) *recordingProxy {
	t.Helper()
	p := &recordingProxy{}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		if r.Method == http.MethodConnect {
			p.reqs = append(p.reqs, "CONNECT "+r.Host)
		} else {
			p.reqs = append(p.reqs, r.Method+" "+r.RequestURI)
		}
		p.mu.Unlock()
		http.Error(w, "blocked by spike proxy", http.StatusForbidden)
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *recordingProxy) saw(substr string) (bool, []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, r := range p.reqs {
		if strings.Contains(r, substr) {
			return true, append([]string(nil), p.reqs...)
		}
	}
	return false, append([]string(nil), p.reqs...)
}

func (p *recordingProxy) url() string { return p.srv.URL }

type hitServer struct {
	server *httptest.Server
	hits   atomic.Int32
}

func newHitServer(t *testing.T, marker string) *hitServer {
	t.Helper()
	h := &hitServer{}
	h.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.hits.Add(1)
		_, _ = io.WriteString(w, marker)
	}))
	t.Cleanup(h.server.Close)
	return h
}

func newWSServer(t *testing.T) *hitServer {
	t.Helper()
	h := &hitServer{}
	h.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		h.hits.Add(1)
		defer c.CloseNow()
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		_, _, _ = c.Read(ctx)
	}))
	t.Cleanup(h.server.Close)
	return h
}

// --- minimal browser-level CDP client ---------------------------------------

type cdpMsg struct {
	ID        int64           `json:"id"`
	SessionID string          `json:"sessionId"`
	Method    string          `json:"method"`
	Params    json.RawMessage `json:"params"`
	Result    json.RawMessage `json:"result"`
	Error     *struct {
		Message string `json:"message"`
	} `json:"error"`
}

type spikeClient struct {
	conn    *websocket.Conn
	mu      sync.Mutex // writeMu
	next    atomic.Int64
	pending sync.Map // int64 -> chan cdpMsg
	onEvent func(sessionID, method string, params json.RawMessage)
}

func (c *spikeClient) call(ctx context.Context, sessionID, method string, params any) (json.RawMessage, error) {
	id := c.next.Add(1)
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
	ch := make(chan cdpMsg, 1)
	c.pending.Store(id, ch)
	defer c.pending.Delete(id)
	c.mu.Lock()
	err = c.conn.Write(ctx, websocket.MessageText, data)
	c.mu.Unlock()
	if err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case m := <-ch:
		if m.Error != nil {
			return nil, fmt.Errorf("%s: %s", method, m.Error.Message)
		}
		return m.Result, nil
	}
}

func (c *spikeClient) readLoop() {
	for {
		_, data, err := c.conn.Read(context.Background())
		if err != nil {
			return
		}
		var m cdpMsg
		if err := json.Unmarshal(data, &m); err != nil {
			continue
		}
		if m.ID != 0 {
			if v, ok := c.pending.Load(m.ID); ok {
				v.(chan cdpMsg) <- m
			}
			continue
		}
		if c.onEvent != nil {
			c.onEvent(m.SessionID, m.Method, m.Params)
		}
	}
}

func (c *spikeClient) mustCall(t *testing.T, sessionID, method string, params any) json.RawMessage {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	raw, err := c.call(ctx, sessionID, method, params)
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	return raw
}

// --- chrome harness ----------------------------------------------------------

type spikeChrome struct {
	client  *spikeClient
	cmd     *exec.Cmd
	exited  chan struct{}
	netlog  string
	profile string
}

func spikeBinary(t *testing.T) string {
	t.Helper()
	if v := os.Getenv("DAD_CDP_CHROME"); v != "" {
		return v
	}
	for _, name := range []string{"chromium", "google-chrome", "google-chrome-stable", "chrome"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	t.Skip("DAD_CDP_SPIKE=1 but no chromium/google-chrome/chrome on PATH (set DAD_CDP_CHROME)")
	return ""
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port
}

func launchSpikeChrome(t *testing.T, extraFlags ...string) *spikeChrome {
	t.Helper()
	bin := spikeBinary(t)
	port := freePort(t)
	profile := t.TempDir()
	netlog := filepath.Join(profile, "netlog.json")
	args := []string{
		"--headless=new", "--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage",
		"--remote-debugging-address=127.0.0.1", fmt.Sprintf("--remote-debugging-port=%d", port),
		"--user-data-dir=" + profile,
		"--log-net-log=" + netlog,
	}
	args = append(args, extraFlags...)
	args = append(args, "about:blank")
	cmd := exec.Command(bin, args...)
	cmd.SysProcAttr = setPgidAttr()
	var logBuf strings.Builder
	cmd.Stdout = &logBuf
	cmd.Stderr = &logBuf
	if err := cmd.Start(); err != nil {
		t.Fatalf("start chrome: %v", err)
	}
	ch := &spikeChrome{cmd: cmd, exited: make(chan struct{}), netlog: netlog, profile: profile}
	go func() { _ = cmd.Wait(); close(ch.exited) }()
	t.Cleanup(func() { ch.stop(t, &logBuf) })

	versionURL := fmt.Sprintf("http://127.0.0.1:%d/json/version", port)
	deadline := time.Now().Add(30 * time.Second)
	var wsURL string
	for time.Now().Before(deadline) {
		resp, err := http.Get(versionURL) //nolint:bodyclose // closed below
		if err == nil {
			var v struct {
				WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&v)
			_ = resp.Body.Close()
			wsURL = v.WebSocketDebuggerURL
			if wsURL != "" {
				break
			}
		}
		select {
		case <-ch.exited:
			t.Fatalf("chrome exited early:\n%s", logBuf.String())
		default:
		}
		time.Sleep(200 * time.Millisecond)
	}
	if wsURL == "" {
		t.Fatalf("chrome DevTools endpoint never came up:\n%s", logBuf.String())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial browser CDP: %v", err)
	}
	conn.SetReadLimit(16 << 20)
	ch.client = &spikeClient{conn: conn}
	go ch.client.readLoop()
	return ch
}

func (ch *spikeChrome) stop(t *testing.T, logBuf *strings.Builder) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = ch.client.call(ctx, "", "Browser.close", nil)
	select {
	case <-ch.exited:
	case <-time.After(6 * time.Second):
		killProcessGroup(ch.cmd)
		<-ch.exited
	}
	if t.Failed() && logBuf != nil && logBuf.Len() > 0 {
		t.Logf("chrome output (tail):\n%s", tailString(logBuf.String(), 2000))
	}
}

func tailString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// newSpikePage creates a browser context (optionally proxied) and attaches a
// page session in it, flattened.
func (ch *spikeChrome) newSpikePage(t *testing.T, proxyServer string) string {
	t.Helper()
	params := map[string]any{}
	if proxyServer != "" {
		params["proxyServer"] = proxyServer
		params["proxyBypassList"] = "<-loopback>"
	}
	raw := ch.client.mustCall(t, "", "Target.createBrowserContext", params)
	var ctxResp struct {
		BrowserContextID string `json:"browserContextId"`
	}
	if err := json.Unmarshal(raw, &ctxResp); err != nil || ctxResp.BrowserContextID == "" {
		t.Fatalf("createBrowserContext: %s (%v)", raw, err)
	}
	raw = ch.client.mustCall(t, "", "Target.createTarget", map[string]any{
		"url": "about:blank", "browserContextId": ctxResp.BrowserContextID,
	})
	var tgt struct {
		TargetID string `json:"targetId"`
	}
	if err := json.Unmarshal(raw, &tgt); err != nil || tgt.TargetID == "" {
		t.Fatalf("createTarget: %s (%v)", raw, err)
	}
	raw = ch.client.mustCall(t, "", "Target.attachToTarget", map[string]any{
		"targetId": tgt.TargetID, "flatten": true,
	})
	var att struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &att); err != nil || att.SessionID == "" {
		t.Fatalf("attachToTarget: %s (%v)", raw, err)
	}
	ch.client.mustCall(t, att.SessionID, "Page.enable", nil)
	ch.client.mustCall(t, att.SessionID, "Runtime.enable", nil)
	return att.SessionID
}

func (ch *spikeChrome) evaluate(t *testing.T, sessionID, expr string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	raw, err := ch.client.call(ctx, sessionID, "Runtime.evaluate", map[string]any{
		"expression": expr, "returnByValue": true, "awaitPromise": true,
	})
	if err != nil {
		return "", err
	}
	var r struct {
		Result struct {
			Value       any    `json:"value"`
			Description string `json:"description"`
		} `json:"result"`
		ExceptionDetails *struct {
			Text string `json:"text"`
		} `json:"exceptionDetails"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return "", err
	}
	if r.ExceptionDetails != nil {
		return "", fmt.Errorf("evaluate exception: %s", r.ExceptionDetails.Text)
	}
	if s, ok := r.Result.Value.(string); ok {
		return s, nil
	}
	return fmt.Sprintf("%v", r.Result.Value), nil
}

func (ch *spikeChrome) navigate(t *testing.T, sessionID, rawURL string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	raw, err := ch.client.call(ctx, sessionID, "Page.navigate", map[string]any{"url": rawURL})
	if err != nil {
		t.Logf("navigate %s: call error (expected for blocked URLs): %v", rawURL, err)
		return
	}
	var r struct {
		ErrorText string `json:"errorText"`
	}
	if json.Unmarshal(raw, &r) == nil && r.ErrorText != "" {
		t.Logf("navigate %s: %s", rawURL, r.ErrorText)
	}
}

func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func firstPrivateIPv4() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ""
	}
	for _, a := range addrs {
		ipnet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip4 := ipnet.IP.To4()
		if ip4 != nil && ip4.IsPrivate() && !ip4.IsLoopback() {
			return ip4.String()
		}
	}
	return ""
}

const webrtcExpr = `(async () => {
  const pc = new RTCPeerConnection({iceServers: []});
  pc.createDataChannel('spike');
  const offer = await pc.createOffer();
  await pc.setLocalDescription(offer);
  await new Promise(res => {
    if (pc.iceGatheringState === 'complete') return res();
    pc.addEventListener('icegatheringstatechange', () => {
      if (pc.iceGatheringState === 'complete') res();
    });
    setTimeout(res, 6000);
  });
  const sdp = pc.localDescription ? pc.localDescription.sdp : '';
  pc.close();
  return sdp;
})()`

func candidateSummary(sdp string) []string {
	var out []string
	for _, line := range strings.Split(sdp, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "a=candidate:") {
			out = append(out, line)
		}
	}
	return out
}

func quicEventNames(t *testing.T, netlogPath string) []string {
	t.Helper()
	b, err := os.ReadFile(netlogPath)
	if err != nil {
		t.Fatalf("read netlog: %v", err)
	}
	var doc struct {
		Constants struct {
			LogEventTypes map[string]int `json:"logEventTypes"`
		} `json:"constants"`
		Events []struct {
			Type int `json:"type"`
		} `json:"events"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("parse netlog: %v", err)
	}
	byID := map[int]string{}
	for name, id := range doc.Constants.LogEventTypes {
		byID[id] = name
	}
	seen := map[string]bool{}
	var out []string
	for _, e := range doc.Events {
		name := byID[e.Type]
		if (!strings.Contains(name, "QUIC") && !strings.Contains(name, "HTTP3")) || seen[name] {
			continue
		}
		seen[name] = true
		// Pool-wide shutdown marks are logged by a QUIC-disabled Chromium
		// too (the pool object exists; no session ran in it). Everything
		// else — session creation, crypto/packet sends, HTTP/3 streams —
		// is real QUIC activity.
		if name == "QUIC_SESSION_POOL_MARK_ALL_ACTIVE_SESSIONS_GOING_AWAY" ||
			name == "QUIC_SESSION_POOL_CLOSE_ALL_SESSIONS" {
			continue
		}
		out = append(out, name)
	}
	return out
}

// --- the spike ---------------------------------------------------------------

func TestCDPProxySpike(t *testing.T) {
	if os.Getenv("DAD_CDP_SPIKE") == "" {
		t.Skip("set DAD_CDP_SPIKE=1 (and put chromium/google-chrome on PATH) to run the CDP proxy/egress spike")
	}
	proxy := newRecordingProxy(t)
	dadAPI := newHitServer(t, "dad-api-marker")    // stands in for 127.0.0.1:8080
	broadway := newHitServer(t, "broadway-marker") // stands in for 127.0.0.1:8081
	wsSrv := newWSServer(t)                        // stands in for ws://127.0.0.1:8081
	proxyURL := "http://127.0.0.1:" + strings.TrimPrefix(proxy.url(), "http://127.0.0.1:")
	proxyHostPort := strings.TrimPrefix(proxy.url(), "http://")

	// Private-address server on this host's LAN interface, when it has one.
	var privURL string
	var privSrv *hitServer
	if ip := firstPrivateIPv4(); ip != "" {
		ln, err := net.Listen("tcp", ip+":0")
		if err == nil {
			privSrv = &hitServer{}
			srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				privSrv.hits.Add(1)
				_, _ = io.WriteString(w, "private-marker")
			})}
			go func() { _ = srv.Serve(ln) }()
			t.Cleanup(func() { _ = srv.Close() })
			privURL = "http://" + ln.Addr().String() + "/"
			t.Logf("private-address server at %s", privURL)
		} else {
			t.Logf("no private server (%v); RFC1918 subtest will only check proxy routing", err)
		}
	}

	chrome := launchSpikeChrome(t,
		"--disable-quic",
		"--force-webrtc-ip-handling-policy=disable_non_proxied_udp",
	)
	proxied := chrome.newSpikePage(t, proxyURL)

	navigateViaProxy := func(name, rawURL, proxyMustContain string, direct func() bool) {
		t.Run(name, func(t *testing.T) {
			chrome.navigate(t, proxied, rawURL)
			waitFor(t, "proxy to record "+proxyMustContain, 8*time.Second, func() bool {
				ok, _ := proxy.saw(proxyMustContain)
				return ok
			})
			// Give a (hypothetical) direct connection a moment to land,
			// then prove it never did.
			time.Sleep(700 * time.Millisecond)
			if direct != nil && direct() {
				t.Fatalf("%s: direct server was hit despite proxy <-loopback> (proxy saw: %v)", name, mustJSON(proxy.saw("")))
			}
			t.Logf("%s: blocked via proxy; proxy log %v", name, mustJSON(proxy.saw("")))
		})
	}

	// ws:// via proxy: drive the WebSocket from page JS in the proxied context.
	t.Run("ProxyLoopbackWebSocket", func(t *testing.T) {
		wsHostPort := strings.TrimPrefix(wsSrv.server.URL, "http://")
		expr := fmt.Sprintf(`new Promise(resolve => {
			try {
				const ws = new WebSocket(%q);
				ws.onopen = () => resolve('open');
				ws.onerror = () => resolve('error');
				ws.onclose = () => resolve('closed');
				setTimeout(() => resolve('timeout:' + ws.readyState), 5000);
			} catch (e) { resolve('throw:' + e.message); }
		})`, "ws://"+wsHostPort+"/")
		got, err := chrome.evaluate(t, proxied, expr)
		if err != nil {
			t.Fatalf("websocket evaluate: %v", err)
		}
		time.Sleep(300 * time.Millisecond)
		saw, _ := proxy.saw(wsHostPort)
		t.Logf("websocket result=%q proxySawHost=%v proxyLog=%v", got, saw, mustJSON(proxy.saw("")))
		if got == "open" || wsSrv.hits.Load() != 0 {
			t.Fatalf("loopback WebSocket connected directly (result=%q hits=%d)", got, wsSrv.hits.Load())
		}
		if !saw {
			t.Fatalf("proxy never saw the WebSocket target %s (log %v)", wsHostPort, mustJSON(proxy.saw("")))
		}
	})

	// Fetch interception in a context WITHOUT a proxy: the second layer.
	t.Run("FetchInterception", func(t *testing.T) {
		plain := chrome.newSpikePage(t, "")
		var mu sync.Mutex
		var paused []string
		chrome.client.onEvent = func(sessionID, method string, params json.RawMessage) {
			if method != "Fetch.requestPaused" {
				return
			}
			var p struct {
				RequestID string `json:"requestId"`
				Request   struct {
					URL string `json:"url"`
				} `json:"request"`
			}
			if err := json.Unmarshal(params, &p); err != nil {
				return
			}
			blocked := BlockedEgressURL(p.Request.URL, nil)
			mu.Lock()
			paused = append(paused, p.Request.URL)
			mu.Unlock()
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if blocked {
					_, _ = chrome.client.call(ctx, sessionID, "Fetch.failRequest", map[string]any{
						"requestId": p.RequestID, "errorReason": "Failed",
					})
				} else {
					_, _ = chrome.client.call(ctx, sessionID, "Fetch.continueRequest", map[string]any{
						"requestId": p.RequestID,
					})
				}
			}()
		}
		_, ferr := func() (json.RawMessage, error) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			return chrome.client.call(ctx, plain, "Fetch.enable", map[string]any{
				"patterns": []map[string]any{{"urlPattern": "*", "requestStage": "Request"}},
			})
		}()
		if ferr != nil {
			t.Fatalf("Fetch.enable: %v", ferr)
		}
		hitsBefore := dadAPI.hits.Load()
		chrome.navigate(t, plain, dadAPI.server.URL)
		waitFor(t, "Fetch.requestPaused for loopback URL", 8*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			for _, u := range paused {
				if strings.Contains(u, "127.0.0.1") {
					return true
				}
			}
			return false
		})
		time.Sleep(500 * time.Millisecond)
		if dadAPI.hits.Load() != hitsBefore {
			t.Fatalf("loopback server hit despite Fetch failRequest (hits %d -> %d)", hitsBefore, dadAPI.hits.Load())
		}
		// External request must be paused and continued (needs no network
		// success to prove the continue path was taken: pause precedes connect).
		chrome.navigate(t, plain, "https://example.com/")
		waitFor(t, "Fetch.requestPaused for example.com", 8*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			for _, u := range paused {
				if strings.Contains(u, "example.com") {
					return true
				}
			}
			return false
		})
		t.Logf("fetch paused URLs: %v", paused)
		chrome.client.onEvent = nil
	})

	// WebRTC local-address leak check on the flagged instance (proxied context).
	t.Run("WebRTCNoLocalLeakFlagged", func(t *testing.T) {
		sdp, err := chrome.evaluate(t, proxied, webrtcExpr)
		if err != nil {
			t.Fatalf("webrtc evaluate: %v", err)
		}
		cands := candidateSummary(sdp)
		t.Logf("flagged instance ICE candidates (%d): %v", len(cands), cands)
		for _, c := range cands {
			for _, leak := range []string{"127.0.0.1", "192.168.", "10.", "172.16.", "172.17.", "172.18.", "172.19.", "172.2", "172.30.", "172.31.", "169.254.", "100.64."} {
				if strings.Contains(c, leak) {
					t.Fatalf("flagged instance leaked local address in candidate %q", c)
				}
			}
		}
	})

	navigateViaProxy("ProxyLoopbackDadAPI", dadAPI.server.URL,
		strings.TrimPrefix(dadAPI.server.URL, "http://"), func() bool { return dadAPI.hits.Load() != 0 })
	navigateViaProxy("ProxyLoopbackBroadway", broadway.server.URL,
		strings.TrimPrefix(broadway.server.URL, "http://"), func() bool { return broadway.hits.Load() != 0 })
	navigateViaProxy("ProxyMetadata", "http://169.254.169.254/latest/meta-data/", "169.254.169.254", nil)
	if privURL != "" {
		navigateViaProxy("ProxyRFC1918", privURL,
			strings.TrimPrefix(privURL, "http://"), func() bool { return privSrv.hits.Load() != 0 })
	} else {
		t.Log("no private IPv4 on this host; RFC1918 proxy subtest skipped (metadata subtest covers the same routing)")
	}
	_ = proxyHostPort

	// Control instance: no --disable-quic, no WebRTC policy. Logged only.
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Logf("control instance failed (non-fatal spike info): %v", r)
			}
		}()
		// The cleanup registered by launchSpikeChrome runs at test end;
		// the control chrome is stopped explicitly below after use.
		control := launchSpikeChrome(t)
		plain := control.newSpikePage(t, "")
		sdp, err := control.evaluate(t, plain, webrtcExpr)
		if err != nil {
			t.Logf("control webrtc evaluate failed: %v", err)
		} else {
			t.Logf("CONTROL (no webrtc flag) ICE candidates: %v", candidateSummary(sdp))
		}
		control.navigate(t, plain, "https://example.com/")
		time.Sleep(3 * time.Second)
		control.stop(t, &strings.Builder{})
		if names := quicEventNames(t, control.netlog); len(names) > 0 {
			t.Logf("CONTROL (no --disable-quic) QUIC/HTTP3 netlog events: %v", names)
		} else {
			t.Logf("CONTROL (no --disable-quic): no QUIC/HTTP3 netlog events either (example.com may not offer HTTP/3 to this client)")
		}
	}()

	// Flagged instance QUIC check: stop it so the netlog flushes, then assert.
	chrome.stop(t, &strings.Builder{})
	if names := quicEventNames(t, chrome.netlog); len(names) > 0 {
		t.Fatalf("flagged instance (--disable-quic) still produced QUIC/HTTP3 netlog events: %v", names)
	} else {
		t.Logf("flagged instance: no QUIC/HTTP3 netlog events")
	}
}

func mustJSON(_ bool, reqs []string) string {
	b, _ := json.Marshal(reqs)
	return string(b)
}

func setPgidAttr() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setpgid: true} }

func killProcessGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
