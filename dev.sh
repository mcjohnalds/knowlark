#!/bin/bash

set -o pipefail

cd "$(dirname "$0")" || exit 1
. ./lib.sh || exit 1

[ $# -eq 1 ] || die "usage: dev.sh <port>"

TF_WORKSPACE=$(get_current_branch) || die "cannot read the branch"
export TF_WORKSPACE

outputs=$(terraform -chdir=terraform/app output -json) ||
  die "cannot read the terraform/app outputs"

DSQL_HOST=$(printf '%s' "$outputs" | jq -re .main_cluster_endpoint.value) ||
  die "cannot read the main_cluster_endpoint output"
SIGNING_KEY_SECRET_ID=$(
  printf '%s' "$outputs" | jq -re .signing_key_secret_id.value
) || die "cannot read the signing_key_secret_id output"

PORT=$1
BASE_URL=http://localhost:$PORT
FROM_EMAIL_ADDRESS="no-reply@localhost"
export PORT BASE_URL FROM_EMAIL_ADDRESS DSQL_HOST SIGNING_KEY_SECRET_ID

exec go run ./cmd/dev
