#!/bin/sh
# Build the Cram MCP Lambda packages into ./build.
#
#   ./build.sh

set -o pipefail

die() {
  echo "build: $*" >&2
  exit 1
}

cd "$(dirname "$0")" || die "cannot find the repo"

mkdir -p build || die "cannot create the build directory"

for cmd in server test-runner; do
  # -s -w drops the debug info. We do this to speed up the upload.
  CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
    go build -trimpath -ldflags="-s -w" -o build/bootstrap "./$cmd" ||
    die "cannot build $cmd"
  rm -f "build/$cmd.zip"
  # Pin zip mtime so the zip stays byte-identical across builds. Without this,
  # terraform things we're changing the Lambda code on every deploy which slows
  # down deploys.
  touch -t 198001010000 build/bootstrap ||
    die "cannot set the timestamp for $cmd"
  zip -qXj "build/$cmd.zip" build/bootstrap || die "cannot zip $cmd"
  rm -f build/bootstrap
done
