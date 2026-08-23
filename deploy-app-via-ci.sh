#!/bin/sh
#   AWS_PROFILE=sandbox ./deploy-app-via-ci.sh

set -o pipefail

. "$(dirname "$0")/lib.sh" || exit 1

upload_source() {
  build_bucket=$(terraform -chdir=terraform/ci output -raw build_bucket) ||
    die "cannot read the build bucket"

  mkdir -p build || die "cannot create the build directory"
  rm -f build/source.zip
  zip -qXr build/source.zip . \
    -x '.git/*' 'build/*' 'terraform/*/.terraform/*' 'knowlark' \
    '*.DS_Store' ||
    die "cannot zip the working tree"

  echo "Uploading the source."
  aws s3 cp build/source.zip "s3://$build_bucket/source/source.zip" \
    >/dev/null ||
    die "cannot upload the source to s3://$build_bucket/source/source.zip"
}

build_field() {
  aws codebuild batch-get-builds --ids "$1" \
    --query "builds[0].$2" --output "$3"
}

read_log_events() {
  if [ -z "$3" ]; then
    aws logs get-log-events --log-group-name "$1" --log-stream-name "$2" \
      --start-from-head --output json 2>/dev/null
  else
    aws logs get-log-events --log-group-name "$1" --log-stream-name "$2" \
      --next-token "$3" --output json 2>/dev/null
  fi
}

upload_source

id=$(aws codebuild start-build --project-name knowlark-ci \
  --query build.id --output text) || die "cannot start the build"
echo "Started $id."

logs=$(build_field "$id" logs json) || die "cannot find the build log"
group=$(printf '%s' "$logs" | jq -re .groupName) ||
  die "cannot read the log group name"
stream=$(printf '%s' "$logs" | jq -re .streamName) ||
  die "cannot read the log stream name"
token=

while :; do
  status=$(build_field "$id" buildStatus text) ||
    die "cannot read the build status"

  events=$(read_log_events "$group" "$stream" "$token")

  if [ -n "$events" ]; then
    printf '%s' "$events" | jq -j '.events[].message'
    token=$(printf '%s' "$events" | jq -r .nextForwardToken)
  fi

  [ "$status" = IN_PROGRESS ] || break
done

[ "$status" = SUCCEEDED ] || die "the build finished as $status"
