#!/bin/sh
# Build Cram MCP and deploy it to AWS.
#
#   AWS_PROFILE=sandbox ./deploy.sh

set -o pipefail

region=us-west-2
domain=cram-mcp.sandbox.adowen.com

die() {
  echo "deploy: $*" >&2
  exit 1
}

cd "$(dirname "$0")" || die "cannot find the repo"

account=$(aws sts get-caller-identity --query Account --output text) ||
  die "cannot read the AWS account id"
state_bucket=cram-tfstate-$account-$region

if ! aws s3api head-bucket --bucket "$state_bucket" >/dev/null 2>&1; then
  echo "Creating s3://$state_bucket for the Terraform state."
  aws s3api create-bucket --bucket "$state_bucket" --region "$region" \
    --create-bucket-configuration "LocationConstraint=$region" \
    >/dev/null || die "cannot create the state bucket"
  aws s3api put-bucket-versioning --bucket "$state_bucket" \
    --versioning-configuration Status=Enabled ||
    die "cannot turn on versioning for the state bucket"
  block=BlockPublicAcls=true,IgnorePublicAcls=true
  block=$block,BlockPublicPolicy=true,RestrictPublicBuckets=true
  aws s3api put-public-access-block --bucket "$state_bucket" \
    --public-access-block-configuration "$block" ||
    die "cannot block public access to the state bucket"
fi

echo "Building."
./build.sh || die "build failed"

echo "Deploying."
terraform -chdir=terraform init -input=false \
  -backend-config="bucket=$state_bucket" -backend-config="region=$region" ||
  die "terraform init failed"

terraform -chdir=terraform apply -input=false -auto-approve \
  -var "region=$region" -var "domain_name=$domain" ||
  die "terraform apply failed"

echo "Migrating the database."
./invoke-ops.sh migrate || die "migrate failed"

outputs=$(terraform -chdir=terraform output -json) ||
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
