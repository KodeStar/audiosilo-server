# syntax=docker/dockerfile:1
#
# AudioSilo server image. The web player is NOT vendored in this repo; it is baked
# in here at image-build time from a pinned, prebuilt frontend image so the server
# and the bundled player ship as one known-compatible artifact. Updating either is
# a new image + `docker pull` - the web build never lives in the /data volume.

# Pinned prebuilt web player image (audiosilo-frontend CI publishes a tiny image
# holding only its static web export, built with baseUrl=/web). Override per
# release: --build-arg WEB_IMAGE=ghcr.io/<owner>/audiosilo-web:<version> (the
# reference must be lowercase). Declared before any FROM so it is usable in the
# web stage's FROM below. To build a server-only image (web_player off, /web
# unmounted), comment out the web stage and the COPY --from=web line.
ARG WEB_IMAGE=ghcr.io/kodestar/audiosilo-web:latest
# The web image is static files FROM scratch, published for linux/amd64 only, so
# every target platform (and an arm64 host) takes that copy. Override for a
# locally built web image of another platform.
ARG WEB_PLATFORM=linux/amd64

# --- build the admin console (admin-ui/) -----------------------------------------
# A static Vite build embedded into the binary (internal/web/adminui). Built on
# the build host's platform: the output is plain JS/CSS, identical for every arch.
FROM --platform=$BUILDPLATFORM node:24-alpine AS admin
WORKDIR /src/admin-ui
COPY admin-ui/package.json admin-ui/package-lock.json ./
# The npm cache is a cache mount (local rebuilds); node_modules stays in the
# layer, so image.yml's gha cache restores it.
RUN --mount=type=cache,target=/root/.npm npm ci
COPY admin-ui/ ./
# vite.config.ts writes to ../internal/web/adminui/dist (embedded by the Go build).
RUN npm run build

# --- build the Go server -------------------------------------------------------
# Pinned to the build host's platform: multi-arch legs cross-compile via
# GOOS/GOARCH instead of running the whole Go toolchain under QEMU emulation
# (which made the arm64 image build many times slower).
#
# SQLITE_ENGINE=native (the default) builds the native C SQLite in (the store's
# sqlite_native engine, see SQLite in CONVENTIONS.md), linked statically against
# glibc: one static binary, so the Alpine image below runs it as it is, and with
# glibc's allocator, not musl's (musl's cost a first scan 27% against the
# pure-Go engine; glibc's runs it 6% faster). The Debian-based Go image has gcc
# and glibc's static libraries; a cross leg adds the target's cross compiler.
# netgo and osusergo keep the static binary off glibc's NSS, and
# sqlite_omit_load_extension off dlopen. SQLITE_ENGINE=modernc builds the
# pure-Go engine without cgo, as before. Keep the tags and the static link in
# step with .goreleaser.yml's audiosilo-linux build (the native tarballs).
FROM --platform=$BUILDPLATFORM golang:1.26 AS build
WORKDIR /src
# Modules first, before the stage's ARGs: a RUN sees every ARG the stage declares
# above it, so a per-arch or per-run value there would bust this layer, which
# both legs share.
# No cache mount: image.yml's gha cache stores layers, not mounts. Pin a tagged
# audiosilo-meta (see Community metadata lookup in CONVENTIONS.md), or Go
# git-clones that 4 GiB repo.
COPY go.mod go.sum ./
RUN go mod download
ARG SQLITE_ENGINE=native
# Target platform for the cross-compile, set by BuildKit per leg (the cache
# mounts need BuildKit, so the legacy builder no longer builds this file).
ARG TARGETOS TARGETARCH BUILDARCH
RUN if [ "$SQLITE_ENGINE" = native ] && [ -n "$TARGETARCH" ] && [ "$TARGETARCH" != "$BUILDARCH" ]; then \
      case "$TARGETARCH" in \
        arm64) pkgs="gcc-aarch64-linux-gnu libc6-dev-arm64-cross" ;; \
        amd64) pkgs="gcc-x86-64-linux-gnu libc6-dev-amd64-cross" ;; \
        *) echo "no cross compiler for $TARGETARCH" >&2; exit 1 ;; \
      esac; \
      apt-get update && apt-get install -y --no-install-recommends $pkgs && rm -rf /var/lib/apt/lists/*; \
    fi
COPY . .
COPY --from=admin /src/internal/web/adminui/dist ./internal/web/adminui/dist
# Release version stamped into the binary (reported by GET /server, the admin
# console and the web player). image.yml passes the release tag on a v* tag and
# dev-<short sha> otherwise (:edge, dispatch); defaults to dev. Declared last:
# it changes every run.
ARG VERSION=dev
# The Go build cache mount speeds up local rebuilds; a fresh CI runner starts
# it empty (the gha cache does not carry mounts).
RUN --mount=type=cache,target=/root/.cache/go-build set -e; \
    ldflags="-s -w -X github.com/kodestar/audiosilo-server/internal/api.Version=${VERSION}"; \
    if [ "$SQLITE_ENGINE" = native ]; then \
      cc=gcc; \
      if [ -n "$TARGETARCH" ] && [ "$TARGETARCH" != "$BUILDARCH" ]; then \
        case "$TARGETARCH" in arm64) cc=aarch64-linux-gnu-gcc ;; amd64) cc=x86_64-linux-gnu-gcc ;; esac; \
      fi; \
      CGO_ENABLED=1 CC=$cc GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
        -tags "sqlite_native sqlite_fts5 sqlite_preupdate_hook sqlite_omit_load_extension netgo osusergo" \
        -ldflags="$ldflags -linkmode external -extldflags -static" \
        -o /out/audiosilo ./cmd/audiosilo; \
    else \
      CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
        -ldflags="$ldflags" -o /out/audiosilo ./cmd/audiosilo; \
    fi

# --- pin the prebuilt web player ----------------------------------------------
FROM --platform=$WEB_PLATFORM ${WEB_IMAGE} AS web

# --- final image ---------------------------------------------------------------
# Track the current stable Alpine (3.20 went EOL in April 2026). Named for
# image.yml's no-cache-filters: CI runs this stage's apk add on every build, so
# ffmpeg and ca-certificates carry Alpine's latest fixes, never a cached layer's.
FROM alpine:3.24 AS runtime
RUN apk add --no-cache ca-certificates ffmpeg su-exec
COPY --from=build /out/audiosilo /usr/local/bin/audiosilo
COPY --from=web   /web           /app/web
COPY docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh
# The server statically links glibc (LGPL-2.1-or-later): its notice ships with it.
COPY NOTICE /usr/share/doc/audiosilo/NOTICE
RUN chmod +x /usr/local/bin/docker-entrypoint.sh
# Default to uid/gid 1000; override with PUID/PGID to match your data dir's owner
# (Unraid: 99/100). The entrypoint chowns /data (stopping at a folder mounted inside
# it) and AUDIOSILO_BACKUP_DIR, checks the folders as that user
# (scripts/test-entrypoint.sh) and drops to it.
ENV AUDIOSILO_WEB_DIR=/app/web \
    PUID=1000 \
    PGID=1000
VOLUME /data
EXPOSE 8080
# Liveness: the server asks its own /healthz on the bind address and TLS mode
# config.yaml and the AUDIOSILO_* environment give it (no curl needed;
# server#217; under tls.mode autocert, without a cached certificate not yet due
# for renewal, only that its TLS listener answers and how long the start under
# way has run, from the data folder's starting.json, see launcher.Healthcheck).
# The entrypoint's healthcheck mode runs it on the data folder the start
# resolved from the command's --data, as PUID:PGID: Docker starts a check as
# root, past the entrypoint, and root may not read config.yaml (an NFS share
# with root_squash). This only marks the container unhealthy: an orchestrator's
# liveness probe or an autoheal sidecar restarts it (see the README). The
# server listens before it opens the database and answers "starting" (healthy)
# through a first start's or an upgrade's migrations, until the start has run
# thirty minutes (a stuck start: unhealthy). The ten-minute start period only
# covers the moments before it listens: Docker ends it at the first check that
# passes, the first "starting" answer included.
HEALTHCHECK --interval=30s --timeout=10s --start-period=10m --retries=3 \
    CMD ["docker-entrypoint.sh", "healthcheck"]
ENTRYPOINT ["docker-entrypoint.sh"]
CMD ["audiosilo", "--data", "/data"]
