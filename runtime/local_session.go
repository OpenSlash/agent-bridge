package remote

import (
	"fmt"
	"strings"

	"github.com/OpenSlash/agent-bridge/protocol"
)

// LocalSession is the embedding-friendly API for running a bidirectional
// agent session without a relay server.
//
// It wraps a Service started with StartLocal: callers receive every protocol
// message through Sink, send user turns with Input, and answer permission
// requests with RespondPermission.
type LocalSession struct {
	service *Service
}

// NewLocalSession returns a ready-to-start local proxy.
func NewLocalSession() *LocalSession {
	return &LocalSession{service: NewService()}
}

// Start launches the CLI or app-server for cfg and streams its protocol
// messages to sink. It returns the stable Tandemesh/Veilo session id.
func (s *LocalSession) Start(cfg Config, sink func(protocol.Message) error) (string, error) {
	if s == nil || s.service == nil {
		return "", fmt.Errorf("local session is nil")
	}
	return s.service.StartLocal(&cfg, sink)
}

// Input sends a user turn to the running agent.
func (s *LocalSession) Input(text string) error {
	if s == nil || s.service == nil {
		return fmt.Errorf("local session is nil")
	}
	if strings.TrimSpace(text) == "" {
		return fmt.Errorf("input is required")
	}
	return s.service.SendInput(text)
}

// Interrupt asks the current turn to stop.
func (s *LocalSession) Interrupt() error {
	if s == nil || s.service == nil {
		return fmt.Errorf("local session is nil")
	}
	return s.service.Interrupt()
}

// RespondPermission resolves a permission-request message.
func (s *LocalSession) RespondPermission(response protocol.PermissionResponsePayload) error {
	if s == nil || s.service == nil {
		return fmt.Errorf("local session is nil")
	}
	return s.service.RespondPermission(response)
}

// Stop terminates the underlying agent process.
func (s *LocalSession) Stop() error {
	if s == nil || s.service == nil {
		return nil
	}
	return s.service.Stop()
}

// SessionID is the stable proxy session id.
func (s *LocalSession) SessionID() string {
	if s == nil || s.service == nil {
		return ""
	}
	return s.service.SessionID()
}

// RuntimeSessionID is the agent-native id (Codex thread id, Claude session id).
func (s *LocalSession) RuntimeSessionID() string {
	if s == nil || s.service == nil {
		return ""
	}
	return s.service.RuntimeSessionID()
}

// Runtime reports the detected runtime ("codex" or "claude").
func (s *LocalSession) Runtime() string {
	if s == nil || s.service == nil {
		return ""
	}
	return s.service.RuntimeID()
}
