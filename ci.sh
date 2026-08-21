#!/bin/sh
# Test and deploy the app.
#
#   ./ci.sh

set -o pipefail

region=us-west-2

die() {
  echo "ci: $*" >&2
  exit 1
}

cd "$(dirname "$0")" || die "cannot find the repo"

account=$(aws sts get-caller-identity --query Account --output text) ||
  die "cannot read the AWS account id"

mkdir -p build || die "cannot create the build directory"

cache=s3://cram-build-$account-$region/cache/gomod-$(
  sha256sum go.sum | cut -c1-16
).tgz

# Restore Go module cache
{
  aws s3 cp "$cache" - | tar -C / -xz && hit=yes || hit=no
  echo "ci: module cache hit=$hit for $cache."
  echo "$hit" >build/go-cache-hit
} >build/go.log 2>&1 &
modules_pid=$!

terraform -chdir=terraform/test init -input=false \
  -backend-config="bucket=cram-tfstate-$account-$region" \
  -backend-config="region=$region" || die "cannot initialise terraform"

terraform -chdir=terraform/test apply -input=false -auto-approve \
  -var "region=$region" || die "cannot apply the test infrastructure"

wait "$modules_pid" || {
  cat build/go.log >&2
  die "cannot restore the Go module cache"
}
cat build/go.log

[ -z "$(gofmt -l .)" ] || die "gofmt failed"
shfmt -i 2 -ci -d *.sh >/dev/null || die "shfmt failed"

prettier --check --prose-wrap always *.md >/dev/null ||
  die "prettier failed on markdown"
prettier --check edge/*.js *.json >/dev/null ||
  die "prettier failed on javascript"

terraform -chdir=terraform fmt -check -recursive >/dev/null ||
  die "terraform fmt failed"

go vet ./... || die "go vet failed"
node --test edge/ >/dev/null || die "the edge tests failed"

TEST_CLUSTER_ENDPOINT=$(
  terraform -chdir=terraform/test output -raw cluster_endpoint
) go test ./server || die "the tests failed"

./apply.sh || die "apply failed"

[ "$(cat build/go-cache-hit)" = yes ] ||
  tar -C / -cz go/pkg/mod | aws s3 cp - "$cache" ||
  die "cannot save the module cache"
