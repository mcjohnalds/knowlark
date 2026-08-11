# Cram MCP

Cram MCP lets you cram knowledge into your human brain as fast as possible via
MCP.

You talk to your agent to add study material to a knowledge base, and the agent
quizzes you on it using mastery learning and spaced repetition.

## Run

```
go run .
```

## Deploy

```
AWS_PROFILE=sandbox ./deploy.sh
```

The hosted zone for `sandbox.adowen.com` belongs to the account rather than to
Cram, so create it by hand, once:

```
AWS_PROFILE=sandbox aws route53 create-hosted-zone \
  --name sandbox.adowen.com --caller-reference sandbox-adowen-1
```

`adowen.com` is at Cloudflare. Add the four name servers it prints there as an
`NS` record set on `sandbox`, DNS only.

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

E2E testing as an agent, see `./agent-e2e-test.md`.
