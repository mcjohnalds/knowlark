#!/bin/bash
set -o pipefail

. "$(dirname "$0")/lib.sh" || exit 1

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

init_terraform() {
  terraform -chdir="terraform/$1" init -input=false \
    -backend-config="bucket=$state_bucket" \
    -backend-config="region=$AWS_REGION"
}

apply_terraform() {
  root=$1
  shift
  echo "Applying terraform/$root."
  terraform -chdir="terraform/$root" apply -input=false -auto-approve \
    -var "region=$AWS_REGION" "$@"
}

plan_terraform() {
  root=$1
  echo "Planning terraform/$root."
  terraform -chdir="terraform/$root" plan -input=false \
    -var "region=$AWS_REGION"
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

# Migrate before we deploy the new code. If we deployed first, the new code
# would serve traffic against the old schema until the migration finished.
migrate_database() {
  DSQL_HOST=$(
    terraform -chdir=terraform/app output -raw main_cluster_endpoint
  ) run_go run ./cmd/migrate
}

upload_inspector_doc() {
  jq --arg id "$2" '{client_id: $id} + .' mcp-inspector.json \
    >build/client-doc.json || die "cannot build the inspector document"
  aws s3 cp build/client-doc.json "s3://$1/mcp-inspector.json" \
    --content-type application/json --cache-control max-age=300 >/dev/null ||
    die "cannot upload the inspector document"
}

report_deployment() {
  outputs=$(terraform -chdir=terraform/app output -json) ||
    die "cannot read the terraform/app outputs"
  test_bucket=$(printf '%s' "$outputs" | jq -re .test_bucket.value) ||
    die "cannot read the test_bucket output"
  inspector=$(printf '%s' "$outputs" | jq -re .inspector_client_id.value) ||
    die "cannot read the inspector_client_id output"
  mcp_url=$(printf '%s' "$outputs" | jq -re .mcp_url.value) ||
    die "cannot read the mcp_url output"
  sign_in_url=$(printf '%s' "$outputs" | jq -re .sign_in_url.value) ||
    die "cannot read the sign_in_url output"

  echo "Uploading the client ID metadata document for MCP Inspector."
  upload_inspector_doc "$test_bucket" "$inspector"

  echo
  echo "MCP endpoint:        $mcp_url"
  echo "Sign in:             $sign_in_url"
  echo "Inspector client id: $inspector"
  echo
}

branch=$GITHUB_REF_NAME
[ -n "$branch" ] || die "cannot read the branch"

account=$(aws sts get-caller-identity --query Account --output text) ||
  die "cannot read the AWS account id"
state_bucket=knowlark-tfstate-$account-$AWS_REGION

create_state_bucket "$state_bucket" || die "cannot create the state bucket"

mkdir -p build || die "cannot create the build directory"

echo "Initializing terraform."

# Terraform init is slow so we run in parallel.
init_terraform app >build/terraform-app.log 2>&1 &
app_pid=$!

./lint.sh || exit 1

echo "Vetting, testing, and building the lambdas."

run_go vet ./... >build/vet.log 2>&1 || {
  cat build/vet.log >&2
  die "go vet failed"
}

node --test edge/ >build/edge-test.log 2>&1 || {
  cat build/edge-test.log >&2
  die "the edge tests failed"
}

build_lambdas || die "cannot build the lambdas"

wait "$app_pid" || {
  cat build/terraform-app.log >&2
  die "cannot initialize terraform/app"
}

cat build/terraform-app.log

if [ "$branch" = main ]; then
  apply_terraform app -target=aws_dsql_cluster.test \
    -target=aws_dsql_cluster.main || die "cannot create the clusters"
fi

test_server || die "the server tests failed"

if [ "$branch" != main ]; then
  plan_terraform app || die "cannot plan terraform/app"
  exit 0
fi

echo "Migrating the database."
migrate_database || die "cannot migrate the database"

apply_terraform app || die "cannot apply terraform/app"

report_deployment
