#!/bin/bash
set -o pipefail

cd "$(dirname "$0")" || exit 1
. ./lib.sh || exit 1

[ -z "$(gofmt -l .)" ] || die "gofmt failed"

shfmt -i 2 -ci -d *.sh .github/workflows/*.sh \
  terraform/app/modules/cdn/*.sh >/dev/null ||
  die "shfmt failed"

prettier --check --prose-wrap always *.md >/dev/null ||
  die "prettier failed on markdown"

prettier --check internal/site/*.js >/dev/null ||
  die "prettier failed on javascript"

prettier --check internal/site/templates/*.html >/dev/null ||
  die "prettier failed on html"

prettier --check internal/site/*.css >/dev/null ||
  die "prettier failed on css"

terraform -chdir=terraform fmt -check -recursive >/dev/null ||
  die "terraform fmt failed"

tflint --chdir=terraform --recursive ||
  die "tflint failed"
