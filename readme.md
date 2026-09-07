# Knowlark

Knowlark is an MCP server that lets you use spaced repetition and mastery
learning to study efficiently.

## System requirements

- Go 1.26 or later.
- Node.js 20 or later.
- Prettier 3.9 or later
- shfmt 3.13 or later.
- Terraform 1.11 or later.
- TFLint 0.64 or later.
- jq.
- AWS CLI.
- agent-browser.
- Inkscape 1.4 or later.
- curl.
- nc.
- AWS account with admin permission.

## First time setup

Create the roles that CI assumes:

```
./bootstrap.sh
```

## Deploy

GitHub actions deploys the `main` branch to `https://knowlark.com`.

## Test

Push a branch to GitHub so GitHub actions can run tests.

Do not run `go test` manually.

## Run locally

```
AWS_PROFILE=sandbox ./dev.sh 8080
```

This is mostly for UI work.

## Monitoring

UptimeRobot polls `GET /health`.

## Ops

The ops Lambda runs admin commands:

```
AWS_PROFILE=sandbox ./invoke-ops.sh \
  '{"command": "delete-user", "user_id": "<user-id>"}'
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
- Keep `if` conditions short enough to fit on one line.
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
- Do not deploy by hand. Only GitHub actions deploys.
- Always squash merge into main branch.
