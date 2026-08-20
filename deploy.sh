#!/bin/sh
# Deploy Cram MCP with CodeBuild.
#
#   AWS_PROFILE=sandbox ./deploy.sh

set -o pipefail

region=us-west-2
project=cram-deploy
log_group=/aws/codebuild/cram-deploy

die() {
  echo "deploy: $*" >&2
  exit 1
}

cd "$(dirname "$0")" || die "cannot find the repo"

account=$(aws sts get-caller-identity --query Account --output text) ||
  die "cannot read the AWS account id"
source_bucket=cram-source-$account-$region

mkdir -p build || die "cannot create the build directory"
rm -f build/source.zip
zip -qXr build/source.zip . \
  -x '.git/*' 'build/*' 'terraform/.terraform/*' 'cram-mcp' '*.DS_Store' ||
  die "cannot zip the working tree"

echo "Uploading the source."
version=$(aws s3api put-object --bucket "$source_bucket" --key source.zip \
  --body build/source.zip --query VersionId --output text) ||
  die "cannot upload the source to s3://$source_bucket/source.zip"

id=$(aws codebuild start-build --region "$region" --project-name "$project" \
  --source-version "$version" --query build.id --output text) ||
  die "cannot start the build"
echo "Started $id."

stream=${id#*:}
position=--start-from-head
status=IN_PROGRESS

# The two calls below take about a second, which is a short enough gap between
# log reads that no extra sleep is needed.
while :; do
  status=$(aws codebuild batch-get-builds --region "$region" --ids "$id" \
    --query 'builds[0].buildStatus' --output text) ||
    die "cannot read the build status"

  events=$(aws logs get-log-events --region "$region" \
    --log-group-name "$log_group" --log-stream-name "$stream" \
    $position --output json 2>/dev/null)

  if [ -n "$events" ]; then
    printf '%s' "$events" | jq -j '.events[].message'
    position="--next-token $(printf '%s' "$events" | jq -r .nextForwardToken)"
  fi

  [ "$status" = IN_PROGRESS ] || break
done

[ "$status" = SUCCEEDED ] || die "the build finished as $status"
