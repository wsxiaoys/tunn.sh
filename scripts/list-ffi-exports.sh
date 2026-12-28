#!/bin/sh
# list-ffi-exports.sh — print sorted C symbol names from the generated
# flutter/ios/Runner/tunn-exports.txt (produced from cmd/libtunn/export.go by
# `make ffi-exports` / `go generate ./cmd/libtunn`).
set -eu

script_dir="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$script_dir/.." && pwd)"
src="${1:-$root/flutter/ios/Runner/tunn-exports.txt}"

if [ ! -f "$src" ]; then
	echo "list-ffi-exports: $src: missing (run make ffi-exports)" >&2
	exit 1
fi

symbols="$(awk '
	/^[[:space:]]*#/ || /^[[:space:]]*$/ { next }
	{
		sub(/^[[:space:]]+/, "")
		sub(/[[:space:]]+$/, "")
		if (substr($0, 1, 1) != "_") {
			printf "list-ffi-exports: %s: expected leading underscore, got %s\n", FILENAME, $0 > "/dev/stderr"
			exit 1
		}
		print substr($0, 2)
	}
' "$src" | LC_ALL=C sort)"
if [ -z "$symbols" ]; then
	echo "list-ffi-exports: no exported symbols found in $src" >&2
	exit 1
fi

printf '%s\n' "$symbols"
