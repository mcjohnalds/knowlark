#!/bin/sh
# Check and test Cram MCP.
#
#   AWS_PROFILE=sandbox ./test.sh

set -o pipefail

die() {
  echo "error: $*" >&2
  exit 1
}

validate() {
  aws cloudformation validate-template --region "$1" \
    --template-body "file://$2" >/dev/null || die "$2 is not valid"
}

cd "$(dirname "$0")" || die "cannot find the repo"

[ -z "$(gofmt -l .)" ] || die "gofmt failed"
shfmt -i 2 -ci -l deploy.sh deploy-lambda.sh invoke-ops.sh test.sh ||
  die "shfmt failed"

prettier --check --prose-wrap always $(git ls-files '*.md') >/dev/null ||
  die "prettier failed on markdown"
prettier --check $(git ls-files '*.js' '*.json') >/dev/null ||
  die "prettier failed on javascript"

go vet ./... || die "go vet failed"
go test ./... || die "go test failed"
node --test edge/ >/dev/null || die "the edge tests failed"

cfn-lint template.yaml edge.yaml || die "cfn-lint failed"

validate us-west-2 template.yaml
validate us-east-1 edge.yaml

echo "Done."
