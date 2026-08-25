#!/bin/bash
set -o pipefail

. "$(dirname "$0")/lib.sh" || exit 1

key=mcp-inspector.json
expires_in=43200

bucket=$(terraform -chdir=terraform/app output -raw test_bucket) ||
  die "cannot read the test_bucket output"

url=$(aws s3 presign "s3://$bucket/$key" --expires-in "$expires_in") ||
  die "cannot presign the inspector document"

doc=$(jq -n --arg id "$url" '{
  client_id: $id,
  client_name: "MCP Inspector",
  redirect_uris: [
    "http://localhost:6274/oauth/callback",
    "http://127.0.0.1:6276/oauth/callback"
  ]
}') || die "cannot build the inspector document"

printf '%s' "$doc" | aws s3 cp - "s3://$bucket/$key" \
  --content-type application/json >/dev/null ||
  die "cannot upload the inspector document"

echo "$url"
