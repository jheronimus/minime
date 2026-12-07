#!/bin/sh
# check-boards.sh — static gate for the board configs in boards/.
#
# The kernel config fragments and the firmware blobs they reference are easy to
# desynchronise: delete a panel blob without editing CONFIG_EXTRA_FIRMWARE and
# the kernel build fails much later, at the point it stages the firmware, with
# an error that does not obviously point back here. This script fails fast and
# names both sides.
#
# POSIX sh, no project dependencies beyond this directory. Run from anywhere.

set -eu

SCRIPTS="$(cd "$(dirname "$0")" && pwd)"
ROOT="$(cd "${SCRIPTS}/../boards" && pwd)"
COMMON="$ROOT/common"
PKGS="$(cd "${SCRIPTS}/.." && pwd)/packages.txt"

# Boards we ship, in release matrix order.
BOARDS="h700 rk3566"

fail=0
note() { echo "  $*"; }
fail() {
    echo "  ERROR: $*" >&2
    fail=1
}

# The kernel build rewrites the __MINIME_*_FIRMWARE_DIR__ placeholders at build
# time, so CONFIG_EXTRA_FIRMWARE paths are relative to the board firmware dir
# first, then the common one.
firmware_dirs_for() {
    echo "$ROOT/$1/firmware $COMMON/firmware"
}

blob_exists() {
    for d in $2; do
        [ -e "$d/$1" ] && return 0
    done
    return 1
}

# Every blob listed across the board config and the base config must exist. The
# reverse (orphan) direction lives in check_orphan_firmware, which needs the
# combined list: a blob listed in the board config is legitimately absent from
# the base config and vice versa.
check_firmware() {
    board="$1"
    label="$2"
    config="$3"
    dirs="$4"

    [ -f "$config" ] || {
        fail "$board: missing kernel config $label"
        return
    }

    value="$(sed -n 's/^CONFIG_EXTRA_FIRMWARE="\(.*\)"$/\1/p' "$config" | head -n 1)"
    if [ -z "$value" ]; then
        note "$board: $label lists no extra firmware (none needed)"
        return
    fi

    note "$board: $label references $(echo "$value" | wc -w | tr -d ' ') blobs"

    # Missing side: referenced but absent on disk. This is the failure that
    # surfaces confusingly at firmware-staging time.
    for blob in $value; do
        blob_exists "$blob" "$dirs" ||
            fail "$board: $label references '$blob' but it does not exist under: $dirs"
    done
}

# A blob on disk that no config lists never reaches the image. Usually means a
# device was dropped without updating the config, which is exactly what we did
# when pruning the H700 panel blobs.
check_orphan_firmware() {
    board="$1"
    dirs="$2"
    union="$3"

    for d in $dirs; do
        [ -d "$d" ] || continue
        for f in "$d"/*/* "$d"/*; do
            [ -f "$f" ] || continue
            rel="${f#"$d"/}"
            case " $union " in
                *" $rel "*) ;;
                *) fail "$board: '$rel' exists on disk but is in no CONFIG_EXTRA_FIRMWARE (orphan blob)" ;;
            esac
        done
    done
}

for board in $BOARDS; do
    dir="$ROOT/$board"
    echo "board: $board"

    if [ ! -d "$dir" ]; then
        fail "missing board directory $dir"
        continue
    fi

    # --- bootloader blobs ------------------------------------------------
    # These are vendored, not built. Require them
    # here because their absence does not fail the image build loudly enough:
    # genimage still produces a .img.zst that simply cannot boot, which is the
    # most expensive way to find out.
    boot_dir="$(dirname "$ROOT")/bootloader/$board/out"
    if [ "$board" = "h700" ]; then
        boot_files="u-boot-sunxi-with-spl.bin u-boot-sunxi-with-spl-ddr3.bin"
    else
        boot_files="idbloader.img u-boot.itb"
    fi
    for bf in $boot_files; do
        if [ ! -f "$boot_dir/$bf" ]; then
            fail "missing vendored bootloader $boot_dir/$bf"
        elif [ ! -s "$boot_dir/$bf" ]; then
            fail "bootloader $boot_dir/$bf is empty"
        fi
    done

    # --- kernel config fragments ------------------------------------------
    for cfg in tiny-base.config tiny-panfrost.config "tiny-$board.config"; do
        path="$dir/$cfg"
        case "$cfg" in
            tiny-base.config | tiny-panfrost.config) path="$COMMON/$cfg" ;;
        esac
        if [ ! -f "$path" ]; then
            fail "missing kernel config fragment $path"
        elif ! grep -q '^CONFIG_' "$path"; then
            fail "$path contains no CONFIG_ symbols"
        fi
    done

    # --- panfrost only ---------------------------------------------------
    # This fork is Alpine + Mesa panfrost. The libmali/Bifrost path is a
    # Buildroot thing and must not creep back in via config or patch series.
    if [ -f "$dir/tiny-$board.config" ]; then
        if grep -qE '^CONFIG_MALI_(KBASE|MIDGARD|BIFROST)=y' "$dir/tiny-$board.config"; then
            fail "$board: proprietary Mali driver enabled in config; panfrost-only"
        fi
    fi
    if [ -d "$dir/patches/linux" ]; then
        if grep -rlE 'CONFIG_MALI_(KBASE|BIFROST)' "$dir/patches/linux" >/dev/null 2>&1; then
            fail "$board: patch series touches proprietary Mali drivers; panfrost-only"
        fi
    fi
    if [ -f "$COMMON/tiny-libmali.config" ]; then
        fail "common/tiny-libmali.config present; this fork is Alpine/panfrost-only"
    fi

    # --- mandatory patch --------------------------------------------------
    # Without this, gpio-keys devices have no evdev name and the udev rules in
    # boards/common/overlay tag nothing as a joystick.
    # See $board/patches/linux/README.md.
    if [ ! -f "$dir/patches/linux/0025-input-name-devices-from-dt-node.patch" ]; then
        fail "$board: missing 0025-input-name-devices-from-dt-node.patch"
    fi

    # --- shipped DTB list --------------------------------------------------
    # boards/<board>/dtbs is the single source of truth for the devices the
    # board supports; tinykernel builds exactly these. Duplicates would build
    # the same target twice and are always a copy/paste mistake.
    dtbs_file="$dir/dtbs"
    if [ ! -f "$dtbs_file" ]; then
        fail "$board: missing $dtbs_file"
    else
        dtbs="$(sed -e 's/#.*//' -e '/^[[:space:]]*$/d' "$dtbs_file")"
        if [ -z "$dtbs" ]; then
            fail "$board: $dtbs_file lists no DTBs"
        else
            dup_dtbs="$(printf '%s\n' "$dtbs" | sort | uniq -d)"
            [ -z "$dup_dtbs" ] ||
                fail "$board: $dtbs_file duplicate entries: $dup_dtbs"
            printf '%s\n' "$dtbs" | while read -r dtb; do
                note "dtb $dtb"
            done
        fi
    fi

    # --- firmware ---------------------------------------------------------
    dirs="$(firmware_dirs_for "$board")"
    union=""
    for label in "tiny-$board.config" tiny-base.config; do
        case "$label" in
            tiny-base.config) config="$COMMON/tiny-base.config" ;;
            *) config="$dir/$label" ;;
        esac
        [ -f "$config" ] || continue
        union="$union $(sed -n 's/^CONFIG_EXTRA_FIRMWARE="\(.*\)"$/\1/p' "$config" | head -n 1)"
        check_firmware "$board" "$label" "$config" "$dirs"
    done
    check_orphan_firmware "$board" "$dirs" "$union"
done

# --- base package list ------------------------------------------------------

if [ -f "$PKGS" ]; then
    note "packages.txt: $(grep -cE '^[a-z0-9]' "$PKGS") entries"
    # musl build; gcompat is explicitly omitted upstream.
    if grep -qx 'gcompat' "$PKGS"; then
        fail "packages.txt: gcompat is intentionally omitted (musl build)"
    fi
    if grep -qx 'libmali' "$PKGS"; then
        fail "packages.txt: libmali is a Buildroot path; this fork uses Mesa panfrost"
    fi
    dup="$(grep -vE '^[[:space:]]*#|^[[:space:]]*$' "$PKGS" | sort | uniq -d)"
    if [ -n "$dup" ]; then
        fail "packages.txt: duplicate entries: $(echo "$dup" | tr '\n' ' ')"
    fi

    # Every locally-built package must have an APKBUILD, and vice versa.
    # build.sh asserts the first direction before entering the chroot; this
    # asserts both, here, so a mismatch is a one-second failure not a
    # thirty-minute one.
    APORTS="$ROOT/../aports"
    claimed="$(sed -n '/^# --- Local packages/,$p' "$PKGS" |
        grep -vE '^[[:space:]]*#|^[[:space:]]*$' | tr '\n' ' ')"
    for p in $claimed; do
        [ -f "$APORTS/$p/APKBUILD" ] ||
            fail "packages.txt claims local package '$p' but aports/$p/APKBUILD is missing"
    done
    # The reverse: an aports/ dir nothing installs is dead weight, and usually
    # means someone added a package and forgot the two lists.
    if [ -d "$APORTS" ]; then
        for d in "$APORTS"/*; do
            [ -d "$d" ] || continue
            p="$(basename "$d")"
            [ "$p" = "tinykernel" ] && continue # built by build_tinykernel, not installed
            case " $claimed " in
                *" $p "*) ;;
                *) fail "aports/$p is built by nothing: add it to the Local packages section of packages.txt" ;;
            esac
        done
    fi
fi

# --- build chain wiring -----------------------------------------------------
#
# These are the places where a rename in one script silently breaks another.
# Cheap to check, very expensive to discover on a device.

BUILD_COMPONENTS_SH="$ROOT/../scripts/build-components.sh"
BUILD_EROF_SH="$ROOT/../scripts/build-erofs.sh"
BUILD_IMAGE_SH="$ROOT/../scripts/build-image.sh"

for s in "$BUILD_COMPONENTS_SH" "$BUILD_EROF_SH" "$BUILD_IMAGE_SH"; do
    [ -f "$s" ] || fail "missing build script $s"
done

if [ -f "$BUILD_COMPONENTS_SH" ]; then
    # build_local_apks hardcodes the package list it builds; packages.txt
    # declares the list that is installed. If they diverge, apk installs a
    # package nobody built.
    # NOTE: [[:space:]] not \s -- BSD sed (macOS) does not understand \s, and a
    # silently-empty match here would make this check vacuous.
    built="$(sed -n 's/^[[:space:]]*ALPINE_PKGS="\(.*\)"$/\1/p' "$BUILD_COMPONENTS_SH" |
        tr -s '[:space:]' ' ' | sed 's/^ //; s/ $//')"
    claimed="$(sed -n '/^# --- Local packages/,$p' "$PKGS" |
        grep -vE '^[[:space:]]*#|^[[:space:]]*$' | tr '\n' ' ' | sed 's/^ //; s/ $//')"
    if [ -n "$claimed" ] && [ -z "$built" ]; then
        fail "could not read ALPINE_PKGS from build-components.sh; the package-list cross-check did not run"
    elif [ -n "$built" ] && [ "$built" != "$claimed" ]; then
        fail "packages.txt Local packages ('$claimed') != build-components.sh ALPINE_PKGS ('$built')"
    fi
fi

# The on-device staging root is .minime/ and is load-bearing: boot.cmd fatloads
# .minime/kernel, .minime/initramfs and .minime/overlays. If a rename changes
# it in one place, the device boots to nothing.
# Comment lines are stripped before grepping, otherwise the explanatory comment
# at the top of scripts/build-image.sh satisfies the check on its own.
if [ -f "$ROOT/common/boot.cmd" ] && [ -f "$BUILD_IMAGE_SH" ]; then
    if ! grep -v '^[[:space:]]*#' "$ROOT/common/boot.cmd" | grep -q '\.minime/kernel'; then
        fail "boot.cmd no longer references .minime/kernel; the staging path changed and the boot path must be re-verified on hardware"
    fi
    if ! grep -v '^[[:space:]]*#' "$BUILD_IMAGE_SH" | grep -q '\.minime/'; then
        fail "scripts/build-image.sh no longer stages to .minime/; it must match boot.cmd"
    fi
fi

if [ "$fail" -ne 0 ]; then
    echo "board check FAILED" >&2
    exit 1
fi
echo "board check passed"
