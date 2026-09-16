#!/bin/bash
set -o pipefail

die() {
  echo "$*" >&2
  exit 1
}

find_subscription() {
  arns=$(
    aws pricing-plan-manager list-subscriptions \
      --region us-east-1 \
      --query 'subscriptionSummaries[?planFamily==`CloudFront`].arn' \
      --output text
  ) || return 1

  for arn in $arns; do
    subscription=$(
      aws pricing-plan-manager get-subscription \
        --region us-east-1 \
        --arn "$arn"
    ) || return 1

    match=$(printf '%s' "$subscription" |
      jq -r --arg arn "$1" \
        '.subscription.resourceArns | index($arn) // empty') || return 1

    if [ -n "$match" ]; then
      printf '%s' "$subscription"
      return 0
    fi
  done
}

cancel() {
  distribution_arn=$1

  subscription=$(find_subscription "$distribution_arn") ||
    die "cannot search the pricing plan subscriptions"

  if [ -z "$subscription" ]; then
    echo "The distribution has no pricing plan."
    return 0
  fi

  arn=$(printf '%s' "$subscription" | jq -re .subscription.arn) ||
    die "cannot read the subscription arn"

  etag=$(printf '%s' "$subscription" | jq -re .eTag) ||
    die "cannot read the subscription etag"

  aws pricing-plan-manager cancel-subscription \
    --region us-east-1 \
    --arn "$arn" \
    --if-match "$etag" >/dev/null ||
    die "cannot cancel the pricing plan subscription"

  echo "Cancelled the pricing plan for the distribution."
}

detach_waf() {
  id=${1##*/}
  config=$(aws cloudfront get-distribution-config --id "$id") ||
    die "cannot read the CloudFront configuration"

  web_acl=$(printf '%s' "$config" | jq -r '.DistributionConfig.WebACLId') ||
    die "cannot read the WAF association"

  if [ -n "$web_acl" ]; then
    update=$(printf '%s' "$config" | jq --arg id "$id" '{
    Id: $id,
    IfMatch: .ETag,
    DistributionConfig: (.DistributionConfig | .WebACLId = "")
  }') || die "cannot prepare the CloudFront configuration"

    aws cloudfront update-distribution --cli-input-json "$update" >/dev/null ||
      die "cannot detach WAF from CloudFront"
  fi

  for ((attempt = 0; attempt < 600; attempt++)); do
    status=$(aws cloudfront get-distribution --id "$id" \
      --query Distribution.Status --output text) ||
      die "cannot read the CloudFront deployment status"

    if [ "$status" = Deployed ]; then
      echo "Detached WAF from CloudFront."
      return 0
    fi

    sleep 1
  done

  die "timed out waiting for CloudFront to detach WAF"
}

case $1 in
  cancel)
    [ $# -eq 2 ] || die "usage: pricing-plan.sh cancel <dist>"
    cancel "$2"
    detach_waf "$2"
    ;;
  *)
    die "usage: pricing-plan.sh cancel <dist>"
    ;;
esac
