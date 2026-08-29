#!/bin/bash
set -o pipefail

cd "$(dirname "$0")/../.." || exit 1
. ./lib.sh || exit 1

status() {
  path=$1
  shift

  curl -s --max-time 10 --retry 3 --retry-delay 1 --retry-all-errors \
    -o /dev/null -w '%{http_code}' "$@" "$base_url$path"
}

wait_for_site() {
  for _ in $(seq 60); do
    [ "$(status /)" != 200 ] || return 0
    sleep 1
  done

  die "$base_url never answered with 200"
}

check() {
  path=$1
  want=$2
  shift 2

  got=$(status "$path" "$@") || die "$path does not respond"

  [ "$got" = "$want" ] || die "$path returns $got, not $want"

  echo "ok $path returns $want"
}

base_url=$(terraform -chdir=terraform/app output -raw site_url) ||
  die "cannot read the site_url output"

echo "Checking $base_url."

wait_for_site

check / 200
check /sign-in 200
check /no-such-page 404
check /mcp 401 -X POST -d '{"jsonrpc":"2.0","id":1,"method":"initialize"}'

echo "The deployment passed every check."
