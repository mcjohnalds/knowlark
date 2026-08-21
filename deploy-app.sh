#!/bin/sh
set -o pipefail

. "$(dirname "$0")/lib.sh" || exit 1

terraform_version=1.15.8
shfmt_version=3.13.1
prettier_version=3.9.6

# Optimization: Make Go use same flags for vet, test, and build. Different
# flags would give each command its own copy of every compiled dependency in
# the build cache.
GOCACHE=/cache/go/build
GOMODCACHE=/cache/go/mod
PATH=/usr/local/go/bin:$PATH
CGO_ENABLED=0
GOFLAGS=-trimpath
export GOCACHE GOMODCACHE PATH CGO_ENABLED GOFLAGS

fetch() {
  curl -sSfL --retry 10 --retry-all-errors "$@"
}

install_go() {
  rm -rf /usr/local/go || return 1
  fetch "https://go.dev/dl/go$1.linux-arm64.tar.gz" | tar -C /usr/local -xz
}

install_terraform() {
  file=terraform_${terraform_version}_linux_arm64.zip
  fetch -o build/terraform.zip \
    "https://releases.hashicorp.com/terraform/$terraform_version/$file" &&
    unzip -qod /usr/local/bin build/terraform.zip
}

install_shfmt() {
  file=shfmt_v${shfmt_version}_linux_arm64
  fetch -o /usr/local/bin/shfmt \
    "https://github.com/mvdan/sh/releases/download/v$shfmt_version/$file" &&
    chmod +x /usr/local/bin/shfmt
}

install_prettier() {
  npm install -g --no-fund --no-audit "prettier@$prettier_version"
}

# Optimization: cache module and build cache.
deps_url() {
  key=$(cat go.mod go.sum | sha256sum | cut -c1-16) || return 1
  echo "s3://$BUILD_BUCKET/cache/deps-$1-$key.tgz"
}

restore_go_cache() {
  aws s3 cp "$1" - | tar -C /cache/go -xz && hit=yes || hit=no
  echo "Restored the Go dependencies, hit=$hit for $1."
  echo "$hit" >build/deps-hit
}

save_go_cache() {
  [ "$(cat build/deps-hit 2>/dev/null)" = no ] || return 0
  echo "Saving the Go dependencies to $1."
  tar -C /cache/go -cz build mod | aws s3 cp - "$1" >/dev/null ||
    die "cannot save the Go dependencies"
}

init_terraform() {
  terraform -chdir="terraform/$1" init -input=false \
    -backend-config="bucket=$STATE_BUCKET" \
    -backend-config="region=$AWS_REGION"
}

apply_terraform() {
  terraform -chdir="terraform/$1" apply -input=false -auto-approve \
    -var "region=$AWS_REGION"
}

build_server() {
  # -s -w drops the debug info. We do this to speed up the upload.
  GOOS=linux GOARCH=arm64 go build -ldflags="-s -w" -o build/bootstrap ./server
}

zip_server() {
  rm -f build/server.zip
  # Pin the zip mtime so the zip stays byte-identical across builds. Without
  # this, terraform thinks we change the Lambda code on every deploy, which
  # slows down deploy.
  touch -t 198001010000 build/bootstrap || return 1
  zip -qXj build/server.zip build/bootstrap
}

test_server() {
  TEST_CLUSTER_ENDPOINT=$(
    terraform -chdir=terraform/test output -raw test_cluster_endpoint
  ) go test ./server
}

upload_inspector_doc() {
  jq --arg id "$2" '{client_id: $id} + .' mcp-inspector.json \
    >build/client-doc.json || die "cannot build the inspector document"
  aws s3 cp build/client-doc.json "s3://$1/mcp-inspector.json" \
    --content-type application/json --cache-control max-age=300 >/dev/null ||
    die "cannot upload the inspector document"
}

report_deployment() {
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
  upload_inspector_doc "$test_bucket" "$inspector"

  echo
  echo "MCP endpoint:        $mcp_url"
  echo "Sign in:             $sign_in_url"
  echo "Inspector client id: $inspector"
  echo
}

go_version=$(./get-go-version.sh) ||
  die "cannot read the Go version from go.mod"

deps=$(deps_url "$go_version") || die "cannot hash the dependencies"

mkdir -p build "$GOCACHE" "$GOMODCACHE" || die "cannot create the build dirs"

restore_go_cache "$deps" >build/deps.log 2>&1 &
deps_pid=$!

install_go "$go_version" >build/go-install.log 2>&1 &
go_pid=$!

install_terraform >build/terraform-install.log 2>&1 &
terraform_pid=$!

install_shfmt >build/shfmt-install.log 2>&1 &
shfmt_pid=$!

install_prettier >build/prettier-install.log 2>&1 &
prettier_pid=$!

wait "$terraform_pid" || {
  cat build/terraform-install.log >&2
  die "cannot install terraform"
}

echo "Initializing terraform and applying terraform/test."

{
  init_terraform test && apply_terraform test
} >build/terraform-test.log 2>&1 &
test_pid=$!

init_terraform app >build/terraform-app.log 2>&1 &
app_pid=$!

wait "$go_pid" || {
  cat build/go-install.log >&2
  die "cannot install go"
}

wait "$shfmt_pid" || {
  cat build/shfmt-install.log >&2
  die "cannot install shfmt"
}

wait "$prettier_pid" || {
  cat build/prettier-install.log >&2
  die "cannot install prettier"
}

echo "Installed go $go_version, terraform $terraform_version," \
  "shfmt $shfmt_version, prettier $prettier_version."

./lint.sh || exit 1

wait "$deps_pid" || {
  cat build/deps.log >&2
  die "cannot restore the Go dependencies"
}
cat build/deps.log

echo "Vetting and building the server."

go vet ./... >build/vet.log 2>&1 &
vet_pid=$!

node --test edge/ >build/edge-test.log 2>&1 &
edge_pid=$!

build_server || die "cannot build the server"

wait "$vet_pid" || {
  cat build/vet.log >&2
  die "go vet failed"
}

wait "$edge_pid" || {
  cat build/edge-test.log >&2
  die "the edge tests failed"
}

zip_server || die "cannot zip the server"

wait "$test_pid" || {
  cat build/terraform-test.log >&2
  die "cannot apply terraform/test"
}

wait "$app_pid" || {
  cat build/terraform-app.log >&2
  die "cannot initialize terraform/app"
}

cat build/terraform-test.log build/terraform-app.log

test_server || die "the server tests failed"

echo "Applying terraform/app."
apply_terraform app || die "cannot apply terraform/app"

echo "Migrating the database."
./invoke-ops.sh migrate || die "cannot migrate the database"

report_deployment

save_go_cache "$deps"
