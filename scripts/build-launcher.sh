#!/bin/sh
# Host: cross-build the Go launcher for aarch64 musl and install it into the
# rootfs later via build-components.sh.
#
# ScreenScraper developer credentials are baked in here, on the host, so they
# never reach the builder container, its image history, or the repo. Values
# come only from the environment, which the release workflow fills from the
# SCREENSCRAPER_DEV_ID / SCREENSCRAPER_DEV_PASSWORD repository secrets. Local
# builds have no credentials and come out keyless; the scraper stays idle.

set -eu

MINIME_ROOT="$(cd "$(dirname "$0")/.." && pwd)"

SS_DEV_ID="${SCREENSCRAPER_DEV_ID:-}"
SS_DEV_PASSWORD="${SCREENSCRAPER_DEV_PASSWORD:-}"

MINIME_LDFLAGS="-I /lib/ld-musl-aarch64.so.1"
if [ -n "$SS_DEV_ID" ] && [ -n "$SS_DEV_PASSWORD" ]; then
    MINIME_LDFLAGS="$MINIME_LDFLAGS -X 'github.com/jheronimus/minime/launcher/library.ssDevID=${SS_DEV_ID}' -X 'github.com/jheronimus/minime/launcher/library.ssDevPassword=${SS_DEV_PASSWORD}'"
    echo "build-launcher: baking ScreenScraper developer credentials into the launcher"
else
    echo "build-launcher: no ScreenScraper developer credentials; scraper will stay idle" >&2
fi

mkdir -p "${MINIME_ROOT}/build"

cd "$MINIME_ROOT"
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
    go build -ldflags="$MINIME_LDFLAGS" \
    -o build/minime-linux-arm64 ./launcher
