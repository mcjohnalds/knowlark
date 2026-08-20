#!/bin/sh
# Check and test Cram MCP.
#
#   AWS_PROFILE=sandbox ./test.sh

set -o pipefail

region=us-west-2
lambda=cram-test-runner
key=test/server.test.gz

die() {
  echo "error: $*" >&2
  exit 1
}

cd "$(dirname "$0")" || die "cannot find the repo"

[ -z "$(gofmt -l .)" ] || die "gofmt failed"
shfmt -i 2 -ci -l apply.sh bootstrap.sh build.sh deploy.sh invoke-ops.sh \
  test.sh || die "shfmt failed"

prettier --check --prose-wrap always $(git ls-files '*.md') >/dev/null ||
  die "prettier failed on markdown"
prettier --check $(git ls-files '*.js' '*.json') >/dev/null ||
  die "prettier failed on javascript"

go vet ./... || die "go vet failed"
node --test edge/ >/dev/null || die "the edge tests failed"

./build.sh || die "build failed"

account=$(aws sts get-caller-identity --query Account --output text) ||
  die "cannot read the AWS account id"
state_bucket=cram-tfstate-$account-$region

terraform -chdir=terraform fmt -check -recursive >/dev/null ||
  die "terraform fmt failed"
terraform -chdir=terraform init -input=false \
  -backend-config="bucket=$state_bucket" -backend-config="region=$region" \
  >/dev/null || die "terraform init failed"
terraform -chdir=terraform validate >/dev/null ||
  die "terraform validate failed"

bucket=$(terraform -chdir=terraform output -raw artifacts_bucket) ||
  die "cannot read the artifacts bucket name"

# We run `go test` in AWS because it massively speeds up the tests.
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
  go test -c -ldflags="-s -w" -o build/server.test ./server ||
  die "cannot build the test binary"
gzip -nc build/server.test >build/server.test.gz ||
  die "cannot compress the test binary"
aws s3 cp build/server.test.gz "s3://$bucket/$key" >/dev/null ||
  die "cannot upload the test binary to s3://$bucket/$key"

result=$(mktemp) || die "cannot create a temporary file"
trap 'rm -f "$result"' EXIT

payload=$(jq -nc --arg bucket "$bucket" --arg key "$key" \
  '{bucket: $bucket, key: $key}')
error=$(aws lambda invoke --region "$region" --function-name "$lambda" \
  --cli-binary-format raw-in-base64-out --cli-read-timeout 0 \
  --payload "$payload" --query FunctionError --output text "$result") ||
  die "cannot invoke $lambda"

if [ "$error" != None ]; then
  jq -r '.errorMessage // .' "$result"
  die "the tests failed"
fi
jq -r . "$result"

echo "Done."
