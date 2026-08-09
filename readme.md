# Cram MCP

Cram MCP lets you cram knowledge into your human brain as fast as possible via
MCP.

You talk to your agent to add study material to a knowledge base, and the agent
quizzes you on it using mastery learning and spaced repetition.

## Run

```
go run .
```

The server listens on `localhost:8080` and serves MCP over streamable HTTP at
`/mcp`. Set `ADDR` to listen elsewhere.

There is no auth yet, and the knowledge base lives in memory, so everything is
lost when the process exits.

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
