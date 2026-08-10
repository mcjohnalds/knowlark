#!/bin/sh
# Build Cram MCP and deploy it to AWS.
#
#   AWS_PROFILE=sandbox ./deploy.sh
#
# The server's own URL is part of its config: it is the OAuth issuer, the
# resource every access token names, and the redirect URI Cognito sends the
# user back to. The URL is a domain we chose, so one pass is enough.
#
# Two stacks, because CloudFront only reads certificates and edge functions
# out of us-east-1.
# The hosted zone is neither. It is made by hand, once, for the whole account.
# See readme.md.

set -o pipefail

stack=${STACK:-cram}
region=${AWS_REGION:-us-west-2}
domain=cram-mcp.sandbox.adowen.com
zone=${domain#*.}

die() {
  echo "deploy: $*" >&2
  exit 1
}

# output <region> <stack> <key>
output() {
  aws cloudformation describe-stacks --region "$1" --stack-name "$2" \
    --query "Stacks[0].Outputs[?OutputKey=='$3'].OutputValue" \
    --output text 2>/dev/null
}

cd "$(dirname "$0")" || die "cannot find the repo"

account=$(aws sts get-caller-identity --query Account --output text) ||
  die "no AWS credentials"
bucket=cram-deploy-$account-$region

zone_id=$(aws route53 list-hosted-zones-by-name --dns-name "$zone" \
  --max-items 1 --query "HostedZones[?Name=='$zone.'].Id" --output text |
  sed 's|.*/||')
[ -n "$zone_id" ] || die "no hosted zone for $zone, see readme.md"

echo "Building."
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o bootstrap ./server ||
  die "build failed"
rm -f bootstrap.zip
zip -qX bootstrap.zip bootstrap || die "zip failed"
key=cram-$(shasum -a 256 bootstrap.zip | cut -c1-16).zip

echo "Uploading to s3://$bucket/$key."
if ! aws s3api head-bucket --bucket "$bucket" --region "$region" \
  >/dev/null 2>&1; then
  aws s3api create-bucket --bucket "$bucket" --region "$region" \
    --create-bucket-configuration "LocationConstraint=$region" >/dev/null ||
    die "cannot create the deploy bucket"
  aws s3api put-public-access-block --bucket "$bucket" \
    --public-access-block-configuration \
    "BlockPublicAcls=true,IgnorePublicAcls=true,BlockPublicPolicy=true,RestrictPublicBuckets=true" ||
    die "cannot lock down the deploy bucket"
fi
aws s3 cp bootstrap.zip "s3://$bucket/$key" >/dev/null || die "upload failed"

# The edge function's code goes in as a parameter rather than on the command
# line, since it runs to several lines. The first run of this sits waiting for
# the certificate, which stays pending until the zone is delegated.
jq -n --rawfile code edge/index.js --arg domain "$domain" \
  --arg zone "$zone_id" --arg hash "$(shasum -a 256 edge/index.js |
    cut -c1-16)" '[
    {ParameterKey: "DomainName", ParameterValue: $domain},
    {ParameterKey: "HostedZoneId", ParameterValue: $zone},
    {ParameterKey: "Code", ParameterValue: $code},
    {ParameterKey: "CodeHash", ParameterValue: $hash}
  ]' >edge-params.json || die "cannot build the edge parameters"

echo "Deploying the edge stack."
aws cloudformation deploy --region us-east-1 --stack-name "$stack-edge" \
  --template-file edge.yaml --capabilities CAPABILITY_IAM \
  --no-fail-on-empty-changeset \
  --parameter-overrides file://edge-params.json ||
  die "cannot deploy the edge stack"

cert=$(output us-east-1 "$stack-edge" CertificateArn)
edge=$(output us-east-1 "$stack-edge" EdgeFunctionArn)
[ -n "$cert" ] && [ -n "$edge" ] || die "the edge stack is missing an output"

echo "Deploying."
aws cloudformation deploy --region "$region" --stack-name "$stack" \
  --template-file template.yaml --capabilities CAPABILITY_IAM \
  --no-fail-on-empty-changeset --parameter-overrides \
  "CodeBucket=$bucket" "CodeKey=$key" "DomainName=$domain" \
  "HostedZoneId=$zone_id" "CertificateArn=$cert" "EdgeFunctionArn=$edge" ||
  die "cloudformation deploy failed"

echo
echo "MCP endpoint: $(output "$region" "$stack" McpUrl)"
echo "Sign in:      $(output "$region" "$stack" SignInUrl)"
