#!/bin/bash
set -o pipefail

cd "$(dirname "$0")/../.." || exit 1
. ./lib.sh || exit 1

# Run `go` with flags so that:
#
# - Every `go` command uses the same module cache.
# - The binary from `go build` only changes if the code changes.
#
# Both of these things speed up the deploy.
run_go() {
  CGO_ENABLED=0 GOFLAGS="-trimpath -buildvcs=false" go "$@"
}

create_state_bucket() {
  if ! aws s3api head-bucket --bucket "$1" >/dev/null 2>&1; then
    echo "Creating s3://$1 for the Terraform state."
    aws s3api create-bucket --bucket "$1" \
      --create-bucket-configuration "LocationConstraint=$AWS_REGION" \
      >/dev/null || return 1
  fi

  aws s3api put-bucket-versioning --bucket "$1" \
    --versioning-configuration Status=Enabled || return 1

  public_access=$(
    cat <<'JSON'
{
  "BlockPublicAcls": true,
  "IgnorePublicAcls": true,
  "BlockPublicPolicy": true,
  "RestrictPublicBuckets": true
}
JSON
  )

  aws s3api put-public-access-block --bucket "$1" \
    --public-access-block-configuration "$public_access" || return 1

  lifecycle=$(
    cat <<'JSON'
{
  "Rules": [
    {
      "ID": "expire-old-state-versions",
      "Status": "Enabled",
      "Filter": {},
      "NoncurrentVersionExpiration": {
        "NoncurrentDays": 30,
        "NewerNoncurrentVersions": 10
      },
      "AbortIncompleteMultipartUpload": {
        "DaysAfterInitiation": 7
      }
    }
  ]
}
JSON
  )

  aws s3api put-bucket-lifecycle-configuration --bucket "$1" \
    --lifecycle-configuration "$lifecycle" || return 1
}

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

apply_terraform() {
  root=$1
  shift
  echo "Applying terraform/$root."
  terraform -chdir="terraform/$root" apply -input=false -auto-approve "$@"
}

build_lambdas() {
  for dir in cmd/lambdas/*; do
    name=${dir#cmd/lambdas/}
    mkdir -p "build/$name" || return 1
    # -s -w drops the debug info. We do this to speed up the upload.
    GOOS=linux GOARCH=arm64 run_go build -ldflags="-s -w" \
      -o "build/$name/bootstrap" "./$dir" || return 1
    rm -f "build/$name.zip"
    # Pin the zip mtime so the zip stays byte-identical across builds. Without
    # this, terraform thinks we change the Lambda code on every deploy, which
    # slows down deploy.
    TZ=UTC touch -t 198001010000 "build/$name/bootstrap" || return 1
    zip -qXj "build/$name.zip" "build/$name/bootstrap" || return 1
  done
}

test_server() {
  TEST_CLUSTER_ENDPOINT=$(
    terraform -chdir=terraform/app output -raw test_cluster_endpoint
  ) run_go test -parallel 16 ./...
}

migrate_database() {
  DSQL_HOST=$(
    terraform -chdir=terraform/app output -raw main_cluster_endpoint
  ) run_go run ./cmd/migrate
}

clear_cache() {
  id=$(terraform -chdir=terraform/app output -json |
    jq -r '.distribution_id.value // empty') || return 1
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
  outputs=$(terraform -chdir=terraform/app output -json) ||
    die "cannot read the terraform/app outputs"
  mcp_url=$(printf '%s' "$outputs" | jq -re .mcp_url.value) ||
    die "cannot read the mcp_url output"
  sign_in_url=$(printf '%s' "$outputs" | jq -re .sign_in_url.value) ||
    die "cannot read the sign_in_url output"

  echo
  echo "MCP endpoint: $mcp_url"
  echo "Sign in:      $sign_in_url"
  echo
}

branch=$GITHUB_REF_NAME
[ -n "$branch" ] || die "cannot read the branch"

check_branch_name "$branch"

state_bucket=$(terraform_state_bucket) ||
  die "cannot read the AWS account id"

create_state_bucket "$state_bucket" || die "cannot create the state bucket"

activate_receipt_rule_set || die "cannot activate an SES receipt rule set"

mkdir -p build || die "cannot create the build directory"

echo "Deploying the $branch workspace."

# Terraform init is slow so we run in parallel.
terraform -chdir=terraform/app init -input=false \
  -backend-config="bucket=$state_bucket" \
  -backend-config="region=$AWS_REGION" >build/terraform-app.log 2>&1 &
app_pid=$!

./lint.sh || exit 1

echo "Vetting, testing, and building the lambdas."

run_go vet ./... >build/vet.log 2>&1 || {
  cat build/vet.log >&2
  die "go vet failed"
}

node --test edge/*.test.js internal/site/*.test.js >build/edge-test.log 2>&1 || {
  cat build/edge-test.log >&2
  die "the javascript tests failed"
}

build_lambdas || die "cannot build the lambdas"

wait "$app_pid" || {
  cat build/terraform-app.log >&2
  die "cannot initialize terraform/app"
}

cat build/terraform-app.log

terraform -chdir=terraform/app workspace select -or-create "$branch" ||
  die "cannot select the $branch workspace"

# A targeted apply only writes the outputs that it can evaluate. The cluster
# endpoint outputs also read the region, so target the region as well.
apply_terraform app -target=aws_dsql_cluster.test \
  -target=aws_dsql_cluster.main -target=data.aws_region.current ||
  die "cannot create the clusters"

test_server || die "the server tests failed"

echo "Migrating the database."
migrate_database || die "cannot migrate the database"

apply_terraform app || die "cannot apply terraform/app"

clear_cache || die "cannot clear the CloudFront cache"

report_deployment
