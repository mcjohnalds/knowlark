# Knowlark

Knowlark is an MCP server that lets you use spaced repetition and mastery
learning to study efficiently.

## System requirements

- Go 1.26 or later.
- Node.js 20 or later.
- Prettier 3.9 or later
- shfmt 3.13 or later.
- Terraform 1.11 or later.
- jq.
- AWS CLI.
- agent-browser.
- Inkscape 1.4 or later.
- curl.
- nc.
- AWS account with admin permission.

## First time setup

If Route 53 has no `sandbox.adowen.com` hosted zone, create one. Then add the
name servers of that zone to `adowen.com`.

Create the role that GitHub Actions assumes:

```
AWS_PROFILE=sandbox ./create-ci-role.sh
```

## Workspaces

CI deploys a Terraform workspace for every branch.

## Run tests

Push to a branch to let CI run tests.

## Deploy the app

Push to the `main` branch to let CI deploy the app.

## Run locally

```
AWS_PROFILE=sandbox ./dev.sh 8080
```

This starts the main server locally. It connects to the sandbox DSQL cluster.
Instead of sending emails via SES, it just logs.

## Ops

The ops Lambda runs admin commands:

```
AWS_PROFILE=sandbox ./invoke-ops.sh delete-user <user-id>
```

## Icons

If you edit `internal/site/lark.svg`, regenerate the icons:

```
./icons.sh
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
- Put callers above the helpers they call. Keep a type, its constructor, and its
  methods together.
- Function names must be actions, not things.
- If a function takes too many options, use an options struct.
- Top-level names must be unambiguous.
- Keep error handling simple. Let errors bubble up to the client.
- Do not copy implementation code from Foo into TestFoo.
- Name every field in a struct literal.
- Do not run tests locally.
- Check `robots.txt` and `sitemap.xml` after you change any route path.
- Do not manually deploy or run migrations. Only CI can do that.
