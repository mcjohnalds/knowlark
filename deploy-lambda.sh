#!/bin/sh
# Build Cram MCP and push it straight to the Lambdas.
#
#   AWS_PROFILE=sandbox ./deploy-lambda.sh

set -o pipefail

region=us-west-2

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

echo "Updating Lambdas."
pids=
for lambda in cram-main cram-ops cram-test-inbox; do
  (
    aws lambda update-function-code --region "$region" \
      --function-name "$lambda" --zip-file fileb://bootstrap.zip \
      >/dev/null || die "cannot update $lambda"
    aws lambda wait function-updated --region "$region" \
      --function-name "$lambda" || die "$lambda did not become active"
  ) &
  pids="$pids $!"
done

failed=
for pid in $pids; do
  wait "$pid" || failed=1
done
if [ -n "$failed" ]; then
  exit 1
fi

echo "Done."
