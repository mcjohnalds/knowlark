#!/bin/bash

set -o pipefail

cd "$(dirname "$0")" || exit 1
. ./lib.sh || exit 1

[ $# -eq 1 ] || die "usage: dev.sh <port>"

branch=$(git rev-parse --abbrev-ref HEAD) || die "cannot read the branch"

check_branch_name "$branch"

state_bucket=$(./get-terraform-state-bucket.sh) || exit 1

terraform -chdir=terraform/app init -input=false \
  -backend-config="bucket=$state_bucket" \
  -backend-config="region=$AWS_REGION" >/dev/null ||
  die "cannot initialize terraform/app"

terraform -chdir=terraform/app workspace select "$branch" >/dev/null ||
  die "cannot select the $branch workspace"

outputs=$(terraform -chdir=terraform/app output -json) ||
  die "cannot read the terraform/app outputs"

DSQL_HOST=$(printf '%s' "$outputs" | jq -re .main_cluster_endpoint.value) ||
  die "cannot read the main_cluster_endpoint output"
SIGNING_KEY_SECRET_ID=$(
  printf '%s' "$outputs" | jq -re .signing_key_secret_id.value
) || die "cannot read the signing_key_secret_id output"
FROM_EMAIL_ADDRESS=$(
  printf '%s' "$outputs" | jq -re .from_email_address.value
) || die "cannot read the from_email_address output"

PORT=$1
BASE_URL=http://localhost:$PORT
export PORT BASE_URL FROM_EMAIL_ADDRESS DSQL_HOST SIGNING_KEY_SECRET_ID

exec go run ./cmd/dev
