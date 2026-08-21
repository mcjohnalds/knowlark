#!/bin/sh
# Build Cram MCP and apply the stack.
#
#   AWS_PROFILE=sandbox ./apply.sh

set -o pipefail

region=us-west-2
domain=cram-mcp.sandbox.adowen.com

die() {
  echo "apply: $*" >&2
  exit 1
}

cd "$(dirname "$0")" || die "cannot find the repo"

account=$(aws sts get-caller-identity --query Account --output text) ||
  die "cannot read the AWS account id"
state_bucket=cram-tfstate-$account-$region

echo "Building."
mkdir -p build || die "cannot create the build directory"

# -s -w drops the debug info. We do this to speed up the upload.
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
  go build -trimpath -ldflags="-s -w" -o build/bootstrap ./server ||
  die "cannot build the server"

rm -f build/server.zip

# Pin the zip mtime so the zip stays byte-identical across builds. Without
# this, terraform thinks we change the Lambda code on every deploy, which slows
# down deploy.
touch -t 198001010000 build/bootstrap || die "cannot set the timestamp"

zip -qXj build/server.zip build/bootstrap || die "cannot zip the server"

echo "Deploying."
terraform -chdir=terraform/app init -input=false \
  -backend-config="bucket=$state_bucket" -backend-config="region=$region" ||
  die "terraform init failed"

terraform -chdir=terraform/app apply -input=false -auto-approve \
  -var "region=$region" -var "domain_name=$domain" ||
  die "terraform apply failed"

echo "Migrating the database."
./invoke-ops.sh migrate || die "migrate failed"

outputs=$(terraform -chdir=terraform/app output -json) ||
  die "cannot read the Terraform outputs"
test_bucket=$(printf '%s' "$outputs" | jq -re .test_bucket.value) ||
  die "missing an output"
inspector=$(printf '%s' "$outputs" | jq -re .inspector_client_id.value) ||
  die "missing an output"
mcp_url=$(printf '%s' "$outputs" | jq -re .mcp_url.value) ||
  die "missing an output"
sign_in_url=$(printf '%s' "$outputs" | jq -re .sign_in_url.value) ||
  die "missing an output"

echo "Uploading the client ID metadata document for MCP Inspector."
jq --arg id "$inspector" '{client_id: $id} + .' mcp-inspector.json \
  >build/client-doc.json || die "cannot build the inspector document"
aws s3 cp build/client-doc.json "s3://$test_bucket/mcp-inspector.json" \
  --content-type application/json --cache-control max-age=300 >/dev/null ||
  die "cannot upload the inspector document"

echo
echo "MCP endpoint:        $mcp_url"
echo "Sign in:             $sign_in_url"
echo "Inspector client id: $inspector"
