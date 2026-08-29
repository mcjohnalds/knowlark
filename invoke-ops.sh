#!/bin/bash
# Run an ops command on the Knowlark ops Lambda.
#
#   AWS_PROFILE=sandbox ./invoke-ops.sh delete-user <user-id>

set -o pipefail

cd "$(dirname "$0")" || exit 1
. ./lib.sh || exit 1

case "$1" in
  delete-user)
    [ $# -eq 2 ] || die "usage: invoke-ops.sh delete-user <user-id>"
    payload=$(jq -nc --arg id "$2" '{command: "delete-user", user_id: $id}')
    ;;
  *)
    die "usage: invoke-ops.sh delete-user <user-id>"
    ;;
esac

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

function_name=$(printf '%s' "$outputs" | jq -re .ops_function_name.value) ||
  die "cannot read the ops_function_name output"

out=$(mktemp) || die "cannot create a temporary file"
trap 'rm -f "$out"' EXIT

error=$(aws lambda invoke --function-name "$function_name" \
  --cli-binary-format raw-in-base64-out --cli-read-timeout 0 \
  --payload "$payload" --query FunctionError --output text "$out") ||
  die "cannot invoke $function_name"
[ "$error" = "None" ] || die "$(cat "$out")"

cat "$out"
echo
