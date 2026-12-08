package remote

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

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
}

// ACPSession is a live ACP client. It maps ACP session/update notifications to
// protocol messages and forwards user prompts as session/prompt requests.
type ACPSession struct {
	mu        sync.Mutex
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	sessionID string
	command   string
	sink      func(protocol.Message) error
	done      chan struct{}
	stopped   bool

	writeMu  sync.Mutex
	nextID   int64
	pending  map[string]chan acpResponse
	permReqs map[string]acpPermissionRequest
	state    acpState
}

type acpResponse struct {
	Result json.RawMessage
	Error  *acpError
}

type acpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type acpMessage struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *acpError       `json:"error,omitempty"`
}

type acpPermissionRequest struct {
	requestID string
	options   map[string]string // option id -> kind/name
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

	s.mu.Lock()
	s.cmd = cmd
	s.stdin = stdin
	s.command = cfg.Command
	s.sink = sink
	s.done = make(chan struct{})
	s.stopped = false
	s.pending = map[string]chan acpResponse{}
	s.permReqs = map[string]acpPermissionRequest{}
	s.mu.Unlock()

	go s.readLoop(stdout)
	go io.Copy(io.Discard, stderr)
	go func() {
		_ = cmd.Wait()
		close(s.done)
	}()

	if _, err := s.call("initialize", map[string]any{
		"protocolVersion": 1,
		"clientCapabilities": map[string]any{
			"fs":       map[string]any{"readTextFile": false, "writeTextFile": false},
			"terminal": false,
		},
	}, 30*time.Second); err != nil {
		_ = s.Stop()
		return "", fmt.Errorf("ACP initialize: %w", err)
	}

	if cfg.SessionID != "" {
		raw, err := s.call("session/load", map[string]any{
			"sessionId":  cfg.SessionID,
			"cwd":        cfg.WorkingDir,
			"mcpServers": []any{},
		}, 60*time.Second)
		if err != nil {
			_ = s.Stop()
			return "", fmt.Errorf("ACP session/load: %w", err)
		}
		s.mu.Lock()
		s.sessionID = cfg.SessionID
		s.state.applySession(raw)
		s.mu.Unlock()
	} else {
		raw, err := s.call("session/new", map[string]any{
			"cwd":        cfg.WorkingDir,
			"mcpServers": []any{},
		}, 60*time.Second)
		if err != nil {
			_ = s.Stop()
			return "", fmt.Errorf("ACP session/new: %w", err)
		}
		var response struct {
			SessionID string `json:"sessionId"`
		}
		if err := json.Unmarshal(raw, &response); err != nil || response.SessionID == "" {
			_ = s.Stop()
			return "", fmt.Errorf("ACP session/new returned no session id: %s", string(raw))
		}
		s.mu.Lock()
		s.sessionID = response.SessionID
		s.state.applySession(raw)
		s.mu.Unlock()
	}
	s.emitState()

	s.mu.Lock()
	sessionID := s.sessionID
	s.mu.Unlock()
	if sessionID == "" {
		sessionID = uuid.NewString()
	}
	return sessionID, nil
}

func (s *ACPSession) readLoop(r io.Reader) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 1024*1024), 8*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var msg acpMessage
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}
		if len(msg.ID) > 0 && msg.Method == "" {
			s.complete(msg)
			continue
		}
		if msg.Method == "session/update" {
			s.handleUpdate(msg.Params)
			continue
		}
		if msg.Method == "session/request_permission" {
			s.handlePermission(msg.ID, msg.Params)
			continue
		}
		if len(msg.ID) > 0 {
			s.respond(msg.ID, nil, &acpError{Code: -32601, Message: "method not supported by bridge: " + msg.Method})
		}
	}
}

func (s *ACPSession) complete(msg acpMessage) {
	var id string
	if err := json.Unmarshal(msg.ID, &id); err != nil {
		return
	}
	s.mu.Lock()
	ch := s.pending[id]
	delete(s.pending, id)
	s.mu.Unlock()
	if ch == nil {
		return
	}
	ch <- acpResponse{Result: msg.Result, Error: msg.Error}
}

func (s *ACPSession) respond(id json.RawMessage, result any, rerr *acpError) {
	payload := map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(id)}
	if rerr != nil {
		payload["error"] = rerr
	} else {
		payload["result"] = result
	}
	data, _ := json.Marshal(payload)
	s.writeMu.Lock()
	_, _ = s.stdin.Write(append(data, '\n'))
	s.writeMu.Unlock()
}

func (s *ACPSession) handleUpdate(raw json.RawMessage) {
	var params struct {
		Update struct {
			SessionUpdate string          `json:"sessionUpdate"`
			Content       json.RawMessage `json:"content"`
			Title         string          `json:"title"`
			Status        string          `json:"status"`
			Commands      json.RawMessage `json:"availableCommands"`
			ConfigOptions json.RawMessage `json:"configOptions"`
			ModelID       string          `json:"currentModelId"`
		} `json:"update"`
	}
	if err := json.Unmarshal(raw, &params); err != nil {
		return
	}
	update := params.Update
	switch update.SessionUpdate {
	case "agent_message_chunk":
		s.emitText(extractACPText(update.Content), false)
	case "agent_thought_chunk":
		s.emitText(extractACPText(update.Content), true)
	case "tool_call":
		title := strings.TrimSpace(update.Title)
		if title != "" {
			s.emitText("[tool] "+title, true)
		}
	case "available_commands_update":
		s.mu.Lock()
		s.state.applyCommands(update.Commands)
		s.mu.Unlock()
	case "config_option_update":
		var options []acpConfigOption
		if json.Unmarshal(update.ConfigOptions, &options) == nil {
			s.mu.Lock()
			s.state.applyConfigOptions(options)
			s.mu.Unlock()
			s.emitState()
		}
	case "current_model_update":
		if update.ModelID != "" {
			s.mu.Lock()
			s.state.currentModel = update.ModelID
			s.mu.Unlock()
			s.emitState()
		}
	}
}

func extractACPText(raw json.RawMessage) string {
	var content struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &content); err == nil && content.Text != "" {
		return content.Text
	}
	return ""
}

func (s *ACPSession) emitText(text string, thinking bool) {
	if strings.TrimSpace(text) == "" {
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

func (s *ACPSession) handlePermission(id json.RawMessage, raw json.RawMessage) {
	var params struct {
		ToolCall struct {
			Title string `json:"title"`
		} `json:"toolCall"`
		Options []struct {
			OptionID string `json:"optionId"`
			Kind     string `json:"kind"`
			Name     string `json:"name"`
		} `json:"options"`
	}
	_ = json.Unmarshal(raw, &params)
	requestID := "acp-" + string(id)
	options := map[string]string{}
	for _, option := range params.Options {
		options[option.OptionID] = option.Kind
	}
	s.mu.Lock()
	s.permReqs[requestID] = acpPermissionRequest{requestID: requestID, options: options}
	sink := s.sink
	s.mu.Unlock()
	if sink != nil {
		_ = sink(protocol.Message{
			Type: protocol.TypePermissionRequest,
			Payload: protocol.PermissionRequestPayload{
				RequestID: requestID,
				Tool:      params.ToolCall.Title,
				Summary:   params.ToolCall.Title,
			},
		})
	}
}

func (s *ACPSession) call(method string, params any, timeout time.Duration) (json.RawMessage, error) {
	s.mu.Lock()
	s.nextID++
	id := strconv.FormatInt(s.nextID, 10)
	ch := make(chan acpResponse, 1)
	s.pending[id] = ch
	s.mu.Unlock()

	payload := map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	s.writeMu.Lock()
	_, err = s.stdin.Write(append(data, '\n'))
	s.writeMu.Unlock()
	if err != nil {
		return nil, err
	}
	select {
	case response := <-ch:
		if response.Error != nil {
			return nil, fmt.Errorf("rpc %s: %s", method, response.Error.Message)
		}
		return response.Result, nil
	case <-time.After(timeout):
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
		return nil, fmt.Errorf("rpc %s timed out", method)
	case <-s.done:
		return nil, fmt.Errorf("ACP server exited")
	}
}

// SendInput starts a prompt turn and waits for it to finish.
func (s *ACPSession) SendInput(text string) error {
	s.mu.Lock()
	sessionID := s.sessionID
	s.mu.Unlock()
	if sessionID == "" {
		return fmt.Errorf("session not started")
	}
	go func() {
		s.mu.Lock()
		sink := s.sink
		s.mu.Unlock()
		if sink != nil {
			_ = sink(protocol.Message{Type: protocol.TypeTurnStart, Payload: protocol.TurnStartPayload{TurnID: uuid.NewString()}})
		}
		raw, err := s.call("session/prompt", map[string]any{
			"sessionId": sessionID,
			"prompt":    []any{map[string]any{"type": "text", "text": text}},
		}, 10*time.Minute)
		status := promptStatus(raw, err)
		if sink == nil {
			return
		}
		// A failed prompt (bad credentials, a crashed agent) would otherwise
		// look like a turn that finished with nothing to say.
		if err != nil {
			_ = sink(protocol.Message{Type: protocol.TypeError, Payload: protocol.ErrorPayload{Code: "acp_prompt", Message: err.Error()}})
		}
		_ = sink(protocol.Message{Type: protocol.TypeTurnEnd, Payload: protocol.TurnEndPayload{Status: status}})
	}()
	return nil
}

// promptStatus maps a session/prompt outcome to a turn-end status.
func promptStatus(raw json.RawMessage, err error) string {
	if err != nil {
		return "failed"
	}
	var result struct {
		StopReason string `json:"stopReason"`
	}
	if json.Unmarshal(raw, &result) == nil && result.StopReason == "cancelled" {
		return "cancelled"
	}
	return "completed"
}

// RespondPermission answers the pending ACP request.
func (s *ACPSession) RespondPermission(response protocol.PermissionResponsePayload) error {
	s.mu.Lock()
	request, ok := s.permReqs[response.RequestID]
	delete(s.permReqs, response.RequestID)
	s.mu.Unlock()
	if !ok {
		return nil
	}
	// RequestID is "acp-<json id>"; restore the original JSON id.
	original := strings.TrimPrefix(request.requestID, "acp-")
	optionID := ""
	for id, kind := range request.options {
		if response.Approved && (kind == "allow_once" || kind == "allow_always") {
			optionID = id
			break
		}
		if !response.Approved && (kind == "reject_once" || kind == "reject_always") {
			optionID = id
			break
		}
	}
	if optionID == "" && len(request.options) > 0 {
		for id := range request.options {
			optionID = id
			break
		}
	}
	s.respond(json.RawMessage(original), map[string]any{
		"outcome": map[string]any{"outcome": "selected", "optionId": optionID},
	}, nil)
	return nil
}

// Interrupt sends session/cancel.
func (s *ACPSession) Interrupt() error {
	s.mu.Lock()
	sessionID := s.sessionID
	s.mu.Unlock()
	if sessionID == "" {
		return fmt.Errorf("session not started")
	}
	payload := map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/cancel",
		"params":  map[string]any{"sessionId": sessionID},
	}
	data, _ := json.Marshal(payload)
	s.writeMu.Lock()
	_, err := s.stdin.Write(append(data, '\n'))
	s.writeMu.Unlock()
	return err
}

// Stop closes the ACP transport and process.
func (s *ACPSession) Stop() error {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return nil
	}
	s.stopped = true
	cmd := s.cmd
	s.mu.Unlock()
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
