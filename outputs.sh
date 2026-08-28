#!/bin/bash

set -o pipefail

cd "$(dirname "$0")" || exit 1
. ./lib.sh || exit 1

outputs=$(read_outputs) || die "cannot read the terraform/app outputs"

printf '%s\n' "$outputs" | jq -r 'to_entries[] | "\(.key)=\(.value.value)"'
