#!/bin/bash
# Run an ops command on the Knowlark ops Lambda.
#
#   AWS_PROFILE=sandbox ./invoke-ops.sh \
#     '{"command": "delete-user", "user_id": "<user-id>"}'
#   AWS_PROFILE=sandbox ./invoke-ops.sh '{"command": "list-schemas"}'
#   AWS_PROFILE=sandbox ./invoke-ops.sh \
#     '{"command": "drop-schema", "schema": "<schema>"}'

set -o pipefail

cd "$(dirname "$0")" || exit 1
. ./lib.sh || exit 1

[ $# -eq 1 ] || die "usage: invoke-ops.sh <payload>"

outputs=$(./read-terraform-outputs.sh) || exit 1

function_name=$(printf '%s' "$outputs" | jq -re .ops_function_name.value) ||
  die "cannot read the ops_function_name output"

out=$(mktemp) || die "cannot create a temporary file"
trap 'rm -f "$out"' EXIT

error=$(aws lambda invoke --function-name "$function_name" \
  --cli-binary-format raw-in-base64-out --cli-read-timeout 0 \
  --payload "$1" --query FunctionError --output text "$out") ||
  die "cannot invoke $function_name"
[ "$error" = "None" ] || die "$(cat "$out")"

jq -re . "$out" || die "cannot read the result"
