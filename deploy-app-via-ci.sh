#!/bin/sh
#   AWS_PROFILE=sandbox ./deploy-app-via-ci.sh

set -o pipefail

die() {
  echo "deploy-app-via-ci: $*" >&2
  exit 1
}

cd "$(dirname "$0")" || die "cannot find the repo"

. ./config.sh || die "cannot read config.sh"

build_bucket=$(terraform -chdir=terraform/ci output -raw build_bucket) ||
  die "cannot read the build bucket"

mkdir -p build || die "cannot create the build directory"
rm -f build/source.zip
zip -qXr build/source.zip . \
  -x '.git/*' 'build/*' 'terraform/*/.terraform/*' 'cram-mcp' '*.DS_Store' ||
  die "cannot zip the working tree"

echo "Uploading the source."
aws s3 cp build/source.zip "s3://$build_bucket/source/source.zip" >/dev/null ||
  die "cannot upload the source to s3://$build_bucket/source/source.zip"

id=$(aws codebuild start-build --project-name cram-ci \
  --query build.id --output text) || die "cannot start the build"
echo "Started $id."

log=$(aws codebuild batch-get-builds --ids "$id" --query 'builds[0].logs' \
  --output json) || die "cannot find the build log"
group=$(printf '%s' "$log" | jq -re .groupName) ||
  die "cannot read the log group name"
stream=$(printf '%s' "$log" | jq -re .streamName) ||
  die "cannot read the log stream name"
token=

read_log_events() {
  if [ -z "$token" ]; then
    set -- --start-from-head
  else
    set -- --next-token "$token"
  fi
  aws logs get-log-events --log-group-name "$group" \
    --log-stream-name "$stream" "$@" --output json 2>/dev/null
}

while :; do
  status=$(aws codebuild batch-get-builds --ids "$id" \
    --query 'builds[0].buildStatus' --output text) ||
    die "cannot read the build status"

  events=$(read_log_events)

  if [ -n "$events" ]; then
    printf '%s' "$events" | jq -j '.events[].message'
    token=$(printf '%s' "$events" | jq -r .nextForwardToken)
  fi

  [ "$status" = IN_PROGRESS ] || break
done

[ "$status" = SUCCEEDED ] || die "the build finished as $status"
