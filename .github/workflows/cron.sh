#!/bin/bash
set -o pipefail

cd "$(dirname "$0")/../.." || exit 1
. ./lib.sh || exit 1

state_bucket=$(terraform_state_bucket) || die "cannot read the AWS account id"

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
