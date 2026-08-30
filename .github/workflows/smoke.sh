#!/bin/bash
set -o pipefail

cd "$(dirname "$0")/../.." || exit 1
. ./lib.sh || exit 1

check() {
  url=$1
  path=$2
  want=$3
  shift 3

  attempts=120

  # A new API Gateway domain refuses connections for about a minute.
  while [ "$attempts" -gt 0 ]; do
    got=$(
      curl -s --max-time 10 --retry 3 --retry-delay 1 \
        -o /dev/null -w '%{http_code}' "$@" "$url$path"
    ) && break

    echo "Waiting for $url to accept connections."

    attempts=$((attempts - 1))

    sleep 1
  done

  [ "$attempts" -gt 0 ] || die "$url never accepted a connection"

  [ "$got" = "$want" ] || die "$path returns $got, not $want"

  echo "ok $path returns $want"
}

base_url=$(terraform -chdir=terraform/app output -raw site_url) ||
  die "cannot read the site_url output"

echo "Checking $base_url."

check "$base_url" / 200
check "$base_url" /sign-in 200
check "$base_url" /no-such-page 404

check "$base_url" /mcp 401 \
  -X POST -d '{"jsonrpc":"2.0","id":1,"method":"initialize"}'

echo "The deployment passed every check."
