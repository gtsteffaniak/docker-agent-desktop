# Roadmap

## Known gaps

- The desktop has no clipboard sharing between apps, and no audio.
- Broadway command parsing for some opcodes (`r`, `R`, `p`, `g`, `u`, `k`) skips fields without checking their widths against the protocol. Verify against GTK's `broadway.js` before relying on them.
- Chromium runs with `--no-sandbox` inside the container. Acceptable for a single-tenant container, but revisit before multi-tenant use.
- Loopback is reachable from Chromium at the OS layer (dad, Broadway and CDP live there). Phase 3 closes it inside the browser: the CDP proxy + `Fetch` interception design is spiked and verified (see [security.md](security.md)); remaining work is wiring the proxy and resolving public names at the proxy before dialing.

## Done

- Stable `/v1` API for apps, files, shell, browser and display input, with a session lease, real session health, and an activity log (see [api.md](api.md) and [sessions.md](sessions.md)).
- App quit: `POST /v1/apps/stop` (SIGTERM, 5 s grace, SIGKILL) and `POST /v1/browser/stop`.
- Broader input: right/middle click, drag, scroll and key combinations on the display; selector-based click/type/select/scroll/key in the browser.
- MCP server wrapping the same surface at `POST /mcp` (see [mcp.md](mcp.md)).
- Playwright on the live browser: `dad-playwright` attaches over CDP to drive, record (codegen script + trace) and replay (see [playwright.md](playwright.md)).

## Done (Phase 1a)

- OS-level fail-closed egress (`DAD_EGRESS` nftables modes + `DAD_EGRESS_ALLOW`), root entrypoint with `setpriv` privilege drop to `bot`, child `oom_score_adj` protection, hardened `docker-compose.example.yml`, and the CDP proxy/loopback spike. See [security.md](security.md).

## Done (Phase 1b)

- Concurrency split behind `DAD_CONCURRENCY=split` (legacy lease behaviour remains the default): browser/file/shell categories are limiter-bounded and lease-free, the GUI lease gates only display input and app start/stop, passive desktop viewing takes no lease, `X-Dad-Caller` attribution throughout, `GET /v1/concurrency` status, and a route-matrix contract test pinning every route's category. The web-fetch limiter (`DAD_FETCH_MAX`, default 8) is reserved for Phase 3. See [configuration.md](configuration.md#concurrency-dad_concurrency) and [sessions.md](sessions.md).

## Planned

1. Phase 3: browser-level proxy + `Fetch` guard wired into Chromium contexts, on the spiked design; `/v1/web/fetch` plugs into the reserved fetch limiter.
2. First-class recording endpoints (`/v1/browser/recording/*` and MCP tools) on top of `dad-playwright`, so agents do not need the shell API to record.
