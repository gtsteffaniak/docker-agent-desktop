# Security

This page describes the container's egress defences as of Phase 1a, and the
CDP spike that proves the browser layer planned for Phase 3. Configuration
reference: [configuration.md](configuration.md#egress-firewall-dad_egress).

Phase 1b's concurrency split (now the default mode, `DAD_CONCURRENCY=split`) changes who may call
mutating routes concurrently, but not the egress/privilege model: the
nftables ruleset, the root→`bot` privilege drop and `oom_score_adj` child
protection are untouched, and every category still runs unprivileged inside
the same network namespace. The one security-adjacent behaviour change is
deliberate: passive desktop viewing no longer takes the exclusive GUI lease,
so watching the desktop cannot lock out (or be used to lock out) headless
work — real input/control still requires the lease in both modes.

## Egress model (Phase 1a, shipped)

Three layers, each fail-closed or default-deny where it can be:

1. **OS-level nftables (`DAD_EGRESS`)** — installed by the root entrypoint in the
   container network namespace (`table inet dad_egress`, OUTPUT chain), then
   privileges drop to `bot` (uid/gid 1000) via
   `setpriv --reuid=1000 --regid=1000 --clear-groups --inh-caps=-all
   --ambient-caps=-all --no-new-privs`. After the drop, nothing dad spawns can
   flush the rules. `public` (default) drops RFC1918, link-local/metadata,
   CGNAT, multicast/reserved and IPv6 ULA/link-local destinations; `web-only`
   is default-deny except TCP 80/443, resolver DNS and allow-listed CIDRs;
   `open` installs nothing (rootless/Podman escape hatch). If the mode is not
   `open` and root/`CAP_NET_ADMIN`/`nft` is missing or the load fails, the
   container refuses to start — it never silently runs unfiltered.
2. **Child OOM protection** — every spawned child (shell jobs, Chromium, GTK
   apps) gets `+400` (configurable) added to its `oom_score_adj`, best-effort,
   so a runaway child loses the OOM race against `dad` itself. Needs no
   `CAP_SYS_RESOURCE`.
3. **Chromium flags** — `--disable-quic` and
   `--force-webrtc-ip-handling-policy=disable_non_proxied_udp` are now always
   passed, so the browser cannot sidestep TCP egress rules with HTTP/3 UDP or
   leak local addresses through ICE. Trade-off: WebRTC *media* cannot flow
   until a UDP-relaying proxy exists (Phase 3); browsing, screencast and
   input are unaffected.

Loopback is deliberately allowed at the OS layer: dad, Broadway (unauthenticated,
loopback-only) and Chromium CDP all live there, behind dad's token check and
loopback-only binds. That means a compromised page could still *dial*
loopback at the OS layer today — closing that from inside Chromium is exactly
what Phase 3 is for, and the spike below proves the mechanism works before
Phase 3 builds on it.

Residual risks: anyone who can `docker exec -u root` (or run the container
`--privileged`) already controls the container and can flush the rules; the
firewall protects against the *contents* (agent-driven shells, browsing),
not against the operator. `DAD_EGRESS=open` disables layer 1 entirely.

## Browser-layer guard (Phase 3, shipped)

`POST /v1/web/fetch` (and its MCP twin) never lets a URL reach a socket
unguarded. Three layers, each sufficient to refuse private destinations on
its own:

1. **Dial-time IP check (pure-Go and proxy).** Every connection dad opens
   for a fetch — direct HTTP or through the render proxy — resolves the
   hostname and dials only if *every* resolved address is public
   (loopback, RFC1918, link-local incl. `169.254.169.254`, CGNAT, ULA,
   the unspecified addresses `::`/`0.0.0.0` — a connect to either lands
   on loopback, i.e. dad itself — multicast and reserved ranges refused;
   `localhost`/`*.localhost`/`metadata.google.internal` refused by name). The check runs on the addresses actually dialed, so
   DNS rebinding (public answer first, private second) is judged on the
   second answer. Redirect hops re-validate scheme and addresses.
2. **In-process SSRF proxy for renders.** Isolated Chromium contexts are
   created with `proxyServer` pointed at a dad loopback proxy and
   `proxyBypassList: "<-loopback>"` (removing Chromium's implicit loopback
   bypass), so loopback/private destinations physically arrive at the
   proxy and are refused before any upstream socket exists.
3. **CDP Fetch guard.** Inside the render, every request is paused and
   refused when it is a non-network scheme (`file:`, `chrome:`, …), a
   classifier-blocked destination, or an Image/Media/Font subresource.
   Public names resolving private pass this layer (it sees URLs, not
   addresses) and are caught by layer 2 at dial time.

Renders run in fresh browser contexts (`Target.createBrowserContext`) that
are always disposed — success, timeout, client cancel or panic — so they
share nothing with the visible profile (no cookies, no history) and leave
no target behind. The visible page's context is never navigated by a
fetch. `DAD_EGRESS` nftables remains the OS backstop under all of it.

## CDP proxy / loopback spike (Phase 1a verification)

Question: can a browser-level context — `Target.createBrowserContext` with
`proxyServer` + `proxyBypassList: "<-loopback>"`, plus `Fetch.enable`
interception, plus the two Chromium flags above — reliably keep Chromium
away from loopback dad/Broadway, metadata/RFC1918 addresses, QUIC and
WebRTC local-IP leaks?

Method (`DAD_CDP_SPIKE=1 go test ./internal/cdp/ -run TestCDPProxySpike -v`,
Google Chrome 157.0.8103.50 on a Linux host, recording HTTP proxy that
answers everything with 403, test servers on loopback and on the host's
RFC1918 address `172.30.0.2`):

| Check | Result |
|-------|--------|
| `http://127.0.0.1:<dad-port>/` in proxied context | Proxy recorded `GET http://127.0.0.1:<port>/`; target server **0 hits**. Loopback is *not* bypassed with `<-loopback>`. |
| `http://127.0.0.1:<broadway-port>/` | Same: proxy recorded the absolute-form GET (and favicon), server **0 hits**. |
| `ws://127.0.0.1:<broadway-port>/` (JS `WebSocket`) | Proxy recorded `CONNECT 127.0.0.1:<port>`; page got `error`, server **0 hits**. |
| `http://169.254.169.254/latest/meta-data/` | Proxy recorded the GET; navigation failed, nothing dialed directly. |
| `http://172.30.0.2:<port>/` (RFC1918) | Proxy recorded the GET; LAN server **0 hits** (a direct dial would have hit it). |
| `Fetch.enable` (unproxied context) + `BlockedEgressURL` classifier | `Fetch.requestPaused` fired for `http://127.0.0.1:<port>/` → `Fetch.failRequest` → `net::ERR_FAILED`, server hits unchanged. `https://example.com/` also paused and was continued. |
| QUIC/HTTP3 (`--log-net-log`) | Flagged instance: **no QUIC session activity** (only pool-shutdown lifecycle marks). Control instance without `--disable-quic`: full `QUIC_SESSION_CREATED`, crypto/packet sends and `HTTP3_*` streams against example.com. |
| WebRTC local-IP leak (SDP candidates) | Flagged instance: single mDNS host candidate (`<uuid>.local`), **no IP literal** — no loopback/RFC1918 address. Control without the flag: identical shape in Chrome 157 (mDNS obfuscation means SDP carries no literal either way); the flag still matters because it forbids non-proxied UDP flows to that candidate. |

Conclusions for Phase 3 (no surprises found):

- The proxy + `<-loopback>` design works exactly as documented, including
  WebSockets (routed as `CONNECT` through the proxy) — a Phase 3 proxy must
  therefore handle (and refuse) loopback `CONNECT`s, and plain-HTTP
  absolute-form requests.
- `Fetch.enable` is a reliable second layer in the same browser: it sees the
  request before any socket opens, on both the main frame and subresources,
  with the URL classifier in `internal/cdp` (`BlockedEgressURL`) deciding.
- `--disable-quic` is effective (control/flagged NetLog contrast above) and
  pages fall back to TCP. The WebRTC policy flag is accepted and harmless to
  browsing; its visible effect in Chrome 157 is at the flow level, not the
  SDP level, because candidates are mDNS-obfuscated by default.
- Known limit, unchanged by design: a public DNS name resolving to a private
  address cannot be judged from its URL at the Fetch layer. Phase 3 must
  cover that in the proxy (resolve-and-check before connecting), with the
  nftables layer as backstop for non-browser processes.

The nftables ruleset itself was live-verified in an isolated network
namespace (veth peer in a child namespace): `public` blocks LAN/metadata
probes while loopback stays up, `web-only` allows TCP 443 but blocks other
ports, and a `DAD_EGRESS_ALLOW` exception re-opens exactly its CIDR.
