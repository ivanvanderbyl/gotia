#!/usr/bin/env bash
# Print the checkout recorded by the latest successful run of this workflow
# and job for this pull request. Failure leaves the caller with the base plan.
set -euo pipefail

artifact_name=$1
repo=$GITHUB_REPOSITORY
workflow=$(gh api "repos/$repo/actions/runs/$GITHUB_RUN_ID" --jq '.workflow_id')
runs=$(gh api "repos/$repo/actions/workflows/$workflow/runs?event=pull_request&status=success&per_page=100" --jq '.workflow_runs[].id')
for run in $runs; do
  [ "$run" != "$GITHUB_RUN_ID" ] || continue
  artifact=$(gh api "repos/$repo/actions/runs/$run/artifacts?per_page=100" \
    --jq ".artifacts[] | select(.name == \"$artifact_name\" and .expired == false) | .id" | head -1)
  [ -n "$artifact" ] || continue
  file=$(mktemp "$RUNNER_TEMP/gotia-artifact.XXXXXX")
  if gh api "repos/$repo/actions/artifacts/$artifact/zip" > "$file"; then
    sha=$(unzip -p "$file" checkout-sha 2>/dev/null || true)
    rm -f "$file"
    if [[ "$sha" =~ ^[0-9a-f]{40}$ ]]; then
      printf '%s\n' "$sha"
      exit 0
    fi
  else
    rm -f "$file"
  fi
done
