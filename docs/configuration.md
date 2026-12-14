# Configuration

Set these as environment variables on `docker run` or in `make dev`.

## Agent and desktop

| Variable | Default | Purpose |
|----------|---------|---------|
| `DAD_TOKEN` | none (required) | API and portal token. The container exits if it is unset. The deprecated name `COMPUTER_AGENT_TOKEN` is still read when `DAD_TOKEN` is unset (with a warning). |
| `DAD_ADDR` | `0.0.0.0:8080` | Address the agent listens on inside the container. |
| `DESKTOP_WIDTH` / `DESKTOP_HEIGHT` | `1280` / `800` | Size of the first GTK display (the terminal). |
| `BROADWAY_DISPLAY` | `:1` | Display name of the first broadwayd. |
| `BROADWAY_PORT` | `8081` | Port of the first broadwayd. Not published. Other apps use the port in their `apps.d` entry. |
| `DAD_BROWSER_START` | `lazy` | `lazy` starts Chromium the first time the browser window needs it. `boot` starts it with the agent. `off` disables the browser. |
| `DAD_EGRESS` | `public` | OS-level egress firewall mode installed by the root entrypoint: `public`, `web-only` or `open`. See [Egress firewall](#egress-firewall-dad_egress). |
| `DAD_EGRESS_ALLOW` | unset | Comma-separated CIDRs/IPs excepted from the egress drops (for example a LAN subnet or a Tailscale CGNAT CIDR). Hostnames are rejected. |
| `DAD_CHILD_OOM_SCORE_ADJ` | `400` | Amount added to every spawned child process's `oom_score_adj` so the kernel OOM killer reaps runaway shells/tabs before `dad`. `0` disables. |
| `DAD_BROWSER_IDLE_MINUTES` | `30` | Stop Chromium after this many minutes with no command or input from a client. The next navigation starts it again. `0` disables the idle stop. |
| `DAD_CONCURRENCY` | `split` | Concurrency mode: `split` (default; headless categories run lease-free under limiters, only GUI input/control needs the lease) or `legacy` (opt-out: one exclusive session lease gates every mutating route). See [Concurrency](#concurrency-dad_concurrency). |
| `DAD_BROWSER_CONTEXT_MAX` | `2` | Chromium contexts allowed at once (the visible page plus headless renders). Split mode only. |
| `DAD_FETCH_MAX` | `8` | Pure-Go web-fetch slots for `/v1/web/fetch` (category 3). Enforced in both concurrency modes for that endpoint. |
| `DAD_WEB_FETCH_QUEUE_MS` | `2000` | Category-3 queue wait for `/v1/web/fetch` before `429`. |
| `DAD_WEB_RENDER_QUEUE_MS` | `10000` | Category-2 queue wait inside `/v1/web/fetch` before `503`/`render-busy`. |
| `DAD_FILE_READ_MAX` | `16` | Concurrent fast file reads (list/read). Split mode only. |
| `DAD_SHELL_MAX` | `6` | Concurrent foreground shell executions. Split mode only. |
| `DAD_SHELL_BG_MAX` | `8` | Concurrent background shell jobs; excess fails fast. Split mode only. |
| `DAD_CONCURRENCY_QUEUE_MS` | unset | Queue-wait override (ms) applied to every category when its slot is busy. Unset keeps the per-category defaults (browser 20 s, shell 15 s, file reads/fetch 10 s, background jobs never queue). |
| `DAD_AUTOSTART_APPS` | `0` | `1` starts every GTK app at boot. Otherwise each app starts when its window opens. |
| `DAD_IMAGE` | `docker-agent-desktop:dev` | Image the e2e and budget scripts test. |
| `BUDGET_BOOT_SECONDS` | `3` | Ceiling for `MEASURED budget_boot_to_healthy_seconds` in `scripts/budgets.sh` (integer). Also logs `budget_boot_docker_run_seconds` and `budget_boot_healthz_wait_seconds`. |
| `DAD_DESKTOP_DIR` | unset | Serve the desktop from this directory instead of the embedded copy. For development. |

## Egress firewall (`DAD_EGRESS`)

The container entrypoint starts as root, installs an `nftables` OUTPUT ruleset in the container's
network namespace (table `inet dad_egress`), then drops all privileges into the `bot` user
(uid/gid 1000, all capabilities cleared, `no_new_privs`) and re-executes itself. Everything dad
spawns afterwards — shell jobs, Chromium, GTK apps — runs as `bot` with no capabilities and
cannot flush or alter the rules. Loopback is always allowed (dad, Broadway and Chromium CDP all
live there, behind dad's token check); see [security.md](security.md) for the full model, including
what still relies on the browser layer.

| Mode | Behaviour |
|------|-----------|
| `public` (default) | Drops RFC1918 (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`), link-local/cloud metadata (`169.254.0.0/16`), CGNAT (`100.64.0.0/10`), multicast/reserved ranges, and the mirrored IPv6 ranges (`fc00::/7`, `fe80::/10`, `ff00::/8`, documentation and discard). Everything else is allowed. Replies (`established,related`) and DNS to the resolvers in `/etc/resolv.conf` always pass. |
| `web-only` | Default-deny: only TCP 80/443, DNS to the configured resolvers, loopback, replies, and `DAD_EGRESS_ALLOW` exceptions may leave. |
| `open` | No ruleset is installed. Explicit escape hatch for rootless Docker, Podman, or kernels without `nftables`. Runs with no egress filtering. |

Fail-closed: whenever `DAD_EGRESS` is not `open`, startup is refused if the entrypoint is not
running as root, lacks `CAP_NET_ADMIN`, or `nft` cannot load the ruleset. There is no silent
downgrade to unfiltered egress. The error names the fix:

```bash
docker run --cap-add=NET_ADMIN -e DAD_TOKEN=... docker-agent-desktop:dev
```

Existing containers must be **recreated** to gain `NET_ADMIN` and the root entrypoint (the
capability and image user are creation-time properties); `docker restart` of a pre-egress
container keeps the old properties and will fail closed.

`DAD_EGRESS_ALLOW` takes a comma-separated list of **IP addresses or CIDRs only** — hostnames
are rejected with an error rather than resolved once at boot (a boot-time DNS answer can go
stale and silently point anywhere). Examples: a LAN NAS (`192.168.1.10` or `192.168.1.0/24`), a
Tailscale network (`100.64.0.0/10`). Prefixes are canonicalised (`192.168.1.10/24` becomes
`192.168.1.0/24`).

On rootless Docker or Podman, where granting `NET_ADMIN` may not be available, run with
`--user 1000:1000 -e DAD_EGRESS=open` and accept unfiltered egress, or use a rootless setup
whose network namespace you control.

Debug: `dad egress print` prints the ruleset for the current environment; inside a running
container, `docker exec -u root <name> nft list table inet dad_egress` shows the live rules.

Child OOM protection: every process dad spawns (shell jobs, Chromium, GTK apps and Broadway
displays) gets `DAD_CHILD_OOM_SCORE_ADJ` (default `+400`) added to its `/proc/<pid>/oom_score_adj`,
best-effort. Raising a same-uid child's score needs no capability, so this works after the
privilege drop and dad's own score is never touched (which would need `CAP_SYS_RESOURCE`).
Chromium overwrites the score with its own per-process-type values during startup (renderers
sit at +300, utilities +200, measured on Chromium 156), so dad re-applies the raise to the
browser process once its startup settles.

## Concurrency (`DAD_CONCURRENCY`)

`split` (the default) replaces the single exclusive lease with limiter categories plus the
GUI lease, so headless work never waits on a human watching the desktop (and vice versa).
`legacy` is an explicit opt-out preserving the original contract: one exclusive session lease
gates every mutating route, so passive desktop viewing, shell work and file work all contend
for the same lease. Headless callers must send `X-Dad-Caller: <id>` (required on
`/v1/web/fetch`; attribution for limiter slots and `429` holder naming everywhere else):

| Category | Bound | Lease in split mode | Notes |
|----------|-------|---------------------|-------|
| GUI session | max 1 (the lease itself) | **required** | Display input (`/v1/display/*`) and app start/stop only. Real input/control. |
| Browser contexts | `DAD_BROWSER_CONTEXT_MAX` (2) | none | The Chromium supervisor owns one slot for its lifetime; headless JS renders will share the budget. Queues 20 s, then `429`. |
| Web fetch | `DAD_FETCH_MAX` (8) | none | `/v1/web/fetch` (pure-Go HTTP, lease-free in both modes — this endpoint always enforces its pools). Timeouts: fetch queue 2 s (`DAD_WEB_FETCH_QUEUE_MS`), static fetch 15 s, render queue 10 s (`DAD_WEB_RENDER_QUEUE_MS`, after releasing the fetch slot), render 20 s, overall ≈47 s. |
| File reads | `DAD_FILE_READ_MAX` (16) | none | `GET /v1/files/list|read` and the MCP equivalents. Queues 10 s, then `429`. |
| Shell exec | `DAD_SHELL_MAX` (6) | none | Foreground `POST /v1/shell/exec`. Queues 15 s, then `429`. |
| Background jobs | `DAD_SHELL_BG_MAX` (8) | none | `background: true` jobs. Never queue: `429` immediately when full. |

File writes, browser mutations and shell/job-kill are lease-free in split mode (bounded by the
categories above where applicable); in legacy mode they require the lease exactly as before.

Measured in the dad image (Chromium 156, cgroup `anon` bytes for the whole container, realistic
pages — Wikipedia articles — settled 4 s; `Pss` is not readable in-container for non-dumpable
Chromium processes, so anon is the honest private-memory figure): blank page ≈ 229 MiB,
1 context ≈ 373 MiB, 2 contexts ≈ 456 MiB, 3 contexts ≈ 648 MiB (closing back to 2 returns to
≈ 458 MiB). Marginal cost per added context is roughly 80–190 MiB anon (≈ 330–440 MiB summed
RSS, which double-counts shared pages). **Default stays 2**: visible page + one headless render
covers the realistic overlap, and the queued third context degrades to a named `429` instead of
risking cgroup OOM. Raise `DAD_BROWSER_CONTEXT_MAX=3` (still fits the example compose `mem_limit`
of 2g) if your workload genuinely renders three pages at once.

A table-driven contract test (`TestRouteMatrixCoversEveryRoute`) pins every route's category;
adding a route without classifying it fails the build.

**Why split is the default now:** split shipped opt-in (Phase 1b) so it could soak; current
clients have since migrated to the caller-attributed contract — quantum-bots sends
`X-Dad-Caller`, distinguishes limiter `429`s from lease `409`s, and launches computers in
split mode deliberately — and the web desktop reads the mode from `/v1/meta` and adapts.
Rollback is one env var either way (`DAD_CONCURRENCY=legacy` restores the single-lease
contract exactly). The `/v1` shapes are identical in both modes (additive only: `429` limiter
errors, the `concurrency` field on `/v1/meta`, `GET /v1/concurrency`).

**Caller attribution:** any client may send `X-Dad-Caller: <id>`. It is logged on the request
line, recorded as the holder name for limiter slots and activity events, and named in errors —
lease conflicts read `session held by alice (requested by caller=bob)`, saturation reads
`browser contexts saturated: 2/2 held by caller=alice since 15:04:05; requested by caller=carol`.
`GET /v1/concurrency` (auth) reports mode, whether split is enforced, GUI lease state, and each
category's limit/in-use/queue/holders.

The web desktop follows the mode from `/v1/meta`: in both modes, merely opening the browser
window is passive viewing and takes **no** lease. Legacy binds the lease lazily on the first
input/command over the socket; split never leases for the browser.

## Apps

| Variable | Default | Purpose |
|----------|---------|---------|
| `DAD_APPS_DIRS` | `/etc/dad/apps.d:~/.config/dad/apps.d` | Colon-separated app registry directories. Later ones override earlier ones by id. |

Each `apps.d` entry sets `id`, `name`, `exec`, `icon`, `order` and `port`. See [desktop.md](desktop.md).

## Logging

| Variable | Default | Purpose |
|----------|---------|---------|
| `DAD_LOG_BACKEND` | `gologger` | `gologger` uses [go-logger](https://github.com/gtsteffaniak/go-logger). `slog` uses the standard library handlers. |
| `DAD_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error`. |
| `DAD_LOG_JSON` | `0` | `1` writes JSON lines. |
| `DAD_LOG_NO_COLOR` | `0` | `1` disables colour in text output. |

Request logs record method, path, status, duration and the optional `X-Dad-Caller` attribution id. Tokens, other headers, query strings and cookies are never logged.

## Renamed from docker-computer

The project was `docker-computer` and its agent `dc-agent`. Every name moved to the `dad` /
`DAD_` prefix:

| Old | New |
|-----|-----|
| `github.com/gtsteffaniak/docker-computer` (Go module, repo) | `github.com/gtsteffaniak/docker-agent-desktop` |
| image `docker-computer`, `ghcr.io/gtsteffaniak/docker-computer` | `docker-agent-desktop`, `ghcr.io/gtsteffaniak/docker-agent-desktop` |
| `dc-agent`, `cmd/dc-agent` | `dad`, `cmd/dad` |
| `dc-playwright`, `dc-apt`, `dc-windows` (GTK module) | `dad-playwright`, `dad-apt`, `dad-windows` |
| `DC_*` environment variables (`DC_AGENT_ADDR` became `DAD_ADDR`) | `DAD_*` |
| `COMPUTER_AGENT_TOKEN` | `DAD_TOKEN` |
| `X-Computer-Token`, `X-Dc-Session` headers | `X-Dad-Token`, `X-Dad-Session` |
| `dc_token` portal cookie | `dad_token` |
| `/etc/dc/apps.d`, `~/.config/dc/apps.d`, `~/.dc/logs` | `/etc/dad/apps.d`, `~/.config/dad/apps.d`, `~/.dad/logs` |
| MCP server name `docker-computer` | `docker-agent-desktop` |

Deprecated aliases, accepted until existing clients switch: `COMPUTER_AGENT_TOKEN`,
`X-Computer-Token` and `X-Dc-Session`. The new name wins when both are set. No other old name is
accepted. Portal users sign in again once (the cookie name changed), and per-user app overrides
move from `~/.config/dc/apps.d` to `~/.config/dad/apps.d`.
