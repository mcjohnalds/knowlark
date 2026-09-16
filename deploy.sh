#!/bin/bash
set -o pipefail

cd "$(dirname "$0")" || exit 1
. ./lib.sh || exit 1

activate_receipt_rule_set() {
  active=$(aws ses describe-active-receipt-rule-set |
    jq -r '.Metadata.Name // empty') || return 1

  if [ -n "$active" ]; then
    echo "SES delivers mail to the $active rule set."
    return 0
  fi

  echo "Activating the default SES receipt rule set."

  aws ses create-receipt-rule-set --rule-set-name default >/dev/null 2>&1

  aws ses set-active-receipt-rule-set --rule-set-name default
}

build_lambdas() {
  for dir in cmd/lambdas/*; do
    name=${dir#cmd/lambdas/}
    mkdir -p "build/$name" || return 1
    # -s -w drops the debug info. We do this to speed up the upload.
    GOOS=linux GOARCH=arm64 go build -ldflags="-s -w" \
      -o "build/$name/bootstrap" "./$dir" || return 1
    rm -f "build/$name.zip"
    # Pin the zip mtime so the zip stays byte-identical across builds. Without
    # this, terraform thinks we change the Lambda code on every deploy, which
    # slows down deploy.
    TZ=UTC touch -t 198001010000 "build/$name/bootstrap" || return 1
    # -1 saves a few seconds.
    zip -1 -qXj "build/$name.zip" "build/$name/bootstrap" || return 1
  done
}

state_bucket=$(./get-terraform-state-bucket.sh) || exit 1

./.github/workflows/put-state-bucket.sh "$state_bucket" ||
  die "cannot create the state bucket"

activate_receipt_rule_set || die "cannot activate an SES receipt rule set"

mkdir -p build || die "cannot create the build directory"

build_lambdas || die "cannot build the lambdas"

terraform -chdir=terraform/database init -input=false -reconfigure \
  -backend-config="bucket=$state_bucket" ||
  die "cannot initialize terraform/database"

terraform -chdir=terraform/app init -input=false -reconfigure \
  -backend-config="bucket=$state_bucket" ||
  die "cannot initialize terraform/app"

echo "Applying terraform/database."

terraform -chdir=terraform/database apply -input=false -auto-approve \
  -parallelism=30 ||
  die "cannot apply terraform/database"

echo "Migrating the database."

DSQL_SCHEMA=public DSQL_HOST=$(
  terraform -chdir=terraform/database output -raw main_cluster_endpoint
) go run ./cmd/migrate || die "cannot migrate the database"

distribution_arn=$(aws cloudfront list-distributions --output json |
  jq -r --arg domain "$TF_VAR_domain" '
    .DistributionList.Items[]? |
    select((.Aliases.Items // []) | index($domain)) |
    .ARN
  ') || die "cannot find the CloudFront distribution"

if [ -n "$distribution_arn" ]; then
  ./terraform/app/modules/cdn/pricing-plan.sh cancel "$distribution_arn" ||
    die "cannot migrate CloudFront to pay-as-you-go"
fi

echo "Applying terraform/app."

terraform -chdir=terraform/app apply -input=false -auto-approve \
  -parallelism=30 ||
  die "cannot apply terraform/app"

app_outputs=$(terraform -chdir=terraform/app output -json) ||
  die "cannot read the terraform/app outputs"

site_url=$(printf '%s' "$app_outputs" | jq -re .site_url.value) ||
  die "cannot read the site_url output"

./.github/workflows/smoke.sh "$site_url" || die "the smoke test failed"

mcp_url=$(printf '%s' "$app_outputs" | jq -re .mcp_url.value) ||
  die "cannot read the mcp_url output"

echo
echo "Site: $site_url"
echo "MCP:  $mcp_url"
echo
