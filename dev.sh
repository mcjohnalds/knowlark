#!/bin/bash

set -o pipefail

. "$(dirname "$0")/lib.sh" || exit 1

[ $# -eq 1 ] || die "usage: dev.sh <port>"

env=$(aws lambda get-function-configuration --function-name knowlark-api \
  --query Environment.Variables --output json) ||
  die "cannot read the knowlark-api configuration"

DSQL_HOST=$(printf '%s' "$env" | jq -re .DSQL_HOST) ||
  die "cannot read DSQL_HOST"
SIGNING_KEY_SECRET_ID=$(printf '%s' "$env" | jq -re .SIGNING_KEY_SECRET_ID) ||
  die "cannot read SIGNING_KEY_SECRET_ID"

PORT=$1
BASE_URL=http://localhost:$PORT
EMAIL_FROM_ADDRESS="Knowlark <no-reply@localhost>"
export PORT BASE_URL EMAIL_FROM_ADDRESS DSQL_HOST SIGNING_KEY_SECRET_ID

exec go run ./cmd/dev
