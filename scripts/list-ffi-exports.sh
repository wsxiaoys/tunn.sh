#!/bin/sh
# list-ffi-exports.sh — print sorted C symbol names declared via `//export` in
# cmd/libtunn/export.go (or an explicit Go file path passed as $1).
set -eu

script_dir="$(cd "$(dirname "$0")" && pwd)"
root="$(cd "$script_dir/.." && pwd)"
src="${1:-$root/cmd/libtunn/export.go}"

if [ ! -f "$src" ]; then
	echo "list-ffi-exports: $src: missing (cannot determine expected FFI exports)" >&2
	exit 1
fi

symbols="$(sed -n 's|^//export[[:space:]]\{1,\}\([A-Za-z_][A-Za-z0-9_]*\)[[:space:]]*$|\1|p' "$src" | LC_ALL=C sort)"
if [ -z "$symbols" ]; then
	echo "list-ffi-exports: no //export symbols found in $src" >&2
	exit 1
fi

printf '%s\n' "$symbols"
