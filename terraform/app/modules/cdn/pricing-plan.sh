#!/bin/bash
set -o pipefail

die() {
  echo "$*" >&2
  exit 1
}

find_subscription() {
  aws pricing-plan-manager list-subscriptions --region us-east-1 |
    jq -c --arg arn "$1" '
      .subscriptionSummaries[]? |
      select(.planFamily == "CloudFront") |
      select(.resourceArns | index($arn)) |
      {subscription: ., eTag: .eTag}
    '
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

  status=$(printf '%s' "$subscription" | jq -re .subscription.status) ||
    die "cannot read the subscription status"

  if [ "$status" != SYNC_IN_PROGRESS ]; then
    aws pricing-plan-manager cancel-subscription \
      --region us-east-1 \
      --arn "$arn" \
      --if-match "$etag" >/dev/null ||
      die "cannot cancel the pricing plan subscription"
  fi

  for ((attempt = 0; attempt < 600; attempt++)); do
    subscription=$(find_subscription "$distribution_arn") ||
      die "cannot read the pricing plan cancellation status"

    if [ -z "$subscription" ]; then
      echo "Cancelled the pricing plan for the distribution."
      return 0
    fi

    sleep 1
  done

  die "timed out waiting for pricing plan cancellation"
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
