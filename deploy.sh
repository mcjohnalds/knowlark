#!/bin/sh
# Build Cram MCP and deploy it to AWS.
#
#   AWS_PROFILE=sandbox ./deploy.sh

set -o pipefail

stack=cram
region=us-west-2
domain=cram-mcp.sandbox.adowen.com
zone=${domain#*.}

die() {
  echo "deploy: $*" >&2
  exit 1
}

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
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
  go build -trimpath -o bootstrap ./server || die "build failed"
rm -f server.zip
zip -qX server.zip bootstrap || die "zip failed"
key=cram-server-$(shasum -a 256 server.zip | cut -c1-16).zip

CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
  go build -trimpath -o bootstrap ./test-runner || die "build failed"
rm -f test-runner.zip
zip -qX test-runner.zip bootstrap || die "zip failed"
test_runner_key=cram-test-runner-$(shasum -a 256 test-runner.zip |
  cut -c1-16).zip

echo "Uploading to s3://$bucket/$key."
if ! aws s3api head-bucket --bucket "$bucket" --region "$region" \
  >/dev/null 2>&1; then
  aws s3api create-bucket --bucket "$bucket" --region "$region" \
    --create-bucket-configuration "LocationConstraint=$region" >/dev/null ||
    die "cannot create the deploy bucket"
  block=BlockPublicAcls=true,IgnorePublicAcls=true
  block=$block,BlockPublicPolicy=true,RestrictPublicBuckets=true
  aws s3api put-public-access-block --bucket "$bucket" \
    --public-access-block-configuration "$block" ||
    die "cannot lock down the deploy bucket"
fi
aws s3 cp server.zip "s3://$bucket/$key" >/dev/null || die "upload failed"
aws s3 cp test-runner.zip "s3://$bucket/$test_runner_key" >/dev/null ||
  die "upload failed"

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

parameter() {
  aws cloudformation describe-stacks --region "$1" --stack-name "$2" \
    --query "Stacks[0].Parameters[?ParameterKey=='$3'].ParameterValue" \
    --output text 2>/dev/null
}

generate_signing_key() {
  kms=$(output "$region" "$stack" SigningKmsKeyArn)
  [ -n "$kms" ] || return 1
  aws kms generate-data-key --region "$region" --key-id "$kms" \
    --key-spec AES_256 --query CiphertextBlob --output text
}

deploy_stack() {
  aws cloudformation deploy --region "$region" --stack-name "$stack" \
    --template-file template.yaml --capabilities CAPABILITY_IAM \
    --no-fail-on-empty-changeset --parameter-overrides \
    "CodeBucket=$bucket" "CodeKey=$key" \
    "TestRunnerCodeKey=$test_runner_key" "DomainName=$domain" \
    "HostedZoneId=$zone_id" "CertificateArn=$cert" "EdgeFunctionArn=$edge" \
    "SigningKeyCiphertext=$1"
}

echo "Deploying."
cipher=$(parameter "$region" "$stack" SigningKeyCiphertext)
[ "$cipher" = "None" ] && cipher=
deploy_stack "$cipher" || die "cloudformation deploy failed"

if [ -z "$cipher" ]; then
  echo "Generating the signing key."
  cipher=$(generate_signing_key) || die "cannot generate the signing key"
  deploy_stack "$cipher" || die "cloudformation deploy failed"
fi

echo "Migrating the database."
./invoke-ops.sh migrate || die "migrate failed"

rule_set=$(output "$region" "$stack" TestInboxRuleSet)
[ -n "$rule_set" ] || die "the stack is missing an output"

echo "Activating the inbound mail rule set."
aws ses set-active-receipt-rule-set --region "$region" \
  --rule-set-name "$rule_set" || die "cannot activate the rule set"

test_bucket=$(output "$region" "$stack" TestBucket)
inspector=$(output "$region" "$stack" InspectorClientId)
[ -n "$test_bucket" ] && [ -n "$inspector" ] ||
  die "the stack is missing an output"

echo "Uploading the client ID metadata document for MCP Inspector."
jq --arg id "$inspector" '{client_id: $id} + .' mcp-inspector.json \
  >client-doc.json || die "cannot build the inspector document"
aws s3 cp client-doc.json "s3://$test_bucket/mcp-inspector.json" \
  --content-type application/json --cache-control max-age=300 >/dev/null ||
  die "cannot upload the inspector document"

echo
echo "MCP endpoint:        $(output "$region" "$stack" McpUrl)"
echo "Sign in:             $(output "$region" "$stack" SignInUrl)"
echo "Inspector client id: $inspector"
