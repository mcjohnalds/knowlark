#!/bin/sh
#   AWS_PROFILE=sandbox ./deploy-ci.sh

set -o pipefail

die() {
  echo "deploy-ci: $*" >&2
  exit 1
}

cd "$(dirname "$0")" || die "cannot find the repo"

. ./config.sh || die "cannot read config.sh"

account=$(aws sts get-caller-identity --query Account --output text) ||
  die "cannot read the AWS account id"
state_bucket=cram-tfstate-$account-$AWS_REGION

if ! aws s3api head-bucket --bucket "$state_bucket" >/dev/null 2>&1; then
  echo "Creating s3://$state_bucket for the Terraform state."
  aws s3api create-bucket --bucket "$state_bucket" \
    --create-bucket-configuration "LocationConstraint=$AWS_REGION" \
    >/dev/null || die "cannot create the state bucket"
fi

aws s3api put-bucket-versioning --bucket "$state_bucket" \
  --versioning-configuration Status=Enabled ||
  die "cannot turn on versioning for the state bucket"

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

aws s3api put-public-access-block --bucket "$state_bucket" \
  --public-access-block-configuration "$public_access" ||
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
  -backend-config="bucket=$state_bucket" -backend-config="region=$AWS_REGION" ||
  die "cannot initialize terraform/ci"

terraform -chdir=terraform/ci apply -input=false -auto-approve \
  -var "region=$AWS_REGION" -var "state_bucket=$state_bucket" ||
  die "cannot apply terraform/ci"
