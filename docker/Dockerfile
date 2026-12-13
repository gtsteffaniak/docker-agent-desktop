# syntax=docker/dockerfile:1.7
#
# docker-agent-desktop runtime image: a web desktop with GTK 3 apps, a headless browser and the agent.
#
# Stages (only the runtime stage is shipped):
#   agent    Go binary for dad. Module and build caches are BuildKit cache mounts.
#   module   The GTK keyboard module (libdad-windows.so), built against the runtime's GTK.
#   playwright  playwright-core from docker/playwright/package-lock.json (npm ci, no browsers).
#   proot    PRoot built from a pinned upstream release (Debian's 5.1.0 cannot handle statx).
#   rootfs   Debian trixie with the apps, Chromium and Node, upgraded to the current archive.
#   runtime  FROM scratch: the rootfs copied in as one layer, then the agent and config.
#
# Build:    DOCKER_BUILDKIT=1 docker build -f docker/Dockerfile -t docker-agent-desktop:dev .
# Options:  --build-arg WITH_SSH_CLIENT=false   leave out the OpenSSH client
#           --build-arg WITH_EMOJI_FONT=1        add colour emoji (fonts-noto-color-emoji, off by default)
#
# Base image: DEBIAN_IMAGE is pinned by digest so builds are reproducible. `make bump-base`
# re-resolves debian:trixie-slim and rewrites the pin (see docs/image.md). The rootfs stage runs
# apt-get upgrade, so security fixes newer than the pinned base still land on every rebuild.
#
# Runtime: the image starts as root so the entrypoint can install nftables egress rules
# (CAP_NET_ADMIN, see DAD_EGRESS in docs/configuration.md), then drops every privilege into the
# unprivileged user "bot" (uid 1000) via setpriv before starting dad. dad, Chromium and the GTK
# apps therefore all run as bot with no capabilities, and cannot alter the firewall afterwards.
# dad-apt installs Debian packages without root into /home/bot (proot tier, persists with a home
# volume); for system-wide installs, use docker exec -u root with apt-get, or build a derived
# image. Build-time package lists are not supported.

ARG DEBIAN_IMAGE=debian:trixie-slim@sha256:a72b4433de1cf7d6bae0c4cee74d0547f58601a643b3375f070c51600d63b6b2

FROM golang:1.27-bookworm AS agent
ENV CGO_ENABLED=0
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download
COPY internal ./internal
COPY cmd/dad ./cmd/dad
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go build -trimpath -ldflags="-s -w" -o /out/dad ./cmd/dad

FROM ${DEBIAN_IMAGE} AS module
RUN rm -f /etc/apt/apt.conf.d/docker-clean \
 && echo 'Binary::apt::APT::Keep-Downloaded-Packages "true";' > /etc/apt/apt.conf.d/keep-cache
RUN --mount=type=cache,target=/var/cache/apt,sharing=locked \
    --mount=type=cache,target=/var/lib/apt,sharing=locked \
    DEBIAN_FRONTEND=noninteractive apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    gcc libc6-dev libgtk-3-dev pkg-config
COPY cmd/dad-windows/module.c /src/module.c
# hadolint ignore=SC2046
RUN cc -O2 -Wall -Wno-deprecated-declarations -shared -fPIC -o /src/libdad-windows.so \
    /src/module.c $(pkg-config --cflags --libs gtk+-3.0)

# playwright-core only: the client library. Playwright's browser downloads are skipped; dad-playwright
# attaches to the image's own Chromium over CDP. npm stays in this stage and is not shipped.
FROM ${DEBIAN_IMAGE} AS playwright
ENV PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1
RUN --mount=type=cache,target=/var/cache/apt,sharing=locked \
    --mount=type=cache,target=/var/lib/apt,sharing=locked \
    rm -f /etc/apt/apt.conf.d/docker-clean \
 && DEBIAN_FRONTEND=noninteractive apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends ca-certificates npm
WORKDIR /opt/dad-playwright
COPY docker/playwright/package.json docker/playwright/package-lock.json ./
RUN --mount=type=cache,target=/root/.npm \
    npm ci --omit=dev --ignore-scripts --no-audit --no-fund \
 && test ! -e node_modules/playwright-core/.local-browsers

# PRoot for dad-apt, the rootless package tier. Debian trixie ships proot 5.1.0, which predates statx
# support: glibc's stat() then misses every bound path, so `ls` of an installed package directory
# fails. v5.5.0 handles it. The source tarball is pinned by commit and sha256.
FROM ${DEBIAN_IMAGE} AS proot
ARG PROOT_COMMIT=25dc6a3134891f98a79f57ce1c2c1b23ff15cad1
ARG PROOT_SHA256=6adb0d808dad47d66f503d6d5a699b455ac1a0a519b905378be4ffc0af92f40e
SHELL ["/bin/bash", "-o", "pipefail", "-c"]
RUN --mount=type=cache,target=/var/cache/apt,sharing=locked \
    --mount=type=cache,target=/var/lib/apt,sharing=locked \
    rm -f /etc/apt/apt.conf.d/docker-clean \
 && DEBIAN_FRONTEND=noninteractive apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    ca-certificates curl gcc libc6-dev libtalloc-dev make pkg-config
WORKDIR /src
RUN curl -fsSL -o proot.tar.gz "https://github.com/proot-me/proot/archive/${PROOT_COMMIT}.tar.gz" \
 && echo "${PROOT_SHA256}  proot.tar.gz" | sha256sum -c - \
 && tar -xzf proot.tar.gz --strip-components=1 \
 && make -C src proot \
 && strip src/proot \
 && src/proot --version | grep -q 'process_vm = yes, seccomp_filter = yes'

FROM ${DEBIAN_IMAGE} AS rootfs
ARG WITH_SSH_CLIENT=true
# Colour emoji font, ~10 MB. Off by default; 1 or true installs it.
ARG WITH_EMOJI_FONT=false
COPY docker/dpkg-excludes.cfg /etc/dpkg/dpkg.cfg.d/50-dad
RUN rm -f /etc/apt/apt.conf.d/docker-clean \
 && echo 'Binary::apt::APT::Keep-Downloaded-Packages "true";' > /etc/apt/apt.conf.d/keep-cache
# The GPU stack is excluded at unpack time by docker/dpkg-excludes.cfg, so it is never written.
# Headless Chromium runs with --disable-gpu, so none of it is loaded. apt-get upgrade brings base
# packages (libssl3t64, zlib1g, ...) up to the archive; the runtime stage below flattens the result,
# so the copies replaced here are not kept in a lower layer.
# hadolint ignore=SC2086,DL3005
RUN --mount=type=cache,target=/var/cache/apt,sharing=locked \
    --mount=type=cache,target=/var/lib/apt,sharing=locked \
    set -eux; \
    pkgs="ca-certificates curl nftables util-linux tini dbus-x11 libgtk-3-bin hicolor-icon-theme librsvg2-common \
          lxterminal mousepad thunar chromium fonts-liberation nodejs libtalloc2"; \
    if [ "$WITH_SSH_CLIENT" = "true" ]; then pkgs="$pkgs openssh-client"; fi; \
    case "$WITH_EMOJI_FONT" in 1|true) pkgs="$pkgs fonts-noto-color-emoji" ;; esac; \
    DEBIAN_FRONTEND=noninteractive apt-get update; \
    DEBIAN_FRONTEND=noninteractive apt-get upgrade -y --no-install-recommends; \
    DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends $pkgs; \
    rm -rf /var/lib/apt/lists/* /var/log/apt /var/log/dpkg.log /var/cache/debconf/*-old; \
    groupadd -g 1000 bot; \
    useradd -m -u 1000 -g 1000 -s /bin/bash bot
COPY --from=playwright /opt/dad-playwright/node_modules /usr/local/lib/dad-playwright/node_modules
COPY --from=proot /src/src/proot /usr/local/bin/proot

# The shipped image starts from scratch so the base layer and the apt layer are one layer: files the
# upgrade replaced exist once, not twice (dive no longer reports the base's libssl/libcrypto as
# wasted). The agent, module and config are later, small layers so code changes do not re-copy
# the rootfs.
FROM scratch AS runtime
# hadolint ignore=DL3067
COPY --from=rootfs / /

COPY --from=agent /out/dad /usr/local/bin/dad
COPY --from=module /src/libdad-windows.so /usr/local/lib/gtk-3.0/3.0.0/modules/libdad-windows.so
COPY --chmod=0755 docker/rootfs/usr/local/bin/entrypoint.sh docker/rootfs/usr/local/bin/dad-playwright \
     docker/rootfs/usr/local/bin/dad-apt /usr/local/bin/
COPY docker/rootfs/usr/local/lib/dad-playwright/dad-playwright.js /usr/local/lib/dad-playwright/dad-playwright.js
COPY docker/rootfs/etc/dad/apps.d/ /etc/dad/apps.d/

LABEL org.opencontainers.image.title="docker-agent-desktop" \
      org.opencontainers.image.description="Web desktop with GTK 3 apps, a headless browser and an agent API" \
      org.opencontainers.image.licenses="MIT" \
      io.docker-agent-desktop.api-version="1"

# No USER line: the container starts as root so the entrypoint can install the nftables egress
# ruleset (needs CAP_NET_ADMIN granted with --cap-add=NET_ADMIN), then setpriv-drops to
# bot (uid/gid 1000, no capabilities, no_new_privs) and re-execs itself before starting
# broadwayd, D-Bus and dad. To run without the root phase (rootless Docker, Podman, kernels
# without nftables), run with --user 1000:1000 and DAD_EGRESS=open. Existing containers must
# be recreated to gain the capability and this entrypoint.
WORKDIR /home/bot
# No default token: the container refuses to start without DAD_TOKEN.
# FROM scratch carries no ENV from the base, so PATH is set here. ~/.local/bin comes first: dad-apt
# puts its command wrappers there.
ENV PATH=/home/bot/.local/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    GTK_PATH=/usr/local/lib/gtk-3.0 \
    GTK_MODULES=dad-windows \
    NODE_PATH=/usr/local/lib/dad-playwright/node_modules \
    PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1 \
    DAD_CDP_URL=http://127.0.0.1:9222 \
    DAD_EGRESS=public

EXPOSE 8080
HEALTHCHECK --interval=5s --timeout=2s --start-period=8s --retries=6 \
  CMD ["curl", "-sf", "http://127.0.0.1:8080/healthz"]

# tini is PID 1: it reaps orphaned children and forwards signals to the whole process group (-g).
ENTRYPOINT ["/usr/bin/tini", "-g", "--", "/usr/local/bin/entrypoint.sh"]
