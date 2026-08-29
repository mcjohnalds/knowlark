#!/bin/bash
set -o pipefail

cd "$(dirname "$0")" || exit 1
. ./lib.sh || exit 1

[ $# -eq 1 ] || die "usage: put-state-bucket.sh <bucket>"

if ! aws s3api head-bucket --bucket "$1" >/dev/null 2>&1; then
  echo "Creating s3://$1 for the Terraform state."
  aws s3api create-bucket --bucket "$1" \
    --create-bucket-configuration "LocationConstraint=$AWS_REGION" \
    >/dev/null || exit 1
fi

aws s3api put-bucket-versioning --bucket "$1" \
  --versioning-configuration Status=Enabled || exit 1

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
  --public-access-block-configuration "$public_access" || exit 1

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
  --lifecycle-configuration "$lifecycle" || exit 1
