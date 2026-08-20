#!/bin/sh
# Prepare the toolchains and apply the stack in CodeBuild.
# Developers run ./apply.sh instead.
#
#   ./ci.sh

set -o pipefail

die() {
  echo "ci: $*" >&2
  exit 1
}

# Downloads Terraform and then the providers. The AWS provider unpacks to more
# than 700 MB, so this is the long pole of the whole deploy.
prepare_terraform() {
  base=https://releases.hashicorp.com/terraform
  name=terraform_${TERRAFORM_VERSION}_linux_arm64.zip
  curl -sSfLo /tmp/terraform.zip "$base/$TERRAFORM_VERSION/$name" || return 1
  unzip -qod /usr/local/bin /tmp/terraform.zip || return 1
  terraform -chdir=terraform init -backend=false -input=false
}

# Installs the Go toolchain and restores the module and build caches. None of
# this shares an input with the provider download, so the two run together.
prepare_go() {
  version=$(awk '/^go /{print $2}' go.mod) || return 1
  rm -rf /usr/local/go || return 1
  curl -sSfL "https://go.dev/dl/go$version.linux-arm64.tar.gz" |
    tar -C /usr/local -xz || return 1
  aws s3 cp "$cache" - | tar -C / -xz && hit=yes || hit=no
  echo "ci: go cache hit=$hit for $cache."
  echo "$hit" >build/go-cache-hit
}

cd "$(dirname "$0")" || die "cannot find the repo"

[ -n "$CACHE_BUCKET" ] || die "CACHE_BUCKET is not set"
[ -n "$TERRAFORM_VERSION" ] || die "TERRAFORM_VERSION is not set"

mkdir -p build || die "cannot create the build directory"

cache=s3://$CACHE_BUCKET/go-$(sha256sum go.sum | cut -c1-16).tgz

prepare_terraform >build/terraform.log 2>&1 &
terraform_pid=$!
prepare_go >build/go.log 2>&1 &
go_pid=$!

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

PATH=/usr/local/go/bin:$PATH
export PATH

./apply.sh || die "apply failed"

[ "$(cat build/go-cache-hit)" = yes ] ||
  tar -C / -cz go | aws s3 cp - "$cache" ||
  die "cannot save the go cache"
