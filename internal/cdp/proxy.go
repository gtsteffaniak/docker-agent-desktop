package cdp

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"
)

// SSRFProxy is dad's in-process HTTP proxy for Chromium renders. It listens
// on loopback only and forwards browser traffic (CONNECT tunnels and
// absolute-form HTTP requests) exclusively to public destinations, dialing
// through GuardedDialContext. It is the layer that makes the render path
// safe against DNS names that resolve private: Chromium gets the proxy in
// its isolated context (with a bypass list that removes the implicit
// loopback bypass), so loopback and private destinations physically arrive
// here and are refused before any socket to them exists. The CDP Fetch
// guard in render.go is the second layer; the nftables egress ruleset is
// the third.
type SSRFProxy struct {
	ln     net.Listener
	server *http.Server
}

// StartSSRFProxy binds the proxy on an ephemeral loopback port. The caller
// owns it for the process lifetime and closes it at shutdown.
func StartSSRFProxy() (*SSRFProxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("cdp: ssrf proxy listen: %w", err)
	}
	p := &SSRFProxy{ln: ln}
	p.server = &http.Server{
		Handler:           http.HandlerFunc(p.handle),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() { _ = p.server.Serve(ln) }()
	return p, nil
}

// Addr returns the proxy's loopback host:port for Chromium's proxyServer.
func (p *SSRFProxy) Addr() string { return p.ln.Addr().String() }

// Close shuts the proxy down.
func (p *SSRFProxy) Close() { _ = p.server.Close() }

// HTTPProxyURL is the proxyServer value for Target.createBrowserContext.
func (p *SSRFProxy) HTTPProxyURL() string { return "http://" + p.Addr() }

func (p *SSRFProxy) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.handleConnect(w, r)
		return
	}
	p.handleAbsoluteForm(w, r)
}

// handleConnect tunnels HTTPS (and wss) traffic. The destination host is
// judged by the dial guard; a blocked destination gets 403 before any
// upstream socket exists.
func (p *SSRFProxy) handleConnect(w http.ResponseWriter, r *http.Request) {
	target := r.Host
	if target == "" {
		target = r.URL.Host
	}
	upstream, err := GuardedDialContext(r.Context(), "tcp", target)
	if err != nil {
		http.Error(w, "blocked by ssrf proxy", http.StatusForbidden)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = upstream.Close()
		http.Error(w, "proxying unsupported", http.StatusInternalServerError)
		return
	}
	client, rw, err := hj.Hijack()
	if err != nil {
		_ = upstream.Close()
		return
	}
	if _, err := io.WriteString(rw, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		_ = client.Close()
		_ = upstream.Close()
		return
	}
	if err := rw.Flush(); err != nil {
		_ = client.Close()
		_ = upstream.Close()
		return
	}
	// Any buffered client bytes past the CONNECT headers belong to the
	// tunnel (TLS ClientHello pipelined early); splice them first.
	if n := rw.Reader.Buffered(); n > 0 {
		buf := make([]byte, n)
		if _, err := rw.Read(buf); err == nil {
			_, _ = upstream.Write(buf)
		}
	}
	splice(client, upstream)
}

// handleAbsoluteForm forwards plain-HTTP proxy requests (absolute-form
// RequestURI). The request is rewritten to origin-form and written to the
// guarded upstream connection; the raw response streams back. Connection:
// close keeps the byte splice unambiguous.
func (p *SSRFProxy) handleAbsoluteForm(w http.ResponseWriter, r *http.Request) {
	u := r.URL
	if u.Scheme != "http" && u.Scheme != "https" {
		http.Error(w, "blocked by ssrf proxy", http.StatusForbidden)
		return
	}
	host := u.Hostname()
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	upstream, err := GuardedDialContext(r.Context(), "tcp", net.JoinHostPort(host, port))
	if err != nil {
		http.Error(w, "blocked by ssrf proxy", http.StatusForbidden)
		return
	}
	defer upstream.Close()

	fwd := r.Clone(r.Context())
	fwd.RequestURI = ""
	fwd.URL = &url.URL{Path: u.Path, RawPath: u.RawPath, RawQuery: u.RawQuery, Fragment: ""}
	fwd.Host = u.Host
	fwd.Header.Set("Connection", "close")
	fwd.Close = true
	if err := fwd.Write(upstream); err != nil {
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "proxying unsupported", http.StatusInternalServerError)
		return
	}
	client, rw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer client.Close()
	// The response is written verbatim; the hijacked writer may hold
	// buffered request bytes that were already consumed, so flush nothing
	// extra — just stream the upstream response.
	_ = rw
	_, _ = io.Copy(client, upstream)
}

// splice copies bytes both ways until either side closes, then closes both.
func splice(client, upstream net.Conn) {
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(upstream, client); done <- struct{}{} }()
	go func() { _, _ = io.Copy(client, upstream); done <- struct{}{} }()
	<-done
	_ = client.Close()
	_ = upstream.Close()
	<-done
}

// ProxyBypassList is the createBrowserContext bypass value: "<-loopback>"
// removes Chromium's implicit loopback bypass so loopback destinations are
// sent to the SSRF proxy (which refuses them) instead of connecting
// directly. The remainder of the default bypass behaviour is irrelevant
// here because every other destination goes through the proxy anyway.
const ProxyBypassList = "<-loopback>"
