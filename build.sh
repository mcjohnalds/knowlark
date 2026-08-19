#!/bin/sh
# Build the Cram MCP Lambda packages into ./build.
#
#   ./build.sh

set -o pipefail

die() {
  echo "build: $*" >&2
  exit 1
}

package() {
  CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
    go build -trimpath -o build/bootstrap "./$1" || die "cannot build $1"
  rm -f "build/$2"
  zip -qXj "build/$2" build/bootstrap || die "cannot zip $1"
  rm -f build/bootstrap
}

cd "$(dirname "$0")" || die "cannot find the repo"

mkdir -p build || die "cannot create the build directory"

package server server.zip
package test-runner test-runner.zip
