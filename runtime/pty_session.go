package remote

import (
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/OpenSlash/agent-bridge/protocol"
	"github.com/aymanbagabas/go-pty"
	"github.com/google/uuid"
)

// PTYConfig describes a generic terminal agent. It is the adapter for CLIs
// that do not expose a native/JSON protocol (Gemini CLI, dsh, and any other
// interactive tool).
type PTYConfig struct {
	Command    string
	Args       []string
	WorkingDir string
	Env        []string
	Cols       int
	Rows       int
}

// PTYSession proxies a CLI running under a pseudo-terminal. Text frames carry
// base64-encoded terminal bytes, so clients can render a terminal or apply a
// display parser.
type PTYSession struct {
	mu        sync.Mutex
	pty       pty.Pty
	cmd       *pty.Cmd
	sessionID string
	command   string
	done      chan struct{}
	stopped   bool
}

// NewPTYSession creates an unstarted terminal session.
func NewPTYSession() *PTYSession {
	return &PTYSession{}
}

// Start launches the command and starts forwarding terminal output to sink.
func (s *PTYSession) Start(cfg PTYConfig, sink func(protocol.Message) error) (string, error) {
	if strings.TrimSpace(cfg.Command) == "" {
		return "", fmt.Errorf("command is required")
	}
	if sink == nil {
		return "", fmt.Errorf("message sink is required")
	}
	command := cfg.Command
	if resolved, err := exec.LookPath(command); err == nil {
		command = resolved
	}

	terminal, err := pty.New()
	if err != nil {
		return "", fmt.Errorf("create pty: %w", err)
	}
	cols, rows := cfg.Cols, cfg.Rows
	if cols <= 0 {
		cols = 120
	}
	if rows <= 0 {
		rows = 40
	}
	_ = terminal.Resize(cols, rows)

	cmd := terminal.Command(command, cfg.Args...)
	if cfg.WorkingDir != "" {
		cmd.Dir = cfg.WorkingDir
	}
	if len(cfg.Env) > 0 {
		cmd.Env = append(os.Environ(), cfg.Env...)
	}
	if err := cmd.Start(); err != nil {
		_ = terminal.Close()
		return "", fmt.Errorf("start %s under pty: %w", cfg.Command, err)
	}

	sessionID := uuid.NewString()
	s.mu.Lock()
	s.pty = terminal
	s.cmd = cmd
	s.sessionID = sessionID
	s.command = cfg.Command
	s.done = make(chan struct{})
	s.stopped = false
	s.mu.Unlock()

	go s.readLoop(terminal, sink)
	go func() {
		_ = cmd.Wait()
		close(s.done)
	}()
	return sessionID, nil
}

func (s *PTYSession) readLoop(terminal pty.Pty, sink func(protocol.Message) error) {
	buffer := make([]byte, 32*1024)
	for {
		n, err := terminal.Read(buffer)
		if n > 0 {
			_ = sink(protocol.Message{
				Type:    protocol.TypeText,
				Payload: protocol.TextPayload{Data: base64.StdEncoding.EncodeToString(buffer[:n])},
			})
		}
		if err != nil {
			return
		}
	}
}

// Input writes a line to the terminal.
func (s *PTYSession) Input(text string) error {
	s.mu.Lock()
	terminal := s.pty
	s.mu.Unlock()
	if terminal == nil {
		return fmt.Errorf("session not started")
	}
	if _, err := terminal.Write([]byte(text + "\r")); err != nil {
		return err
	}
	return nil
}

// SendInput matches the Service input API used by embedding hosts.
func (s *PTYSession) SendInput(text string) error { return s.Input(text) }

// Interrupt sends Ctrl-C.
func (s *PTYSession) Interrupt() error {
	s.mu.Lock()
	terminal := s.pty
	s.mu.Unlock()
	if terminal == nil {
		return fmt.Errorf("session not started")
	}
	_, err := terminal.Write([]byte{3})
	return err
}

// RespondPermission is a no-op for raw terminals.
func (s *PTYSession) RespondPermission(protocol.PermissionResponsePayload) error {
	return nil
}

// Stop terminates the terminal and the child process.
func (s *PTYSession) Stop() error {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return nil
	}
	s.stopped = true
	terminal := s.pty
	done := s.done
	s.mu.Unlock()

	if terminal != nil {
		_ = terminal.Close()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
	return nil
}

// SessionID returns the proxy session id.
func (s *PTYSession) SessionID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionID
}

// RuntimeID reports the executable name so the host can advertise it.
func (s *PTYSession) RuntimeID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.command == "" {
		return "pty"
	}
	return "pty:" + strings.TrimSpace(s.command)
}

// RuntimeSessionID is empty for a generic terminal.
func (s *PTYSession) RuntimeSessionID() string { return "" }

// Done is closed when the child process exits.
func (s *PTYSession) Done() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.done
}
