#!/bin/sh
# Check, test, and apply the stack in CodeBuild.
# Developers run ./deploy.sh instead.
#
#   ./ci.sh

set -o pipefail

die() {
  echo "ci: $*" >&2
  exit 1
}

# Download Terraform and providers.
prepare_terraform() {
  base=https://releases.hashicorp.com/terraform
  name=terraform_${TERRAFORM_VERSION}_linux_arm64.zip
  curl -sSfLo /tmp/terraform.zip "$base/$TERRAFORM_VERSION/$name" || return 1
  unzip -qod /usr/local/bin /tmp/terraform.zip || return 1
  terraform -chdir=terraform init -backend=false -input=false
}

# Install Go toolchain and restore the module cache.
prepare_go() {
  version=$(awk '/^go /{print $2}' go.mod) || return 1
  rm -rf /usr/local/go || return 1
  curl -sSfL "https://go.dev/dl/go$version.linux-arm64.tar.gz" |
    tar -C /usr/local -xz || return 1
  aws s3 cp "$cache" - | tar -C / -xz && hit=yes || hit=no
  echo "ci: module cache hit=$hit for $cache."
  echo "$hit" >build/go-cache-hit
}

# Install formatters.
prepare_formatters() {
  binary=shfmt_v${SHFMT_VERSION}_linux_arm64
  curl -sSfLo /usr/local/bin/shfmt \
    "https://github.com/mvdan/sh/releases/download/v$SHFMT_VERSION/$binary" ||
    return 1
  chmod +x /usr/local/bin/shfmt || return 1
  npm install -g --no-fund --no-audit "prettier@$PRETTIER_VERSION"
}

cd "$(dirname "$0")" || die "cannot find the repo"

[ -n "$CACHE_BUCKET" ] || die "CACHE_BUCKET is not set"
[ -n "$TERRAFORM_VERSION" ] || die "TERRAFORM_VERSION is not set"
[ -n "$SHFMT_VERSION" ] || die "SHFMT_VERSION is not set"
[ -n "$PRETTIER_VERSION" ] || die "PRETTIER_VERSION is not set"

mkdir -p build || die "cannot create the build directory"

cache=s3://$CACHE_BUCKET/cache/gomod-$(sha256sum go.sum | cut -c1-16).tgz

prepare_terraform >build/terraform.log 2>&1 &
terraform_pid=$!
prepare_go >build/go.log 2>&1 &
go_pid=$!
prepare_formatters >build/formatters.log 2>&1 &
formatters_pid=$!

wait "$terraform_pid" || {
  cat build/terraform.log >&2
  die "cannot prepare terraform"
}
cat build/terraform.log

wait "$go_pid" || {
  cat build/go.log >&2
  die "cannot prepare go"
}
cat build/go.log

wait "$formatters_pid" || {
  cat build/formatters.log >&2
  die "cannot prepare the formatters"
}
cat build/formatters.log

PATH=/usr/local/go/bin:$PATH
export PATH

echo "Checking."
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

echo "Testing."
go test ./server || die "the tests failed"

./apply.sh || die "apply failed"

[ "$(cat build/go-cache-hit)" = yes ] ||
  tar -C / -cz go/pkg/mod | aws s3 cp - "$cache" ||
  die "cannot save the module cache"
