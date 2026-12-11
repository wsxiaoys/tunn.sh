#!/bin/sh
# Fail if any Go file in the tree is not gofmt-clean.
# Shared by the PR `lint` job and the push-to-master `go test (linux)` job so
# both gates use one predicate.
set -eu

unformatted=$(gofmt -l .)
if [ -z "$unformatted" ]; then
  exit 0
fi

echo "::error::gofmt found unformatted Go files:"
# Word splitting is intentional: gofmt -l prints one path per line, and the
# diff below is what the author needs to apply.
# shellcheck disable=SC2086
gofmt -d $unformatted
exit 1
