#!/usr/bin/env bash
# End-to-end checks against the real image (real Chromium and broadwayd, no fakes): health, auth,
# the web desktop, the app registry, per-app Broadway pages, the browser window's screencast,
# navigation state and history, network exposure, and then the full /v1 API and MCP server
# (scripts/e2e_v1.py).
set -euo pipefail

IMAGE="${DAD_IMAGE:-docker-agent-desktop:dev}"
TOKEN="${DAD_TOKEN:-e2e-token}"
NAME="dad-e2e-$$"
DOCKER="${DOCKER:-docker}"
WORKDIR=$(mktemp -d)
HOMEVOL="dad-e2e-home-$$"
trap 'rm -rf "$WORKDIR"; $DOCKER rm -f "$NAME" "$NAME-tier" "$NAME-split" "$NAME-web" >/dev/null 2>&1 || true; $DOCKER volume rm -f "$HOMEVOL" >/dev/null 2>&1 || true' EXIT

fail() { echo "FAIL: $*" >&2; $DOCKER logs "$NAME" 2>&1 | tail -n 50 >&2 || true; exit 1; }

# Port 0 lets Docker pick a free host port on loopback only. NET_ADMIN lets
# the root entrypoint install the nftables egress ruleset before dropping
# to uid 1000 (DAD_EGRESS=public is the image default). The main container
# pins DAD_CONCURRENCY=legacy explicitly (split is the default since the
# Phase 1b flip; the containers below prove the default, this one proves
# the legacy opt-out the bulk of this script was written against).
$DOCKER run -d --name "$NAME" --cap-add=NET_ADMIN -p 127.0.0.1::8080 \
  --add-host pubfixture.test:203.0.113.1 \
  -e DAD_TOKEN="$TOKEN" \
  -e DAD_CONCURRENCY=legacy \
  -e DAD_BROWSER_START=boot \
  -e DAD_BROWSER_HOME=about:blank \
  -e DESKTOP_WIDTH=1280 \
  -e DESKTOP_HEIGHT=800 \
  "$IMAGE" >/dev/null

hostport=$($DOCKER port "$NAME" 8080 | head -n 1 | awk -F: '{print $NF}')
[[ -n "$hostport" ]] || fail "could not determine published port"
BASE="http://127.0.0.1:${hostport}"
H=(-H "X-Dad-Token: $TOKEN")

echo "== wait healthz =="
healthy=0
for _ in $(seq 1 100); do
  if curl -sf "$BASE/healthz" >/dev/null; then healthy=1; break; fi
  sleep 0.1
done
[[ $healthy == 1 ]] || fail "healthz never answered"
echo OK

echo "== explicit legacy opt-out reported =="
curl -sf "${H[@]}" "$BASE/v1/meta" | grep -q '"concurrency":"legacy"' || fail "main container does not report legacy mode"
echo OK

echo "== auth =="
code=$(curl -s -o /dev/null -w '%{http_code}' "$BASE/v1/apps")
[[ "$code" == 401 ]] || fail "unauthenticated request returned $code, want 401"
code=$(curl -s -o /dev/null -w '%{http_code}' -H "X-Dad-Token: wrong" "$BASE/v1/apps")
[[ "$code" == 401 ]] || fail "wrong token returned $code, want 401"
# The pre-rename header was removed with the /api surface: it must not authenticate.
code=$(curl -s -o /dev/null -w '%{http_code}' -H "X-Computer-Token: $TOKEN" "$BASE/v1/apps")
[[ "$code" == 401 ]] || fail "legacy X-Computer-Token returned $code, want 401"
echo OK

echo "== desktop =="
code=$(curl -s -o /dev/null -w '%{http_code}' "$BASE/desktop/")
[[ "$code" == 401 ]] || fail "desktop without token returned $code, want 401"
curl -s -c "$WORKDIR/jar" -o /dev/null "$BASE/portal/?token=$TOKEN"
code=$(curl -s -b "$WORKDIR/jar" -o "$WORKDIR/desktop.html" -w '%{http_code}' "$BASE/desktop/")
[[ "$code" == 200 ]] || fail "desktop with cookie returned $code, want 200"
grep -q 'id="dock"' "$WORKDIR/desktop.html" || fail "desktop page has no dock"
for f in desktop.js desktop.css; do
  code=$(curl -s -b "$WORKDIR/jar" -o /dev/null -w '%{http_code}' "$BASE/desktop/$f")
  [[ "$code" == 200 ]] || fail "desktop asset $f returned $code"
done
echo OK

echo "== acquire a session (one lease for the whole run) =="
SID=$(curl -sf "${H[@]}" -H 'Content-Type: application/json' \
  -d '{"holder":{"kind":"agent","name":"e2e"}}' "$BASE/v1/session/acquire" \
  | python3 -I -c 'import json,sys; print(json.load(sys.stdin)["id"])')
[[ -n "$SID" ]] || fail "session acquire returned no id"
S=(-H "X-Dad-Session: $SID")
echo OK

echo "== app registry =="
curl -sf "${H[@]}" "$BASE/v1/apps" -o "$WORKDIR/apps.json" || fail "list apps"
python3 -I - "$WORKDIR/apps.json" <<'PY' || fail "registry should list terminal, editor, files and browser with ports"
import json, sys
apps = {a["id"]: a for a in json.load(open(sys.argv[1]))["apps"]}
assert apps["terminal"]["port"] == 8081 and apps["editor"]["port"] == 8083 and apps["files"]["port"] == 8082, apps
assert apps["browser"]["port"] == 0, apps["browser"]
print("apps", sorted(apps))
PY
code=$(curl -s -o /dev/null -w '%{http_code}' "${H[@]}" "${S[@]}" -X POST "$BASE/v1/apps/start?id=not-registered")
[[ "$code" == 400 ]] || fail "unregistered app returned $code, want 400"

echo "== start gtk apps and load each app page =="
for app in terminal editor files; do
  curl -sf "${H[@]}" "${S[@]}" -X POST "$BASE/v1/apps/start?id=${app}" >/dev/null || fail "start $app"
done
for app in terminal editor files; do
  ok=0
  for _ in $(seq 1 60); do
    body=$(curl -s -b "$WORKDIR/jar" "$BASE/apps/${app}/" || true)
    if grep -q 'keys={F11:1,F12:1}' <<<"$body"; then ok=1; break; fi
    sleep 0.5
  done
  [[ $ok == 1 ]] || fail "app $app page never came up with the keys script"
done
echo OK

echo "== cdp screencast =="
# Chromium boots in the background: the frame route is 503 until its screencast is attached.
ok=0
for _ in $(seq 1 120); do
  if curl -sf -m 30 "${H[@]}" "$BASE/v1/browser/frame" -o "$WORKDIR/browser.jpg"; then ok=1; break; fi
  sleep 0.25
done
[[ $ok == 1 ]] || fail "browser frame"
python3 -I - "$WORKDIR/browser.jpg" <<'PY' || fail "browser frame is not a JPEG"
import sys
d = open(sys.argv[1], 'rb').read()
assert d[:2] == b'\xff\xd8' and len(d) > 500, len(d)
print("jpeg_bytes", len(d))
PY
seq=$(curl -s -D - -o /dev/null "${H[@]}" "$BASE/v1/browser/frame?since=0" | tr -d '\r' | awk -F': ' 'tolower($1)=="x-frame-seq"{print $2}')
[[ -n "$seq" && "$seq" -ge 1 ]] || fail "frame did not carry X-Frame-Seq"
code=$(curl -s -o /dev/null -w '%{http_code}' "${H[@]}" "$BASE/v1/browser/frame?since=$seq")
[[ "$code" == 204 ]] || fail "no newer frame should return 204, got $code"
echo OK

echo "== browser navigation and address state =="
# localhost resolves to the agent itself, so this needs no network access.
curl -sf "${H[@]}" "${S[@]}" -H 'Content-Type: application/json' -d '{"url":"http://localhost:8080/healthz"}' \
  "$BASE/v1/browser/navigate" >/dev/null || fail "navigate"
url=""
for _ in $(seq 1 40); do
  url=$(curl -sf "${H[@]}" "$BASE/v1/browser/state" | python3 -I -c 'import json,sys; print(json.load(sys.stdin)["url"])')
  [[ "$url" == *"/healthz" ]] && break
  sleep 0.25
done
[[ "$url" == *"/healthz" ]] || fail "state url should follow the navigation, got '$url'"
code=$(curl -s -o /dev/null -w '%{http_code}' "${H[@]}" "${S[@]}" -H 'Content-Type: application/json' -d '{"url":"javascript:alert(1)"}' "$BASE/v1/browser/navigate")
[[ "$code" == 400 ]] || fail "javascript: URL returned $code, want 400"
curl -sf "${H[@]}" "${S[@]}" -X POST "$BASE/v1/browser/back" >/dev/null || fail "back"
echo OK

echo "== v1 api: sessions, shell, files, health, apps, browser, display =="
code=$(curl -s -o /dev/null -w '%{http_code}' "${H[@]}" "$BASE/v1/meta")
[[ "$code" == 200 ]] || fail "v1/meta returned $code, want 200"
curl -sf "${H[@]}" "$BASE/v1/meta" | grep -q '"api_version":"1"' || fail "v1/meta is not api_version 1"
# Mutating calls without a session are 409, and the removed legacy session
# header does not count as one.
code=$(curl -s -o /dev/null -w '%{http_code}' "${H[@]}" -H 'Content-Type: application/json' \
  -d '{"command":"echo hi"}' "$BASE/v1/shell/exec")
[[ "$code" == 409 ]] || fail "shell exec without a session returned $code, want 409"
code=$(curl -s -o /dev/null -w '%{http_code}' "${H[@]}" -H "X-Dc-Session: $SID" -H 'Content-Type: application/json' \
  -d '{"command":"echo hi"}' "$BASE/v1/shell/exec")
[[ "$code" == 409 ]] || fail "shell exec with only the legacy session header returned $code, want 409"
curl -sf "${H[@]}" "${S[@]}" -H 'Content-Type: application/json' -d '{"command":"echo e2e-ok"}' \
  "$BASE/v1/shell/exec" | grep -q 'e2e-ok' || fail "shell exec did not echo"
curl -sf "${H[@]}" "${S[@]}" -H 'Content-Type: application/json' -d "{\"session_id\":\"$SID\"}" \
  "$BASE/v1/session/keepalive" >/dev/null || fail "keepalive"
curl -sf "${H[@]}" "${S[@]}" -H 'Content-Type: application/json' \
  -d '{"path":"e2e.txt","content":"hello-v1","encoding":"text"}' "$BASE/v1/files/write" >/dev/null || fail "files write"
curl -sf "${H[@]}" "$BASE/v1/files/read?path=e2e.txt" | grep -q 'hello-v1' || fail "files read did not return the written content"
curl -sf "${H[@]}" "$BASE/v1/files/list?path=" | grep -q 'e2e.txt' || fail "files list missing e2e.txt"
curl -sf "${H[@]}" "${S[@]}" -X DELETE "$BASE/v1/files?path=e2e.txt" >/dev/null || fail "files delete"
curl -sf "${H[@]}" "${S[@]}" -H 'Content-Type: application/json' -d '{"expression":"1+1"}' \
  "$BASE/v1/browser/evaluate" | grep -q '"value":2' || fail "browser evaluate did not return 2"
curl -sf "${H[@]}" "$BASE/v1/display/screenshot" -o "$WORKDIR/v1-display.png" || fail "v1 display screenshot"
python3 -I - "$WORKDIR/v1-display.png" <<'PY' || fail "v1 display screenshot is not a PNG"
import sys
d = open(sys.argv[1], 'rb').read()
assert d[:4] == b'\x89PNG' and len(d) > 100, len(d)
print("png_bytes", len(d))
PY
curl -sf "${H[@]}" "$BASE/v1/apps" | python3 -I -c 'import json,sys; a={x["id"]:x for x in json.load(sys.stdin)["apps"]}; assert a["terminal"]["running"], a' \
  || fail "v1/apps should report terminal running"
curl -sf "${H[@]}" "$BASE/v1/session/events" | grep -q 'shell.exec' || fail "session events missing shell.exec"
curl -sf "${H[@]}" "$BASE/v1/health" | python3 -I -c 'import json,sys; h=json.load(sys.stdin); assert h["status"]=="ok", h; assert h["checks"]["chromium"]=="ok", h' \
  || fail "v1/health is not ok"
code=$(curl -s -o /dev/null -w '%{http_code}' "${H[@]}" "$BASE/mcp")
[[ "$code" == 405 ]] || fail "GET /mcp returned $code, want 405"
curl -sf "${H[@]}" -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"e2e","version":"0"}}}' \
  "$BASE/mcp" | grep -q '"result"' || fail "MCP initialize did not return a result"
curl -sf "${H[@]}" "${S[@]}" -X POST -H 'Content-Type: application/json' -d "{\"session_id\":\"$SID\"}" \
  "$BASE/v1/session/release" >/dev/null || fail "session release"
echo OK

echo "== browser stream gate, wait and takeover =="
code=$(curl -s -o /dev/null -w '%{http_code}' "$BASE/v1/browser/stream")
[[ "$code" == 401 ]] || fail "stream without a token returned $code, want 401"
code=$(curl -s -o /dev/null -w '%{http_code}' "${H[@]}" "$BASE/v1/browser/stream?session=ses_wrong")
[[ "$code" == 409 ]] || fail "stream with an unknown session returned $code, want 409"
# Wait reports the free lease immediately; takeover needs explicit force.
curl -sf "${H[@]}" -H 'Content-Type: application/json' -d '{"timeout_ms":1000}' \
  "$BASE/v1/session/wait" | grep -q '"free":true' || fail "wait on a free lease did not report free"
HSID=$(curl -sf "${H[@]}" -H 'Content-Type: application/json' \
  -d '{"holder":{"kind":"agent","name":"e2e-holder"}}' "$BASE/v1/session/acquire" \
  | python3 -I -c 'import json,sys; print(json.load(sys.stdin)["id"])')
[[ -n "$HSID" ]] || fail "holder acquire returned no id"
curl -sf "${H[@]}" -H 'Content-Type: application/json' -d '{"timeout_ms":1000}' \
  "$BASE/v1/session/wait" | grep -q '"free":false' || fail "wait on a held lease did not report held"
code=$(curl -s -o /dev/null -w '%{http_code}' "${H[@]}" -H 'Content-Type: application/json' \
  -d '{"holder":{"kind":"agent","name":"e2e-taker"},"force":false}' "$BASE/v1/session/takeover")
[[ "$code" == 400 ]] || fail "takeover without force returned $code, want 400"
TSID=$(curl -sf "${H[@]}" -H 'Content-Type: application/json' \
  -d '{"holder":{"kind":"agent","name":"e2e-taker"},"force":true}' "$BASE/v1/session/takeover" \
  | python3 -I -c 'import json,sys; print(json.load(sys.stdin)["session"]["id"])')
[[ -n "$TSID" ]] || fail "takeover returned no session id"
code=$(curl -s -o /dev/null -w '%{http_code}' "${H[@]}" -H "X-Dad-Session: $HSID" -H 'Content-Type: application/json' \
  -d '{"command":"echo hi"}' "$BASE/v1/shell/exec")
[[ "$code" == 409 ]] || fail "evicted holder could still mutate: $code"
curl -sf "${H[@]}" -H 'Content-Type: application/json' -d "{\"session_id\":\"$TSID\"}" \
  "$BASE/v1/session/release" >/dev/null || fail "takeover session release"
echo OK

echo "== gtk app and broadway display processes running =="
$DOCKER exec "$NAME" sh -c 'pgrep -x lxterminal >/dev/null && pgrep -x broadwayd >/dev/null' || fail "terminal or broadwayd not running"
echo OK

echo "== network exposure: only the agent port is reachable from other containers =="
# Broadway has no authentication, so every broadwayd must listen on loopback only. Probe the
# container's address from a second container on the same network.
ip=$($DOCKER inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$NAME")
[[ -n "$ip" ]] || fail "no container IP"
probe() { $DOCKER run --rm --entrypoint curl "$IMAGE" -s -o /dev/null -m 3 -w '%{http_code}' "http://$ip:$1/$2" || true; }
code=$(probe 8080 healthz)
[[ "$code" == 200 ]] || fail "agent port 8080 should be reachable from the network, got '$code'"
for port in 8081 8082 8083; do
  code=$(probe "$port" "")
  [[ "$code" == 000 ]] || fail "broadwayd port $port is reachable from the network (HTTP $code)"
done
echo OK

echo "== egress firewall: ruleset installed, dad dropped to bot, metadata unreachable =="
$DOCKER exec "$NAME" nft list table inet dad_egress >/dev/null 2>&1 \
  || fail "dad_egress nftables table missing (DAD_EGRESS ruleset not installed)"
$DOCKER exec "$NAME" sh -c 'nft list table inet dad_egress | grep -q "169.254.0.0/16 drop"' \
  || fail "dad_egress table has no metadata drop rule"
# shellcheck disable=SC2016 # expands inside the container
$DOCKER exec "$NAME" sh -c 'ps -o user= -p "$(pgrep -x dad | head -n 1)"' | grep -q '^bot' \
  || fail "dad is not running as bot after the entrypoint privilege drop"
if $DOCKER exec "$NAME" curl -sf -m 3 http://169.254.169.254/ >/dev/null 2>&1; then
  fail "cloud metadata address reachable from inside the container despite DAD_EGRESS=public"
fi
echo OK

echo "== v1 api and MCP (real Chromium + broadwayd) =="
python3 -I "$(dirname "$0")/e2e_v1.py" "$BASE" "$TOKEN" "$NAME" "$DOCKER" || fail "v1/MCP e2e"

echo "== default concurrency mode (split, DAD_CONCURRENCY unset): headless lease-free, GUI still leased =="
# No DAD_CONCURRENCY env on purpose: split is the default, and this container
# proves an env-less start lands there (meta + concurrency status below).
$DOCKER run -d --name "$NAME-split" --cap-add=NET_ADMIN -p 127.0.0.1::8080 \
  -e DAD_TOKEN="$TOKEN" -e DAD_BROWSER_START=off "$IMAGE" >/dev/null
splitport=$($DOCKER port "$NAME-split" 8080 | head -n 1 | awk -F: '{print $NF}')
[[ -n "$splitport" ]] || fail "split container: could not determine published port"
SBASE="http://127.0.0.1:${splitport}"
for _ in $(seq 1 100); do
  curl -sf "$SBASE/healthz" >/dev/null && break
  sleep 0.1
done
curl -sf "$SBASE/healthz" >/dev/null || fail "split container healthz never answered"
curl -sf "${H[@]}" "$SBASE/v1/meta" | grep -q '"concurrency":"split"' || fail "default mode is not split (meta does not report split)"
curl -sf "${H[@]}" "$SBASE/v1/concurrency" -o "$WORKDIR/conc.json" || fail "split: GET /v1/concurrency"
grep -q '"mode":"split"' "$WORKDIR/conc.json" || fail "split: concurrency status does not report split mode"
grep -q '"enforced":true' "$WORKDIR/conc.json" || fail "split: limiters not enforced in status"
# Headless shell works with the token alone, while nobody holds the GUI lease.
curl -sf "${H[@]}" -H 'Content-Type: application/json' -d '{"command":"echo split-shell-ok"}' \
  "$SBASE/v1/shell/exec" | grep -q 'split-shell-ok' || fail "split: shell exec without a session failed"
# GUI input still requires the lease.
code=$(curl -s -o "$WORKDIR/gui.out" -w '%{http_code}' "${H[@]}" -H 'Content-Type: application/json' \
  -d '{"x":1,"y":2}' "$SBASE/v1/display/click")
[[ "$code" == 409 ]] || fail "split: display click without a session returned $code, want 409"
# Caller attribution: the 409 names the requester.
SCID=$(curl -sf "${H[@]}" -H 'Content-Type: application/json' \
  -d '{"holder":{"kind":"agent","name":"split-alice"}}' "$SBASE/v1/session/acquire" \
  | python3 -I -c 'import json,sys; print(json.load(sys.stdin)["id"])')
curl -s "${H[@]}" -H 'X-Dad-Caller: split-bob' -H 'Content-Type: application/json' \
  -d '{"x":1,"y":2}' "$SBASE/v1/display/click" | grep -q 'requested by caller=split-bob' \
  || fail "split: 409 does not name the requesting caller"
curl -sf "${H[@]}" -H 'Content-Type: application/json' -d "{\"session_id\":\"$SCID\"}" \
  "$SBASE/v1/session/release" >/dev/null || fail "split: session release"
$DOCKER rm -f "$NAME-split" >/dev/null
echo OK

echo "== web fetch (Phase 3): static fetch, SSRF refusals, isolated renders (GUI lease held throughout) =="
WF=(-H "X-Dad-Token: $TOKEN" -H "X-Dad-Caller: e2e-web" -H 'Content-Type: application/json')
webfetch() { curl -s "${WF[@]}" -d "{\"url\":\"$1\",\"render\":\"${2:-never}\"}" "$BASE/v1/web/fetch"; }
# Static fetch of a public page, token+caller only (the GUI lease SID acquired
# above is deliberately NOT sent: the endpoint is lease-free in legacy mode).
webfetch "https://example.com/" >"$WORKDIR/wf-static.json" || fail "web fetch static example.com"
grep -q '"rendered_js":false' "$WORKDIR/wf-static.json" || fail "static fetch should not render"
grep -q 'Example Domain' "$WORKDIR/wf-static.json" || fail "static fetch content missing"
# Missing caller → 400.
code=$(curl -s -o /dev/null -w '%{http_code}' "${H[@]}" -H 'Content-Type: application/json' \
  -d '{"url":"https://example.com/"}' "$BASE/v1/web/fetch")
[[ "$code" == 400 ]] || fail "web fetch without X-Dad-Caller returned $code, want 400"
# Private/loopback/metadata targets are refused with a clear 403. The
# unspecified forms ([::], 0.0.0.0) connect to loopback on Linux and must
# be refused too.
for u in "http://127.0.0.1:8080/" "http://127.0.0.1:9222/json/version" "http://127.0.0.1:8081/" \
         "http://169.254.169.254/latest/meta-data/" "http://[::1]:8080/" "http://[::]:8080/" "http://0.0.0.0:8080/"; do
  code=$(curl -s -o "$WORKDIR/wf-block.json" -w '%{http_code}' "${WF[@]}" -d "{\"url\":\"$u\"}" "$BASE/v1/web/fetch")
  [[ "$code" == 403 ]] || fail "web fetch $u returned $code, want 403: $(cat "$WORKDIR/wf-block.json")"
done
code=$(curl -s -o /dev/null -w '%{http_code}' "${WF[@]}" -d '{"url":"file:///etc/passwd"}' "$BASE/v1/web/fetch")
[[ "$code" == 400 ]] || fail "web fetch file:// returned $code, want 400"
# Redirect/rebinding fixture: the container's own hostname resolves (via its
# /etc/hosts entry, present at dad's start) to a private address while serving
# a redirect to the metadata IP. The dial guard judges the resolved
# addresses and refuses before dialing. (The public-first-hop cases — a real
# redirect to a private second hop, and a private subresource from a public
# page — follow below in the pubfixture block.)
cat >"$WORKDIR/redir.js" <<'JS'
const http = require('http');
http.createServer((req, res) => {
  res.writeHead(302, { Location: 'http://169.254.169.254/latest/meta-data/' });
  res.end();
}).listen(18080, '0.0.0.0');
JS
$DOCKER cp "$WORKDIR/redir.js" "$NAME:/tmp/redir.js" >/dev/null
$DOCKER exec -d "$NAME" node /tmp/redir.js
sleep 1
chost=$($DOCKER exec "$NAME" hostname)
code=$(curl -s -o "$WORKDIR/wf-redir.json" -w '%{http_code}' "${WF[@]}" -d "{\"url\":\"http://$chost:18080/\"}" "$BASE/v1/web/fetch")
[[ "$code" == 403 ]] || fail "web fetch private-resolving fixture returned $code, want 403: $(cat "$WORKDIR/wf-redir.json")"
# Public-first-hop fixture: pubfixture.test resolves (via --add-host, present
# at dad's start) to 203.0.113.1, a TEST-NET address dad's classifier treats
# as public; scripts/ipalias.go adds that address to the container's lo (the
# image has no iproute2), where the node fixture listens on all interfaces.
# The only nftables rules ahead of the lo accept drop never-legitimate
# destinations (unspecified/multicast/reserved); TEST-NET is not among
# them, so the alias still passes. This exercises the deferred cases for real: a
# redirect from an allowed first hop to a private second hop, and a private
# subresource fetched from an allowed page.
command -v go >/dev/null || fail "go toolchain required to build scripts/ipalias.go (the lo-alias fixture helper)"
go build -trimpath -o "$WORKDIR/ipalias" "$(dirname "$0")/ipalias.go" || fail "build ipalias helper"
$DOCKER cp "$WORKDIR/ipalias" "$NAME:/tmp/ipalias" >/dev/null
$DOCKER exec "$NAME" /tmp/ipalias lo 203.0.113.1/32 >/dev/null || fail "add fixture alias 203.0.113.1 to lo"
cat >"$WORKDIR/pubfixture.js" <<'JS'
const http = require('http');
http.createServer((req, res) => {
  if (req.url.startsWith('/redir')) {
    res.writeHead(302, { Location: 'http://169.254.169.254/latest/meta-data/' });
    res.end();
    return;
  }
  if (req.url.startsWith('/sub')) {
    res.writeHead(200, { 'Content-Type': 'text/html' });
    res.end(
      '<html><head><title>fixture</title></head><body><div id="r">pending</div>' +
        "<script>fetch('http://127.0.0.1:8080/healthz').then(function(){document.getElementById('r').textContent='SUBRESOURCE-LOADED';}).catch(function(){document.getElementById('r').textContent='SUBRESOURCE-BLOCKED';});</script>" +
        '</body></html>',
    );
    return;
  }
  res.writeHead(200, { 'Content-Type': 'text/html' });
  res.end('<html><head><title>pubfixture</title></head><body><h1>Pubfixture</h1><p>PUBFIXTURE-OK serves this page from a public-looking first hop for the fetch guard tests.</p></body></html>');
}).listen(18081, '0.0.0.0');
JS
$DOCKER cp "$WORKDIR/pubfixture.js" "$NAME:/tmp/pubfixture.js" >/dev/null
$DOCKER exec -d "$NAME" node /tmp/pubfixture.js
sleep 1
# The first hop itself is fetchable (proves the fixture is reachable, not refused).
webfetch "http://pubfixture.test:18081/" >"$WORKDIR/wf-pub.json" || fail "web fetch pubfixture first hop"
grep -Eq 'PUBFIXTURE-OK|"title":"pubfixture"' "$WORKDIR/wf-pub.json" || fail "pubfixture first-hop content missing: $(cat "$WORKDIR/wf-pub.json")"
# Redirect to a private second hop: refused in both phases.
code=$(curl -s -o "$WORKDIR/wf-pubredir.json" -w '%{http_code}' "${WF[@]}" -d '{"url":"http://pubfixture.test:18081/redir"}' "$BASE/v1/web/fetch")
[[ "$code" == 403 ]] || fail "web fetch redirect-to-private returned $code, want 403: $(cat "$WORKDIR/wf-pubredir.json")"
grep -q '"category":3' "$WORKDIR/wf-pubredir.json" || fail "static redirect refusal missing category 3: $(cat "$WORKDIR/wf-pubredir.json")"
code=$(curl -s -o "$WORKDIR/wf-pubredir-render.json" -w '%{http_code}' "${WF[@]}" -d '{"url":"http://pubfixture.test:18081/redir","render":"always"}' "$BASE/v1/web/fetch")
[[ "$code" == 403 ]] || fail "render redirect-to-private returned $code, want 403: $(cat "$WORKDIR/wf-pubredir-render.json")"
grep -q '"category":2' "$WORKDIR/wf-pubredir-render.json" || fail "render redirect refusal missing category 2: $(cat "$WORKDIR/wf-pubredir-render.json")"
# Private subresource from a public page: the page renders, the loopback
# fetch inside it is refused (SUBRESOURCE-BLOCKED, never LOADED).
webfetch "http://pubfixture.test:18081/sub" always >"$WORKDIR/wf-pubsub.json" || fail "web fetch pubfixture subresource page"
grep -q 'SUBRESOURCE-BLOCKED' "$WORKDIR/wf-pubsub.json" || fail "private subresource was not blocked: $(cat "$WORKDIR/wf-pubsub.json")"
grep -q 'SUBRESOURCE-LOADED' "$WORKDIR/wf-pubsub.json" && fail "private subresource unexpectedly LOADED"
# Render path: isolated context, visible page untouched, no leftover targets.
page_targets() {
  $DOCKER exec "$NAME" sh -c 'curl -s http://127.0.0.1:9222/json/list' |
    python3 -I -c 'import json,sys; print(sum(1 for t in json.load(sys.stdin) if t.get("type")=="page"))'
}
webfetch "https://example.com/" always >"$WORKDIR/wf-render.json" || fail "web fetch render example.com"
grep -q '"rendered_js":true' "$WORKDIR/wf-render.json" || fail "render=always did not render"
grep -q 'Example Domain' "$WORKDIR/wf-render.json" || fail "rendered content missing"
[[ "$(page_targets)" == 1 ]] || fail "render left extra page targets: $(page_targets)"
# Rendering a private target fails in the render phase too.
code=$(curl -s -o /dev/null -w '%{http_code}' "${WF[@]}" -d '{"url":"http://127.0.0.1:8080/","render":"always"}' "$BASE/v1/web/fetch")
[[ "$code" == 403 ]] || fail "render private target returned $code, want 403"
# Sequential renders leave no extra contexts.
for _ in 1 2 3; do
  webfetch "https://example.com/" always >"$WORKDIR/wf-render.json" || fail "sequential render"
done
[[ "$(page_targets)" == 1 ]] || fail "sequential renders leaked contexts: $(page_targets)"
# Client cancel disposes the render context promptly.
curl -s -m 0.3 "${WF[@]}" -d '{"url":"https://en.wikipedia.org/wiki/Internet","render":"always"}' "$BASE/v1/web/fetch" >/dev/null 2>&1 || true
for _ in $(seq 1 50); do
  [[ "$(page_targets)" == 1 ]] && break
  sleep 0.1
done
[[ "$(page_targets)" == 1 ]] || fail "cancelled render context was not disposed promptly: $(page_targets) targets"
# Parallel burst respects the category-2 cap (visible page + 2 renders max)
# and every caller eventually succeeds via the queue.
pids=()
for i in 1 2 3 4 5 6; do
  (webfetch "https://example.com/" always >"$WORKDIR/wf-burst-$i.json") &
  pids+=($!)
done
maxtargets=1
running=1
while [[ $running == 1 ]]; do
  running=0
  for p in "${pids[@]}"; do
    kill -0 "$p" 2>/dev/null && running=1
  done
  [[ $running == 1 ]] || break
  n=$(page_targets)
  [[ "$n" -gt "$maxtargets" ]] && maxtargets="$n"
  sleep 0.1
done
wait "${pids[@]}" || fail "parallel burst render failed"
[[ "$maxtargets" -le 3 ]] || fail "category-2 cap exceeded during burst: $maxtargets page targets"
[[ "$(page_targets)" == 1 ]] || fail "burst left extra contexts: $(page_targets)"
# The audit log carries the caller attribution.
$DOCKER logs "$NAME" 2>&1 | grep -q 'web.fetch.*caller=e2e-web' || fail "audit log missing web.fetch caller line"
echo OK

echo "== web fetch saturation (split by default, browser cap 1 held by the visible page) =="
$DOCKER run -d --name "$NAME-web" --cap-add=NET_ADMIN -p 127.0.0.1::8080 \
  -e DAD_TOKEN="$TOKEN" -e DAD_BROWSER_START=boot \
  -e DAD_BROWSER_CONTEXT_MAX=1 -e DAD_WEB_RENDER_QUEUE_MS=300 "$IMAGE" >/dev/null
webport=$($DOCKER port "$NAME-web" 8080 | head -n 1 | awk -F: '{print $NF}')
[[ -n "$webport" ]] || fail "web container: could not determine published port"
WB="http://127.0.0.1:${webport}"
for _ in $(seq 1 100); do
  curl -sf "$WB/healthz" >/dev/null && break
  sleep 0.1
done
curl -sf "$WB/healthz" >/dev/null || fail "web container healthz never answered"
# The visible page's supervisor holds the only browser slot.
for _ in $(seq 1 50); do
  curl -sf "${H[@]}" "$WB/v1/concurrency" | grep -q '"category":"browser","limit":1,"in_use":1' && break
  sleep 0.2
done
code=$(curl -s -o "$WORKDIR/wf-busy.json" -w '%{http_code}' "${WF[@]}" \
  -d '{"url":"https://example.com/","render":"always"}' "$WB/v1/web/fetch")
[[ "$code" == 503 ]] || fail "render=always over cap returned $code, want 503: $(cat "$WORKDIR/wf-busy.json")"
grep -q '"category":2' "$WORKDIR/wf-busy.json" || fail "503 body missing category 2: $(cat "$WORKDIR/wf-busy.json")"
grep -q 'render slots busy' "$WORKDIR/wf-busy.json" || fail "503 body missing render-busy message"
$DOCKER rm -f "$NAME-web" >/dev/null
echo OK

echo "== rootless package tier: dad-apt installs as uid 1000 into a home volume, and it persists =="
# tier_run: a fresh container (the real entrypoint and agent) with the home volume mounted, then a
# command as the default user. Each call removes the previous container, so the second call proves
# the install survived in the volume alone.
tier_run() {
  $DOCKER rm -f "$NAME-tier" >/dev/null 2>&1 || true
  $DOCKER run -d --name "$NAME-tier" --cap-add=NET_ADMIN -v "$HOMEVOL:/home/bot" \
    -e DAD_TOKEN="$TOKEN" -e DAD_BROWSER_START=off -e DAD_AUTOSTART_APPS=0 "$IMAGE" >/dev/null
  # The image now starts as root (for the egress ruleset) and drops to bot
  # in the entrypoint; exec would otherwise default to root, so pin bot.
  $DOCKER exec --user 1000:1000 "$NAME-tier" bash -c "$1"
}
# shellcheck disable=SC2016 # expands inside the container
tier_run '
  set -eux
  [ "$(id -u)" = 1000 ]
  ! command -v jq && ! command -v figlet
  dad-apt install jq figlet
  [ "$(jq -cn "{tier:1}")" = "{\"tier\":1}" ]       # library (libjq/libonig) bound in
  figlet hi | grep -q "|_|"                            # data dir /usr/share/figlet + alternative
  dad-apt exec ls /usr/share/figlet | grep -q standard.flf
  [ ! -e /usr/bin/jq ] && [ ! -e /usr/share/figlet ]   # the image itself is untouched
' >"$WORKDIR/tier1.log" 2>&1 || { cat "$WORKDIR/tier1.log" >&2; fail "dad-apt install as uid 1000"; }
# shellcheck disable=SC2016 # expands inside the container
tier_run '
  set -eux
  dad-apt list | grep -q "^jq"
  [ "$(jq -cn "{persisted:true}")" = "{\"persisted\":true}" ]
  figlet ok | grep -q "|"
  dad-apt remove figlet
  ! command -v figlet
  jq --version
' >"$WORKDIR/tier2.log" 2>&1 || { cat "$WORKDIR/tier2.log" >&2; fail "dad-apt packages did not persist in the home volume"; }
$DOCKER rm -f "$NAME-tier" >/dev/null
echo OK

echo "E2E passed"
