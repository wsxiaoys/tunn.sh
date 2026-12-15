#!/usr/bin/env bash
# Require that the current commit ($GITHUB_SHA) has already been proved by CI
# before allowing a store release (TestFlight or Google Play):
#   - On master: at least one successful release.yml run for $GITHUB_SHA.
#   - On any other ref: at least one successful build.yml or release.yml run
#     for $GITHUB_SHA (release.yml only runs off master).
#
# Required environment variables (provided by GitHub Actions):
#   GH_TOKEN           GitHub token with actions:read permission
#   GITHUB_REPOSITORY  owner/repo
#   GITHUB_SHA         commit SHA to verify
#   GITHUB_REF_NAME    branch or tag name
set -euo pipefail

: "${GH_TOKEN:?GH_TOKEN must be set}"
: "${GITHUB_REPOSITORY:?GITHUB_REPOSITORY must be set}"
: "${GITHUB_SHA:?GITHUB_SHA must be set}"
: "${GITHUB_REF_NAME:?GITHUB_REF_NAME must be set}"

green() {
  gh api "repos/$GITHUB_REPOSITORY/actions/workflows/$1/runs?head_sha=$GITHUB_SHA&status=success" --jq '.total_count'
}

build=$(green build.yml)
release=$(green release.yml)
echo "green runs for $GITHUB_SHA on $GITHUB_REF_NAME: build=$build release=$release"

ok=1
if [ "$GITHUB_REF_NAME" = "master" ]; then
  [ "$release" -gt 0 ] || ok=0
else
  { [ "$build" -gt 0 ] || [ "$release" -gt 0 ]; } || ok=0
fi

if [ "$ok" -eq 0 ]; then
  echo "::error::no successful build or release run proves $GITHUB_SHA on $GITHUB_REF_NAME"
  exit 1
fi
