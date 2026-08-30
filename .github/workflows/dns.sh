#!/bin/bash
set -o pipefail

cd "$(dirname "$0")/../.." || exit 1
. ./lib.sh || exit 1
. ./roles.env || die "cannot read roles.env"

export TF_VAR_sandbox_ci_role=$SANDBOX_CI_ROLE

state_bucket=$(./get-terraform-state-bucket.sh) || exit 1

./.github/workflows/put-state-bucket.sh "$state_bucket" ||
  die "cannot create the state bucket"

terraform -chdir=terraform/dns init -input=false \
  -backend-config="bucket=$state_bucket" ||
  die "cannot initialize terraform/dns"

echo "Applying terraform/dns."

terraform -chdir=terraform/dns apply -input=false -auto-approve ||
  die "cannot apply terraform/dns"
