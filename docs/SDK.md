# Agent Bridge SDK

Agent Bridge exposes two layers:

- `github.com/OpenSlash/agent-bridge/protocol` — transport-agnostic wire
  messages shared by desktop, mobile, relay and host implementations.
- `github.com/OpenSlash/agent-bridge/runtime` — process/runtime bridge that
  owns an agent CLI or app-server and turns it into protocol messages.

## Local bidirectional session

Use `runtime.LocalSession` when the host itself serves the client (no relay):

```go
session := remote.NewLocalSession()
defer session.Stop()

id, err := session.Start(remote.Config{
    Command:          "codex",
    WorkingDir:       "/work/project",
    RuntimeSessionID: "01a215f6-1203-7152-bbe1-4c5d3f5a78e5",
    Resume:           true,
    PermissionMode:   protocol.PermissionModeDefault,
    SandboxMode:      protocol.SandboxModeWorkspaceWrite,
}, func(message protocol.Message) error {
    // Forward to WebSocket/SSE/mobile.
    return nil
})
if err != nil {
    panic(err)
}

_ = session.Input("continue the refactor")
_ = session.Interrupt()
```

`Start` detects the runtime from `Command`:

- `codex` uses the Codex app-server protocol and keeps the thread live.
- `claude` uses Claude Code stream-json.
- additional runtimes are added as adapters.

## Protocol

Clients exchange `protocol.Message` frames. The important fields are:

```text
type       message type
sid        stable session id
payload    type-specific payload
```

Messages flow in both directions:

```text
host -> client   text, turn-start, turn-end, permission-request,
                 session-lifecycle, session-created, ...
client -> host   input, control, permission-response,
                 session-config, session-action, ...
```

`text.payload.data` is base64-encoded terminal/output bytes so the SDK stays
independent of a particular display. Use `runtime.NewDisplayParser()` when a
chat-style client needs structured text.

## Adapters

A runtime adapter must provide:

```text
Detect/Start/Attach
SendInput
Interrupt
Permissions
History
Capabilities
```

Current adapters: Claude Code and Codex. A generic PTY adapter and an ACP
adapter are the next additions so any CLI or ACP agent can be hosted without
changing the protocol.

## Generic PTY sessions

CLIs without a native protocol (Gemini CLI, dsh, or any interactive terminal
tool) can run under a pseudo-terminal:

```go
session := remote.NewPTYSession()
id, err := session.Start(remote.PTYConfig{
    Command:    "gemini",
    Args:       []string{"--sandbox"},
    WorkingDir: "/work/project",
}, sink)
defer session.Stop()

_ = session.SendInput("continue")
_ = session.Interrupt() // Ctrl-C
```

Frames are `text` with base64-encoded terminal bytes. Clients can render a
terminal directly or pass the bytes through `runtime.NewDisplayParser()`.

