#!/bin/sh
# Build a board bootloader from source and stage the blobs under
# bootloader/<board>/out/. The image build only consumes those blobs.
#
# H700 also builds the SRAM suspend stub and a TF-A BL31 that embeds it, so
# PSCI SYSTEM_SUSPEND ("mem" in /sys/power/state) works on both DRAM variants.
set -eu

usage() {
    echo "Usage: $0 <board> [u-boot-version]" >&2
    echo "  board: h700 | rk3566" >&2
    echo "  H700 defaults to U-Boot 2026.10, the version the suspend stub targets." >&2
    exit 1
}

BOARD="${1:-}"
UBOOT_VERSION="${2:-}"

[ -n "$BOARD" ] || usage

ROOT="$(CDPATH='' cd -- "$(dirname -- "$0")/.." && pwd)"
BL_DIR="${ROOT}/bootloader"
OUT_DIR="${BL_DIR}/${BOARD}/out"
WORK_DIR="${BOOTLOADER_WORK_DIR:-${ROOT}/build-bootloader-tmp}"

case "$BOARD" in
    h700)
        ATF_VERSION="v2.12.0"
        ATF_PLAT="sun50i_h616"
        UBOOT_VERSION="${UBOOT_VERSION:-2026.10}"
        ;;
    rk3566)
        ATF_PLAT=""
        if [ -z "$UBOOT_VERSION" ]; then
            echo "rk3566 needs an explicit U-Boot version" >&2
            usage
        fi
        ;;
    *)
        echo "Unsupported board: ${BOARD}" >&2
        usage
        ;;
esac

mkdir -p "$OUT_DIR" "$WORK_DIR"

JOBS="${JOBS:-$(getconf _NPROCESSORS_ONLN 2>/dev/null || echo 4)}"

if [ "$(uname -m)" = "aarch64" ] || [ "$(uname -m)" = "arm64" ]; then
    if command -v aarch64-linux-gnu-gcc >/dev/null 2>&1; then
        CROSS_COMPILE="aarch64-linux-gnu-"
    else
        CROSS_COMPILE=""
    fi
else
    CROSS_COMPILE="aarch64-linux-gnu-"
    if ! command -v "${CROSS_COMPILE}gcc" >/dev/null 2>&1; then
        echo "ERROR: ${CROSS_COMPILE}gcc not found; install gcc-aarch64-linux-gnu" >&2
        exit 1
    fi
fi

export ARCH=arm
export CROSS_COMPILE

# Reuse clones between runs, but always start from the requested tag with no
# build artifacts and no previously applied patches.
ensure_checkout() {
    _dir="$1"
    _url="$2"
    _ref="$3"
    if [ -d "${_dir}/.git" ] && [ "$(git -C "$_dir" describe --tags --exact-match 2>/dev/null || true)" != "$_ref" ]; then
        rm -rf "$_dir"
    fi
    if [ ! -d "${_dir}/.git" ]; then
        git clone --depth 1 --branch "$_ref" "$_url" "$_dir"
    fi
    git -C "$_dir" reset --hard --quiet
    git -C "$_dir" clean -fdxq
}

apply_patches() {
    _dir="$1"
    _pattern="$2"
    # shellcheck disable=SC2086 # the callers pass a glob on purpose
    for _p in $_pattern; do
        [ -f "$_p" ] || continue
        echo "Applying $(basename "$_p")"
        git -C "$_dir" apply "$_p"
    done
}

if [ "$BOARD" = "rk3566" ]; then
    echo "Building RK3566 bootloader (U-Boot ${UBOOT_VERSION})..."
    RKBIN_DIR="${OUT_DIR}/rkbin"
    for _f in bl31.elf rk3566_ddr_1056MHz_v1.25.bin; do
        if [ ! -f "${RKBIN_DIR}/${_f}" ]; then
            echo "ERROR: ${RKBIN_DIR}/${_f} is missing; RK3566 needs the Rockchip rkbin files" >&2
            exit 1
        fi
    done

    ensure_checkout "${WORK_DIR}/uboot" "https://github.com/u-boot/u-boot.git" "v${UBOOT_VERSION}"
    apply_patches "${WORK_DIR}/uboot" "${ROOT}/boards/rk3566/patches/uboot/*.patch"

    (
        cd "${WORK_DIR}/uboot"
        export ROCKCHIP_TPL="${RKBIN_DIR}/rk3566_ddr_1056MHz_v1.25.bin"
        export BL31="${RKBIN_DIR}/bl31.elf"
        make "anbernic-rgxx3-rk3566_defconfig"
        ./scripts/kconfig/merge_config.sh -m .config "${BL_DIR}/common/config/uboot.config"
        make olddefconfig
        make -j"$JOBS"
    )

    cp -f "${WORK_DIR}/uboot/idbloader.img" "${OUT_DIR}/idbloader.img"
    cp -f "${WORK_DIR}/uboot/u-boot.itb" "${OUT_DIR}/u-boot.itb"
    echo "$UBOOT_VERSION" >"${OUT_DIR}/.uboot-version"
    echo "Bootloader built successfully for ${BOARD}."
    exit 0
fi

echo "Building H700 bootloader (U-Boot ${UBOOT_VERSION}, ATF ${ATF_VERSION})..."

# U-Boot is needed first: the suspend stub compiles U-Boot's H616 DRAM driver
# (with the resume patch applied to a private copy), and TF-A embeds the stub.
ensure_checkout "${WORK_DIR}/uboot" "https://github.com/u-boot/u-boot.git" "v${UBOOT_VERSION}"
apply_patches "${WORK_DIR}/uboot" "${ROOT}/boards/h700/patches/uboot/*.patch"

ensure_checkout "${WORK_DIR}/atf" "https://github.com/ARM-software/arm-trusted-firmware.git" "$ATF_VERSION"
apply_patches "${WORK_DIR}/atf" "${ROOT}/boards/h700/patches/atf/*.patch"

# The stub builds into the source tree, so work on a disposable copy and keep
# the vendored copy pristine.
STUB_SRC="${WORK_DIR}/suspend-stub"
rm -rf "$STUB_SRC"
cp -R "${BL_DIR}/h700/suspend-stub" "$STUB_SRC"

for variant in lpddr4 lpddr3; do
    case "$variant" in
        lpddr4) DEFCONFIG="${BL_DIR}/h700/config/lpddr4.defconfig" ;;
        lpddr3) DEFCONFIG="${BL_DIR}/h700/config/ddr3.defconfig" ;;
    esac
    STUB_BUILD="${WORK_DIR}/stub-${variant}"
    rm -rf "$STUB_BUILD"
    mkdir -p "$STUB_BUILD"
    echo "Building suspend stub for ${variant}..."
    make -C "$STUB_BUILD" -f "${STUB_SRC}/Makefile" \
        SRC_DIR="$STUB_SRC" \
        UBOOT_DIR="${WORK_DIR}/uboot" \
        ATF_DIR="${WORK_DIR}/atf" \
        DEFCONFIG="$DEFCONFIG" \
        OUT="suspend_stub_${variant}.bin" \
        CROSS_COMPILE="$CROSS_COMPILE"
done

STUB_LPDDR4="${STUB_SRC}/suspend_stub_lpddr4.bin"
STUB_LPDDR3="${STUB_SRC}/suspend_stub_lpddr3.bin"
for _f in "$STUB_LPDDR4" "$STUB_LPDDR3"; do
    [ -s "$_f" ] || {
        echo "ERROR: suspend stub was not produced: ${_f}" >&2
        exit 1
    }
done

echo "Building ATF BL31 with the suspend stub embedded..."
make -C "${WORK_DIR}/atf" -j"$JOBS" \
    CROSS_COMPILE="$CROSS_COMPILE" \
    PLAT="$ATF_PLAT" \
    DEBUG=0 \
    SUNXI_SYSTEM_SUSPEND=1 \
    SUNXI_SUSPEND_STUB="$STUB_LPDDR4" \
    SUNXI_SUSPEND_STUB2="$STUB_LPDDR3" \
    bl31

BL31="${WORK_DIR}/atf/build/${ATF_PLAT}/release/bl31.bin"
[ -f "$BL31" ] || {
    echo "ERROR: BL31 was not produced: ${BL31}" >&2
    exit 1
}

build_uboot() {
    _defconfig="$1"
    _name="$2"
    _output="$3"

    make -C "${WORK_DIR}/uboot" mrproper
    cp -f "$_defconfig" "${WORK_DIR}/uboot/configs/${_name}"
    (
        cd "${WORK_DIR}/uboot"
        make "$_name"
        ./scripts/kconfig/merge_config.sh -m .config "${BL_DIR}/common/config/uboot.config"
        make olddefconfig
        make -j"$JOBS" BL31="$BL31"
    )
    cp -f "${WORK_DIR}/uboot/u-boot-sunxi-with-spl.bin" "${OUT_DIR}/${_output}"
}

echo "Building U-Boot (LPDDR4)..."
build_uboot "${BL_DIR}/h700/config/lpddr4.defconfig" "minime_h700_lpddr4_defconfig" "u-boot-sunxi-with-spl.bin"

echo "Building U-Boot (LPDDR3 fallback)..."
build_uboot "${BL_DIR}/h700/config/ddr3.defconfig" "minime_h700_lpddr3_defconfig" "u-boot-sunxi-with-spl-ddr3.bin"

echo "$UBOOT_VERSION" >"${OUT_DIR}/.uboot-version"
echo "Bootloader built successfully for ${BOARD}."
