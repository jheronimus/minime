#!/bin/sh
# Count production Go SLOC in cmd/ and platform/: excludes tests, blank lines, comments.
set -eu

cd "$(dirname "$0")/.."

set --
for f in $(find launcher -name "*.go" 2>/dev/null | sort); do
    case "$f" in *_test.go) continue ;; esac
    set -- "$@" "$f"
done
[ "$#" -gt 0 ] || exit 0

awk '
BEGIN { state = "code" }
FNR == 1 {
	state = "code"
	count = 0
}
{
	out = ""
	line = $0
	for (i = 1; i <= length(line); i++) {
		c = substr(line, i, 1)
		n = substr(line, i + 1, 1)
		if (state == "code") {
			if (c == "/" && n == "/") break
			if (c == "/" && n == "*") { state = "block"; i++; continue }
			if (c == "\"") state = "str"
			else if (c == "`") state = "raw"
			else if (c == "'\''") state = "rune"
			out = out c
		} else if (state == "block") {
			if (c == "*" && n == "/") { state = "code"; i++ }
		} else if (state == "str" || state == "rune") {
			out = out c
			if (c == "\\") { out = out n; i++ }
			else if ((state == "str" && c == "\"") || (state == "rune" && c == "'\''")) state = "code"
		} else if (state == "raw") {
			out = out c
			if (c == "`") state = "code"
		}
	}
	if (out ~ /[^ \t\r]/) count++
}
FNR == 1 && NR > 1 { printf "%d\t%s\n", prevcount, prev }
{ prev = FILENAME; prevcount = count }
END {
	if (NR > 0) printf "%d\t%s\n", prevcount, prev
}
' "$@" | sort -rn | awk -F'\t' '
	{ printf "%-40s %6d\n", $2, $1; total += $1 }
	END { printf "%-40s %6d\n", "TOTAL", total }'
