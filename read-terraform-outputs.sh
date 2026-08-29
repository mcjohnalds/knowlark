#!/bin/bash

set -o pipefail

cd "$(dirname "$0")" || exit 1
. ./lib.sh || exit 1

branch=$(git rev-parse --abbrev-ref HEAD) || die "cannot read the branch"

check_branch_name "$branch"

state_bucket=$(./get-terraform-state-bucket.sh) || exit 1

terraform -chdir=terraform/app init -input=false \
  -backend-config="bucket=$state_bucket" \
  -backend-config="region=$AWS_REGION" >/dev/null ||
  die "cannot initialize terraform/app"

terraform -chdir=terraform/app workspace select "$branch" >/dev/null ||
  die "cannot select the $branch workspace"

terraform -chdir=terraform/app output
