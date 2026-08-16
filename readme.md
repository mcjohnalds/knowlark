# Cram MCP

Cram MCP lets you cram knowledge into your human brain as fast as possible via
MCP.

You talk to your agent to add study material to a knowledge base, and the agent
quizzes you on it using mastery learning and spaced repetition.

## Bootstrap

Create zone:

```
AWS_PROFILE=sandbox aws route53 create-hosted-zone \
  --name sandbox.adowen.com --caller-reference sandbox-adowen-1
```

Add name servers to `adowen.com` DNS.

## Email

Verify the address that the end to end test signs in with, run this command:

```
AWS_PROFILE=sandbox aws sesv2 create-email-identity \
  --region us-west-2 --email-identity john@adowen.com
```

Then click the link that AWS emails.

Before real users sign in, request production access for SES.

## Deploy

```
AWS_PROFILE=sandbox ./deploy.sh
```

## Fast Lambda Deploy

If you only changed the Go code, run this instead. It updates the Lambdas
quickly.

```
AWS_PROFILE=sandbox ./deploy-lambda.sh
```

## Ops

The ops Lambda runs admin commands:

```
AWS_PROFILE=sandbox ./invoke-ops.sh migrate
AWS_PROFILE=sandbox ./invoke-ops.sh delete-user <user-id>
```

## Test

```
AWS_PROFILE=sandbox ./test.sh
```

## E2E Test

Follow steps in `./agent-e2e-test.md`.

## Guidelines

If your change raises cold start time, benchmark before and after.
