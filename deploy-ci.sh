#!/bin/sh
#   AWS_PROFILE=sandbox ./deploy-ci.sh

set -o pipefail

. "$(dirname "$0")/lib.sh" || exit 1

create_state_bucket() {
  if ! aws s3api head-bucket --bucket "$1" >/dev/null 2>&1; then
    echo "Creating s3://$1 for the Terraform state."
    aws s3api create-bucket --bucket "$1" \
      --create-bucket-configuration "LocationConstraint=$AWS_REGION" \
      >/dev/null || die "cannot create the state bucket"
  fi

  aws s3api put-bucket-versioning --bucket "$1" \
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

  aws s3api put-public-access-block --bucket "$1" \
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

  aws s3api put-bucket-lifecycle-configuration --bucket "$1" \
    --lifecycle-configuration "$lifecycle" ||
    die "cannot set the lifecycle rule for the state bucket"
}

account=$(aws sts get-caller-identity --query Account --output text) ||
  die "cannot read the AWS account id"
state_bucket=knowlark-tfstate-$account-$AWS_REGION

create_state_bucket "$state_bucket"

echo "Applying terraform/ci."
terraform -chdir=terraform/ci init -input=false \
  -backend-config="bucket=$state_bucket" -backend-config="region=$AWS_REGION" ||
  die "cannot initialize terraform/ci"

terraform -chdir=terraform/ci apply -input=false -auto-approve \
  -var "region=$AWS_REGION" -var "state_bucket=$state_bucket" ||
  die "cannot apply terraform/ci"
