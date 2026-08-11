# Cram MCP

Cram MCP lets you cram knowledge into your human brain as fast as possible via
MCP.

You talk to your agent to add study material to a knowledge base, and the agent
quizzes you on it using mastery learning and spaced repetition.

## Run

```
go run ./server
```

This runs without auth.

To run with auth, set `BASE_URL`, `COGNITO_DOMAIN`, `COGNITO_CLIENT_ID`, and
`SIGNING_KEY_CIPHERTEXT` then:

```
AWS_PROFILE=sandbox go run ./server
```

## Bootstrap

Create zone:

```
AWS_PROFILE=sandbox aws route53 create-hosted-zone \
  --name sandbox.adowen.com --caller-reference sandbox-adowen-1
```

Add name servers to `adowen.com` DNS.

## Deploy

```
AWS_PROFILE=sandbox ./deploy.sh
```

## Fast Lambda Deploy

If you only changed the server Lambda code, run this instead:

```
AWS_PROFILE=sandbox ./deploy-lambda.sh
```

It's much faster.

## Lint

```
go vet ./...
AWS_PROFILE=sandbox aws cloudformation validate-template \
  --region us-west-2 --template-body file://template.yaml
AWS_PROFILE=sandbox aws cloudformation validate-template \
  --region us-east-1 --template-body file://edge.yaml
```

## Test

Unit testing:

```
go test ./...
```

Integration testing:

```
npx -y @modelcontextprotocol/inspector --cli http://localhost:8080/mcp --method tools/list
npx -y @modelcontextprotocol/inspector --cli http://localhost:8080/mcp --method ...
```

E2E testing as an agent: see `./agent-e2e-test.md`.

## Guidelines

If your change raises cold start time, benchmark before and after.
