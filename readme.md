# Cram MCP

Cram MCP lets you cram knowledge into your human brain as fast as possible via
MCP.

You talk to your agent to add study material to a knowledge base, and the agent
quizzes you on it using mastery learning and spaced repetition.

## Run

```
go run .
```

Serves MCP over streamable HTTP at `localhost:8080/mcp`. Set `ADDR` to listen
elsewhere.

A local run needs no auth and puts everyone on one shared knowledge base. Auth
turns on as soon as `BASE_URL` is set, which is how it runs in AWS. The
knowledge base lives in memory either way.

## Connect

```
claude mcp add --transport http cram http://localhost:8080/mcp
```

## Test

```
go test ./...
```

To poke at a running server by hand, use the MCP inspector:

```
npx -y @modelcontextprotocol/inspector --cli http://localhost:8080/mcp --method tools/list
npx -y @modelcontextprotocol/inspector --cli http://localhost:8080/mcp --method prompts/list
npx -y @modelcontextprotocol/inspector --cli http://localhost:8080/mcp \
  --method tools/call --tool-name cram_topic_upsert \
  --tool-arg id=interchange-fees --tool-arg 'content=# Interchange fees'
npx -y @modelcontextprotocol/inspector --cli http://localhost:8080/mcp \
  --method tools/call --tool-name cram_topic_list
```

## Deploy

```
AWS_PROFILE=sandbox ./deploy.sh
```

Set `STACK` or `AWS_REGION` to deploy somewhere else. The default is a stack
named `cram` in `us-west-2`.

To tear it all down:

```
AWS_PROFILE=sandbox aws cloudformation delete-stack --region us-west-2 --stack-name cram
```

## Auth

The server runs its own OAuth 2.1 authorization server next to the MCP endpoint.
Cognito supplies only the sign in page, and its tokens stay on the server, so
MCP clients only ever hold tokens Cram issued.

Auth codes, refresh tokens, consent, and the token signing key are all in
memory, so a second Lambda instance is a second, unrelated server and a cold
start signs everyone out. DSQL and a KMS signing key replace that.
