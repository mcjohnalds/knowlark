#!/bin/sh
#   AWS_PROFILE=sandbox ./deploy-ci.sh

set -o pipefail

region=us-west-2

die() {
  echo "deploy-ci: $*" >&2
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
fi

aws s3api put-bucket-versioning --bucket "$state_bucket" \
  --versioning-configuration Status=Enabled ||
  die "cannot turn on versioning for the state bucket"

block=BlockPublicAcls=true,IgnorePublicAcls=true
block=$block,BlockPublicPolicy=true,RestrictPublicBuckets=true
aws s3api put-public-access-block --bucket "$state_bucket" \
  --public-access-block-configuration "$block" ||
  die "cannot block public access to the state bucket"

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

aws s3api put-bucket-lifecycle-configuration --bucket "$state_bucket" \
  --lifecycle-configuration "$lifecycle" ||
  die "cannot set the lifecycle rule for the state bucket"

echo "Applying terraform/ci."
terraform -chdir=terraform/ci init -input=false \
  -backend-config="bucket=$state_bucket" -backend-config="region=$region" ||
  die "cannot initialize terraform/ci"

terraform -chdir=terraform/ci apply -input=false -auto-approve \
  -var "region=$region" || die "cannot apply terraform/ci"
