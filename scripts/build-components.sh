#!/bin/sh
# shellcheck shell=sh disable=SC3043,SC3045
# Container: build everything that goes into the OS side of the image.
#
# Resolves the Alpine minirootfs, builds the local APKs and tinykernel, then
# assembles the rootfs and applies the common and board overlays. The kernel
# Image and DTBs are staged in out/<board> for the erofs stage.

set -eu

ulimit -n 65536 2>/dev/null || true

abuild() {
	/usr/bin/abuild -F "$@"
}

ALPINE_BRANCH="v3.25"
ALPINE_ARCH="aarch64"
ALPINE_MINIROOTFS_BASE_URL="https://dl-cdn.alpinelinux.org/alpine/${ALPINE_BRANCH}/releases/${ALPINE_ARCH}"

ALPINE_OUTPUT_DIR="${ALPINE_OUTPUT_DIR:-/alpine-output}"
ALPINE_BUILD_DIR="${ALPINE_BUILD_DIR:-${ALPINE_OUTPUT_DIR}/build}"
ALPINE_PACKAGES_DIR="${ALPINE_PACKAGES_DIR:-${ALPINE_OUTPUT_DIR}/packages/main}"
ALPINE_ROOTFS_DIR="${ALPINE_ROOTFS_DIR:-${ALPINE_OUTPUT_DIR}/rootfs}"
ALPINE_DL_DIR="${ALPINE_DL_DIR:-/alpine-dl/src}"
ALPINE_JOBS="${ALPINE_JOBS:-$(nproc 2>/dev/null || echo 4)}"

MINIME_ROOT="${MINIME_ROOT:-$(cd "$(dirname "$0")/.." && pwd)}"
ALPINE_APORTS_BRANCH="${ALPINE_BRANCH#v}-stable"

BOARD="${BOARD:-h700}"
while [ $# -gt 0 ]; do
	case "$1" in
	-b | --board)
		BOARD="$2"
		shift 2
		;;
	*) shift ;;
	esac
done

log() { printf '[components] %s\n' "$*" >&2; }
die() {
	log "ERROR: $*"
	exit 1
}

case "${BOARD}" in
h700 | rk3566) ;;
*) die "unsupported BOARD=${BOARD} (supported: h700, rk3566)" ;;
esac
export DTB_BOARD="${BOARD}"

# macOS Docker inherits kern.maxfilesperproc (61440 by default), which is too
# low for the kernel build. Warn before it fails with "No file descriptors".
if [ "$(uname)" = "Linux" ] && grep -qi docker /proc/1/cgroup 2>/dev/null; then
	fd_limit=$(ulimit -n 2>/dev/null || echo 0)
	if [ "$fd_limit" -lt 100000 ] 2>/dev/null; then
		log "WARNING: fd limit is ${fd_limit}; kernel build may fail."
		log "  On macOS: sudo sysctl kern.maxfilesperproc=1048576 kern.maxfiles=1048576"
	fi
fi

# Fetch and verify the newest minirootfs for the pinned Alpine branch.
resolve_minirootfs() {
	mkdir -p "${ALPINE_DL_DIR}"
	mm_index="${ALPINE_DL_DIR}/.latest-releases"
	curl -fsSL --retry 3 "${ALPINE_MINIROOTFS_BASE_URL}/latest-releases.yaml" \
		-o "${mm_index}" || die "could not fetch latest-releases.yaml"

	# Each YAML entry starts with "-" on its own line. version: precedes
	# flavor:, sha256: follows it, so track the version until the minirootfs
	# flavor matches.
	mm_version=$(awk '
		/^-[[:space:]]*$/ { in_mini = 0; mm_version = "" }
		!in_mini && /version:/ {
			sub(/^[[:space:]]*version:[[:space:]]*/, "")
			mm_version = $0
		}
		/flavor:[[:space:]]*alpine-minirootfs/ {
			if (mm_version != "") { print mm_version; exit }
		}
	' "${mm_index}") || die "no minirootfs version in latest-releases.yaml"
	mm_sha=$(awk '
		/^-[[:space:]]*$/ { in_mini = 0 }
		/flavor:[[:space:]]*alpine-minirootfs/ { in_mini = 1 }
		in_mini && /sha256:/ {
			sub(/^[[:space:]]*sha256:[[:space:]]*/, "")
			print
			exit
		}
	' "${mm_index}") || die "no minirootfs sha256 in latest-releases.yaml"

	case "${mm_version}" in
	${ALPINE_BRANCH#v}.*) ;;
	*) die "this fork is locked to ${ALPINE_BRANCH}; got ${mm_version}" ;;
	esac

	mm_tar="alpine-minirootfs-${mm_version}-${ALPINE_ARCH}.tar.gz"
	mm_path="${ALPINE_DL_DIR}/${mm_tar}"
	mm_url="${ALPINE_MINIROOTFS_BASE_URL}/${mm_tar}"

	if [ ! -f "${mm_path}" ]; then
		log "downloading ${mm_url}"
		curl -fL --retry 3 -o "${mm_path}" "${mm_url}" ||
			die "download failed: ${mm_url}"
	fi

	mm_got=$(sha256sum "${mm_path}" | awk '{print $1}')
	[ "${mm_got}" = "${mm_sha}" ] ||
		die "minirootfs sha256 mismatch (want ${mm_sha}, got ${mm_got})"

	log "minirootfs: ${mm_version} (sha256 $(printf '%s' "${mm_got}" | cut -c1-12)...)"
	MINIROOTFS_TAR="${mm_path}"
}

prepare_mesa_apk() {
	upstream_dir=$(mktemp -d "${ALPINE_BUILD_DIR}/mesa-aports.XXXXXX")
	generated_dir="${ALPINE_BUILD_DIR}/mesa"

	if ! git clone --quiet --depth 1 --filter=blob:none --single-branch \
		--branch "${ALPINE_APORTS_BRANCH}" --sparse \
		https://github.com/alpinelinux/aports.git "${upstream_dir}"; then
		rm -rf "${upstream_dir}"
		die "could not fetch Alpine aports branch ${ALPINE_APORTS_BRANCH}"
	fi
	if ! git -C "${upstream_dir}" sparse-checkout set main/mesa; then
		rm -rf "${upstream_dir}"
		die "could not select Alpine Mesa recipe"
	fi

	upstream_commit=$(git -C "${upstream_dir}" rev-parse --short HEAD)
	rm -rf "${generated_dir}"
	mkdir -p "${generated_dir}"
	cp -a "${upstream_dir}/main/mesa/." "${generated_dir}/"
	if ! patch --batch --forward --fuzz=0 -p1 -d "${generated_dir}" \
		<"${MINIME_ROOT}/aports/mesa/minime.patch"; then
		rm -rf "${upstream_dir}" "${generated_dir}"
		die "Minime Mesa patch no longer applies to Alpine aports ${upstream_commit}"
	fi
	rm -rf "${upstream_dir}"

	log "Mesa APKBUILD: Alpine aports ${ALPINE_APORTS_BRANCH}@${upstream_commit}"
	printf '%s\n' "${generated_dir}"
}

# Build locally maintained APKs and Mesa from Alpine's current aports recipe.
# Each maintained APKBUILD opts into the cross toolchain with arch="aarch64".
build_local_apks() {
	CBUILD="$(uname -m)-alpine-linux-musl"
	CHOST="aarch64-alpine-linux-musl"
	CARCH="aarch64"
	REPODEST="${ALPINE_PACKAGES_DIR}"
	export CBUILD CHOST CARCH REPODEST

	mkdir -p "${ALPINE_PACKAGES_DIR}" "${ALPINE_BUILD_DIR}"
	find "${ALPINE_PACKAGES_DIR}" -name "*APKINDEX*" -delete 2>/dev/null || true

	log "updating apk repositories index..."
	sudo apk update

	# tinykernel drives the host kernel toolchain and is staged directly into
	# the image, not installed as a rootfs package.
	build_tinykernel

	# Keep in sync with the Local packages section of packages.txt.
	ALPINE_PKGS="fatresize mesa mdnsd libretro-beetle-ngp libretro-beetle-pce-fast libretro-beetle-supergrafx libretro-beetle-wswan libretro-fbneo libretro-fceumm libretro-flycast libretro-gambatte libretro-handy libretro-melonds libretro-mgba libretro-mupen64plus-next libretro-pcsx-rearmed libretro-picodrive libretro-ppsspp libretro-snes9x libretro-yabause"

	for ALPINE_PKG in ${ALPINE_PKGS}; do
		pkg_dir="${MINIME_ROOT}/aports/${ALPINE_PKG}"
		[ -d "${pkg_dir}" ] || die "missing aports/${ALPINE_PKG}"

		apkbuild_dir="${pkg_dir}"
		if [ "${ALPINE_PKG}" = mesa ]; then
			apkbuild_dir=$(prepare_mesa_apk)
			pkg_meta=$(CARCH="${CARCH}" sh -c \
				'. "$1"; printf "%s\n%s\n%s\n" "$pkgname" "$pkgver" "$pkgrel"' \
				sh "${apkbuild_dir}/APKBUILD")
			pkg_name=$(printf '%s\n' "${pkg_meta}" | sed -n '1p')
			pkg_ver=$(printf '%s\n' "${pkg_meta}" | sed -n '2p')
			pkg_rel=$(printf '%s\n' "${pkg_meta}" | sed -n '3p')
		else
			pkg_name=$(sed -n 's/^pkgname=//p' "${apkbuild_dir}/APKBUILD")
			pkg_ver=$(sed -n 's/^pkgver=//p' "${apkbuild_dir}/APKBUILD")
			pkg_rel=$(sed -n 's/^pkgrel=//p' "${apkbuild_dir}/APKBUILD")
		fi
		[ -n "${pkg_name}" ] && [ -n "${pkg_ver}" ] && [ -n "${pkg_rel}" ] ||
			die "missing pkgname/pkgver/pkgrel in aports/${ALPINE_PKG}/APKBUILD"

		apk_dir="${ALPINE_PACKAGES_DIR}/aports/${CARCH}"
		apk_file="${apk_dir}/${pkg_name}-${pkg_ver}-r${pkg_rel}.apk"
		stamp_file="${apk_dir}/.${pkg_name}-${pkg_ver}-r${pkg_rel}.sha256"
		pkg_hash=$(
			{
				find "${apkbuild_dir}" -type f -exec sha256sum {} +
				if [ "${ALPINE_PKG}" = mesa ]; then
					sha256sum "${MINIME_ROOT}/aports/mesa/minime.patch"
				fi
			} | LC_ALL=C sort -k2 | sha256sum | awk '{print $1}'
		)

		if [ "${FORCE_PKGS_REBUILD:-0}" != "1" ] &&
			[ -f "${apk_file}" ] &&
			[ -f "${stamp_file}" ] &&
			[ "$(cat "${stamp_file}")" = "${pkg_hash}" ]; then
			log "Reusing cached APK: ${apk_file}"
			continue
		fi

		cd "${apkbuild_dir}"
		log "abuild: ${ALPINE_PKG}"
		MAKEFLAGS="-j${ALPINE_JOBS}" \
			abuild -r -P "${ALPINE_PACKAGES_DIR}" -D "${ALPINE_DL_DIR}" -c
		[ -f "${apk_file}" ] || die "${ALPINE_PKG} did not produce APK at ${apk_file}"
		printf '%s\n' "${pkg_hash}" >"${stamp_file}"
	done
}

# abuild-fetch makes one attempt with no retry; pre-download the kernel tarball
# with curl so a transient CDN failure is retried instead of aborting.
ensure_kernel_tarball() {
	tk_sha=$(sed -n 's/^sha512sums="\([0-9a-f]\{128\}\).*/\1/p' "${TK_APKB}")
	[ -n "${tk_sha}" ] || die "tinykernel APKBUILD has no sha512sums"
	name="linux-${tk_ver}.tar.xz"
	url="https://cdn.kernel.org/pub/linux/kernel/v${tk_ver%%.*}.x/${name}"
	dest="${ALPINE_DL_DIR}/${name}"
	mkdir -p "${ALPINE_DL_DIR}"

	if [ -f "${dest}" ] && printf '%s  %s\n' "${tk_sha}" "${dest}" | sha512sum -c - >/dev/null 2>&1; then
		log "kernel tarball cached: ${name}"
		return 0
	fi

	tries=0
	while [ "${tries}" -lt 4 ]; do
		tries=$((tries + 1))
		log "downloading ${url} (attempt ${tries}/4)"
		if curl -fL --retry 3 --retry-all-errors --retry-delay 2 -o "${dest}.part" "${url}" &&
			printf '%s  %s\n' "${tk_sha}" "${dest}.part" | sha512sum -c - >/dev/null 2>&1; then
			mv -f "${dest}.part" "${dest}"
			log "kernel tarball verified: ${name}"
			return 0
		fi
		rm -f "${dest}.part"
		log "kernel tarball download/checksum failed; retrying"
	done
	die "could not download ${name} (sha512 ${tk_sha})"
}

build_tinykernel() {
	TK_APKB="${MINIME_ROOT}/aports/tinykernel/APKBUILD"
	[ -f "${TK_APKB}" ] || die "missing aports/tinykernel/APKBUILD"

	tk_ver=$(sed -n 's/^pkgver=//p' "${TK_APKB}")
	tk_rel=$(sed -n 's/^pkgrel=//p' "${TK_APKB}")
	board_apk_name="tinykernel-${BOARD}-${tk_ver}-r${tk_rel}.apk"

	apk_dir="${ALPINE_PACKAGES_DIR}/build/aarch64"
	mkdir -p "${apk_dir}"
	apk_file="${apk_dir}/tinykernel-${tk_ver}-r${tk_rel}.apk"
	stamp_file="${apk_dir}/.tinykernel-${tk_ver}-r${tk_rel}.sha256"

	# A cached kernel is only valid for the exact APKBUILD that produced it;
	# a restored CI cache otherwise serves a package built from older inputs.
	tk_hash="$(find "${MINIME_ROOT}/aports/tinykernel" -type f -exec sha256sum {} + |
		LC_ALL=C sort -k2 | sha256sum | awk '{print $1}')"

	need_build=1
	if [ "${FORCE_KERNEL_REBUILD:-0}" = "1" ] || [ "${FORCE_KERNEL_REBUILD:-0}" = "true" ]; then
		log "FORCE_KERNEL_REBUILD requested; compiling tinykernel"
	elif [ -f "${apk_file}" ] && [ -f "${stamp_file}" ] &&
		[ "$(cat "${stamp_file}")" = "${tk_hash}" ]; then
		log "Reusing cached tinykernel APK: ${apk_file}"
		need_build=0
	else
		log "Compiling tinykernel"
	fi

	if [ "${need_build}" = "1" ]; then
		# An interrupted rootpkg leaves fakeroot-owned src/ and pkg/ files;
		# abuild would then skip unpack and fail to cd into src/.
		rm -rf "${ALPINE_BUILD_DIR}/tinykernel" 2>/dev/null ||
			die "could not clear ${ALPINE_BUILD_DIR}/tinykernel; rm as root first"
		mkdir -p "${ALPINE_BUILD_DIR}/tinykernel"
		cp -a "${MINIME_ROOT}/aports/tinykernel/." "${ALPINE_BUILD_DIR}/tinykernel/"
		cd "${ALPINE_BUILD_DIR}/tinykernel"
		sed -i 's/gcc-aarch64//g; s/binutils-aarch64//g; s/CROSS_COMPILE=aarch64-alpine-linux-musl-/CROSS_COMPILE=/g' APKBUILD

		log "abuild: tinykernel (${BOARD})"
		ensure_kernel_tarball
		JOBS="${ALPINE_JOBS:-2}" MAKEFLAGS="-j${ALPINE_JOBS:-2}" \
			abuild -r -P "${ALPINE_PACKAGES_DIR}" -D "${ALPINE_DL_DIR}"
	fi

	[ -f "${apk_file}" ] || die "tinykernel did not produce APK at ${apk_file}"
	printf '%s\n' "${tk_hash}" >"${stamp_file}"
	log "staging tinykernel from APK: ${apk_file}"
	mkdir -p "${ALPINE_OUTPUT_DIR}/boot"
	rm -rf "${ALPINE_OUTPUT_DIR}/boot/lib" "${ALPINE_OUTPUT_DIR}/boot/var" "${ALPINE_OUTPUT_DIR}/boot/dtbs"
	tar -xzf "${apk_file}" -C "${ALPINE_OUTPUT_DIR}/boot"
	mv -f "${ALPINE_OUTPUT_DIR}/boot/var/lib/minime/tinykernel.Image" "${ALPINE_OUTPUT_DIR}/boot/Image"
	mv -f "${ALPINE_OUTPUT_DIR}/boot/var/lib/minime/dtbs" "${ALPINE_OUTPUT_DIR}/boot/dtbs"
	rm -rf "${ALPINE_OUTPUT_DIR}/boot/var"

	target_out="${MINIME_ROOT}/out/${BOARD}"
	mkdir -p "${target_out}"
	cp -f "${apk_file}" "${target_out}/${board_apk_name}"
}

# Overlay the OpenRC services, system config, udev rules and launcher.
apply_overlays() {
	COMMON_DIR="${MINIME_ROOT}/boards/common"
	BOARD_DIR="${MINIME_ROOT}/boards/${BOARD}"
	[ -d "${BOARD_DIR}" ] || die "missing board dir ${BOARD_DIR}"

	cp -a "${COMMON_DIR}/overlay/." "${ALPINE_ROOTFS_DIR}/"

	# Our kernel does not expose this sysctl; keep the rest of Alpine's file.
	if [ -f "${ALPINE_ROOTFS_DIR}/usr/lib/sysctl.d/00-alpine.conf" ]; then
		sed -i '/^[[:space:]]*kernel\.unprivileged_bpf_disabled[[:space:]]*=/d' \
			"${ALPINE_ROOTFS_DIR}/usr/lib/sysctl.d/00-alpine.conf"
	fi

	if [ -d "${BOARD_DIR}/overlay" ]; then
		cp -a "${BOARD_DIR}/overlay/." "${ALPINE_ROOTFS_DIR}/"
	fi

	mkdir -p "${ALPINE_ROOTFS_DIR}/usr/share/minime/scripts"
	for s in device.sh log-boot.sh collect-diagnostics.sh audio.sh; do
		if [ -f "${COMMON_DIR}/scripts/${s}" ]; then
			install -m 0755 "${COMMON_DIR}/scripts/${s}" \
				"${ALPINE_ROOTFS_DIR}/usr/share/minime/scripts/"
		fi
	done

	ln -sf /run/resolv.conf "${ALPINE_ROOTFS_DIR}/etc/resolv.conf"
	touch "${ALPINE_ROOTFS_DIR}/.build_time"

	if [ -f "${MINIME_ROOT}/build/minime-linux-arm64" ]; then
		mkdir -p "${ALPINE_ROOTFS_DIR}/usr/bin"
		install -m 0755 "${MINIME_ROOT}/build/minime-linux-arm64" \
			"${ALPINE_ROOTFS_DIR}/usr/bin/minime"
	fi
}

assemble_rootfs() {
	PKG_LIST="${MINIME_ROOT}/packages.txt"
	[ -f "${PKG_LIST}" ] || die "missing ${PKG_LIST}"

	umount -lf "${ALPINE_ROOTFS_DIR}/proc" 2>/dev/null || true
	umount -lf "${ALPINE_ROOTFS_DIR}/sys" 2>/dev/null || true
	umount -lf "${ALPINE_ROOTFS_DIR}/dev" 2>/dev/null || true
	chmod -R +w "${ALPINE_ROOTFS_DIR}" 2>/dev/null || true
	rm -rf "${ALPINE_ROOTFS_DIR}" 2>/dev/null || true
	mkdir -p "${ALPINE_ROOTFS_DIR}"
	tar -xf "${MINIROOTFS_TAR}" -C "${ALPINE_ROOTFS_DIR}"

	# The minirootfs URL is <base>/releases/<arch>; apk repos are <base>/main
	# and <base>/community.
	ALPINE_REPO_BASE="https://dl-cdn.alpinelinux.org/alpine/${ALPINE_BRANCH}"
	cat >"${ALPINE_ROOTFS_DIR}/etc/apk/repositories" <<-EOF
		${ALPINE_REPO_BASE}/main
		${ALPINE_REPO_BASE}/community
		/local-repo
	EOF

	mkdir -p "${ALPINE_ROOTFS_DIR}/local-repo/aarch64"
	find "${ALPINE_PACKAGES_DIR}" -name '*.apk' -exec cp -f {} "${ALPINE_ROOTFS_DIR}/local-repo/aarch64/" \;
	if ls "${ALPINE_ROOTFS_DIR}/local-repo/aarch64/"*.apk >/dev/null 2>&1; then
		(cd "${ALPINE_ROOTFS_DIR}/local-repo/aarch64" && apk index -o APKINDEX.tar.gz ./*.apk)
	fi

	WORLD_PKGS="$(grep -vE '^[[:space:]]*#|^[[:space:]]*$' "${PKG_LIST}" | tr '\n' ' ')"
	[ -n "${WORLD_PKGS}" ] || die "resolved package list is empty from ${PKG_LIST}"

	for local_pkg in $(sed -n '/^# --- Local packages/,$p' "${PKG_LIST}" |
		grep -vE '^[[:space:]]*#|^[[:space:]]*$' | tr '\n' ' '); do
		[ -d "${MINIME_ROOT}/aports/${local_pkg}" ] ||
			die "packages.txt lists local package '${local_pkg}' but aports/${local_pkg} does not exist"
	done

	cp /etc/resolv.conf "${ALPINE_ROOTFS_DIR}/etc/resolv.conf" 2>/dev/null || true
	mount -t proc proc "${ALPINE_ROOTFS_DIR}/proc" 2>/dev/null || mount --bind /proc "${ALPINE_ROOTFS_DIR}/proc"
	mount -t sysfs sysfs "${ALPINE_ROOTFS_DIR}/sys" 2>/dev/null || mount --bind /sys "${ALPINE_ROOTFS_DIR}/sys"
	mount -t tmpfs tmpfs "${ALPINE_ROOTFS_DIR}/dev" 2>/dev/null || mount --bind /dev "${ALPINE_ROOTFS_DIR}/dev"
	trap 'umount -f -R "${ALPINE_ROOTFS_DIR}/proc" 2>/dev/null || umount -lf "${ALPINE_ROOTFS_DIR}/proc" 2>/dev/null || true; umount -f -R "${ALPINE_ROOTFS_DIR}/sys" 2>/dev/null || umount -lf "${ALPINE_ROOTFS_DIR}/sys" 2>/dev/null || true; umount -f -R "${ALPINE_ROOTFS_DIR}/dev" 2>/dev/null || umount -lf "${ALPINE_ROOTFS_DIR}/dev" 2>/dev/null || true' EXIT

	# chroot so apk run triggers fire (font caches, etc.). WORLD_PKGS is
	# intentionally unquoted: apk needs one argv entry per package.
	# shellcheck disable=SC2086
	chroot "${ALPINE_ROOTFS_DIR}" /sbin/apk add \
		--no-cache --allow-untrusted --force-overwrite ${WORLD_PKGS}

	apply_overlays

	# No auth model: telnet autologin and dropbear accept blank root.
	chroot "${ALPINE_ROOTFS_DIR}" /bin/sh -c \
		"passwd -d root 2>/dev/null || sed -i 's/^root:.*/root::0:0:root:\/root:\/bin\/sh/' /etc/shadow" 2>/dev/null || true

	# Kernel modules live in the EROFS rootfs, not on the FAT card.
	if [ -d "${ALPINE_OUTPUT_DIR}/boot/lib/modules" ]; then
		cp -a "${ALPINE_OUTPUT_DIR}/boot/lib/modules/." "${ALPINE_ROOTFS_DIR}/lib/modules/"
		TK_KVER=$(find "${ALPINE_ROOTFS_DIR}/lib/modules" -maxdepth 1 -mindepth 1 -type d 2>/dev/null | head -1)
		TK_KVER=$(basename "$TK_KVER" 2>/dev/null || true)
		if [ -n "${TK_KVER}" ]; then
			chroot "${ALPINE_ROOTFS_DIR}" \
				/sbin/depmod -a "${TK_KVER}" 2>/dev/null || true
		fi
	fi

	umount -f -R "${ALPINE_ROOTFS_DIR}/sys" 2>/dev/null || umount -lf "${ALPINE_ROOTFS_DIR}/sys" 2>/dev/null || true
	umount -f -R "${ALPINE_ROOTFS_DIR}/proc" 2>/dev/null || umount -lf "${ALPINE_ROOTFS_DIR}/proc" 2>/dev/null || true
	umount -f -R "${ALPINE_ROOTFS_DIR}/dev" 2>/dev/null || umount -lf "${ALPINE_ROOTFS_DIR}/dev" 2>/dev/null || true
	trap - EXIT

	rm -rf "${ALPINE_ROOTFS_DIR}/local-repo"
	sed -i '\|/local-repo|d' "${ALPINE_ROOTFS_DIR}/etc/apk/repositories" 2>/dev/null || true
}

stage_kernel_artifacts() {
	TARGET_OUT="${MINIME_ROOT}/out/${BOARD}"
	mkdir -p "${TARGET_OUT}"

	cp -f "${ALPINE_OUTPUT_DIR}/boot/Image" "${TARGET_OUT}/Image" ||
		die "kernel Image missing in ${ALPINE_OUTPUT_DIR}/boot/"
	[ -d "${ALPINE_OUTPUT_DIR}/boot/dtbs" ] ||
		die "kernel DTBs missing in ${ALPINE_OUTPUT_DIR}/boot/dtbs"
	find "${ALPINE_OUTPUT_DIR}/boot/dtbs" -name '*.dtb' -exec cp -f {} "${TARGET_OUT}/" \;
}

resolve_minirootfs
build_local_apks
assemble_rootfs
stage_kernel_artifacts
log "components built for ${BOARD}"
