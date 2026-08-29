#!/bin/bash
set -o pipefail

cd "$(dirname "$0")/../.." || exit 1
. ./lib.sh || exit 1

state_bucket=$(./get-terraform-state-bucket.sh) || exit 1

./put-state-bucket.sh "$state_bucket" || die "cannot create the state bucket"

terraform -chdir=terraform/dns init -input=false \
  -backend-config="bucket=$state_bucket" \
  -backend-config="region=$AWS_REGION" ||
  die "cannot initialize terraform/dns"

echo "Applying terraform/dns."

terraform -chdir=terraform/dns apply -input=false -auto-approve ||
  die "cannot apply terraform/dns"
