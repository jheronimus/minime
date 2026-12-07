#!/bin/sh
# shellcheck shell=sh
# Container: build the SD card image and the OTA update package.
#
# Consumes Image, initramfs.img, system.erofs and DTBs from out/<board>, and
# writes minime-alpine-<board>.img.zst and .tar.zst there.
#
# The staging root is .minime/ -- load-bearing, because
# boards/common/boot.cmd hardcodes .minime/kernel, .minime/initramfs and
# .minime/overlays. Renaming it is a deliberate hardware-verified change.

set -eu

BOARD=""
INPUT_DIR=""
OUTPUT_DIR=""
RELEASE=""

usage() {
    cat >&2 <<EOF
Usage: $0 --board <h700|rk3566> [--input-dir <dir>] [--output-dir <dir>] [--release <name>]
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
        --release)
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

[ -n "$BOARD" ] || {
    echo "ERROR: --board is required." >&2
    usage
}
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

INPUT_DIR="${INPUT_DIR:-${MINIME_ROOT}/out/${BOARD}}"
OUTPUT_DIR="${OUTPUT_DIR:-${INPUT_DIR}}"
[ -n "$RELEASE" ] || RELEASE="minime-$(date +%Y%m%d)"
mkdir -p "$OUTPUT_DIR"

WORK_TMP="$(mktemp -d)"
trap 'rm -rf "${WORK_TMP}"' EXIT
STAGE_DIR="${WORK_TMP}/stage"
BINARIES_DIR="${WORK_TMP}/binaries"
ROOTPATH_TMP="${WORK_TMP}/rootpath"
mkdir -p "$BINARIES_DIR" "$ROOTPATH_TMP" \
    "${STAGE_DIR}/.minime/devices" "${STAGE_DIR}/.minime/config/bluetooth"

log_stage() { printf '[image] %s\n' "$*" >&2; }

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
        echo "WARNING: no DTBs found in ${INPUT_DIR}; boot.cmd will use its default_device" >&2
fi

# Device-tree overlays, selected at boot by `undervolt=` in device.cfg.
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
    log_stage "compiled DT overlays: ${STAGE_DIR}/.minime/overlays"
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

# --- 2. Boot script and device config ----------------------------------------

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

# --- 3. Update package --------------------------------------------------------

PKG_NAME="minime-alpine-${BOARD}-${RELEASE}"
# OTA packages carry the OS and launcher only. roms/ is user content transferred
# separately; the exclude keeps an update from touching the user's roms directory.
(cd "$STAGE_DIR" && tar --exclude='./roms' -cf - . | zstd -q -9 -T0 >"${OUTPUT_DIR}/${PKG_NAME}.tar.zst")
cp -f "${OUTPUT_DIR}/${PKG_NAME}.tar.zst" "${OUTPUT_DIR}/minime-alpine-${BOARD}.tar.zst"
log_stage "update package: ${OUTPUT_DIR}/${PKG_NAME}.tar.zst"

# Raw images expand their partition on first boot; OTA updates must not.
touch "${STAGE_DIR}/.minime/config/first_boot_expand"

# --- 4. Bootloader blobs -----------------------------------------------------

# Vendored under bootloader/<board>/out/; no u-boot toolchain is needed here.
stage_bootloader_file() {
    src="$1"
    dst="$2"
    if [ ! -f "${src}" ]; then
        echo "WARNING: ${src##*/} not found in ${BOOTLOADER_DIR}; image will not be bootable" >&2
        return 1
    fi
    if ! cp -f "${src}" "${dst}"; then
        echo "ERROR: failed to copy ${src} to ${dst}" >&2
        return 1
    fi
}

if [ -d "$BOOTLOADER_DIR" ]; then
    if [ "${BOARD}" = "h700" ]; then
        stage_bootloader_file "${BOOTLOADER_DIR}/u-boot-sunxi-with-spl.bin" \
            "${BINARIES_DIR}/" || true
        # LPDDR3 fallback is staged on the FAT partition; initramfs-init.sh
        # swaps it in only when vdd-dram measures exactly 1200mV.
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

# --- 5. Format FAT32 userdata and run genimage -------------------------------

STAGE_MB="$(du -sm "$STAGE_DIR" | cut -f1)"
VFAT_MB=$((STAGE_MB + 256))
[ "$VFAT_MB" -lt 1040 ] && VFAT_MB=1040
dd if=/dev/zero of="${BINARIES_DIR}/userdata.vfat" bs=1M count="${VFAT_MB}" status=none
mkdosfs -F 32 -s 32 -n minime "${BINARIES_DIR}/userdata.vfat"
if [ -f "${STAGE_DIR}/boot.scr" ]; then
    MTOOLS_SKIP_CHECK=1 mcopy -i "${BINARIES_DIR}/userdata.vfat" "${STAGE_DIR}/boot.scr" ::boot.scr
fi
if [ -e "${STAGE_DIR}/.minime" ]; then
    if MTOOLS_SKIP_CHECK=1 mcopy -i "${BINARIES_DIR}/userdata.vfat" -s "${STAGE_DIR}/.minime" ::; then
        MTOOLS_SKIP_CHECK=1 mattrib -i "${BINARIES_DIR}/userdata.vfat" +h "::.minime" || true
    fi
fi
for item in "${STAGE_DIR}"/*; do
    [ -e "$item" ] || continue
    b="$(basename "$item")"
    [ "$b" = "boot.scr" ] && continue
    case "$b" in
        .minime) continue ;;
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
