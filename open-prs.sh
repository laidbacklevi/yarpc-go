#!/usr/bin/env bash
# Opens the five connection-pool PRs on yarpc/yarpc-go, in order, from the branches that are
# already pushed to the fork, then writes the PR numbers into the stack table of each description.
#
#   ./open-prs.sh                 open the PRs
#   DRY_RUN=1 ./open-prs.sh       print the gh commands and write the final descriptions to out/, change nothing
#   DRAFT=1 ./open-prs.sh         open them as drafts
#
# Needs: gh (logged in to github.com) and python3. Safe to re-run after a failure: the PRs that
# were already opened are remembered in prs.json (and looked up on GitHub) and are not opened again.
#
# Overridable: REPO (default github.com/yarpc/yarpc-go), FORK_OWNER (default laidbacklevi).
set -euo pipefail
cd "$(dirname "$0")"

REPO="${REPO:-github.com/yarpc/yarpc-go}"
FORK_OWNER="${FORK_OWNER:-laidbacklevi}"
BRANCHES=(
  saurabhnegi/pool-1-benchmarks
  saurabhnegi/pool-2-scale-up
  saurabhnegi/pool-3-grpc-ready
  saurabhnegi/pool-4-h2-first-dial
  saurabhnegi/pool-5-h2-conn-lifecycle
)
TITLES=(
  "transport: add connection pool scenario benchmarks"
  "transport: scale up in parallel and back off from failed dials"
  "transport/grpc: send requests to connections that are ready"
  "transport/http: share the first HTTP/2 dial and honor request deadlines while it runs"
  "transport/http: drain GOAWAY'd HTTP/2 connections and probe silent ones"
)
STATE=prs.json

command -v gh >/dev/null || { echo "gh is not installed"; exit 1; }
command -v python3 >/dev/null || { echo "python3 is not installed"; exit 1; }
for k in 1 2 3 4 5; do [ -s "pr-$k.md" ] || { echo "pr-$k.md is missing"; exit 1; }; done
[ -n "${DRY_RUN:-}" ] || gh auth status >/dev/null 2>&1 || { echo "gh is not logged in: run 'gh auth login' (github.com) first"; exit 1; }

get_num() { python3 - "$1" <<'PY'
import json, os, sys
p = "prs.json"
d = json.load(open(p)) if os.path.exists(p) else {}
print(d.get(sys.argv[1], ""))
PY
}
put_num() { python3 - "$1" "$2" <<'PY'
import json, os, sys
p = "prs.json"
d = json.load(open(p)) if os.path.exists(p) else {}
d[sys.argv[1]] = sys.argv[2]
json.dump(d, open(p, "w"), indent=1)
PY
}

declare -A NUM
for k in 1 2 3 4 5; do
  branch="${BRANCHES[$((k-1))]}"
  title="${TITLES[$((k-1))]}"
  if [ -n "${DRY_RUN:-}" ]; then
    NUM[$k]=$((9000 + k))
    printf 'DRY RUN: gh pr create --repo %s --base main --head %s --title "%s" --body-file pr-%s.md%s\n' \
      "$REPO" "$FORK_OWNER:$branch" "$title" "$k" "${DRAFT:+ --draft}"
    continue
  fi
  num="$(get_num "$k")"
  if [ -z "$num" ]; then
    num="$(gh pr list --repo "$REPO" --state all --head "$branch" --json number,headRepositoryOwner \
      --jq ".[] | select(.headRepositoryOwner.login==\"$FORK_OWNER\") | .number" | head -1)"
  fi
  if [ -n "$num" ]; then
    echo "PR $k is already open: #$num"
  else
    out="$(gh pr create --repo "$REPO" --base main --head "$FORK_OWNER:$branch" \
      --title "$title" --body-file "pr-$k.md" ${DRAFT:+--draft} 2>&1)" || { echo "$out"; echo "PR $k failed; fix the error above and run this script again"; exit 1; }
    num="$(printf '%s\n' "$out" | grep -o '/pull/[0-9]*' | tail -1 | grep -o '[0-9]*' || true)"
    [ -n "$num" ] || { echo "could not read the PR number from: $out"; exit 1; }
    echo "opened PR $k: #$num"
    sleep 3
  fi
  put_num "$k" "$num"
  NUM[$k]="$num"
done

# Fill the PR numbers into the stack table of every description (rows "| k |" and "| **k** |").
mkdir -p out
python3 - "${NUM[1]}" "${NUM[2]}" "${NUM[3]}" "${NUM[4]}" "${NUM[5]}" <<'PY'
import re, sys
nums = dict(zip("12345", sys.argv[1:6]))
for n in "12345":
    s = open(f"pr-{n}.md").read()
    for k in "12345":
        pat = re.compile(r"^(\| (?:\*\*)?" + k + r"(?:\*\*)? \| )(\*\*)?_\(to be opened\)_(\*\*)?( \|.*)$", re.M)
        s, c = pat.subn(lambda m: m.group(1) + (m.group(2) or "") + "#" + nums[k] + (m.group(3) or "") + m.group(4), s)
        if c != 1:
            sys.exit(f"pr-{n}.md: expected one stack-table row for PR {k}, found {c}")
    if "_(to be opened)_" in s:
        sys.exit(f"pr-{n}.md: a placeholder is left")
    open(f"out/pr-{n}.md", "w").write(s)
PY

for k in 1 2 3 4 5; do
  if [ -n "${DRY_RUN:-}" ]; then
    printf 'DRY RUN: gh pr edit %s --repo %s --body-file out/pr-%s.md\n' "${NUM[$k]}" "$REPO" "$k"
  else
    gh pr edit "${NUM[$k]}" --repo "$REPO" --body-file "out/pr-$k.md" >/dev/null
    echo "updated the description of PR $k (#${NUM[$k]})"
  fi
done

if [ -z "${DRY_RUN:-}" ]; then
  echo
  for k in 1 2 3 4 5; do echo "https://${REPO#https://}/pull/${NUM[$k]}"; done
fi
