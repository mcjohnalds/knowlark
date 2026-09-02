#!/bin/bash
set -o pipefail

cd "$(dirname "$0")/../.." || exit 1
. ./lib.sh || exit 1

state_bucket=$(./get-terraform-state-bucket.sh) || exit 1

git fetch --no-tags --prune --depth=1 origin \
  '+refs/heads/*:refs/remotes/origin/*' || die "cannot fetch the branches"

tips=$(git for-each-ref --format='%(refname:strip=3) %(committerdate:unix)' \
  refs/remotes/origin) || die "cannot read the branch commit dates"

while read -r branch committed; do
  if [ -z "$branch" ] || [ "$branch" = main ] || [ "$branch" = HEAD ]; then
    continue
  fi

  stale_seconds=$((3 * 24 * 60 * 60))
  now=$(date +%s) || die "cannot read the time"

  if [ $((now - committed)) -lt "$stale_seconds" ]; then
    continue
  fi

  echo "The $branch branch received no commit in 3 days."

  git push --quiet origin --delete "$branch" ||
    die "cannot delete the $branch branch"
done <<EOF
$tips
EOF

branches=$(git ls-remote --heads origin | sed -e 's|.*refs/heads/||') ||
  die "cannot list the branches"

printf '%s\n' "$branches" | grep -qxF -- main ||
  die "the branch list holds no main branch"

workspaces=$(aws s3 ls "s3://$state_bucket/env:/" |
  awk '$1 == "PRE" { print $2 }' | tr -d /) ||
  die "cannot list the workspaces"

for workspace in $workspaces; do
  check_branch_name "$workspace"

  if printf '%s\n' "$branches" | grep -qxF -- "$workspace"; then
    continue
  fi

  echo "The branch of the $workspace workspace is gone."
  ./.github/workflows/delete.sh "$workspace" ||
    die "cannot destroy $workspace"
done
