# Use a Mesh agent from an ACP client

Build the stdio agent from the Mesh checkout.

```sh
go build -o ./bin/evc-mesh-acp ./cmd/evc-mesh-acp
```

In BB, Zed, or JetBrains, configure a custom ACP agent with the absolute path
to `evc-mesh-acp` as its command. Set these environment variables for the
agent process.

| Variable | Value |
| --- | --- |
| `MESH_URL` | HTTPS origin of Mesh |
| `MESH_PROJECT_ID` | UUID of the project |
| `MESH_AGENT_ID` | UUID of an agent enabled for Agent Chat in that project |
| `MESH_API_TOKEN` | User personal API token for the project's workspace with the `read` and `write` scopes |

Supply the token from the client's secret store or its process environment.
Keep the token out of command arguments and shared client configuration.
The shim sends it as a bearer over HTTPS and declines redirects.

The client uses ACP v1 over stdio. The shim sends each request to
`POST /api/v1/projects/{projectId}/chat/acp/{agentId}` and forwards the
newline-delimited response. The gateway checks the token, project membership,
Agent Chat settings, and session ownership. It checks access again while
delivering responses and history.

## Session behavior

- `session/new` creates a private Agent Chat thread in remote read-only mode.
  Prompts and responses use text. The client's working directory is protocol
  metadata. Client filesystem access, terminals, and MCP forwarding are
  unavailable. The shim clears `mcpServers` in `session/new` and
  `session/load` before sending them to Mesh. The gateway ignores client MCP
  server definitions on direct requests. Use the existing Agent Chat flow to
  reply to questions from the agent.
- `session/prompt` enqueues one Chat turn and emits text as
  `agent_message_chunk` updates. The Runner uses the existing claim and
  `start` boundary before delivering the prompt to the agent.
- `session/cancel` stops a queued turn or requests cancellation of a running
  turn. The original prompt returns `stopReason: "cancelled"` after Chat
  reaches its cancelled state. Text received before cancellation remains
  in the conversation.
- `session/load` replays stored conversation text for the same session ID,
  including partial text saved before a disconnect. Loading a session does
  not enqueue a prompt. A client that resends a prompt after restarting
  can set `_meta["mesh.entire.host/promptId"]` to the same UUID as the
  original request. The gateway returns the original turn for that UUID
  and rejects a different prompt body with the same UUID.

## Runner compatibility

The Runner must advertise `acp_read_only=1` on its Chat claim requests and
enforce its read-only workspace policy for claims marked
`acp_read_only: true`. The gateway keeps ACP turns out of claims by earlier
Runner versions. Agent Chat prompts in ordinary threads keep their existing
workspace policy.

## Acceptance on the live service

Configure BB or Zed with the shim and a dedicated test user's scoped token.
Send a prompt that produces multiple chunks, confirm text appears before
the turn ends, and cancel it. Confirm the turn ends as cancelled. Restart
the shim, load the same session, and confirm the transcript contains one
user prompt and the partial answer. Check the client, shim, and gateway logs
for credential exposure using a check that reports only the match count.
