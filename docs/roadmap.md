# Roadmap

## Known gaps

- The desktop has no clipboard sharing between apps, and no audio.
- Broadway command parsing for some opcodes (`r`, `R`, `p`, `g`, `u`, `k`) skips fields without checking their widths against the protocol. Verify against GTK's `broadway.js` before relying on them.
- Chromium runs with `--no-sandbox` inside the container. Acceptable for a single-tenant container, but revisit before multi-tenant use.
- Loopback is reachable from Chromium at the OS layer (dad, Broadway and CDP live there). Phase 3 closes it inside the browser with the CDP proxy + `Fetch` interception (shipped — see [security.md](security.md#browser-layer-guard-phase-3-shipped)).

## Done

- Stable `/v1` API for apps, files, shell, browser and display input, with a session lease, real session health, and an activity log (see [api.md](api.md) and [sessions.md](sessions.md)).
- App quit: `POST /v1/apps/stop` (SIGTERM, 5 s grace, SIGKILL) and `POST /v1/browser/stop`.
- Broader input: right/middle click, drag, scroll and key combinations on the display; selector-based click/type/select/scroll/key in the browser.
- MCP server wrapping the same surface at `POST /mcp` (see [mcp.md](mcp.md)).
- Playwright on the live browser: `dad-playwright` attaches over CDP to drive, record (codegen script + trace) and replay (see [playwright.md](playwright.md)).

## Done (Phase 1a)

- OS-level fail-closed egress (`DAD_EGRESS` nftables modes + `DAD_EGRESS_ALLOW`), root entrypoint with `setpriv` privilege drop to `bot`, child `oom_score_adj` protection, hardened `docker-compose.example.yml`, and the CDP proxy/loopback spike. See [security.md](security.md).

## Done (Phase 1b)

- Concurrency split behind `DAD_CONCURRENCY=split` (legacy remained the default at the time; flipped later — see below): browser/file/shell categories are limiter-bounded and lease-free, the GUI lease gates only display input and app start/stop, passive desktop viewing takes no lease, `X-Dad-Caller` attribution throughout, `GET /v1/concurrency` status, and a route-matrix contract test pinning every route's category. The web-fetch limiter (`DAD_FETCH_MAX`, default 8) was reserved for Phase 3. See [configuration.md](configuration.md#concurrency-dad_concurrency) and [sessions.md](sessions.md).

## Done (Phase 3)

- `/v1/web/fetch` (+ MCP `web_fetch`): SSRF-guarded pure-Go fetch (dial-time IP checks, redirect revalidation) with escalation to isolated Chromium renders — in-process SSRF proxy + per-context proxy config, CDP Fetch guard, always-disposed contexts. Lease-free in both concurrency modes, bounded by the category-3 fetch pool and category-2 render pool, caller-attributed and audit-logged. See [security.md](security.md#browser-layer-guard-phase-3-shipped) and [api.md](api.md).

## Done (concurrency default flip)

- Split is now the default `DAD_CONCURRENCY` mode (unset ⇒ split); `legacy` remains an explicit opt-out restoring the single-lease contract. Flipped once clients migrated: quantum-bots sends `X-Dad-Caller`, handles `429` separately from `409`, and launches computers in split mode. Headless callers must now send `X-Dad-Caller` (required on `/v1/web/fetch`, attribution elsewhere). See [configuration.md](configuration.md#concurrency-dad_concurrency).

## Planned

1. First-class recording endpoints (`/v1/browser/recording/*` and MCP tools) on top of `dad-playwright`, so agents do not need the shell API to record.
