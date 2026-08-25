#!/bin/bash
set -o pipefail

. "$(dirname "$0")/lib.sh" || exit 1

key=mcp-inspector.json
expires_in=43200

bucket=$(terraform -chdir=terraform/app output -raw test_bucket) ||
  die "cannot read the test_bucket output"

mcp_url=$(terraform -chdir=terraform/app output -raw mcp_url) ||
  die "cannot read the mcp_url output"

client_id=$(aws s3 presign "s3://$bucket/$key" --expires-in "$expires_in") ||
  die "cannot presign the inspector document"

doc=$(jq -n --arg id "$client_id" '{
  client_id: $id,
  client_name: "MCP Inspector",
  redirect_uris: ["http://127.0.0.1:6276/oauth/callback"]
}') || die "cannot build the inspector document"

printf '%s' "$doc" | aws s3 cp - "s3://$bucket/$key" \
  --content-type application/json >/dev/null ||
  die "cannot upload the inspector document"

stub=$(mktemp -d) || die "cannot make a temp directory"
trap 'rm -rf "$stub"' EXIT

cat >"$stub/open" <<'EOF' || die "cannot write the browser stub"
#!/bin/bash
exit 0
EOF

chmod +x "$stub/open" || die "cannot write the browser stub"

PATH="$stub:$PATH" MCP_AUTO_OPEN_ENABLED=true \
  npx -y @modelcontextprotocol/inspector --cli "$mcp_url" \
  --client-metadata-url "$client_id" "$@"
