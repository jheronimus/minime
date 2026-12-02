#!/bin/sh
# Host: cross-build the Go launcher for aarch64 musl and install it into the
# rootfs later via build-components.sh.
#
# ScreenScraper developer credentials are baked in here, on the host, so they
# never reach the builder container, its image history, or the repo. Values
# come from the environment (CI repository secrets) or, locally, from a
# gitignored screenscraper.keys file:

set -eu

MINIME_ROOT="$(cd "$(dirname "$0")/.." && pwd)"

# Environment values win over the local file; keep them aside before sourcing.
ENV_DEV_ID="${SCREENSCRAPER_DEV_ID:-}"
ENV_DEV_PASSWORD="${SCREENSCRAPER_DEV_PASSWORD:-}"
if [ -f "$MINIME_ROOT/screenscraper.keys" ]; then
	# shellcheck source=/dev/null
	. "$MINIME_ROOT/screenscraper.keys"
fi

SS_DEV_ID="${ENV_DEV_ID:-${SCREENSCRAPER_DEV_ID:-}}"
SS_DEV_PASSWORD="${ENV_DEV_PASSWORD:-${SCREENSCRAPER_DEV_PASSWORD:-}}"

MINIME_LDFLAGS="-I /lib/ld-musl-aarch64.so.1"
if [ -n "$SS_DEV_ID" ] && [ -n "$SS_DEV_PASSWORD" ]; then
	MINIME_LDFLAGS="$MINIME_LDFLAGS -X 'main.ssDevID=${SS_DEV_ID}' -X 'main.ssDevPassword=${SS_DEV_PASSWORD}'"
	echo "build-launcher: baking ScreenScraper developer credentials into the launcher"
else
	echo "build-launcher: no ScreenScraper developer credentials; scraper will stay idle" >&2
fi

mkdir -p "${MINIME_ROOT}/build"

cd "$MINIME_ROOT"
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
	go build -ldflags="$MINIME_LDFLAGS" \
	-o build/minime-linux-arm64 ./launcher
