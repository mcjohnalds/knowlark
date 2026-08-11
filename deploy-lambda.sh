#!/bin/sh
# Build Cram MCP and push it straight to the Lambda.
#
#   AWS_PROFILE=sandbox ./deploy-lambda.sh

set -o pipefail

stack=${STACK:-cram}
region=${AWS_REGION:-us-west-2}

die() {
  echo "deploy-lambda: $*" >&2
  exit 1
}

cd "$(dirname "$0")" || die "cannot find the repo"

echo "Building."
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
  go build -trimpath -o bootstrap ./server || die "build failed"
rm -f bootstrap.zip
zip -qX bootstrap.zip bootstrap || die "zip failed"

echo "Updating $stack."
aws lambda update-function-code --region "$region" --function-name "$stack" \
  --zip-file fileb://bootstrap.zip >/dev/null ||
  die "cannot update the function"
aws lambda wait function-updated --region "$region" --function-name "$stack" ||
  die "the function did not become active"

echo "Done."
