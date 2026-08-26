#!/bin/bash
#   AWS_PROFILE=sandbox ./create-ci-role.sh

set -o pipefail

cd "$(dirname "$0")" || exit 1
. ./lib.sh || exit 1

owner=mcjohnalds
repository=knowlark
role=knowlark-ci
issuer=token.actions.githubusercontent.com

account=$(aws sts get-caller-identity --query Account --output text) ||
  die "cannot read the AWS account id"

provider=arn:aws:iam::$account:oidc-provider/$issuer

if ! aws iam get-open-id-connect-provider \
  --open-id-connect-provider-arn "$provider" >/dev/null 2>&1; then
  echo "Creating the GitHub OIDC provider."
  aws iam create-open-id-connect-provider --url "https://$issuer" \
    --client-id-list sts.amazonaws.com >/dev/null ||
    die "cannot create the OIDC provider"
fi

trust=$(
  cat <<JSON
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Principal": { "Federated": "$provider" },
      "Action": "sts:AssumeRoleWithWebIdentity",
      "Condition": {
        "StringEquals": { "$issuer:aud": "sts.amazonaws.com" },
        "StringLike": {
          "$issuer:sub": [
            "repo:$owner/$repository:*",
            "repo:$owner@*/$repository@*:*"
          ]
        }
      }
    }
  ]
}
JSON
)

if aws iam get-role --role-name "$role" >/dev/null 2>&1; then
  echo "Updating the trust policy of $role."
  aws iam update-assume-role-policy --role-name "$role" \
    --policy-document "$trust" || die "cannot update the trust policy"
else
  echo "Creating the $role role."
  aws iam create-role --role-name "$role" \
    --assume-role-policy-document "$trust" >/dev/null ||
    die "cannot create the role"
fi

aws iam attach-role-policy --role-name "$role" \
  --policy-arn arn:aws:iam::aws:policy/AdministratorAccess ||
  die "cannot attach the administrator policy"

echo "arn:aws:iam::$account:role/$role"
