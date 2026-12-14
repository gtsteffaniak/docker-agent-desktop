# Sessions

At most one live session may drive the computer at a time. This is the contract the agent side (any HTTP or MCP client) implements against. The session is a lease on the whole computer, not on one app: while an agent holds it, the user can still watch — and take over from — the desktop, but no second agent can drive it.

> **Split mode (`DAD_CONCURRENCY=split`, Phase 1b):** the lease still exists and still gates the GUI category — display input and app start/stop — in both modes. What changes in split mode is that headless work (browser, files, shell) no longer needs the lease at all: it is bounded by limiter categories instead (see [configuration.md](configuration.md#concurrency-dad_concurrency) and the split-mode section below). Everything on this page about acquiring/keeping/releasing the lease is unchanged; only *which routes demand it* differs. Split is the default; `DAD_CONCURRENCY=legacy` opts back into the lease-gates-everything contract.

## Acquiring

```
POST /v1/session/acquire
{"holder": {"kind": "agent", "name": "agent-run-42", "run_id": "run-42"}, "ttl_ms": 90000}
```

- `holder.kind` is `agent` or `user`; `holder.name` is required and is what a waiting caller sees. Agents should put a run id in both `name` (or `run_id`) so a human can tell who is driving.
- `ttl_ms` is optional. The lease TTL comes from `DAD_SESSION_LEASE_MS` (default 90000 ms), clamped to 10 s..10 min; a per-acquire `ttl_ms` is clamped the same way.
- Success is `201` with the session: `{"id": "ses_…", "holder": {...}, "acquired_at": "…", "expires_at": "…", "paused": false}`.
- When a session is already held, acquire returns `409` with the holder, so the caller knows who to wait for:

```json
{"error": "session held by agent-run-42", "holder": {"kind": "agent", "name": "agent-run-42"}, "expires_at": "…", "paused": false}
```

The `409` never includes the holder's session id: the id is what authorizes mutating calls, so only the caller that acquired the session knows it. There is no queue. A caller that needs the computer waits with `POST /v1/session/wait` (see below) and retries, or takes the lease over explicitly with `POST /v1/session/takeover`.

## Keepalive

```
POST /v1/session/keepalive
{"session_id": "ses_…"}
```

Extends the lease by its TTL and returns the updated session. The holder is expected to keepalive well inside the TTL — a keepalive every 15 s against the default 90 s lease, so several missed check-ins are tolerated before the session is treated as abandoned. A keepalive for an unknown, expired, or someone else's session is `409`. A session that is not kept alive expires on its own: a reaper closes stale sessions every 5 s, and every session read expires one lazily, so a dead agent never holds the computer forever. Expiry is recorded as a `session.expired` activity event.

## Acting

Mutating `/v1` endpoints require the `X-Dad-Session` header with the live session's id. Reads never do. A call with no session, a wrong session, or a paused session gets `409` with the same holder body as acquire. The MCP tools enforce the identical rule in-process via their `session_id` argument (see [mcp.md](mcp.md)).

The web desktop is a client like any other: it holds one `user` session (`holder.name: "desktop"`, 5 min lease, 30 s keepalive, released on page hide) for its mutations (app start, browser control in legacy mode). While an agent holds the lease the desktop keeps working read-only — frames and state still flow — and its mutations are refused with the holder named. Either way, merely opening the browser window is passive viewing and takes **no** lease: in legacy mode the desktop binds its session to the browser socket lazily on the first input/command; in split mode browser viewing/control never leases.

## Browser stream

The live browser socket (`GET /v1/browser/stream`, see [api.md](api.md)) cannot carry the `X-Dad-Session` header, so the session travels as `?session=<id>` at connect, or a `{"type":"session","session_id":"..."}` message that (re)binds the socket mid-connection. Frames and state flow without a session (reads); every control message is refused while no live, unpaused session is bound. The gate re-checks the bound session against the live lease on every message, so expiry, release, pause and takeover take effect mid-connection.

## Split mode: what the lease gates

In split mode (the default) the lease gates only the GUI category:

- **Needs the lease (both modes):** `POST /v1/display/click|type|key|scroll|drag`, `POST /v1/apps/start|stop`, and the matching MCP tools. Real input/control of the shared screen stays single-driver.
- **Lease-free in split (lease-gated in legacy):** shell exec and job kill, file writes, and every browser mutation. These are bounded by limiter categories instead — browser contexts (default 2), file reads (16), foreground shell (6), background jobs (8, fail-fast) — with FIFO queueing and a `429` naming the current holders when saturated. See [configuration.md](configuration.md#concurrency-dad_concurrency).
- **Passive viewing needs nothing in either mode that matters:** the desktop connects to the browser stream bare; frames and state flow. In legacy mode control messages additionally require a bound live session (above); in split mode they ride the browser limiter with no lease check.

The MCP headless tools mirror this: in split mode their `session_id` argument is optional (ignored), and events are attributed to the `X-Dad-Caller` when sent. GUI tools still require a live session by id.

Attribution applies in both modes: send `X-Dad-Caller: <id>` and lease conflicts name you (`session held by alice (requested by caller=bob)`), limiter saturation names holders and requester, requests are logged with the caller, and split-mode headless events carry the caller as actor. The `409` JSON shape (`error`/`holder`/`expires_at`/`paused`) is unchanged.

## Pause and resume

```
POST /v1/session/pause   {"session_id": "ses_…"}
POST /v1/session/resume  {"session_id": "ses_…"}
```

A paused session keeps the lease — nobody else can acquire — but mutating calls with it get `409`. This is the user-takeover hook: the desktop (or the agent's owner) pauses the agent's session, drives the computer directly, then resumes it. The agent sees the `409 "session paused"` and waits instead of failing its run.

## Wait and takeover

```
POST /v1/session/wait
{"timeout_ms": 30000}
```

Long-polls until the lease is free or the timeout elapses (default 30 s, clamped to 1 s..5 min). Never acquires, only reports: `{"free":…, "session":…, "browser_running":…, "viewers":…, "apps_running":…, "uptime_s":…, "waited_ms":…}`. `free:true` still requires a separate acquire: another contender can take the lease between the wait returning and the acquire landing. A read, so no session is needed to call it.

```
POST /v1/session/takeover
{"holder": {"kind": "agent", "name": "agent-run-43"}, "ttl_ms": 90000, "force": true}
```

Force-acquires the lease, evicting whoever holds it. Requires explicit `"force": true` in the body; without it, `400` (same for a missing `holder.name` or a `holder.kind` that is not `agent`/`user`). Success is `201` with the new session plus `evicted` — the evicted session, or `null` when none was held. The evicted holder is named in the activity log (`session.takeover` event) and in the response, so a takeover is always visible after the fact.

Takeover is an explicit, logged, evicting operation, not a polite request. A holder that is taken over learns about it from the activity log / its next keepalive `409`, not from a push.

## Release

```
POST /v1/session/release
{"session_id": "ses_…"}
```

Ends the session. Unknown ids are `404`. Agents must release when their run ends; if they do not, the lease expires on its own. Closing a session does not stop the browser or any app — use `/v1/browser/stop` and `/v1/apps/stop` for that when the run is done.

## Inspecting

```
GET /v1/session
```

Returns the live session (or `null`) plus what a waiting caller needs to decide whether to wait: whether the browser is running, how many viewers are watching the screencast, which apps are running, and the agent's uptime.

## Activity log

```
GET /v1/session/events?since=N&limit=100
```

An in-memory ring (cap 500, oldest drops first) of what happened on the computer: `session.acquired/released/expired/paused/resumed/takeover`, `shell.exec`, `files.write/delete/move/mkdir`, `apps.start/stop`, `browser.start/stop/navigate/act`, `health.degraded`. Each event has a monotonic `seq`, a timestamp, a `type`, an `actor` (the session holder's name, or `user`/`system`), and a human-readable `detail` — never secrets. Poll with `since` = the last `latest_seq` seen. The log is in-memory by design: dad is stateless across restarts, and the agent side persists what it needs. Display input is deliberately not logged — it is far too noisy.

## Environment

| Variable | Default | Meaning |
|----------|---------|---------|
| `DAD_SESSION_LEASE_MS` | `90000` | Lease TTL in milliseconds, clamped to 10000..600000. |

## What is NOT here

- `/healthz` is container liveness only (bare `200`). It is not session health and is intentionally untouched. Real session health is `GET /v1/health` (see [api.md](api.md)).
- There is no server-side queue and no priority. Waiting is `POST /v1/session/wait`; force-taking is `POST /v1/session/takeover`, which is explicit and logged — see above.
