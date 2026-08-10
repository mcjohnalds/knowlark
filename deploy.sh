#!/bin/sh
# Build Cram MCP and deploy it to AWS.
#
#   AWS_PROFILE=sandbox ./deploy.sh
#
# The server's own URL is part of its config: it is the OAuth issuer, the
# resource every access token names, and the redirect URI Cognito sends the
# user back to. A Lambda function URL only exists once the stack does, so the
# stack goes up twice. The second pass is a no-op from then on.

set -o pipefail

stack=${STACK:-cram}
region=${AWS_REGION:-us-west-2}

die() {
  echo "deploy: $*" >&2
  exit 1
}

output() {
  aws cloudformation describe-stacks --region "$region" \
    --stack-name "$stack" --query \
    "Stacks[0].Outputs[?OutputKey=='$1'].OutputValue" --output text \
    2>/dev/null
}

deploy() {
  aws cloudformation deploy --region "$region" --stack-name "$stack" \
    --template-file template.yaml --capabilities CAPABILITY_IAM \
    --no-fail-on-empty-changeset --parameter-overrides \
    "CodeBucket=$bucket" "CodeKey=$key" "BaseUrl=$1" ||
    die "cloudformation deploy failed"
}

cd "$(dirname "$0")" || die "cannot find the repo"

account=$(aws sts get-caller-identity --query Account --output text) ||
  die "no AWS credentials"
bucket=cram-deploy-$account-$region

echo "Building."
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o bootstrap . ||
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

# Pass one puts the code up. On a first ever deploy there is no URL yet, so the
# server starts with a base URL that cannot work and every request fails.
url=$(output SiteUrl)
echo "Deploying."
deploy "${url%/}"

# Pass two hands the server its real URL and tells Cognito to redirect there.
url=$(output SiteUrl)
[ -n "$url" ] || die "the stack has no function URL"
deploy "${url%/}"

echo
echo "MCP endpoint: $(output McpUrl)"
echo "Sign in:      $(output SignInUrl)"
