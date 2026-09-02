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

subscribe() {
  distribution_arn=$1
  web_acl_arn=$2

  subscription=$(find_subscription "$distribution_arn") ||
    die "cannot search the pricing plan subscriptions"

  if [ -n "$subscription" ]; then
    echo "The distribution already has a pricing plan."
    return 0
  fi

  aws pricing-plan-manager create-subscription \
    --region us-east-1 \
    --plan-family CloudFront \
    --plan-tier FREE \
    --resource-arns "$distribution_arn" "$web_acl_arn" >/dev/null ||
    die "cannot create the pricing plan subscription"

  echo "Subscribed the distribution to the CloudFront Free plan."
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

case $1 in
  subscribe)
    [ $# -eq 3 ] || die "usage: pricing-plan.sh subscribe <dist> <web-acl>"
    subscribe "$2" "$3"
    ;;
  cancel)
    [ $# -eq 2 ] || die "usage: pricing-plan.sh cancel <dist>"
    cancel "$2"
    ;;
  *)
    die "usage: pricing-plan.sh <subscribe|cancel> ..."
    ;;
esac
