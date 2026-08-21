#!/bin/sh
set -o pipefail

terraform_version=1.15.8
shfmt_version=3.13.1
prettier_version=3.9.6

die() {
  echo "deploy-app: $*" >&2
  exit 1
}

fetch() {
  curl -sSfL --retry 10 --retry-all-errors "$@"
}

wait_for() {
  wait "$2" || {
    cat "build/$1-install.log" >&2
    die "cannot install $1"
  }
}

cd "$(dirname "$0")" || die "cannot find the repo"

. ./config.sh || die "cannot read config.sh"

go_version=$(awk '$1 == "go" { print $2; exit }' go.mod) ||
  die "cannot read the Go version from go.mod"
[ -n "$go_version" ] || die "go.mod has no go directive"

mkdir -p build || die "cannot create the build directory"

rm -rf /usr/local/go || die "cannot clear the old Go"

{
  fetch "https://go.dev/dl/go$go_version.linux-arm64.tar.gz" |
    tar -C /usr/local -xz
} >build/go-install.log 2>&1 &
go_pid=$!

{
  file=terraform_${terraform_version}_linux_arm64.zip
  fetch -o build/terraform.zip \
    "https://releases.hashicorp.com/terraform/$terraform_version/$file" &&
    unzip -qod /usr/local/bin build/terraform.zip
} >build/terraform-install.log 2>&1 &
terraform_pid=$!

{
  file=shfmt_v${shfmt_version}_linux_arm64
  fetch -o /usr/local/bin/shfmt \
    "https://github.com/mvdan/sh/releases/download/v$shfmt_version/$file" &&
    chmod +x /usr/local/bin/shfmt
} >build/shfmt-install.log 2>&1 &
shfmt_pid=$!

{
  npm install -g --no-fund --no-audit "prettier@$prettier_version"
} >build/prettier-install.log 2>&1 &
prettier_pid=$!

wait_for go "$go_pid"
wait_for terraform "$terraform_pid"
wait_for shfmt "$shfmt_pid"
wait_for prettier "$prettier_pid"

echo "Installed go $go_version, terraform $terraform_version," \
  "shfmt $shfmt_version, prettier $prettier_version."

PATH=/usr/local/go/bin:$PATH
GOCACHE=/go/build-cache
GOMODCACHE=/go/pkg/mod
export PATH GOCACHE GOMODCACHE

cache=s3://$BUILD_BUCKET/cache/gomod-$(sha256sum go.sum | cut -c1-16).tgz

# Restore Go module cache
{
  aws s3 cp "$cache" - | tar -C / -xz && hit=yes || hit=no
  echo "Restored the module cache, hit=$hit for $cache."
  echo "$hit" >build/go-cache-hit
} >build/go.log 2>&1 &
modules_pid=$!

echo "Applying terraform/test."
terraform -chdir=terraform/test init -input=false \
  -backend-config="bucket=$STATE_BUCKET" -backend-config="region=$AWS_REGION" ||
  die "cannot initialize terraform/test"

terraform -chdir=terraform/test apply -input=false -auto-approve \
  -var "region=$AWS_REGION" || die "cannot apply terraform/test"

wait "$modules_pid" || {
  cat build/go.log >&2
  die "cannot restore the Go module cache"
}
cat build/go.log

[ -z "$(gofmt -l .)" ] || die "gofmt failed"
shfmt -i 2 -ci -d *.sh >/dev/null || die "shfmt failed"

prettier --check --prose-wrap always *.md >/dev/null ||
  die "prettier failed on markdown"
prettier --check edge/*.js *.json >/dev/null ||
  die "prettier failed on javascript"

terraform -chdir=terraform fmt -check -recursive >/dev/null ||
  die "terraform fmt failed"

go vet ./... || die "go vet failed"
node --test edge/ >/dev/null || die "the edge tests failed"

TEST_CLUSTER_ENDPOINT=$(
  terraform -chdir=terraform/test output -raw test_cluster_endpoint
) go test ./server || die "the server tests failed"

echo "Building the server."

# -s -w drops the debug info. We do this to speed up the upload.
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
  go build -trimpath -ldflags="-s -w" -o build/bootstrap ./server ||
  die "cannot build the server"

rm -f build/server.zip

# Pin the zip mtime so the zip stays byte-identical across builds. Without
# this, terraform thinks we change the Lambda code on every deploy, which slows
# down deploy.
touch -t 198001010000 build/bootstrap || die "cannot set the timestamp"

zip -qXj build/server.zip build/bootstrap || die "cannot zip the server"

echo "Applying terraform/app."
terraform -chdir=terraform/app init -input=false \
  -backend-config="bucket=$STATE_BUCKET" -backend-config="region=$AWS_REGION" ||
  die "cannot initialize terraform/app"

terraform -chdir=terraform/app apply -input=false -auto-approve \
  -var "region=$AWS_REGION" || die "cannot apply terraform/app"

echo "Migrating the database."
./invoke-ops.sh migrate || die "cannot migrate the database"

outputs=$(terraform -chdir=terraform/app output -json) ||
  die "cannot read the terraform/app outputs"
test_bucket=$(printf '%s' "$outputs" | jq -re .test_bucket.value) ||
  die "cannot read the test_bucket output"
inspector=$(printf '%s' "$outputs" | jq -re .inspector_client_id.value) ||
  die "cannot read the inspector_client_id output"
mcp_url=$(printf '%s' "$outputs" | jq -re .mcp_url.value) ||
  die "cannot read the mcp_url output"
sign_in_url=$(printf '%s' "$outputs" | jq -re .sign_in_url.value) ||
  die "cannot read the sign_in_url output"

echo "Uploading the client ID metadata document for MCP Inspector."
jq --arg id "$inspector" '{client_id: $id} + .' mcp-inspector.json \
  >build/client-doc.json || die "cannot build the inspector document"
aws s3 cp build/client-doc.json "s3://$test_bucket/mcp-inspector.json" \
  --content-type application/json --cache-control max-age=300 >/dev/null ||
  die "cannot upload the inspector document"

echo
echo "MCP endpoint:        $mcp_url"
echo "Sign in:             $sign_in_url"
echo "Inspector client id: $inspector"
echo

[ "$(cat build/go-cache-hit)" = yes ] ||
  tar -C / -cz "${GOMODCACHE#/}" | aws s3 cp - "$cache" ||
  die "cannot save the module cache"
