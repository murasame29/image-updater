#!/usr/bin/env bash
set -euo pipefail

default_branch="${1:?usage: verify_release_commit.sh <default-branch> [commit]}"
commit="${2:-${GITHUB_SHA:?}}"

git fetch --no-tags origin "+refs/heads/${default_branch}:refs/remotes/origin/${default_branch}"
if ! git merge-base --is-ancestor "${commit}" "refs/remotes/origin/${default_branch}"; then
  echo "release commit ${commit} is not reachable from ${default_branch}" >&2
  exit 1
fi
