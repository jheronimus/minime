#!/bin/sh
# shellcheck shell=sh disable=SC3043
# Temporary OpenRC timing markers. /dev/kmsg supplies monotonic timestamps
# without forcing synchronous writes to the FAT log partition.

minime_init_timing() {
	if ! printf '<6>MINIME_INIT_TIMING service=%s event=%s\n' \
		"${RC_SVCNAME:-unknown}" "$1" >/dev/kmsg 2>/dev/null; then
		printf 'MINIME_INIT_TIMING: unable to write marker for %s\n' \
			"${RC_SVCNAME:-unknown}" >&2
	fi
	return 0
}

minime_timed_action() {
	local action implementation implementation_status

	action="$1"
	implementation="$2"

	minime_init_timing "${action}.begin"
	if "${implementation}"; then
		implementation_status=0
	else
		implementation_status=$?
	fi
	minime_init_timing "${action}.end status=${implementation_status}"
	return "${implementation_status}"
}
