#!/bin/sh
# Create/update CI pipeline.
#
#   AWS_PROFILE=sandbox ./bootstrap.sh

set -o pipefail

region=us-west-2

die() {
  echo "bootstrap: $*" >&2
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

echo "Creating the CI resources."
terraform -chdir=terraform/ci init -input=false \
  -backend-config="bucket=$state_bucket" -backend-config="region=$region" ||
  die "terraform init failed"

terraform -chdir=terraform/ci apply -input=false -auto-approve \
  -var "region=$region" || die "cannot create the CI resources"
