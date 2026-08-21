#!/bin/sh
# Run an ops command on the Cram MCP ops Lambda.
#
#   AWS_PROFILE=sandbox ./invoke-ops.sh migrate
#   AWS_PROFILE=sandbox ./invoke-ops.sh delete-user <user-id>

set -o pipefail

die() {
  echo "invoke-ops: $*" >&2
  exit 1
}

cd "$(dirname "$0")" || die "cannot find the repo"

. ./config.sh || die "cannot read config.sh"

case "$1" in
  migrate)
    [ $# -eq 1 ] || die "usage: invoke-ops.sh migrate"
    payload=$(jq -nc '{command: "migrate"}')
    ;;
  delete-user)
    [ $# -eq 2 ] || die "usage: invoke-ops.sh delete-user <user-id>"
    payload=$(jq -nc --arg id "$2" '{command: "delete-user", userId: $id}')
    ;;
  *)
    die "usage: invoke-ops.sh [migrate|delete-user <user-id>]"
    ;;
esac

out=$(mktemp) || die "cannot create a temporary file"
trap 'rm -f "$out"' EXIT

error=$(aws lambda invoke --function-name cram-ops \
  --cli-binary-format raw-in-base64-out --cli-read-timeout 0 \
  --payload "$payload" --query FunctionError --output text "$out") ||
  die "cannot invoke cram-ops"
[ "$error" = "None" ] || die "$(cat "$out")"

cat "$out"
echo
