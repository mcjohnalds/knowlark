#!/bin/bash

set -o pipefail

cd "$(dirname "$0")" || exit 1
. ./lib.sh || exit 1

state_bucket=$(./get-terraform-state-bucket.sh) || exit 1

aws s3 cp "s3://$state_bucket/env:/main/app.tfstate" - | jq -e .outputs ||
  die "cannot read the terraform/app outputs"
