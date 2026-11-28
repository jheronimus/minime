#!/bin/sh
# shellcheck shell=sh
# update.sh: self-update Minime from the GitHub "testing" release.
#
# Detects board (h700/rk3326/rk3566) on-device, downloads the matching OTA
# archive (minime-alpine-<board>.tar.zst), compares it against the installed
# manifest, extracts it onto the SD card, and reboots. User data (roms/,
# bios/, saves/, .minime/config/) is preserved.

set -eu

REPO="jheronimus/minime"
RELEASE="testing"
SDCARD="/mnt/sdcard"
UPDATE_DIR="${SDCARD}/.minime/update"
LOG_FILE="${UPDATE_DIR}/update.log"
PID_FILE="${UPDATE_DIR}/update.pid"
INSTALLED_MANIFEST="${SDCARD}/.minime/manifest.json"

usage() {
	echo "Usage: ${0##*/} [-h|--help]" >&2
	exit 1
}

log() {
	echo "[update] $*"
}

die() {
	log "ERROR: $*" >&2
	exit 1
}

# Detach from the invoking shell (telnet/ssh-safe): re-run under setsid with
# output redirected to the SD-card log so it survives session drop.
detach() {
	mkdir -p "${UPDATE_DIR}"
	if [ -f "${PID_FILE}" ] && kill -0 "$(cat "${PID_FILE}" 2>/dev/null)" 2>/dev/null; then
		echo "[update] ERROR: already running (pid $(cat "${PID_FILE}" 2>/dev/null))" >&2
		exit 1
	fi
	echo "[update] starting in background; log: ${LOG_FILE}"
	UPDATE_DETACHED=1 setsid /bin/sh "$0" "$@" </dev/null >>"${LOG_FILE}" 2>&1 &
	echo $! >"${PID_FILE}"
	exit 0
}

detect_board() {
	compat="$(tr '\0' '\n' </proc/device-tree/compatible 2>/dev/null || true)"
	case "${compat}" in
	*"sun50i-h700"*) echo "h700" ;;
	*"rk3326"*) echo "rk3326" ;;
	*"rk3566"* | *"rk3568"*) echo "rk3566" ;;
	*)
		dtb="$(basename "${SDCARD}/.minime/dtb" 2>/dev/null || true)"
		case "${dtb}" in
		"sun50i-h700-"*) echo "h700" ;;
		"rk3326-"*) echo "rk3326" ;;
		"rk3566-"* | "rk3568-"*) echo "rk3566" ;;
		*) die "cannot detect board (compatible='${compat}' dtb='${dtb}')" ;;
		esac
		;;
	esac
}

json_field() {
	key="$1"
	sed -n "s/.*\"${key}\": *\"\\([^\"]*\\)\".*/\\1/p" | head -n1
}

for arg in "$@"; do
	case "$arg" in
	-h | --help) usage ;;
	*) usage ;;
	esac
done

if [ "${UPDATE_DETACHED:-0}" != "1" ]; then
	detach "$@"
fi

echo $$ >"${PID_FILE}"
trap 'rm -f "${PID_FILE}"' EXIT

BOARD="$(detect_board)"
ARCHIVE="${UPDATE_DIR}/minime-alpine-${BOARD}.tar.zst"
URL="https://github.com/${REPO}/releases/download/${RELEASE}/minime-alpine-${BOARD}.tar.zst"

log "board=${BOARD} url=${URL}"

[ -d "${SDCARD}" ] || die "no SD card at ${SDCARD}"

mkdir -p "${UPDATE_DIR}"
if command -v curl >/dev/null 2>&1; then
	if ! curl -L --fail --show-error -o "${ARCHIVE}" "${URL}"; then
		rm -f "${ARCHIVE}"
		die "download failed for ${URL}"
	fi
elif command -v wget >/dev/null 2>&1; then
	if ! wget -q -O "${ARCHIVE}" "${URL}"; then
		rm -f "${ARCHIVE}"
		die "download failed for ${URL}"
	fi
else
	die "neither curl nor wget is available on this image"
fi

SIZE="$(wc -c <"${ARCHIVE}" 2>/dev/null || echo 0)"
log "downloaded ${SIZE} bytes"

REMOTE_MANIFEST="$(unzstd -c "${ARCHIVE}" 2>/dev/null | tar -xOf - ./.minime/manifest.json 2>/dev/null || true)"
if [ -n "${REMOTE_MANIFEST}" ] && [ -f "${INSTALLED_MANIFEST}" ]; then
	rem_board="$(printf '%s' "${REMOTE_MANIFEST}" | json_field board)"
	rem_commit="$(printf '%s' "${REMOTE_MANIFEST}" | json_field minime_commit)"
	loc_board="$(json_field board <"${INSTALLED_MANIFEST}")"
	loc_commit="$(json_field minime_commit <"${INSTALLED_MANIFEST}")"

	if [ "${rem_board}" = "${loc_board}" ] &&
		[ "${rem_commit}" = "${loc_commit}" ] &&
		[ -n "${rem_commit}" ] && [ "${rem_commit}" != "unknown" ]; then
		log "already up to date (${rem_board} ${rem_commit})"
		rm -f "${ARCHIVE}"
		rmdir "${UPDATE_DIR}" 2>/dev/null || true
		exit 0
	fi
fi

log "installing ${SIZE} bytes (${rem_board:-${BOARD}} ${rem_commit:-?})..."

/etc/init.d/minime stop >/dev/null 2>&1 || true
killall -9 minime 2>/dev/null || true
sleep 1

unzstd -c "${ARCHIVE}" | tar -xf - -C "${SDCARD}"

[ -f "${INSTALLED_MANIFEST}" ] ||
	die "install incomplete: .minime/manifest.json missing; leaving archive at ${ARCHIVE}"

rm -f "${ARCHIVE}"

log "update installed; flushing filesystem..."
sync
mount -o remount,ro "${SDCARD}" 2>/dev/null || true
sync
sleep 2

log "rebooting"
reboot
exit 0
