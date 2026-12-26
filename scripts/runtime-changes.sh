#!/usr/bin/env bash
# Says which of the runtime workflow's jobs a change needs, as GitHub outputs.
# Anything it isn't sure of, it runs.
set -euo pipefail
runtime=true machine=true
case $GITHUB_EVENT_NAME in
  pull_request)
    files=$(git diff --name-only "origin/$BASE...HEAD")
    grep -qvE '^(docs|web|site)/|\.md$|/reference_test\.go$|^\.github/workflows/(ci|site)\.yml$' <<<"$files" || runtime=false
    grep -qvE '^internal/(server|integration)/' <<<"$files" || machine=false
    ;;
  push)
    # Same files as the pull request's head, which passed: main hadn't moved.
    head=$(gh api "repos/$GITHUB_REPOSITORY/commits/$GITHUB_SHA/pulls" --jq '.[0].head.sha // empty') || head=
    if [ -n "$head" ] && git fetch -q origin "$head" && [ "$(git rev-parse "$head^{tree}")" = "$(git rev-parse "$GITHUB_SHA^{tree}")" ] &&
      [ "$(gh api "repos/$GITHUB_REPOSITORY/commits/$head/check-runs?check_name=runtime&filter=latest" --jq '[.check_runs[].conclusion] | unique | join(",")')" = success ]; then
      runtime=false
    fi
    ;;
esac
echo "runtime=$runtime"
echo "machine=$machine"
