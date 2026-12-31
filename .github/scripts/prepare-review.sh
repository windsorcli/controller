#!/usr/bin/env bash
# Writes the PR under review to pr-review/ in the workspace, as data for the
# model: diff.patch (diffstat and patch against the merge base) and head/ (the
# files at the PR head). Nothing in pr-review/ is run. A symlink in the PR
# becomes a plain file that holds the link target. The diff uses the Git
# attributes of the base branch, so a PR cannot hide a file from the patch.
#
# Outputs head_sha. When EXPECTED_SHA is no longer the PR head, writes nothing
# and leaves head_sha empty, or fails when REQUIRE_HEAD is "true".
#
# Required env: GH_TOKEN, GH_REPO (owner/repo), PR_NUMBER, EXPECTED_SHA.
# Optional env: REQUIRE_HEAD.
set -euo pipefail

: "${GH_REPO:?}" "${PR_NUMBER:?}" "${EXPECTED_SHA:?}"

OUT=pr-review

if ! [[ "$PR_NUMBER" =~ ^[0-9]+$ ]]; then
  echo "::error::The PR number is not a number."
  exit 1
fi

PR_JSON="$(gh api "repos/$GH_REPO/pulls/$PR_NUMBER")"
HEAD_SHA="$(jq -r .head.sha <<< "$PR_JSON")"
BASE_REF="$(jq -r .base.ref <<< "$PR_JSON")"

if [ "$HEAD_SHA" != "$EXPECTED_SHA" ]; then
  if [ "${REQUIRE_HEAD:-}" = "true" ]; then
    echo "::error::The requested commit is not the head of PR $PR_NUMBER, which is $HEAD_SHA. Start the review again with that commit."
    exit 1
  fi
  echo "Event head $EXPECTED_SHA is stale; live head is $HEAD_SHA. Skipping."
  exit 0
fi

git fetch --quiet --no-tags origin "refs/heads/$BASE_REF"
BASE_SHA="$(git rev-parse FETCH_HEAD)"
git fetch --quiet --no-tags origin "$HEAD_SHA"

mkdir -p "$OUT/head"
git --attr-source="$BASE_SHA" diff --no-color --no-ext-diff --no-textconv --stat --patch \
  "$BASE_SHA...$HEAD_SHA" > "$OUT/diff.patch"

INDEX="$(mktemp -d)/index"
GIT_INDEX_FILE="$INDEX" git read-tree "$HEAD_SHA"
GIT_INDEX_FILE="$INDEX" GIT_LFS_SKIP_SMUDGE=1 \
  git -c core.symlinks=false checkout-index --all --prefix="$OUT/head/"

echo "head_sha=$HEAD_SHA" >> "$GITHUB_OUTPUT"
