#!/usr/bin/env bash
# Clone the repos the Merger works on, onto the machine that runs it.
#
# The Merger drives real git working copies — rev-list, worktree, cherry-pick,
# push — so it only works where those clones are. Deployed on a server without
# them, every repo shows "not on this machine" and no branches can be listed.
# This puts them there.
#
# Re-running is safe: an existing clone is fetched rather than re-cloned, and
# nothing is checked out over your work.
#
#   ./scripts/setup-merger-repos.sh                 # clone into ~/repos
#   ACE_MERGER_REPO_ROOT=/srv/repos ./scripts/setup-merger-repos.sh
#
# The server must be able to reach git.example.com and have credentials for it;
# the merger's push step needs write access, not just read.
set -euo pipefail

ROOT="${ACE_MERGER_REPO_ROOT:-$HOME/repos}"
BASE="https://git.example.com/global/wallet/core-api"

# name:mainline — the branch the merger treats as that fork's trunk.
REPOS=(
  "core-api:env/dev"
  "core-api:env/uat"
)

mkdir -p "$ROOT"
echo "repo root: $ROOT"
echo

failed=0
for entry in "${REPOS[@]}"; do
  name="${entry%%:*}"
  mainline="${entry##*:}"
  dir="$ROOT/$name"

  if [ -d "$dir/.git" ]; then
    echo "· $name — already cloned, fetching"
    # --prune so branches deleted upstream stop being offered as a feature to port
    if ! git -C "$dir" fetch --all --prune --quiet; then
      echo "  ! fetch failed for $name"
      failed=1
      continue
    fi
  else
    echo "· $name — cloning (this is a large repo, allow several minutes)"
    if ! git clone --quiet "$BASE/$name.git" "$dir"; then
      echo "  ! clone failed for $name — check credentials for git.example.com"
      failed=1
      continue
    fi
  fi

  # The merger compares a feature branch against this, so it has to exist locally.
  if git -C "$dir" rev-parse --verify --quiet "origin/$mainline" >/dev/null; then
    echo "  mainline origin/$mainline ok  ($(git -C "$dir" rev-list --count "origin/$mainline") commits)"
  else
    echo "  ! mainline origin/$mainline not found — the merger cannot diff against it"
    failed=1
  fi
done

echo
if [ "$failed" -ne 0 ]; then
  echo "finished with errors — the Merger will still show the failed repos as missing"
  exit 1
fi

echo "done. Point the server at these clones and restart it:"
echo
echo "    export ACE_MERGER_REPO_ROOT=$ROOT"
echo
echo "Both repos should then be selectable at /merger instead of"
echo "reading \"not on this machine\"."
