#!/bin/sh
# shellcheck shell=sh
export PATH=/bin:/sbin:/usr/bin:/usr/sbin
mount -t proc proc /proc
mount -t sysfs sysfs /sys
mount -t devtmpfs devtmpfs /dev

# Single-owner backlight: set to max from sysfs before bootsplash
for max_bl in /sys/class/backlight/*/max_brightness; do
    if [ -r "$max_bl" ]; then
        bl_dir="${max_bl%/*}"
        if [ -w "$bl_dir/brightness" ]; then
            cat "$max_bl" >"$bl_dir/brightness" 2>/dev/null || true
        fi
    fi
done

CARD_DEV=""
BOOT_LOG_DIR="/mnt/sdcard"
CHECKED_FSCK_DEVICES=""
CLEAN_SHUTDOWN=0

log_card() {
    if [ -w "${BOOT_LOG_DIR}" ] 2>/dev/null; then
        echo "[INITRAMFS $(date -u +'%T' 2>/dev/null || date 2>/dev/null || true)] $*" >>"${BOOT_LOG_DIR}/boot.log" 2>/dev/null || true
    fi
}

run_fat_fsck() {
    case " ${CHECKED_FSCK_DEVICES} " in
        *" $1 "*)
            FSCK_RC=0
            return 0
            ;;
    esac
    CHECKED_FSCK_DEVICES="${CHECKED_FSCK_DEVICES} $1"
    /sbin/fsck.fat -a "$1" >/dev/null 2>&1
    FSCK_RC=$?
}

finish_card_mount() {
    if ! mount -t vfat "$CARD_DEV" /mnt/sdcard 2>/dev/null; then
        echo "ERROR: failed to mount repaired FAT partition $CARD_DEV" >/dev/console
        exec sh
    fi
    [ -f /mnt/sdcard/.minime/system ] || {
        umount /mnt/sdcard 2>/dev/null || true
        return 1
    }

    if [ "$CLEAN_SHUTDOWN" -eq 1 ]; then
        if ! rm -f /mnt/sdcard/.minime/.clean-shutdown 2>/dev/null ||
            [ -e /mnt/sdcard/.minime/.clean-shutdown ]; then
            log_card "[INITRAMFS] WARNING: failed to remove clean-shutdown marker; checking FAT filesystem"
            sync
            umount /mnt/sdcard 2>/dev/null || {
                log_card "ERROR: failed to unmount $CARD_DEV before fsck"
                exec sh
            }
            CLEAN_SHUTDOWN=0
            run_fat_fsck "$CARD_DEV"
            if finish_card_mount; then
                return 0
            fi
            return 1
        fi
        sync
        log_card "[INITRAMFS] FAT fsck skipped after clean shutdown"
    else
        case "$FSCK_RC" in
            0 | 1)
                log_card "[INITRAMFS] FAT fsck completed (exit $FSCK_RC)"
                ;;
            *)
                log_card "[INITRAMFS] WARNING: FAT fsck exited with code $FSCK_RC"
                ;;
        esac
    fi
    rm -f /mnt/sdcard/FSCK*.REC /mnt/sdcard/fsck*.rec 2>/dev/null || true
    log_card "[INITRAMFS] Mounted MINIME FAT partition on $CARD_DEV"

    return 0
}

try_system_card() {
    CARD_DEV=""
    CANDIDATE_DEV="$1"
    if ! mount -t vfat -o ro "$CANDIDATE_DEV" /mnt/sdcard 2>/dev/null; then
        return 1
    fi
    if [ ! -f /mnt/sdcard/.minime/system ]; then
        umount /mnt/sdcard 2>/dev/null || true
        return 1
    fi

    CARD_DEV="$CANDIDATE_DEV"
    CLEAN_SHUTDOWN=0
    if [ -f /mnt/sdcard/.minime/.clean-shutdown ]; then
        CLEAN_SHUTDOWN=1
    fi
    umount /mnt/sdcard 2>/dev/null || {
        log_card "ERROR: failed to unmount $CARD_DEV before fsck"
        exec sh
    }

    if [ "$CLEAN_SHUTDOWN" -eq 1 ]; then
        FSCK_RC=0
    else
        log_card "[INITRAMFS] Checking FAT filesystem on $CARD_DEV..."
        run_fat_fsck "$CARD_DEV"
    fi

    if ! finish_card_mount; then
        CARD_DEV=""
        return 1
    fi
    return 0
}

mkdir -p /mnt/sdcard

# bootdev_card resolves the partition U-Boot actually booted from. boot.scr
# passes "<devnum>:<part>" (e.g. 0:1 for mmcblk0p1). A second card can carry
# the same "minime" label (a foreign system card), so the boot device wins over
# label probing whenever it is a usable FAT partition.
bootdev_card() {
    cmdline="$(cat /proc/cmdline 2>/dev/null)"
    case "$cmdline" in
        *minime.bootdev=*) ;;
        *) return 1 ;;
    esac
    bd="${cmdline#*minime.bootdev=}"
    bd="${bd%% *}"
    dev="/dev/mmcblk${bd%%:*}p${bd##*:}"
    [ -b "$dev" ] || return 1
    blkid -s TYPE "$dev" 2>/dev/null | grep -Fq 'TYPE="vfat"' || return 1
    echo "$dev"
    return 0
}

# Wait for Linux to enumerate SD/eMMC devices and mount the partition.
BOOT_DEV="$(bootdev_card 2>/dev/null || true)"
BOOT_DEV_TRIED=0
for _i in 1 2 3 4 5 6 7 8 9 10; do
    if [ -n "$BOOT_DEV" ] && [ "$BOOT_DEV_TRIED" -eq 0 ] && [ -b "$BOOT_DEV" ]; then
        BOOT_DEV_TRIED=1
        if try_system_card "$BOOT_DEV"; then
            break
        fi
    fi
    for dev in /dev/mmcblk*p1 /dev/vd*1 /dev/sd*1; do
        [ -b "$dev" ] || continue
        [ "$dev" = "$BOOT_DEV" ] && continue
        try_system_card "$dev" && break
    done
    [ -n "$CARD_DEV" ] && break
    sleep 1
done

if [ -z "$CARD_DEV" ]; then
    echo "ERROR: failed to mount a MINIME FAT partition" >/dev/console
    exec sh
fi
log_card "[INITRAMFS] Initialized persistent logging on $CARD_DEV"

# Mount the secondary data card (TF2). It is data only: nothing on it is ever
# executed or used as a system image. Only a FAT volume labelled "roms" is
# mounted here; any other card is left for the launcher, which offers to format
# it once the UI is up.
DATA_CARD_DEV=""
mkdir -p /mnt/sdcard2
for dev in /dev/mmcblk*p1 /dev/vd*1 /dev/sd*1; do
    [ -b "$dev" ] || continue
    [ "$dev" = "$CARD_DEV" ] && continue
    blkid -s LABEL "$dev" 2>/dev/null | grep -Fq 'LABEL="roms"' || continue
    if [ "$CLEAN_SHUTDOWN" -eq 0 ]; then
        log_card "[INITRAMFS] Checking data-card FAT filesystem on $dev..."
        run_fat_fsck "$dev"
    fi
    if mount -t vfat "$dev" /mnt/sdcard2 2>/dev/null; then
        DATA_CARD_DEV="$dev"
        mkdir -p /mnt/sdcard2/roms /mnt/sdcard2/bios /mnt/sdcard2/saves
        log_card "[INITRAMFS] Mounted data card $dev on /mnt/sdcard2"
        break
    fi
done
# H700 DDR3/DDR4 runtime detection.
# The default U-Boot at SD card offset 8K is built for LPDDR4 (DCDC3=1100mV).
# If this device has LPDDR3 memory (DCDC3=1200mV), swap in the DDR3 U-Boot
# binary stored on the FAT partition and reboot so it takes effect.
if [ -f /mnt/sdcard/.minime/u-boot-ddr3.bin ] && [ ! -f /mnt/sdcard/.minime/.ddr3-swapped ]; then
    dram_uv=""
    for r in /sys/class/regulator/regulator.*/; do
        if [ "$(cat "$r/name" 2>/dev/null)" = "vdd-dram" ]; then
            dram_uv="$(cat "$r/microvolts" 2>/dev/null)"
            break
        fi
    done
    if [ "$dram_uv" = "1200000" ]; then
        log_card "[INITRAMFS] LPDDR3 detected (DCDC3=${dram_uv}uV), swapping U-Boot binary..."
        DISK_DEV="${CARD_DEV%p1}"
        if dd if=/mnt/sdcard/.minime/u-boot-ddr3.bin of="$DISK_DEV" bs=1k seek=8 2>/dev/null; then
            touch /mnt/sdcard/.minime/.ddr3-swapped
            sync
            log_card "[INITRAMFS] DDR3 U-Boot written to ${DISK_DEV}, rebooting..."
            umount /mnt/sdcard 2>/dev/null || true
            reboot -f
        else
            log_card "[INITRAMFS] WARNING: failed to write DDR3 U-Boot, continuing with DDR4"
        fi
    fi
fi

# First-boot hardware probe.
if [ -f /mnt/sdcard/.minime/config/first_boot_probe ]; then
    log_card "[INITRAMFS] Running first-boot hardware probe..."
    mount -o remount,rw /mnt/sdcard

    if [ -f /sbin/first-boot-probe.sh ]; then
        sh /sbin/first-boot-probe.sh
    fi

    rm -f /mnt/sdcard/.minime/config/first_boot_probe
    umount /mnt/sdcard
    reboot -f
fi

# Grow partition 1 and recreate FAT32 at full card size.
# FAT32 cannot be grown in place reliably (fatresize has geometry bugs), so on
# first boot we stage the seeded FAT contents into RAM, wipe the partition with
# mkfs.vfat at its full resized size, and restore the contents.
if [ -f /mnt/sdcard/.minime/config/first_boot_expand ]; then
    log_card "[INITRAMFS] Expanding SD card on $CARD_DEV..."
    DISK_DEV="${CARD_DEV%p1}"
    PART_NUM="${CARD_DEV##*p}"

    # Stage all FAT contents into a RAM-backed tmpfs BEFORE resizing the
    # partition. parted resizepart + partprobe re-read the partition table and
    # invalidate a still-mounted vfat (the kernel flips it read-only), so the
    # seed must be copied while the card is still healthy. FAT32 cannot be
    # grown in place, so the volume is wiped and recreated at full size below.
    STAGE=/tmp/stage
    mkdir -p "$STAGE"
    if ! mount -t tmpfs -o size=80% tmpfs "$STAGE" 2>/dev/null; then
        log_card "ERROR: failed to mount staging tmpfs at $STAGE"
        exec sh
    fi
    echo 3 >/proc/sys/vm/drop_caches 2>/dev/null || true
    log_card "[INITRAMFS] Staging FAT contents into $STAGE..."
    if ! CP_OUT="$(cp -a /mnt/sdcard/. "$STAGE"/ 2>&1)"; then
        log_card "ERROR: failed to stage FAT contents: ${CP_OUT}"
        exec sh
    fi
    echo 3 >/proc/sys/vm/drop_caches 2>/dev/null || true

    # Release the vfat mount before re-reading the partition table so partprobe
    # re-reads the grown partition cleanly instead of invalidating the mount.
    umount /mnt/sdcard 2>/dev/null || true
    # Point logging at the staged copy (which is restored onto the card below)
    # so boot.log continuity is kept across the unmounted window.
    BOOT_LOG_DIR="$STAGE"

    # parted and mkfs.vfat are not in the initramfs to avoid dynamic linking
    # complexity. We mount the EROFS system image from the staged copy (it must
    # survive the reformat) and run them via chroot with the device nodes,
    # proc, and sysfs bind-mounted.
    mkdir -p /mnt/system
    if ! mount -t erofs -o loop,ro "$STAGE/.minime/system" /mnt/system 2>/dev/null; then
        log_card "ERROR: failed to mount /mnt/system for partition expansion"
        exec sh
    fi
    mount --bind /dev /mnt/system/dev
    mount --bind /proc /mnt/system/proc
    mount --bind /sys /mnt/system/sys

    PARTED_OUT="$(chroot /mnt/system parted -s -f "$DISK_DEV" resizepart "$PART_NUM" 100% 2>&1)"
    PARTED_RC=$?
    chroot /mnt/system partprobe "$DISK_DEV" 2>/dev/null || true

    sleep 1

    PART_SECTORS="$(cat "/sys/block/${DISK_DEV##*/}/${CARD_DEV##*/}/size" 2>/dev/null || echo 0)"
    log_card "[INITRAMFS] parted output: ${PARTED_OUT} (exit ${PARTED_RC})"
    log_card "[INITRAMFS] $CARD_DEV: sectors=${PART_SECTORS}"

    if [ "$PARTED_RC" -ne 0 ]; then
        log_card "ERROR: failed to expand partition $PART_NUM on $DISK_DEV"
        exec sh
    fi

    # Wipe and recreate FAT32 at the full resized partition size.
    log_card "[INITRAMFS] Recreating FAT32 on $CARD_DEV..."
    MKFS_OUT="$(chroot /mnt/system mkfs.vfat -F 32 -s 32 -n minime "$CARD_DEV" 2>&1)"
    MKFS_RC=$?
    log_card "[INITRAMFS] mkfs.vfat output: ${MKFS_OUT} (exit ${MKFS_RC})"
    if [ "$MKFS_RC" -ne 0 ]; then
        log_card "ERROR: failed to recreate $CARD_DEV"
        exec sh
    fi

    mount -t vfat "$CARD_DEV" /mnt/sdcard 2>/dev/null || {
        log_card "ERROR: failed to remount recreated $CARD_DEV"
        exec sh
    }

    echo 3 >/proc/sys/vm/drop_caches 2>/dev/null || true
    log_card "[INITRAMFS] Restoring staged FAT contents..."
    if ! RESTORE_OUT="$(cp -a "$STAGE"/. /mnt/sdcard/ 2>&1)"; then
        log_card "ERROR: failed to restore FAT contents: ${RESTORE_OUT}"
        exec sh
    fi
    echo 3 >/proc/sys/vm/drop_caches 2>/dev/null || true
    BOOT_LOG_DIR="/mnt/sdcard"

    # Re-hide the Minime directory (mkfs.vfat resets the hidden attribute).
    # Run via chroot into the EROFS system (its busybox has the fatattr applet).
    mount --bind /mnt/sdcard /mnt/system/mnt/sdcard 2>/dev/null || true
    chroot /mnt/system fatattr +h /mnt/sdcard/.minime 2>/dev/null || true
    umount /mnt/system/mnt/sdcard 2>/dev/null || true

    umount "$STAGE" 2>/dev/null || true
    rm -f /mnt/sdcard/.minime/config/first_boot_expand
    sync

    log_card "[INITRAMFS] Partition recreation successful. Rebooting..."
    umount /mnt/sdcard 2>/dev/null || true
    reboot -f
fi

log_card "[INITRAMFS] Mounting EROFS system image..."
mkdir -p /mnt/system
if ! mount -t erofs -o loop,ro /mnt/sdcard/.minime/system /mnt/system; then
    log_card "ERROR: failed to mount /mnt/sdcard/.minime/system"
    exec sh
fi
log_card "[INITRAMFS] EROFS system image mounted successfully."

# Pre-emptively fix clock skew by advancing the system time to the rootfs build time
# if the RTC woke up in the past (e.g. 2017). This prevents OpenRC from printing
# "WARNING: clock skew detected!" during boot before NTP syncs.
BUILD_TIME=$(date -r /mnt/system/.build_time +%s 2>/dev/null || date -r /mnt/system/bin/busybox +%s 2>/dev/null || echo 0)
CUR_TIME=$(date +%s 2>/dev/null || echo 0)
if [ "$BUILD_TIME" -gt "$CUR_TIME" ]; then
    log_card "[INITRAMFS] Advancing system time to $BUILD_TIME to prevent clock skew"
    date -s "@$BUILD_TIME" >/dev/null 2>&1 || true
fi

# Establish a per-boot log directory.  Boot-id = YYYYmmdd-N, where N is a
# per-day monotonic counter stored in .minime/logs/.seq (format "DATE N").
# The time-of-day is deliberately omitted: the RTC wakes in the past, so
# HHMMSS would be wrong or repeated across cold boots.  Runs after the clock
# skew fix above so the date (and thus the 7-day prune via FAT mtime) is sane.
LOGS_DIR="/mnt/sdcard/.minime/logs"
mkdir -p "${LOGS_DIR}"
seq_date=""
seq_num="0"
if [ -f "${LOGS_DIR}/.seq" ]; then
    read -r seq_date seq_num <"${LOGS_DIR}/.seq" 2>/dev/null || true
fi
today="$(date +%Y%m%d 2>/dev/null || echo 19700101)"
if [ "${seq_date}" != "${today}" ]; then
    seq_num="1"
else
    seq_num="$((seq_num + 1))"
fi
BOOT_ID="${today}-${seq_num}"
printf '%s %s\n' "${today}" "${seq_num}" >"${LOGS_DIR}/.seq"

# Adopt U-Boot's stage markers (.minime/boot.log) and any early initramfs
# boot.log, then point subsequent logging at the per-boot dir.
BOOT_LOG_DIR="${LOGS_DIR}/${BOOT_ID}"
mkdir -p "${BOOT_LOG_DIR}"
if [ -f /mnt/sdcard/.minime/boot.log ]; then
    cat /mnt/sdcard/.minime/boot.log >>"${BOOT_LOG_DIR}/boot.log" 2>/dev/null || true
fi
if [ -f /mnt/sdcard/boot.log ]; then
    cat /mnt/sdcard/boot.log >>"${BOOT_LOG_DIR}/boot.log" 2>/dev/null || true
    rm -f /mnt/sdcard/boot.log 2>/dev/null || true
fi
printf '%s\n' "${BOOT_ID}" >"${LOGS_DIR}/current"
sync
log_card "[INITRAMFS] Boot log: ${BOOT_ID}"

# Hard check that target init exists and is executable before switch_root
if [ ! -x /mnt/system/sbin/init ]; then
    log_card "ERROR: /mnt/system/sbin/init is missing or not executable"
    ls -la /mnt/system/sbin/init 2>&1 || true
    exec sh
fi

log_card "[INITRAMFS] Moving mounts and switching root to /mnt/system..."
mount -o move /sys /mnt/system/sys
mount -o move /proc /mnt/system/proc
mount -o move /dev /mnt/system/dev
mount -o move /mnt/sdcard /mnt/system/mnt/sdcard
mkdir -p /mnt/system/mnt/sdcard2
if [ -n "$DATA_CARD_DEV" ]; then
    mount -o move /mnt/sdcard2 /mnt/system/mnt/sdcard2
fi

exec switch_root /mnt/system /sbin/init
