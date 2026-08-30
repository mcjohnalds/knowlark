#!/bin/bash
set -o pipefail

cd "$(dirname "$0")" || exit 1
. ./lib.sh || exit 1

wait_for_ci() {
  attempts=360

  while [ "$attempts" -gt 0 ]; do
    run=$(
      gh api -X GET repos/{owner}/{repo}/actions/runs \
        -f head_sha="$1" -f event=push \
        --jq '[.workflow_runs[] | select(.name == "push")][0]
              | "\(.status) \(.conclusion)"'
    ) || die "cannot read the workflow runs from GitHub"

    case $run in
      "completed success")
        echo "CI passed on $1."
        return 0
        ;;
      completed*)
        die "CI did not pass on $1"
        ;;
    esac

    echo "Waiting for CI on $1."

    attempts=$((attempts - 1))

    sleep 5
  done

  die "CI did not finish within 30 minutes"
}

message=$1

[ -n "$message" ] || die "usage: ${0##*/} <commit-message>"

branch=$(git rev-parse --abbrev-ref HEAD) ||
  die "cannot read the name of the current branch"

[ "$branch" != main ] || die "main cannot merge into itself"

[ -z "$(git status --porcelain)" ] ||
  die "the working tree has uncommitted changes"

git fetch origin || die "cannot fetch origin"

head=$(git rev-parse HEAD) || die "cannot read the head commit"

[ "$head" = "$(git rev-parse "origin/$branch" 2>/dev/null)" ] ||
  die "push $branch to GitHub first"

git merge-base --is-ancestor origin/main "$branch" ||
  die "rebase $branch onto main first"

wait_for_ci "$head"

git switch main || die "cannot switch to main"

git merge --ff-only origin/main || die "cannot fast forward main"

git merge --squash "$branch" || die "cannot merge $branch into main"

git commit -m "$message" || die "cannot commit $branch"

git push origin main || die "cannot push main"

echo "Merged $branch into main."
