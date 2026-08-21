#!/bin/sh
# Install the pinned toolchain, then run ci.sh.
#
#   ./toolchain.sh

set -o pipefail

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

./ci.sh || die "ci failed"
