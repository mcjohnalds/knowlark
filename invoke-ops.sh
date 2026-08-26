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

out=$(mktemp) || die "cannot create a temporary file"
trap 'rm -f "$out"' EXIT

error=$(aws lambda invoke --function-name knowlark-ops \
  --cli-binary-format raw-in-base64-out --cli-read-timeout 0 \
  --payload "$payload" --query FunctionError --output text "$out") ||
  die "cannot invoke knowlark-ops"
[ "$error" = "None" ] || die "$(cat "$out")"

cat "$out"
echo
