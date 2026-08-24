#!/bin/sh
set -o pipefail

. "$(dirname "$0")/lib.sh" || exit 1

terraform_version=1.15.8
shfmt_version=3.13.1
prettier_version=3.9.6

# Use same flags for Go vet, test, and build so they all share the same cache.
GOROOT=/cache/go
GOCACHE=/cache/go-build
GOMODCACHE=/cache/go-mod
PATH=/cache/bin:/cache/go/bin:$PATH
CGO_ENABLED=0
GOFLAGS=-trimpath
export GOROOT GOCACHE GOMODCACHE PATH CGO_ENABLED GOFLAGS

fetch() {
  curl -sSfL --retry 10 --retry-all-errors "$@"
}

cache_url() {
  versions="$1 $terraform_version $shfmt_version $prettier_version"
  key=$(printf '%s\n' "$versions" | cat - go.mod go.sum | sha256sum |
    cut -c1-16) || return 1
  echo "s3://$BUILD_BUCKET/cache/toolchain-$key.tzst"
}

restore_cache() {
  aws s3 cp "$1" - | tar -C / -x --zstd
}

save_cache() {
  echo "Saving the toolchain cache to $1."
  tar -C / -c --zstd cache | aws s3 cp - "$1" >/dev/null
}

build_cache() {
  rm -rf /cache || return 1
  mkdir -p /cache/bin "$GOCACHE" "$GOMODCACHE" || return 1

  fetch "https://go.dev/dl/go$1.linux-arm64.tar.gz" | tar -C /cache -xz ||
    return 1

  release=https://releases.hashicorp.com/terraform/$terraform_version
  file=terraform_${terraform_version}_linux_arm64.zip
  fetch -o /tmp/terraform.zip "$release/$file" || return 1
  unzip -qod /cache/bin /tmp/terraform.zip || return 1

  release=https://github.com/mvdan/sh/releases/download/v$shfmt_version
  file=shfmt_v${shfmt_version}_linux_arm64
  fetch -o /cache/bin/shfmt "$release/$file" || return 1
  chmod +x /cache/bin/shfmt || return 1

  npm install --prefix /cache/prettier --no-fund --no-audit \
    "prettier@$prettier_version" >/dev/null || return 1
  bin=/cache/prettier/node_modules/prettier/bin/prettier.cjs
  printf '#!/bin/sh\nexec node %s "$@"\n' "$bin" >/cache/bin/prettier ||
    return 1
  chmod +x /cache/bin/prettier || return 1

  go mod download && go build ./...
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

build_lambdas() {
  for dir in cmd/*; do
    name=${dir#cmd/}
    mkdir -p "build/$name" || return 1
    # -s -w drops the debug info. We do this to speed up the upload.
    GOOS=linux GOARCH=arm64 go build -ldflags="-s -w" \
      -o "build/$name/bootstrap" "./$dir" || return 1
    rm -f "build/$name.zip"
    # Pin the zip mtime so the zip stays byte-identical across builds. Without
    # this, terraform thinks we change the Lambda code on every deploy, which
    # slows down deploy.
    touch -t 198001010000 "build/$name/bootstrap" || return 1
    zip -qXj "build/$name.zip" "build/$name/bootstrap" || return 1
  done
}

test_server() {
  TEST_CLUSTER_ENDPOINT=$(
    terraform -chdir=terraform/test output -raw test_cluster_endpoint
  ) go test ./...
}

upload_inspector_doc() {
  jq --arg id "$2" '{client_id: $id} + .' mcp-inspector.json \
    >build/client-doc.json || die "cannot build the inspector document"
  aws s3 cp build/client-doc.json "s3://$1/mcp-inspector.json" \
    --content-type application/json --cache-control max-age=300 >/dev/null ||
    die "cannot upload the inspector document"
}

publish_site() {
  outputs=$(terraform -chdir=terraform/app output -json) ||
    die "cannot read the terraform/app outputs"
  bucket=$(printf '%s' "$outputs" | jq -re .site_bucket.value) ||
    die "cannot read the site_bucket output"

  aws s3 sync site "s3://$bucket" --delete \
    --cache-control "no-cache" >/dev/null ||
    die "cannot upload the site"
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

go_version=$(awk '$1 == "go" { print $2; exit }' go.mod | grep .) ||
  die "cannot read the Go version from go.mod"

cache=$(cache_url "$go_version") || die "cannot build the cache key"

mkdir -p build || die "cannot create the build directory"

if restore_cache "$cache" >build/cache.log 2>&1; then
  echo "Restored the toolchain from $cache."
else
  echo "No toolchain at $cache. Building it."
  build_cache "$go_version" || die "cannot build the toolchain"
  save_cache "$cache" || die "cannot save the toolchain"
fi

echo "Initializing terraform."

# Terraform init is slow so we run in parallel.
init_terraform test >build/terraform-test.log 2>&1 &
test_pid=$!

init_terraform app >build/terraform-app.log 2>&1 &
app_pid=$!

./lint.sh || exit 1

echo "Vetting, testing, and building the lambdas."

go vet ./... >build/vet.log 2>&1 || {
  cat build/vet.log >&2
  die "go vet failed"
}

node --test edge/ >build/edge-test.log 2>&1 || {
  cat build/edge-test.log >&2
  die "the edge tests failed"
}

build_lambdas || die "cannot build the lambdas"

wait "$test_pid" || {
  cat build/terraform-test.log >&2
  die "cannot initialize terraform/test"
}

wait "$app_pid" || {
  cat build/terraform-app.log >&2
  die "cannot initialize terraform/app"
}

cat build/terraform-test.log build/terraform-app.log

echo "Applying terraform/test."
apply_terraform test || die "cannot apply terraform/test"

test_server || die "the server tests failed"

echo "Applying terraform/app."
apply_terraform app || die "cannot apply terraform/app"

echo "Publishing the site."
publish_site

echo "Migrating the database."
./invoke-ops.sh migrate || die "cannot migrate the database"

report_deployment
