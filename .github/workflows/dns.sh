#!/bin/bash
set -o pipefail

cd "$(dirname "$0")/../.." || exit 1
. ./lib.sh || exit 1

state_bucket=$(terraform_state_bucket) ||
  die "cannot read the AWS account id"

put_state_bucket "$state_bucket" || die "cannot create the state bucket"

init_terraform dns || die "cannot initialize terraform/dns"

apply_terraform dns || die "cannot apply terraform/dns"
