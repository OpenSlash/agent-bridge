package remote

import "github.com/OpenSlash/agent-bridge/protocol"

// Session is the runtime-independent handle used by embedding hosts.
//
// Implementations:
//   - *Service    native Claude Code / Codex app-server sessions
//   - *PTYSession generic terminal CLIs (Gemini, dsh, ...)
//
// A host keeps a Session and forwards protocol messages to its clients; the
// transport (WebSocket, relay, terminal) is not part of this interface.
type Session interface {
	SendInput(string) error
	Interrupt() error
	RespondPermission(protocol.PermissionResponsePayload) error
	Stop() error
	SessionID() string
	RuntimeID() string
	RuntimeSessionID() string
}

var (
	_ Session = (*Service)(nil)
	_ Session = (*PTYSession)(nil)
	_ Session = (*ACPSession)(nil)
)
