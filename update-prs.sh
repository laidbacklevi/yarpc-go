#!/usr/bin/env bash
# Replaces the descriptions of the four connection-pool PRs on yarpc/yarpc-go (#2624-#2627) with the ones in this
# directory, and the description of #2623, the benchmark harness, which is not part of the series.
# The branches of #2624-#2627 were force-pushed to the fork already; this only edits PR descriptions (and, if asked, titles).
#
#   ./update-prs.sh                       update #2624-#2627 and #2623
#   SET_TITLES=1 ./update-prs.sh          also set the titles of #2624-#2627 to the subjects of their last commits
#   CLOSE_HARNESS=1 ./update-prs.sh       also close #2623 (the harness stays on its branch, saurabhnegi/pool-1-benchmarks)
#   DRY_RUN=1 ./update-prs.sh             print the commands, change nothing
#
# Needs gh (logged in to github.com). It uses `gh pr edit`, and the REST API for a PR where that fails
# (some gh versions fail on the projects query that `gh pr edit` makes).
set -euo pipefail
cd "$(dirname "$0")"

REPO="${REPO:-yarpc/yarpc-go}"
HARNESS=2623
FILES=(pr-1.md pr-2.md pr-3.md pr-4.md pr-harness.md)
NUMS=(2624 2625 2626 2627 "$HARNESS")
TITLES=(
  "transport: scale up in parallel and back off from failed dials"
  "transport/grpc: send requests to connections that are ready"
  "transport/http: share the first HTTP/2 dial and honor request deadlines while it runs"
  "transport/http: drain GOAWAY'd HTTP/2 connections and probe silent ones"
)
CLOSE_COMMENT="Closing: this is the benchmark harness behind the numbers in #2624-#2627 and is not proposed for merge. It stays on its branch so that the numbers can be reproduced."

command -v gh >/dev/null || { echo "gh is not installed"; exit 1; }
for f in "${FILES[@]}"; do [ -s "$f" ] || { echo "$f is missing"; exit 1; }; done
[ -n "${DRY_RUN:-}" ] || gh auth status >/dev/null 2>&1 || { echo "gh is not logged in: run 'gh auth login' (github.com) first"; exit 1; }

for i in "${!FILES[@]}"; do
  f="${FILES[$i]}"
  num="${NUMS[$i]}"
  if [ -n "${DRY_RUN:-}" ]; then
    printf 'DRY RUN: gh pr edit %s --repo github.com/%s --body-file %s\n' "$num" "$REPO" "$f"
    [ -z "${SET_TITLES:-}" ] || [ "$i" -ge "${#TITLES[@]}" ] || printf 'DRY RUN: gh pr edit %s --repo github.com/%s --title "%s"\n' "$num" "$REPO" "${TITLES[$i]}"
    continue
  fi
  if gh pr edit "$num" --repo "github.com/$REPO" --body-file "$f" >/dev/null 2>&1; then
    echo "updated the description of #$num from $f"
  else
    gh api -X PATCH "repos/$REPO/pulls/$num" -F "body=@$f" >/dev/null
    echo "updated the description of #$num from $f through the API"
  fi
  if [ -n "${SET_TITLES:-}" ] && [ "$i" -lt "${#TITLES[@]}" ]; then
    if gh pr edit "$num" --repo "github.com/$REPO" --title "${TITLES[$i]}" >/dev/null 2>&1; then
      echo "set the title of #$num"
    else
      gh api -X PATCH "repos/$REPO/pulls/$num" -f "title=${TITLES[$i]}" >/dev/null
      echo "set the title of #$num through the API"
    fi
  fi
done

if [ -n "${CLOSE_HARNESS:-}" ]; then
  if [ -n "${DRY_RUN:-}" ]; then
    printf 'DRY RUN: gh pr close %s --repo github.com/%s --comment "..."\n' "$HARNESS" "$REPO"
  elif gh pr close "$HARNESS" --repo "github.com/$REPO" --comment "$CLOSE_COMMENT" >/dev/null 2>&1; then
    echo "closed #$HARNESS"
  else
    gh api -X POST "repos/$REPO/issues/$HARNESS/comments" -f "body=$CLOSE_COMMENT" >/dev/null
    gh api -X PATCH "repos/$REPO/pulls/$HARNESS" -f state=closed >/dev/null
    echo "closed #$HARNESS through the API"
  fi
fi
