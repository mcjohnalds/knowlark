#!/bin/bash
set -o pipefail

cd "$(dirname "$0")" || exit 1
. ./lib.sh || exit 1

TF_WORKSPACE=$(get_current_branch) || die "cannot read the branch"
export TF_WORKSPACE

expires_in=43200
state=$PWD/.mcp-state
real_home=$HOME

mkdir -p "$state" || die "cannot make the state directory"

mcp_url=$(terraform -chdir=terraform/app output -raw mcp_url) ||
  die "cannot read the mcp_url output"

client_id=
if [ -n "$(find "$state/client-id" -mmin -660 2>/dev/null)" ]; then
  client_id=$(cat "$state/client-id") || die "cannot read the client_id"
fi

if [ -z "$client_id" ]; then
  bucket=$(terraform -chdir=terraform/app output -raw test_bucket) ||
    die "cannot read the test_bucket output"

  key=mcp-inspector-$(uuidgen | tr 'A-Z' 'a-z').json

  client_id=$(aws s3 presign "s3://$bucket/$key" \
    --expires-in "$expires_in") ||
    die "cannot presign the inspector document"

  doc=$(jq -n --arg id "$client_id" '{
    client_id: $id,
    client_name: "MCP Inspector",
    redirect_uris: ["http://127.0.0.1:6276/oauth/callback"]
  }') || die "cannot build the inspector document"

  printf '%s' "$doc" | aws s3 cp - "s3://$bucket/$key" \
    --content-type application/json >/dev/null ||
    die "cannot upload the inspector document"

  printf '%s\n' "$client_id" >"$state/client-id" ||
    die "cannot cache the client_id"
fi

port=6276
while [ "$port" -lt 6296 ] && nc -z 127.0.0.1 "$port" >/dev/null 2>&1; do
  port=$((port + 1))
done

[ "$port" -lt 6296 ] || die "cannot find a free callback port"

stub=$(mktemp -d) || die "cannot make a temp directory"
trap 'rm -rf "$stub"' EXIT

cat >"$stub/open" <<'EOF' || die "cannot write the browser stub"
#!/bin/bash
exit 0
EOF

chmod +x "$stub/open" || die "cannot write the browser stub"

# A private HOME and callback port stop a run in another clone from clobbering
# our OAuth store or stealing the port. The inspector finds the store by HOME.
PATH="$stub:$PATH" MCP_AUTO_OPEN_ENABLED=true \
  HOME="$state" npm_config_cache="$real_home/.npm" \
  MCP_OAUTH_CALLBACK_URL="http://127.0.0.1:$port/oauth/callback" \
  npx -y @modelcontextprotocol/inspector --cli "$mcp_url" \
  --client-metadata-url "$client_id" "$@"
