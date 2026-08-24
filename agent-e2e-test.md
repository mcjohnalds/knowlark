# Agent end to end test

Use the deployed Knowlark as a new user. Report any bugs. Broken UX counts as a
bug.

Drive the site with `agent-browser --headless`.

## 1. Visit the site

Read the site URL from the `terraform/app` outputs.

Open the landing page. Follow every link and button. Visit every page.

## 2. Sign in

Read the test email address from the `terraform/app` outputs.

Enter a bad email address.

Enter the test email address. Knowlark emails a one-time password to that
address. The `knowlark-inbox` Lambda writes the email to CloudWatch Logs. Read
the password there. The email takes about 15 seconds to arrive.

Enter a wrong one-time password.

Then enter a fresh password and sign in.

## 3. Connect an agent

Read the MCP Inspector client id from the `terraform/app` outputs.

Run `@modelcontextprotocol/inspector` with the `--cli` flag. Without the flag it
opens a web browser.

Connect the inspector to the MCP endpoint through the OAuth flow. Approve the
consent page. Confirm that the client reaches the tools.

## 4. Study

Simulate a conversation between a user and yourself and the MCP.

- Start a session.
- Add learning material.
- Answer quiz questions.
- Get some answers right and some wrong.
- Dispute a mark.
- Start a second session.
- Add learning material.
- Start a third session.
- Answer a quiz question.

## 5. Clean up

Read the `sub` claim from the access token. Delete that user with
`./invoke-ops.sh delete-user <user-id>`.

Close the browser.

## 6. Report

Report if you noticed any issues.

Do not report anything else about the E2E test.
