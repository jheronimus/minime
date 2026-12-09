#!/bin/sh
# shellcheck shell=sh
# Container: build system.erofs and initramfs.img from the assembled rootfs.

set -eu

BOARD="h700"
while [ $# -gt 0 ]; do
    case "$1" in
        -b | --board)
            BOARD="$2"
            shift 2
            ;;
        *) shift ;;
    esac
done

MINIME_ROOT="${MINIME_ROOT:-$(cd "$(dirname "$0")/.." && pwd)}"
ALPINE_OUTPUT_DIR="${ALPINE_OUTPUT_DIR:-/alpine-output}"
TARGET_DIR="${ALPINE_ROOTFS_DIR:-${ALPINE_OUTPUT_DIR}/rootfs}"
BINARIES_DIR="${MINIME_ROOT}/out/${BOARD}"

[ -d "${TARGET_DIR}" ] || {
    echo "ERROR: rootfs ${TARGET_DIR} is missing" >&2
    exit 1
}
mkdir -p "${BINARIES_DIR}"

# Build system.erofs. Tar the rootfs without proc/sys/dev leftovers, extract
# into a clean directory, and make it the immutable root.
echo "Building system.erofs..."
EROF_STAGE=$(mktemp -d)
umount -f -R "${TARGET_DIR}/proc" 2>/dev/null || umount -lf "${TARGET_DIR}/proc" 2>/dev/null || true
umount -f -R "${TARGET_DIR}/sys" 2>/dev/null || umount -lf "${TARGET_DIR}/sys" 2>/dev/null || true
umount -f -R "${TARGET_DIR}/dev" 2>/dev/null || umount -lf "${TARGET_DIR}/dev" 2>/dev/null || true
(cd "${TARGET_DIR}" && tar -cf - --exclude='./proc/*' --exclude='./sys/*' --exclude='./dev/*' .) |
    (cd "${EROF_STAGE}" && tar -xf -)
mkdir -p "${EROF_STAGE}/mnt/sdcard" "${EROF_STAGE}/mnt/sdcard2"
mkfs.erofs -z lz4hc "${BINARIES_DIR}/system.erofs" "${EROF_STAGE}"
rm -rf "${EROF_STAGE}"

# The initramfs mounts the SD card and switch_roots into the EROFS root. It
# needs a static busybox, fsck.fat, the musl loader and the init script.
echo "Assembling initramfs..."
INITRD_STAGE=$(mktemp -d)
mkdir -p "${INITRD_STAGE}/bin" "${INITRD_STAGE}/sbin" "${INITRD_STAGE}/lib" "${INITRD_STAGE}/usr" \
    "${INITRD_STAGE}/proc" "${INITRD_STAGE}/sys" "${INITRD_STAGE}/dev" \
    "${INITRD_STAGE}/tmp" "${INITRD_STAGE}/mnt/sdcard" "${INITRD_STAGE}/mnt/system"

ln -sf lib "${INITRD_STAGE}/lib64"
ln -sf ../lib "${INITRD_STAGE}/usr/lib"
ln -sf ../lib "${INITRD_STAGE}/usr/lib64"

BUSYBOX_STATIC="${TARGET_DIR}/bin/busybox.static"
[ -f "${BUSYBOX_STATIC}" ] || {
    echo "ERROR: busybox.static not found - add busybox-static to packages.txt" >&2
    exit 1
}
cp -f "${BUSYBOX_STATIC}" "${INITRD_STAGE}/bin/busybox"
for app in sh mount mountpoint umount sleep reboot poweroff cp mkdir rm cat echo dd grep \
    sync chroot date blkid mkfifo chmod touch; do
    ln -sf busybox "${INITRD_STAGE}/bin/${app}"
done
ln -sf ../bin/busybox "${INITRD_STAGE}/sbin/switch_root"

FSCK_FAT=""
for candidate in "${TARGET_DIR}/sbin/fsck.fat" "${TARGET_DIR}/usr/sbin/fsck.fat"; do
    if [ -x "${candidate}" ]; then
        FSCK_FAT="${candidate}"
        break
    fi
done
[ -n "${FSCK_FAT}" ] || {
    echo "ERROR: fsck.fat not found - add dosfstools to packages.txt" >&2
    exit 1
}
cp -a "${FSCK_FAT}" "${INITRD_STAGE}/sbin/fsck.fat"
cp -d "${TARGET_DIR}/lib/ld-"*.so* "${INITRD_STAGE}/lib/" 2>/dev/null || true
cp -d "${TARGET_DIR}/lib/libc."* "${INITRD_STAGE}/lib/" 2>/dev/null || true

if [ -f "${MINIME_ROOT}/boards/common/initramfs-init.sh" ]; then
    cp -f "${MINIME_ROOT}/boards/common/initramfs-init.sh" "${INITRD_STAGE}/init"
    chmod +x "${INITRD_STAGE}/init"
fi

(cd "${INITRD_STAGE}" && find . | cpio -H newc -o | lz4 -l -1 >"${BINARIES_DIR}/initramfs.img")
rm -rf "${INITRD_STAGE}"

echo "erofs stage complete for ${BOARD}."
