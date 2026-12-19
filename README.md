# Agent Bridge

Agent Bridge provides shared protocol and runtime packages for proxying Codex
and Claude CLI sessions over remote transports.

## Packages

- `protocol` - wire message types and payload contracts.
- `runtime` - session runtime, process bridge, attached mode, permissions, and
  resource helpers.
- `acp` - Agent Client Protocol client over stdio: protocol negotiation (v1 and
  v2), session new/load/resume, prompts, session updates, permission requests
  and MCP server configuration. Hosts keep the policy: which tools to allow and
  where files may go.

## Live ACP settings

`ACPSession` sends a complete `acp_settings` array on its catalog keepalives.
An empty array clears previous choices; missing means no update. Render the
reported names and descriptions as plain text. Use `SetACPSetting(kind, id,
value)` with the IDs from that snapshot. Legacy `mode`, `select` (including
grouped choices) and `boolean` are supported. Boolean IDs are `true` and
`false` strings; the runtime sends JSON booleans to the agent. Model selection
still uses `Models` and `SetModel`. Wait for the next catalog before changing
the displayed selection. Choices and modes may change on any agent update.

## Development

```bash
go test ./...
```

## Module

```go
module github.com/OpenSlash/agent-bridge
```

## License

Agent Bridge is licensed under the Apache License, Version 2.0. See `LICENSE`.
