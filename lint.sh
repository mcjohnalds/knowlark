#!/bin/bash
set -o pipefail

. "$(dirname "$0")/lib.sh" || exit 1

[ -z "$(gofmt -l .)" ] || die "gofmt failed"

shfmt -i 2 -ci -d *.sh >/dev/null || die "shfmt failed"

prettier --check --prose-wrap always *.md >/dev/null ||
  die "prettier failed on markdown"

prettier --check edge/*.js *.json >/dev/null ||
  die "prettier failed on javascript"

prettier --check internal/site/templates/*.html >/dev/null ||
  die "prettier failed on html"

terraform -chdir=terraform fmt -check -recursive >/dev/null ||
  die "terraform fmt failed"
