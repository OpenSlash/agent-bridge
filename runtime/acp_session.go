package remote

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/OpenSlash/agent-bridge/acp"
	"github.com/OpenSlash/agent-bridge/protocol"
	"github.com/google/uuid"
)

// ACPConfig describes an Agent Client Protocol server launched over stdio.
// dsh (`dsh-acp-server`), Gemini CLI and other ACP agents use this transport.
type ACPConfig struct {
	Command    string
	Args       []string
	WorkingDir string
	Env        []string
	SessionID  string // resume this ACP session when set
	// MCPServers are handed to the session.
	MCPServers []acp.MCPServer
}

// ACPSession is a live ACP client. It maps ACP session/update notifications to
// protocol messages and forwards user prompts as session/prompt requests. The
// protocol itself is the acp package's; this type turns it into a Session.
type ACPSession struct {
	activity  activityObserver
	mu        sync.Mutex
	cmd       *exec.Cmd
	client    *acp.Client
	protocol  int
	sessionID string
	command   string
	sink      func(protocol.Message) error
	done      chan struct{}
	ctx       context.Context
	cancel    context.CancelFunc
	stopped   bool

	// Serialize client settings writes without blocking agent notifications.
	settingsMu sync.Mutex

	permReqs map[string]acpPermissionRequest
	turn     *acpTurn
	state    acpState
}

// acpPermissionRequest is a permission request waiting for the user.
type acpPermissionRequest struct {
	params json.RawMessage
	reply  chan bool
}

// acpTurn is the prompt in progress: the end it waits for, and the messages
// already streamed in chunks, which v2 agents repeat whole at the end.
type acpTurn struct {
	*acp.Turn
	chunked map[string]bool
}

// NewACPSession creates an unstarted ACP client.
func NewACPSession() *ACPSession {
	return &ACPSession{}
}

// Start launches the ACP server, performs initialize and creates or resumes a
// session, then streams updates to sink.
func (s *ACPSession) Start(cfg ACPConfig, sink func(protocol.Message) error) (string, error) {
	if strings.TrimSpace(cfg.Command) == "" {
		return "", fmt.Errorf("command is required")
	}
	if sink == nil {
		return "", fmt.Errorf("message sink is required")
	}
	cmd := exec.Command(cfg.Command, cfg.Args...)
	if cfg.WorkingDir != "" {
		cmd.Dir = cfg.WorkingDir
	}
	if len(cfg.Env) > 0 {
		cmd.Env = append(cmd.Environ(), cfg.Env...)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return "", err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return "", err
	}
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("start ACP server: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	s.cmd = cmd
	s.command = cfg.Command
	s.sink = sink
	s.done = make(chan struct{})
	s.ctx, s.cancel = ctx, cancel
	s.stopped = false
	s.permReqs = map[string]acpPermissionRequest{}
	s.mu.Unlock()

	client := acp.NewClient(stdin, stdout, acp.Handlers{Notify: s.handleNotification, Request: s.handleRequest})
	s.mu.Lock()
	s.client = client
	s.mu.Unlock()
	go func() { _, _ = io.Copy(io.Discard, stderr) }()
	go func() {
		_ = cmd.Wait()
		close(s.done)
	}()

	version, _, err := acp.Initialize(ctx, client, "auto", acp.ClientInfo{Name: "agent-bridge"})
	if err != nil {
		_ = s.Stop()
		return "", fmt.Errorf("ACP initialize: %w", err)
	}
	cwd := cfg.WorkingDir
	var raw json.RawMessage
	var switched bool
	sessionID := cfg.SessionID
	if sessionID != "" {
		if raw, err = acp.ResumeSession(ctx, client, version, sessionID, cwd, cfg.MCPServers); err != nil {
			_ = s.Stop()
			return "", fmt.Errorf("ACP session/load: %w", err)
		}
	} else {
		if sessionID, raw, err = acp.NewSession(ctx, client, version, cwd, cfg.MCPServers); err != nil {
			_ = s.Stop()
			return "", fmt.Errorf("ACP session/new: %w", err)
		}
		// In auto mode Claude's adapter denies every tool on its own; in
		// default it asks, and the request reaches the user.
		_, switched, _ = acp.LeaveAutoMode(ctx, client, sessionID, raw)
	}
	s.mu.Lock()
	s.protocol = version
	s.sessionID = sessionID
	s.state.applySession(raw)
	if switched {
		s.state.setMode("default")
	}
	s.mu.Unlock()
	s.emitState()
	return sessionID, nil
}

func (s *ACPSession) handleNotification(method string, params json.RawMessage) {
	if method != "session/update" {
		return
	}
	update, ok := acp.DecodeUpdate(params)
	if !ok {
		return
	}
	s.mu.Lock()
	turn := s.turn
	foreign := s.sessionID != "" && update.SessionID != "" && update.SessionID != s.sessionID
	s.mu.Unlock()
	if foreign {
		return
	}
	if turn != nil {
		turn.Observe(update)
	}
	switch update.Type {
	case acp.UpdateToolCall, acp.UpdateToolCallUpdate, acp.UpdatePlan:
		if s.activity.notify(update.Type, update.Raw) {
			return
		}
	}
	switch update.Type {
	case acp.UpdateMessageChunk:
		if turn != nil && update.MessageID != "" {
			s.mu.Lock()
			turn.chunked[update.MessageID] = true
			s.mu.Unlock()
		}
		s.emitText(update.Text, false)
	case acp.UpdateMessage:
		s.mu.Lock()
		seen := turn != nil && update.MessageID != "" && turn.chunked[update.MessageID]
		s.mu.Unlock()
		if !seen {
			s.emitText(update.Text, false)
		}
	case acp.UpdateThoughtChunk:
		s.emitText(update.Text, true)
	case acp.UpdateToolCall:
		if title := strings.TrimSpace(update.ToolName); title != "" {
			s.emitText("[tool] "+title, true)
		}
	case acp.UpdateCommands:
		var u struct {
			Commands json.RawMessage `json:"availableCommands"`
		}
		if json.Unmarshal(update.Raw, &u) == nil {
			s.mu.Lock()
			s.state.applyCommands(u.Commands)
			s.mu.Unlock()
		}
	case acp.UpdateCurrentMode:
		var u struct {
			ModeID string `json:"currentModeId"`
		}
		if json.Unmarshal(update.Raw, &u) == nil && u.ModeID != "" {
			s.mu.Lock()
			s.state.setMode(u.ModeID)
			s.mu.Unlock()
			s.emitState()
		}
	case acp.UpdateConfigOptions:
		var u struct {
			ConfigOptions []acpConfigOption `json:"configOptions"`
		}
		if json.Unmarshal(update.Raw, &u) == nil && u.ConfigOptions != nil {
			s.mu.Lock()
			s.state.applyConfigOptions(u.ConfigOptions)
			s.mu.Unlock()
			s.emitState()
		}
	case acp.UpdateCurrentModel:
		var u struct {
			ModelID string `json:"currentModelId"`
		}
		if json.Unmarshal(update.Raw, &u) == nil && u.ModelID != "" {
			s.mu.Lock()
			s.state.currentModel = u.ModelID
			s.mu.Unlock()
			s.emitState()
		}
	}
}

// handleRequest answers the agent's requests. A permission request waits for
// the user's answer; files and terminals are not offered to the agent.
func (s *ACPSession) handleRequest(method string, params json.RawMessage) (any, *acp.Error) {
	if method != "session/request_permission" {
		return nil, &acp.Error{Code: acp.MethodNotFound, Message: "method not supported by bridge: " + method}
	}
	tool, _ := acp.PermissionRequest(params)
	requestID := "acp-" + uuid.NewString()
	request := acpPermissionRequest{params: params, reply: make(chan bool, 1)}
	s.mu.Lock()
	s.permReqs[requestID] = request
	sink, ctx := s.sink, s.ctx
	s.mu.Unlock()
	if sink != nil {
		_ = sink(protocol.Message{
			Type:    protocol.TypePermissionRequest,
			Payload: protocol.PermissionRequestPayload{RequestID: requestID, Tool: tool, Summary: tool},
		})
	}
	select {
	case approved := <-request.reply:
		return acp.PermissionOutcome(params, approved), nil
	case <-ctx.Done():
		return acp.PermissionOutcome(params, false), nil
	}
}

func (s *ACPSession) emitText(text string, thinking bool) {
	// Blank text counts: a streamed reply may send a space or a line break
	// on its own.
	if text == "" {
		return
	}
	s.mu.Lock()
	sink := s.sink
	s.mu.Unlock()
	if sink != nil {
		_ = sink(protocol.Message{
			Type:    protocol.TypeText,
			Payload: protocol.TextPayload{Data: text, Thinking: thinking},
		})
	}
}

// call sends a request on the session's connection.
func (s *ACPSession) call(method string, params any, timeout time.Duration) (json.RawMessage, error) {
	s.mu.Lock()
	client, ctx := s.client, s.ctx
	s.mu.Unlock()
	if client == nil {
		return nil, fmt.Errorf("session not started")
	}
	return client.Call(ctx, method, params, timeout)
}

// SendInput starts a prompt turn; the turn's end arrives as a turn-end frame.
func (s *ACPSession) SendInput(text string) error {
	s.mu.Lock()
	sessionID, client, ctx, version, sink := s.sessionID, s.client, s.ctx, s.protocol, s.sink
	turn := &acpTurn{Turn: acp.NewTurn(), chunked: map[string]bool{}}
	s.turn = turn
	s.mu.Unlock()
	if sessionID == "" || client == nil {
		return fmt.Errorf("session not started")
	}
	go func() {
		_ = sink(protocol.Message{Type: protocol.TypeTurnStart, Payload: protocol.TurnStartPayload{TurnID: uuid.NewString()}})
		stopReason, err := turn.Prompt(ctx, client, version, sessionID, acp.PromptBlocks(text), 10*time.Minute)
		status := "completed"
		switch {
		case err != nil:
			// A failed prompt (bad credentials, a crashed agent) would otherwise
			// look like a turn that finished with nothing to say.
			status = "failed"
			_ = sink(protocol.Message{Type: protocol.TypeError, Payload: protocol.ErrorPayload{Code: "acp_prompt", Message: err.Error()}})
		case stopReason == "cancelled":
			status = "cancelled"
		}
		_ = sink(protocol.Message{Type: protocol.TypeTurnEnd, Payload: protocol.TurnEndPayload{Status: status}})
	}()
	return nil
}

// RespondPermission answers the pending ACP request.
func (s *ACPSession) RespondPermission(response protocol.PermissionResponsePayload) error {
	s.mu.Lock()
	request, ok := s.permReqs[response.RequestID]
	delete(s.permReqs, response.RequestID)
	s.mu.Unlock()
	if ok {
		request.reply <- response.Approved
	}
	return nil
}

// Interrupt sends session/cancel.
func (s *ACPSession) Interrupt() error {
	s.mu.Lock()
	sessionID, client := s.sessionID, s.client
	s.mu.Unlock()
	if sessionID == "" || client == nil {
		return fmt.Errorf("session not started")
	}
	return acp.Cancel(client, sessionID)
}

// Stop closes the ACP transport and process; pending permission requests
// are denied.
func (s *ACPSession) Stop() error {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return nil
	}
	s.stopped = true
	cmd, cancel := s.cmd, s.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
	return nil
}

// SessionID returns the ACP session id.
func (s *ACPSession) SessionID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionID
}

// RuntimeID reports the ACP server command.
func (s *ACPSession) RuntimeID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.command == "" {
		return "acp"
	}
	return "acp:" + strings.TrimSpace(s.command)
}

// RuntimeSessionID is the ACP session id, usable for session/load.
func (s *ACPSession) RuntimeSessionID() string { return s.SessionID() }

// Done is closed when the ACP server exits.
func (s *ACPSession) Done() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.done
}
