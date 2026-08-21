#!/bin/sh
# Test and deploy.
#
#   ./toolchain.sh

set -o pipefail

region=us-west-2
go_version=1.26.5
terraform_version=1.15.8
shfmt_version=3.13.1
prettier_version=3.9.6

curl="curl -sSfL --retry 10 --retry-all-errors"

die() {
  echo "toolchain: $*" >&2
  exit 1
}

cd "$(dirname "$0")" || die "cannot find the repo"

mkdir -p build || die "cannot create the build directory"

rm -rf /usr/local/go || die "cannot clear the old Go"

{
  $curl "https://go.dev/dl/go$go_version.linux-arm64.tar.gz" |
    tar -C /usr/local -xz
} >build/go-install.log 2>&1 &
go_pid=$!

{
  base=https://releases.hashicorp.com/terraform
  name=terraform_${terraform_version}_linux_arm64.zip
  $curl -o build/terraform.zip "$base/$terraform_version/$name" &&
    unzip -qod /usr/local/bin build/terraform.zip
} >build/terraform-install.log 2>&1 &
terraform_pid=$!

{
  base=https://github.com/mvdan/sh/releases/download
  $curl -o /usr/local/bin/shfmt \
    "$base/v$shfmt_version/shfmt_v${shfmt_version}_linux_arm64" &&
    chmod +x /usr/local/bin/shfmt
} >build/shfmt-install.log 2>&1 &
shfmt_pid=$!

{
  npm install -g --no-fund --no-audit "prettier@$prettier_version"
} >build/prettier-install.log 2>&1 &
prettier_pid=$!

for tool in go:$go_pid terraform:$terraform_pid shfmt:$shfmt_pid \
  prettier:$prettier_pid; do
  name=${tool%:*}
  wait "${tool#*:}" || {
    cat "build/$name-install.log" >&2
    die "cannot install $name"
  }
done

echo "toolchain: installed go $go_version, terraform $terraform_version," \
  "shfmt $shfmt_version, prettier $prettier_version."

PATH=/usr/local/go/bin:$PATH
GOCACHE=/go/build-cache
GOMODCACHE=/go/pkg/mod
export PATH GOCACHE GOMODCACHE

account=$(aws sts get-caller-identity --query Account --output text) ||
  die "cannot read the AWS account id"

cache=s3://cram-build-$account-$region/cache/gomod-$(
  sha256sum go.sum | cut -c1-16
).tgz

# Restore Go module cache
{
  aws s3 cp "$cache" - | tar -C / -xz && hit=yes || hit=no
  echo "toolchain: module cache hit=$hit for $cache."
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
