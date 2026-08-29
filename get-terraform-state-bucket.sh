#!/bin/bash
set -o pipefail

cd "$(dirname "$0")" || exit 1
. ./lib.sh || exit 1

account=$(aws sts get-caller-identity --query Account --output text) ||
  die "cannot read the AWS account id"

printf '%s\n' "knowlark-tfstate-$account-$AWS_REGION"
