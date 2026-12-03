#!/usr/bin/env bash
# Replaces the descriptions of the five connection-pool PRs on yarpc/yarpc-go with the ones in this directory.
# The branches of PRs 2-5 were force-pushed to the fork already; this only edits the PR descriptions.
#
#   ./update-prs.sh                 update #2623-#2627
#   DRY_RUN=1 ./update-prs.sh       print the commands, change nothing
#
# Needs gh (logged in to github.com). It uses `gh pr edit`, and the REST API for a PR where that fails
# (some gh versions fail on the projects query that `gh pr edit` makes).
set -euo pipefail
cd "$(dirname "$0")"

REPO="${REPO:-yarpc/yarpc-go}"
NUMS=(2623 2624 2625 2626 2627)

command -v gh >/dev/null || { echo "gh is not installed"; exit 1; }
for k in 1 2 3 4 5; do [ -s "pr-$k.md" ] || { echo "pr-$k.md is missing"; exit 1; }; done
[ -n "${DRY_RUN:-}" ] || gh auth status >/dev/null 2>&1 || { echo "gh is not logged in: run 'gh auth login' (github.com) first"; exit 1; }

for k in 1 2 3 4 5; do
  num="${NUMS[$((k-1))]}"
  if [ -n "${DRY_RUN:-}" ]; then
    printf 'DRY RUN: gh pr edit %s --repo github.com/%s --body-file pr-%s.md\n' "$num" "$REPO" "$k"
    continue
  fi
  if gh pr edit "$num" --repo "github.com/$REPO" --body-file "pr-$k.md" >/dev/null 2>&1; then
    echo "updated the description of PR $k (#$num)"
  else
    gh api -X PATCH "repos/$REPO/pulls/$num" -F "body=@pr-$k.md" >/dev/null
    echo "updated the description of PR $k (#$num) through the API"
  fi
done
