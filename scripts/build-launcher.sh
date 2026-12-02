#!/bin/sh
# Host: cross-build the Go launcher for aarch64 musl and install it into the
# rootfs later via build-components.sh.

set -eu

MINIME_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
mkdir -p "${MINIME_ROOT}/build"

cd "$MINIME_ROOT"
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
	go build -ldflags="-I /lib/ld-musl-aarch64.so.1" \
	-o build/minime-linux-arm64 ./launcher
