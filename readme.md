# Cram MCP

Cram MCP lets you cram knowledge into your human brain as fast as possible via
MCP.

You talk to your agent to add study material to a knowledge base, and the agent
quizzes you on it using mastery learning and spaced repetition.

## Design

See `./design.md` for high-level explanation of tools and workflows.

## System requirements

- Go 1.26 or later.
- Node.js 20 or later.
- Prettier 3.9 or later
- shfmt 3.13 or later.
- Terraform 1.11 or later.
- jq.
- AWS CLI.
- agent-browser.
- curl.
- nc.
- AWS account with admin permission.

## First time setup

Create zone:

```
AWS_PROFILE=sandbox aws route53 create-hosted-zone \
  --name sandbox.adowen.com --caller-reference sandbox-adowen-1
```

Add name servers to `adowen.com` DNS.

Deploy CI and app:

```
AWS_PROFILE=sandbox ./deploy-ci.sh
AWS_PROFILE=sandbox ./deploy-app-via-ci.sh
```

## Deploy CI

```
AWS_PROFILE=sandbox ./deploy-ci.sh
```

## Deploy app

```
AWS_PROFILE=sandbox ./deploy-app-via-ci.sh
```

This also runs the tests.

## Ops

The ops Lambda runs admin commands:

```
AWS_PROFILE=sandbox ./invoke-ops.sh migrate
AWS_PROFILE=sandbox ./invoke-ops.sh delete-user <user-id>
```

## Lint

```
./lint.sh
```

## E2E Test

Follow steps in `./agent-e2e-test.md`.

## Guidelines

- One wide log per request.
- Max 80 characters per line.
- Function names must be actions, not things.
- Top-level names must be unambiguous.
- Keep error handling simple. Let errors bubble up to the client.
- Do not run Cram locally.
