# Agent end to end test

Use the deployed Knowlark as a new user. Report any bugs. Broken UX counts as a
bug.

1. Pick a browser session name that no other agent uses. Start every
   `agent-browser` command with `AGENT_BROWSER_SESSION=<name>`.

2. Read the outputs of the deployment:

   ```
   AWS_PROFILE=sandbox ./read-terraform-outputs.sh
   ```

   Read `site_url`, `mcp_url`, `test_email_address`, and `test_bucket`.

3. Run `agent-browser open --headless <site_url>`.

4. Follow every link and button. Visit every page.

5. Open `<site_url>/sign-in`.

6. Enter a bad email address.

7. Enter `<test_email_address>`. Knowlark emails a one-time password to that
   address.

8. Wait 15 seconds.

9. Run this command. It lists the emails, oldest first.

   ```
   AWS_REGION=us-west-2 AWS_PROFILE=sandbox \
     aws s3 ls s3://<test_bucket>/mail/ | sort
   ```

   Run this command with the key of the newest email. Read the one-time password
   from the email body.

   ```
   AWS_REGION=us-west-2 AWS_PROFILE=sandbox \
     aws s3 cp s3://<test_bucket>/mail/<key> -
   ```

10. Enter a wrong one-time password.

11. Ask for a fresh one-time password.

12. Repeat steps 8 and 9.

13. Enter the fresh one-time password. Sign in.

14. Run `AWS_PROFILE=sandbox ./mcp.sh <mcp_url> --method tools/list` in the
    background. The script runs the MCP Inspector CLI against the MCP endpoint.
    The script prints `Please navigate to: <url>`, then waits for you to
    authorize it.

15. Open `<url>` in your browser session.

16. Read the consent page. Approve it.

17. Read the output of the command from step 14. Confirm that the client reaches
    the tools.

18. Simulate a conversation between a user and yourself and the MCP. Call each
    tool with this command:

    ```
    AWS_PROFILE=sandbox ./mcp.sh <mcp_url> --method tools/call \
      --tool-name <name> --tool-arg <key>=<value>
    ```

    These runs reuse the stored access token, so they do not need the browser.
    In that conversation:

    - Start a session.
    - Add learning material.
    - Answer quiz questions.
    - Get some answers right and some wrong.
    - Dispute a mark.
    - Start a second session.
    - Add learning material.
    - Start a third session.
    - Answer a quiz question.

19. Read the `sub` claim from the access token:

    ```
    jq -r '.servers[].byIssuer[].tokens.access_token' \
      .mcp-state/.mcp-inspector/storage/oauth.json |
      awk -F. '{p=$2; while (length(p) % 4) p = p "="; print p}' |
      tr '_-' '/+' | base64 -d | jq -r .sub
    ```

20. Run the delete command with the `sub` claim:

    ```
    AWS_PROFILE=sandbox ./invoke-ops.sh \
      '{"command": "delete-user", "user_id": "<sub>"}'
    ```

21. Run `agent-browser close`.

22. Report the issues that you found. Do not report anything else about the end
    to end test. Users seeing a raw error message is not a problem - don't
    report it.
