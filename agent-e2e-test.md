# Agent end to end test

These instructions drive the deployed server through the full OAuth flow, then
call every tool. An agent can run them without a human.

Cognito signs users in with an email one time password. An agent cannot read the
email. So the test creates a user with a permanent password, and signs in with
that password instead.

Use `agent-browser --headless`. Never open a page in the user's browser.

Always run `@modelcontextprotocol/inspector` with the `--cli` flag or else it
will open in a web browser.

## 1. Read the stack outputs

```
export AWS_PROFILE=sandbox
region=us-west-2
base=https://cram-mcp.sandbox.adowen.com
pool=$(aws cloudformation describe-stacks --region $region --stack-name cram \
  --output text --query "Stacks[0].Outputs[?OutputKey=='UserPoolId'].OutputValue")
cid=$(aws cloudformation describe-stacks --region $region --stack-name cram \
  --output text --query "Stacks[0].Outputs[?OutputKey=='InspectorClientId'].OutputValue")
```

## 2. Create the test user

```
user=cram-test@adowen.com
pass=$(openssl rand -base64 24)
aws cognito-idp admin-create-user --region $region --user-pool-id "$pool" \
  --username "$user" --message-action SUPPRESS \
  --user-attributes Name=email,Value="$user" Name=email_verified,Value=true
aws cognito-idp admin-set-user-password --region $region --user-pool-id "$pool" \
  --username "$user" --password "$pass" --permanent
```

## 3. Build the authorize URL

```
verifier=$(openssl rand -hex 32)
chal=$(printf %s "$verifier" | openssl dgst -binary -sha256 | openssl base64 |
  tr '+/' '-_' | tr -d '=')
enc() { jq -rn --arg v "$1" '$v|@uri'; }
redirect=http://127.0.0.1:6276/oauth/callback
url="$base/authorize?response_type=code&client_id=$(enc "$cid")\
&redirect_uri=$(enc $redirect)&code_challenge=$chal&code_challenge_method=S256\
&resource=$(enc $base/mcp)&state=test123"
```

Shell state does not survive between tool calls. Write these variables to a
file, and read the file at the start of each later command.

## 4. Sign in and approve consent

Cognito hides the password form behind three extra steps. Take a snapshot before
each click. Element refs change on every snapshot.

```
agent-browser open --headless "$url"
agent-browser snapshot -i
```

Then work through these pages:

1. "Sign in": fill the email box, click "Next".
2. "Check your email": click "Try another way".
3. "Choose a sign-in method": click "Password", click "Continue".
4. "Enter your password": fill the password box, click "Continue".
5. "Authorize MCP Inspector": click "Approve".

The heading on the last page proves the server read `client_name` from the
metadata document in S3.

The browser then fails to reach `127.0.0.1:6276` and shows an error page. The
authorization code is lost. Step 5 collects a second one.

## 5. Capture an authorization code

The server stores consent, so a second authorize request redirects straight to
the callback. Listen on the callback port, then load the same URL again.

```
(printf 'HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok' |
  nc -l 127.0.0.1 6276 >/tmp/cb.txt) &
sleep 1
agent-browser open --headless "$url"
sleep 3
code=$(sed -n 's/.*[?&]code=\([^&]*\).*/\1/p' /tmp/cb.txt | head -1)
```

## 6. Exchange the code

```
tokens=$(curl -s -X POST "$base/token" -d grant_type=authorization_code \
  -d code="$code" -d client_id="$cid" -d redirect_uri="$redirect" \
  -d code_verifier="$verifier")
access=$(echo "$tokens" | jq -r .access_token)
```

Decode the payload of the access token. Check that `aud` is `$base/mcp` and that
`sub` is a user id. Save `sub`.

## 7. Call the tools

```
i() {
  npx -y @modelcontextprotocol/inspector --cli "$base/mcp" \
    --header "Authorization: Bearer $access" "$@"
}
i --method tools/list
i --method tools/call --tool-name topic_create \
  --tool-args-json '{"content":"Paris is the capital of France."}'
i --method tools/call --tool-name topic_list
i --method tools/call --tool-name topic_update \
  --tool-args-json '{"topic_id":"<topic_id>","content":"Paris is the capital of France. Berlin is the capital of Germany."}'
i --method tools/call --tool-name concept_create \
  --tool-args-json '{"topic_id":"<topic_id>"}'
i --method tools/call --tool-name attempt_create --tool-args-json \
  '{"concept_id":"<concept_id>","question":"What is the capital of France?","answer":"Paris","score":100}'
i --method tools/call --tool-name attempt_update \
  --tool-args-json '{"attempt_id":"<attempt_id>","score":90}'
i --method tools/call --tool-name topic_get --tool-args-json '{"topic_id":"<topic_id>"}'
i --method tools/call --tool-name concept_delete \
  --tool-args-json '{"concept_id":"<concept_id>"}'
i --method tools/call --tool-name topic_delete --tool-args-json '{"topic_id":"<topic_id>"}'
```

Each call returns the id that the next call needs. Read the id out of the result
before you run the next command.

Expect 9 tools. Expect `topic_get` to report the concept with `due` set to
false, and one attempt with a score of 90.

## 8. Check refresh token rotation

```
refresh=$(echo "$tokens" | jq -r .refresh_token)
next=$(curl -s -X POST "$base/token" -d grant_type=refresh_token \
  -d refresh_token="$refresh" -d client_id="$cid")
next_refresh=$(echo "$next" | jq -r .refresh_token)
curl -s -X POST "$base/token" -d grant_type=refresh_token \
  -d refresh_token="$refresh" -d client_id="$cid"
curl -s -X POST "$base/token" -d grant_type=refresh_token \
  -d refresh_token="$next_refresh" -d client_id="$cid"
```

Expect a new token, then `invalid_grant` for the spent token, then
`invalid_grant` for its replacement. The third result proves that reuse revokes
the whole family.

## 9. Check the rejections

```
curl -s -o /dev/null -w "%{http_code}\n" -X POST "$base/mcp"
curl -s -o /dev/null -w "%{http_code}\n" -X POST "$base/mcp" \
  -H "Authorization: Bearer garbage"
curl -s "$base/authorize?response_type=code&client_id=$(enc https://example.com/nope.json)\
&redirect_uri=$(enc $redirect)&code_challenge=$chal&code_challenge_method=S256"
```

Expect 401, 401, then 400 with a message about the metadata document.

## 10. Clean up

Run the delete command from the repo. Give it the `sub` from step 6.

```
agent-browser close
aws cognito-idp admin-delete-user --region $region --user-pool-id "$pool" \
  --username "$user"
db_endpoint=$(aws cloudformation describe-stacks --region $region \
  --stack-name cram --output text \
  --query "Stacks[0].Outputs[?OutputKey=='MainClusterEndpoint'].OutputValue")
DB_ENDPOINT=$db_endpoint go run ./server delete-user "$sub"
rm -f /tmp/cb.txt
```
