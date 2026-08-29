#!/bin/bash
set -o pipefail

cd "$(dirname "$0")" || exit 1
. ./lib.sh || exit 1

issuer=token.actions.githubusercontent.com

read_account() {
  aws sts get-caller-identity --query Account --output text
}

put_oidc_provider() {
  if aws iam get-open-id-connect-provider \
    --open-id-connect-provider-arn "arn:aws:iam::$1:oidc-provider/$issuer" \
    >/dev/null 2>&1; then
    echo "The GitHub OIDC provider exists in $1."
    return 0
  fi

  echo "Creating the GitHub OIDC provider in $1."

  aws iam create-open-id-connect-provider --url "https://$issuer" \
    --client-id-list sts.amazonaws.com >/dev/null
}

put_ci_role() {
  if aws iam get-role --role-name knowlark-ci >/dev/null 2>&1; then
    echo "Updating the trust policy of knowlark-ci in $1."
    aws iam update-assume-role-policy --role-name knowlark-ci \
      --policy-document "$2" || return 1
  else
    echo "Creating knowlark-ci in $1."
    aws iam create-role --role-name knowlark-ci \
      --assume-role-policy-document "$2" >/dev/null || return 1
  fi

  aws iam attach-role-policy --role-name knowlark-ci \
    --policy-arn arn:aws:iam::aws:policy/AdministratorAccess
}

trust_github() {
  cat <<JSON
{
  "Effect": "Allow",
  "Principal": { "Federated": "arn:aws:iam::$1:oidc-provider/$issuer" },
  "Action": "sts:AssumeRoleWithWebIdentity",
  "Condition": {
    "StringEquals": { "$issuer:aud": "sts.amazonaws.com" },
    "StringLike": {
      "$issuer:sub": [
        "repo:mcjohnalds/knowlark:$2",
        "repo:mcjohnalds@*/knowlark@*:$2"
      ]
    }
  }
}
JSON
}

export AWS_PROFILE=knowlark-production

production=$(read_account) || die "cannot read the production account id"

put_oidc_provider "$production" ||
  die "cannot create the production OIDC provider"

trust=$(
  cat <<JSON
{
  "Version": "2012-10-17",
  "Statement": [
    $(trust_github "$production" ref:refs/heads/main)
  ]
}
JSON
) || die "cannot build the production trust policy"

put_ci_role "$production" "$trust" || die "cannot create the production role"

export AWS_PROFILE=sandbox

sandbox=$(read_account) || die "cannot read the sandbox account id"

put_oidc_provider "$sandbox" || die "cannot create the sandbox OIDC provider"

trust=$(
  cat <<JSON
{
  "Version": "2012-10-17",
  "Statement": [
    $(trust_github "$sandbox" '*'),
    {
      "Effect": "Allow",
      "Principal": { "AWS": "arn:aws:iam::$production:role/knowlark-ci" },
      "Action": "sts:AssumeRole"
    }
  ]
}
JSON
) || die "cannot build the sandbox trust policy"

put_ci_role "$sandbox" "$trust" || die "cannot create the sandbox role"

echo "arn:aws:iam::$production:role/knowlark-ci"
echo "arn:aws:iam::$sandbox:role/knowlark-ci"
