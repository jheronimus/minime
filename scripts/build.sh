#!/bin/sh
# shellcheck shell=sh disable=SC2086
# Host entrypoint for a full image build.
#
# Builds the launcher, then runs the OS and image stages in the builder
# container. Run scripts/build-components.sh, build-erofs.sh and build-image.sh
# directly only from inside that container.

set -eu

BOARD="h700"
while [ $# -gt 0 ]; do
    case "$1" in
        -b | --board)
            BOARD="$2"
            shift 2
            ;;
        -h | --help)
            echo "Usage: $0 [--board h700|rk3566]"
            exit 0
            ;;
        *)
            echo "Unknown argument: $1" >&2
            exit 2
            ;;
    esac
done

case "$BOARD" in
    h700 | rk3566) ;;
    *)
        echo "ERROR: unsupported board '$BOARD' (supported: h700, rk3566)" >&2
        exit 1
        ;;
esac

MINIME_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
REGISTRY_IMAGE="${REGISTRY_IMAGE:-ghcr.io/jheronimus/minime-builder:latest}"
BUILDER_IMAGE="${BUILDER_IMAGE:-minime-alpine-builder:local}"
PODMAN_CMD="${PODMAN_CMD:-$(command -v podman 2>/dev/null || command -v docker 2>/dev/null || echo podman)}"

# An arm64 host (CI's ubuntu-24.04-arm) rejects --platform linux/arm64 with
# "unknown version specified" in crun; run natively there instead.
case "$(uname -m)" in
    aarch64 | arm64) PLATFORM_ARGS="" ;;
    *) PLATFORM_ARGS="--platform linux/arm64" ;;
esac

"${MINIME_ROOT}/scripts/build-launcher.sh"

mkdir -p "${HOME}/alpine-output/${BOARD}" "${HOME}/alpine-ccache" "${HOME}/alpine-dl/src"

if [ -z "${FORCE_BUILD_CONTAINER:-}" ] && $PODMAN_CMD image inspect "$BUILDER_IMAGE" >/dev/null 2>&1; then
    echo "Builder image $BUILDER_IMAGE already exists locally"
elif [ -z "${FORCE_BUILD_CONTAINER:-}" ] && $PODMAN_CMD pull "$REGISTRY_IMAGE"; then
    $PODMAN_CMD tag "$REGISTRY_IMAGE" "$BUILDER_IMAGE"
    echo "Pulled $REGISTRY_IMAGE and tagged as $BUILDER_IMAGE"
else
    echo "Building $BUILDER_IMAGE locally..."
    $PODMAN_CMD build -t "$BUILDER_IMAGE" $PLATFORM_ARGS "${MINIME_ROOT}/container"
fi

$PODMAN_CMD run -i --rm --privileged --user 0:0 $PLATFORM_ARGS \
    --ulimit nofile=65536:65536 -e HOME=/home/builder \
    -v "${MINIME_ROOT}:/minime" \
    -v "${HOME}/alpine-output/${BOARD}:/alpine-output" \
    -v "${HOME}/alpine-ccache:/alpine-ccache" \
    -v "${HOME}/alpine-dl:/alpine-dl" \
    -e 'CROSS_COMPILE=ccache ' -e 'CC=ccache gcc' -e 'CXX=ccache g++' \
    -e PREFIX=/usr \
    -e ARCH=aarch64 \
    -e SDKROOT=/ \
    -e BOARD="$BOARD" \
    "$BUILDER_IMAGE" \
    sh -c "/minime/scripts/build-components.sh --board $BOARD && \
		/minime/scripts/build-erofs.sh --board $BOARD && \
		/minime/scripts/build-image.sh --board $BOARD"
