#!/bin/bash

set -o pipefail

cd "$(dirname "$0")" || exit 1
. ./lib.sh || exit 1

[ -n "$DSQL_SCHEMA" ] || die "DSQL_SCHEMA is not set"

check_branch_name "$DSQL_SCHEMA"

outputs=$(./read-terraform-outputs.sh) || exit 1

DSQL_HOST=$(printf '%s' "$outputs" | jq -re .main_cluster_endpoint.value) ||
  die "cannot read the main_cluster_endpoint output"

export DSQL_SCHEMA DSQL_HOST

exec go test -parallel 16 ./...
