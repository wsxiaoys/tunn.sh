#!/bin/sh
# Offline-sign the release client binaries with the Ed25519 update key.
#
# Why: a node replaces its own binary with the one the relay serves. The relay
# is an online component, so a compromise there could push a malicious binary or
# roll a node back to a vulnerable release. The client verifies an offline
# Ed25519 signature (and a strictly increasing version) before it will replace
# $cache/tunn; this script produces those signatures, so the trust root stays
# out of the relay's reach.
#
# This is an operator-local release step: the private key never enters the
# repository or CI. With TUNN_SIGN_KEY_FILE unset the script is a no-op that
# exits 0, so `make dist` and a from-source build stay green without the key.
#
# Usage:
#   TUNN_SIGN_KEY_FILE=/path/tunn-sign.key scripts/sign-updates.sh [dist-dir]
#
# Environment:
#   TUNN_SIGN_KEY_FILE  path to the base64 Ed25519 private key (as written by
#                       `go run ./cmd/tunn-sign keygen`). Required to sign; when
#                       unset the script is a no-op that exits 0.
#   UPDATE_VERSION      monotonic version (uint64). Default is the current UTC
#                       time as YYYYMMDDHHMMSS.
#
# The sidecars are written in place as <binary>.sig (next to each
# tunn-<os>-<arch>); the release build embeds the matching public key and the
# same UPDATE_VERSION via `-ldflags -X`.
set -eu

dist=${1:-${DIST:-dist}}

if [ -z "${TUNN_SIGN_KEY_FILE:-}" ]; then
  echo "sign-updates: TUNN_SIGN_KEY_FILE unset; skipping (offline signing is operator-local)" >&2
  exit 0
fi

exec go run ./cmd/tunn-sign sign --key "$TUNN_SIGN_KEY_FILE" --dist "$dist"
