#!/bin/sh
# Check and test Cram MCP.
#
#   AWS_PROFILE=sandbox ./test.sh

set -o pipefail

die() {
  echo "test: $*" >&2
  exit 1
}

unformatted() {
  [ -z "$("$@")" ] || die "$1 wants changes, run it with -w"
}

validate() {
  aws cloudformation validate-template --region "$1" \
    --template-body "file://$2" >/dev/null || die "$2 is not valid"
}

cd "$(dirname "$0")" || die "cannot find the repo"

unformatted gofmt -l .
unformatted shfmt -i 2 -ci -l deploy.sh deploy-lambda.sh test.sh

prettier --check --prose-wrap always $(git ls-files '*.md') >/dev/null ||
  die "markdown is not formatted"
prettier --check $(git ls-files '*.js' '*.json') >/dev/null ||
  die "javascript is not formatted"

go vet ./... || die "go vet failed"
go test ./... || die "go test failed"
node --test edge/ >/dev/null || die "the edge tests failed"

validate us-west-2 template.yaml
validate us-west-2 db.yaml
validate us-east-1 edge.yaml

echo "Done."
