#!/bin/sh
# Count production Go SLOC in launcher/, every package included: excludes
# tests, test support, blank lines and comments.
set -eu

cd "$(dirname "$0")/.."

# The launcher is a main package plus one subdirectory per domain, so the file
# list has to descend into the packages rather than glob one level. platformtest
# is imported only by _test.go files, so it is test support, not production.
set --
for f in $(find launcher -name '*.go' ! -name '*_test.go' ! -path '*/platformtest/*' | sort); do
    set -- "$@" "$f"
done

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
