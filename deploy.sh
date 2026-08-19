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

tf() {
  terraform -chdir=terraform "$@"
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
tf init -input=false -backend-config="bucket=$state_bucket" \
  -backend-config="region=$region" || die "terraform init failed"
tf apply -input=false -auto-approve -var "region=$region" \
  -var "domain_name=$domain" || die "terraform apply failed"

echo "Migrating the database."
./invoke-ops.sh migrate || die "migrate failed"

test_bucket=$(tf output -raw test_bucket) || die "missing an output"
inspector=$(tf output -raw inspector_client_id) || die "missing an output"

echo "Uploading the client ID metadata document for MCP Inspector."
jq --arg id "$inspector" '{client_id: $id} + .' mcp-inspector.json \
  >build/client-doc.json || die "cannot build the inspector document"
aws s3 cp build/client-doc.json "s3://$test_bucket/mcp-inspector.json" \
  --content-type application/json --cache-control max-age=300 >/dev/null ||
  die "cannot upload the inspector document"

echo
echo "MCP endpoint:        $(tf output -raw mcp_url)"
echo "Sign in:             $(tf output -raw sign_in_url)"
echo "Inspector client id: $inspector"
