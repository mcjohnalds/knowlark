#!/bin/bash
set -o pipefail

cd "$(dirname "$0")/../.." || exit 1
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

select_workspace() {
  terraform -chdir="terraform/$1" workspace select -or-create \
    "$GITHUB_REF_NAME"
}

migrate_database() {
  DSQL_HOST=$(
    terraform -chdir=terraform/database output -raw main_cluster_endpoint
  ) go run ./cmd/migrate
}

clear_cache() {
  id=$(printf '%s' "$app_outputs" | jq -r '.distribution_id.value // empty') ||
    return 1
  if [ -z "$id" ]; then
    echo "No CloudFront distribution to clear."
    return 0
  fi
  invalidation=$(
    aws cloudfront create-invalidation --distribution-id "$id" \
      --paths "/*" --query Invalidation.Id --output text
  ) || return 1
  echo "Clearing the CloudFront cache with $invalidation."
  aws cloudfront wait invalidation-completed --distribution-id "$id" \
    --id "$invalidation"
}

report_deployment() {
  outputs=$app_outputs
  mcp_url=$(printf '%s' "$outputs" | jq -re .mcp_url.value) ||
    die "cannot read the mcp_url output"
  sign_in_url=$(printf '%s' "$outputs" | jq -re .sign_in_url.value) ||
    die "cannot read the sign_in_url output"

  echo
  echo "MCP endpoint: $mcp_url"
  echo "Sign in:      $sign_in_url"
  echo
}

[ -n "$GITHUB_REF_NAME" ] || die "cannot read the branch"

check_branch_name "$GITHUB_REF_NAME"

[ -n "$AWS_ACCOUNT_ID" ] || die "cannot read the AWS account id"

state_bucket="knowlark-tfstate-$AWS_ACCOUNT_ID-$AWS_REGION"

# This if check saves a few seconds on feature branches.
if [ "$GITHUB_REF_NAME" = main ]; then
  ./.github/workflows/put-state-bucket.sh "$state_bucket" ||
    die "cannot create the state bucket"

  activate_receipt_rule_set || die "cannot activate an SES receipt rule set"
fi

mkdir -p build || die "cannot create the build directory"

echo "Deploying the $GITHUB_REF_NAME workspace."

# Terraform init is slow so we run in parallel.
terraform -chdir=terraform/database init -input=false -reconfigure \
  -backend-config="bucket=$state_bucket" \
  >build/terraform-database.log 2>&1 &
database_pid=$!

terraform -chdir=terraform/app init -input=false -reconfigure \
  -backend-config="bucket=$state_bucket" \
  >build/terraform-app.log 2>&1 &
app_pid=$!

./lint.sh || exit 1

echo "Vetting, testing, and building the lambdas."

go vet ./... >build/vet.log 2>&1 &
vet_pid=$!

node --test internal/site/*.test.js >build/js-test.log 2>&1 &
js_test_pid=$!

build_lambdas || die "cannot build the lambdas"

wait "$vet_pid" || {
  cat build/vet.log >&2
  die "go vet failed"
}

wait "$js_test_pid" || {
  cat build/js-test.log >&2
  die "the javascript tests failed"
}

wait "$database_pid" || {
  cat build/terraform-database.log >&2
  die "cannot initialize terraform/database"
}

wait "$app_pid" || {
  cat build/terraform-app.log >&2
  die "cannot initialize terraform/app"
}

cat build/terraform-database.log
cat build/terraform-app.log

select_workspace database ||
  die "cannot select the terraform/database workspace"

echo "Applying terraform/database."

terraform -chdir=terraform/database apply -input=false -auto-approve \
  -parallelism=30 ||
  die "cannot apply terraform/database"

echo "Migrating the database."
migrate_database || die "cannot migrate the database"

select_workspace app || die "cannot select the terraform/app workspace"

echo "Applying terraform/app."

terraform -chdir=terraform/app apply -input=false -auto-approve \
  -parallelism=30 ||
  die "cannot apply terraform/app"

app_outputs=$(terraform -chdir=terraform/app output -json) ||
  die "cannot read the terraform/app outputs"

clear_cache || die "cannot clear the CloudFront cache"

site_url=$(printf '%s' "$app_outputs" | jq -re .site_url.value) ||
  die "cannot read the site_url output"

./.github/workflows/smoke.sh "$site_url" || die "the smoke test failed"

report_deployment
