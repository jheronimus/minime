#!/bin/sh
# shellcheck shell=sh
# Image and update-package builder.
#
# The packaging step, not a compiler: everything it consumes is produced by
# scripts/build.sh (OS artifacts) and by the launcher build (payload).
#
# Stitches the two halves of the system onto a FAT32 SD card image:
#   * the Alpine OS artifacts produced by scripts/build.sh
#     (Image, initramfs.img, system.erofs, *.dtb)
#   * the launcher payload (releases/<name>-base.zip and -extras.zip)
#
# Derived from Minime's packages/image/build.sh. Changes: no --target/--ui
# arguments, the payload zips are unpacked directly instead of a per-UI
# tarball, and the rk3326 branch is gone.
#
# ON-DEVICE PATHS ARE .minime/ -- DELIBERATELY.
# The staging root is .minime/. That name is load-bearing:
# boards/common/boot.cmd hardcodes .minime/kernel, .minime/initramfs,
# .minime/devices/, .minime/boot.log and .minime/overlays (the CPU
# undervolt DTBOs compiled below). Renaming it is a mechanical rename, but it
# is a rename of the single most fragile part of the system -- the path the
# bootloader fatloads -- for cosmetics. It stays until it is done
# deliberately, on hardware, as its own change.
# Repo-internal paths (boards, packages.txt) are ours and are not Minime's.
#
# Usage:
#   scripts/sd-image.sh --board <h700|rk3566> --input-dir <dir>
#       --output-dir <dir> [--payload-dir <dir>] [--release <name>]

set -eu

BOARD="" INPUT_DIR="" OUTPUT_DIR="" PAYLOAD_DIR="" RELEASE=""

usage() {
	cat >&2 <<EOF
Usage: $0 --board <h700|rk3566> --input-dir <dir> --output-dir <dir>
          [--payload-dir <dir>] [--release <name>]

  --input-dir   dir holding Image, initramfs.img, system.erofs, *.dtb
                (normally out/<board>)
  --output-dir  where to write the .img.zst and .tar.zst
  --payload-dir dir holding the launcher payload zips (optional)
  --release     release basename, e.g. Minime-20261101
EOF
	exit 1
}

while [ $# -gt 0 ]; do
	case "$1" in
	--board)
		BOARD="$2"
		shift 2
		;;
	--input-dir)
		INPUT_DIR="$2"
		shift 2
		;;
	--output-dir)
		OUTPUT_DIR="$2"
		shift 2
		;;
	--payload-dir)
		PAYLOAD_DIR="$2"
		shift 2
		;;
	--release | --minime-release)
		RELEASE="$2"
		shift 2
		;;
	-h | --help) usage ;;
	*)
		echo "Unknown arg: $1" >&2
		usage
		;;
	esac
done

if [ -z "$BOARD" ] || [ -z "$INPUT_DIR" ] || [ -z "$OUTPUT_DIR" ]; then
	echo "ERROR: --board, --input-dir and --output-dir are all required." >&2
	usage
fi

case "$BOARD" in
rk3566 | h700) ;;
*)
	echo "ERROR: unsupported board '$BOARD' (supported: h700, rk3566)" >&2
	exit 1
	;;
esac

MINIME_ROOT="${MINIME_ROOT:-$(cd "$(dirname "$0")/.." && pwd)}"
BOARD_DIR="${MINIME_ROOT}/boards/${BOARD}"
COMMON_DIR="${MINIME_ROOT}/boards/common"
BOOTLOADER_DIR="${MINIME_ROOT}/bootloader/${BOARD}/out"

[ -d "$BOARD_DIR" ] || {
	echo "ERROR: no board dir $BOARD_DIR" >&2
	exit 1
}
PAYLOAD_DIR="${PAYLOAD_DIR:-${MINIME_ROOT}/releases}"
mkdir -p "$OUTPUT_DIR"

if [ -z "$RELEASE" ]; then
	RELEASE="minime-$(date +%Y%m%d)"
fi

WORK_TMP="$(mktemp -d)"
trap 'rm -rf "${WORK_TMP}"' EXIT
STAGE_DIR="${WORK_TMP}/stage"
BINARIES_DIR="${WORK_TMP}/binaries"
ROOTPATH_TMP="${WORK_TMP}/rootpath"
mkdir -p "$OUTPUT_DIR" "$BINARIES_DIR" "$ROOTPATH_TMP" \
	"${STAGE_DIR}/.minime/devices" "${STAGE_DIR}/.minime/config/bluetooth"

# --- 1. Stage the OS payload ------------------------------------------------

for f in Image:kernel initramfs.img:initramfs system.erofs:system; do
	src="${f%%:*}"
	dst="${f##*:}"
	[ -f "${INPUT_DIR}/${src}" ] || {
		echo "ERROR: ${src} missing in ${INPUT_DIR}" >&2
		exit 1
	}
	cp -f "${INPUT_DIR}/${src}" "${STAGE_DIR}/.minime/${dst}"
done
cp -f "${INPUT_DIR}"/*.dtb "${STAGE_DIR}/.minime/devices/" 2>/dev/null || true

DEFAULT_DEVICE=""
if [ -f "${BOARD_DIR}/boot.env" ]; then
	DEFAULT_DEVICE="$(grep '^DEFAULT_DEVICE=' "${BOARD_DIR}/boot.env" | head -1 | cut -d= -f2- | tr -d '"' || true)"
fi
if [ -n "$DEFAULT_DEVICE" ] && [ -f "${STAGE_DIR}/.minime/devices/${DEFAULT_DEVICE}" ]; then
	cp -f "${STAGE_DIR}/.minime/devices/${DEFAULT_DEVICE}" "${STAGE_DIR}/.minime/dtb"
else
	first_dtb="$(find "${STAGE_DIR}/.minime/devices" -name '*.dtb' 2>/dev/null | sort | head -1 || true)"
	[ -n "$first_dtb" ] && cp -f "$first_dtb" "${STAGE_DIR}/.minime/dtb" ||
		echo "WARNING: no DTBs found in ${INPUT_DIR}; boot.cmd will fall back to its built-in default_device" >&2
fi

# Compile the board's device-tree overlays, if any (e.g. the RK3566 CPU
# undervolt levels that boot.cmd applies from .minime/overlays/). The overlay
# is selected at boot by `undervolt=` in .minime/config/device.cfg, generated
# by boards/common/scripts/device.sh.
OVERLAY_SRC_DIR="${BOARD_DIR}/dtbo"
if [ -d "$OVERLAY_SRC_DIR" ]; then
	command -v dtc >/dev/null 2>&1 || {
		echo "ERROR: dtc is required to compile ${OVERLAY_SRC_DIR}/*.dts" >&2
		exit 1
	}
	mkdir -p "${STAGE_DIR}/.minime/overlays"
	for overlay_dts in "${OVERLAY_SRC_DIR}"/*.dts; do
		[ -f "$overlay_dts" ] || continue
		dtbo_name="$(basename "$overlay_dts" .dts).dtbo"
		dtc -@ -I dts -O dtb -o "${STAGE_DIR}/.minime/overlays/${dtbo_name}" "$overlay_dts"
	done
	echo "[image] compiled DT overlays: ${STAGE_DIR}/.minime/overlays" >&2
fi

# --- 2. Stage launcher payload (if present) ----------------------------------

log_stage() { printf '[image] %s\n' "$*" >&2; }

base_zip="${PAYLOAD_DIR}/${RELEASE}-base.zip"
if [ ! -f "$base_zip" ]; then
	base_zip="$(find "${PAYLOAD_DIR}" -name '*-base.zip' -type f 2>/dev/null | sort -V | tail -1 || true)"
fi

if [ -n "$base_zip" ] && [ -f "$base_zip" ]; then
	log_stage "unpacking ${base_zip}"
	unzip -q -o "$base_zip" -d "$STAGE_DIR"
	extras_zip="${base_zip%-base.zip}-extras.zip"
	if [ -f "$extras_zip" ]; then
		log_stage "unpacking ${extras_zip}"
		unzip -q -o "$extras_zip" -d "$STAGE_DIR"
	fi

	mkdir -p "${STAGE_DIR}/.system"
	if [ -d "${STAGE_DIR}/SYSTEM" ]; then
		cp -a "${STAGE_DIR}/SYSTEM/." "${STAGE_DIR}/.system/"
		rm -rf "${STAGE_DIR}/SYSTEM"
	fi
	if [ -d "${STAGE_DIR}/BASE" ]; then
		cp -a "${STAGE_DIR}/BASE/." "${STAGE_DIR}/"
		rm -rf "${STAGE_DIR}/BASE"
	fi
	if [ -d "${STAGE_DIR}/EXTRAS" ]; then
		cp -a "${STAGE_DIR}/EXTRAS/." "${STAGE_DIR}/"
		rm -rf "${STAGE_DIR}/EXTRAS"
	fi
else
	log_stage "no payload zip found; staging base OS configuration"
fi

MINIME_COMMIT="$(git -C "$MINIME_ROOT" rev-parse --short HEAD 2>/dev/null || echo unknown)"
cat <<JSON >"${STAGE_DIR}/.minime/manifest.json"
{
  "board": "${BOARD}",
  "release": "${RELEASE}",
  "minime_commit": "${MINIME_COMMIT}",
  "os": "alpine",
  "timestamp": "$(date -u +'%Y-%m-%dT%H:%M:%SZ')"
}
JSON

# --- 3. Boot script and device config ---------------------------------------

if [ -f "${COMMON_DIR}/boot.cmd" ] && [ -f "${BOARD_DIR}/boot.env" ]; then
	BOOTARGS=""
	EXTRA_ENV=""
	# shellcheck source=/dev/null
	. "${BOARD_DIR}/boot.env"
	sed -e "s|@BOOTARGS@|${BOOTARGS}|g" \
		-e "s|@DEFAULT_DEVICE@|${DEFAULT_DEVICE}|g" \
		-e "s|@EXTRA_ENV@|${EXTRA_ENV}|g" \
		"${COMMON_DIR}/boot.cmd" >"${WORK_TMP}/boot.cmd"
	mkimage -C none -A arm -T script -d "${WORK_TMP}/boot.cmd" "${STAGE_DIR}/boot.scr"
fi
if [ -x "${COMMON_DIR}/scripts/device.sh" ]; then
	"${COMMON_DIR}/scripts/device.sh" init-cfg "${STAGE_DIR}/.minime/config/device.cfg"
fi
echo 1 >"${STAGE_DIR}/.minime/config/bluetooth/enabled"

# --- 4. Update package -------------------------------------------------------

PKG_NAME="minime-alpine-${BOARD}-${RELEASE}"
# OTA packages carry the OS and launcher only; roms/ is user content transferred
# onto the card separately. The exclude guards against a payload zip carrying a
# roms/ tree: an update must never deposit files into (or restore entries onto)
# the user's roms directory.
(cd "$STAGE_DIR" && tar --exclude='./roms' -cf - . | zstd -q -9 -T0 >"${OUTPUT_DIR}/${PKG_NAME}.tar.zst")
cp -f "${OUTPUT_DIR}/${PKG_NAME}.tar.zst" "${OUTPUT_DIR}/minime-alpine-${BOARD}.tar.zst"
log_stage "update package: ${OUTPUT_DIR}/${PKG_NAME}.tar.zst"

# --- 4b. Fresh disk image flags (not for OTA) --------------------------------
# Raw images (.img.zst) need partition expansion on first boot; OTA updates must not.
touch "${STAGE_DIR}/.minime/config/first_boot_expand"

# --- 5. Bootloader blobs -----------------------------------------------------

# The bootloader is not built here. The blobs are vendored under
# bootloader/<board>/out/, so image assembly needs no u-boot toolchain.
stage_bootloader_file() {
	src="$1"
	dst="$2"
	if [ ! -f "${src}" ]; then
		echo "WARNING: ${src##*/} not found in ${BOOTLOADER_DIR}; image will not be bootable" >&2
		return 1
	fi
	if ! cp -f "${src}" "${dst}"; then
		# Distinct from "missing": a copy failure is a permissions or space
		# problem, and reporting it as a missing file sends you hunting for
		# the wrong thing.
		echo "ERROR: failed to copy ${src} to ${dst}" >&2
		return 1
	fi
}

if [ -d "$BOOTLOADER_DIR" ]; then
	if [ "${BOARD}" = "h700" ]; then
		stage_bootloader_file "${BOOTLOADER_DIR}/u-boot-sunxi-with-spl.bin" \
			"${BINARIES_DIR}/" || true
		# Staged, not flashed. boards/h700/genimage.cfg puts the LPDDR4 build
		# at offset 8K; this LPDDR3 build sits on the FAT partition as a
		# fallback that initramfs-init.sh only swaps in after measuring
		# vdd-dram at exactly 1200mV. Inert on DDR4 hardware such as the
		# RG35XX SP v1, where that regulator reads 1100mV.
		stage_bootloader_file "${BOOTLOADER_DIR}/u-boot-sunxi-with-spl-ddr3.bin" \
			"${STAGE_DIR}/.minime/u-boot-ddr3.bin" || true
	else
		for f in idbloader.img u-boot.itb; do
			stage_bootloader_file "${BOOTLOADER_DIR}/${f}" "${BINARIES_DIR}/" || true
		done
	fi
else
	echo "ERROR: ${BOOTLOADER_DIR} does not exist; image will not be bootable" >&2
fi

# --- 6. Format FAT32 userdata and run genimage ------------------------------

STAGE_MB="$(du -sm "$STAGE_DIR" | cut -f1)"
VFAT_MB=$((STAGE_MB + 256))
[ "$VFAT_MB" -lt 1040 ] && VFAT_MB=1040
dd if=/dev/zero of="${BINARIES_DIR}/userdata.vfat" bs=1M count="${VFAT_MB}" status=none
mkdosfs -F 32 -s 32 -n minime "${BINARIES_DIR}/userdata.vfat"
[ -f "${STAGE_DIR}/boot.scr" ] && MTOOLS_SKIP_CHECK=1 mcopy -i "${BINARIES_DIR}/userdata.vfat" "${STAGE_DIR}/boot.scr" ::boot.scr
for item in .minime .system; do
	if [ -e "${STAGE_DIR}/${item}" ]; then
		if MTOOLS_SKIP_CHECK=1 mcopy -i "${BINARIES_DIR}/userdata.vfat" -s "${STAGE_DIR}/${item}" ::; then
			MTOOLS_SKIP_CHECK=1 mattrib -i "${BINARIES_DIR}/userdata.vfat" +h "::${item}" || true
		fi
	fi
done
# Anything else in the stage (Tools, Emus, Bios, Roms, etc.).
for item in "${STAGE_DIR}"/*; do
	[ -e "$item" ] || continue
	b="$(basename "$item")"
	[ "$b" = "boot.scr" ] && continue
	case "$b" in
	.minime | .system) continue ;;
	esac
	MTOOLS_SKIP_CHECK=1 mcopy -i "${BINARIES_DIR}/userdata.vfat" -s "$item" ::
done

GENIMAGE_CFG="${BOARD_DIR}/genimage.cfg"
[ -f "$GENIMAGE_CFG" ] || GENIMAGE_CFG="${COMMON_DIR}/genimage.cfg"
cp -f "$GENIMAGE_CFG" "${ROOTPATH_TMP}/genimage.cfg"
sed -i "s/__IMAGE_NAME__/${PKG_NAME}.img/g" "${ROOTPATH_TMP}/genimage.cfg"

genimage --rootpath "${ROOTPATH_TMP}" --tmppath "${WORK_TMP}/genimage.tmp" \
	--inputpath "${BINARIES_DIR}" --outputpath "${OUTPUT_DIR}" \
	--config "${ROOTPATH_TMP}/genimage.cfg"
zstd -q -9 -T0 -f "${OUTPUT_DIR}/${PKG_NAME}.img" -o "${OUTPUT_DIR}/${PKG_NAME}.img.zst"
rm -f "${OUTPUT_DIR}/${PKG_NAME}.img"
cp -f "${OUTPUT_DIR}/${PKG_NAME}.img.zst" "${OUTPUT_DIR}/minime-alpine-${BOARD}.img.zst"
log_stage "image: ${OUTPUT_DIR}/${PKG_NAME}.img.zst"
