package acp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"time"
)

// Capabilities is what an agent says it supports at initialize.
type Capabilities struct {
	// MCPHTTP is whether it connects to MCP servers over HTTP itself.
	MCPHTTP bool
	// LoadSession is whether it can continue an earlier session.
	LoadSession bool
}

// ClientInfo names the host to the agent and what it serves.
type ClientInfo struct {
	Name    string
	Version string
	// FS says the host answers fs/read_text_file and fs/write_text_file, so
	// the agent may ask it for files instead of reading them itself.
	FS bool
}

// Initialize negotiates the protocol. mode is "1", "2" or "auto" (or
// empty): auto offers v2 and falls back to v1 for agents that answer with
// an older version. It returns the version in use.
func Initialize(ctx context.Context, c *Client, mode string, info ClientInfo) (int, Capabilities, error) {
	var caps Capabilities
	chosen := strings.TrimSpace(mode)
	if chosen == "" {
		chosen = "auto"
	}
	call := func(version int) (int, error) {
		var params map[string]any
		if version == 2 {
			params = map[string]any{
				"protocolVersion": 2,
				"capabilities":    map[string]any{},
				"info":            map[string]any{"name": info.Name, "version": info.Version},
			}
		} else {
			params = map[string]any{
				"protocolVersion": 1,
				"clientCapabilities": map[string]any{
					"fs":       map[string]any{"readTextFile": info.FS, "writeTextFile": info.FS},
					"terminal": false,
				},
				"clientInfo": map[string]any{"name": info.Name, "version": info.Version},
			}
		}
		raw, err := c.Call(ctx, "initialize", params, 30*time.Second)
		if err != nil {
			return 0, err
		}
		// v1 says agentCapabilities.mcpCapabilities.http: true; v2 lists
		// capabilities.session.mcp.http as an (empty) object.
		var result struct {
			ProtocolVersion   int `json:"protocolVersion"`
			AgentCapabilities struct {
				LoadSession     bool `json:"loadSession"`
				MCPCapabilities struct {
					HTTP bool `json:"http"`
				} `json:"mcpCapabilities"`
			} `json:"agentCapabilities"`
			Capabilities struct {
				Session *struct {
					MCP map[string]json.RawMessage `json:"mcp"`
				} `json:"session"`
			} `json:"capabilities"`
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			return 0, err
		}
		v2Session := result.Capabilities.Session != nil
		v2HTTP := false
		if v2Session {
			_, v2HTTP = result.Capabilities.Session.MCP["http"]
		}
		caps.MCPHTTP = result.AgentCapabilities.MCPCapabilities.HTTP || v2HTTP
		// v1 says agentCapabilities.loadSession: true. In v2 session/resume is
		// a baseline method of any agent that lists capabilities.session.
		caps.LoadSession = result.AgentCapabilities.LoadSession || v2Session
		if result.ProtocolVersion == 0 {
			result.ProtocolVersion = 1
		}
		return result.ProtocolVersion, nil
	}
	var version int
	var err error
	switch chosen {
	case "2":
		version, err = call(2)
	case "auto":
		if version, err = call(2); err == nil && version != 2 {
			version, err = call(1)
		}
	default:
		version, err = call(1)
	}
	return version, caps, err
}

// NewSession opens a session and returns its id with the full result,
// which carries the session's modes, models and config options.
func NewSession(ctx context.Context, c *Client, protocol int, cwd string, servers []MCPServer) (string, json.RawMessage, error) {
	raw, err := c.Call(ctx, "session/new", map[string]any{
		"cwd":        cwd,
		"mcpServers": MCPServersPayload(servers, protocol),
	}, 30*time.Second)
	if err != nil {
		return "", nil, err
	}
	var session struct {
		SessionID string `json:"sessionId"`
	}
	if err := json.Unmarshal(raw, &session); err != nil || session.SessionID == "" {
		return "", raw, errors.New("session/new returned no sessionId: " + string(raw))
	}
	return session.SessionID, raw, nil
}

// ResumeSession reattaches to an earlier session. ACP v1 names the method
// session/load and v2 session/resume; agents that only implement the other
// one answer "method not found", so that one is tried before giving up.
func ResumeSession(ctx context.Context, c *Client, protocol int, sessionID, cwd string, servers []MCPServer) (json.RawMessage, error) {
	params := map[string]any{
		"sessionId":  sessionID,
		"cwd":        cwd,
		"mcpServers": MCPServersPayload(servers, protocol),
	}
	methods := []string{"session/load", "session/resume"}
	if protocol == 2 {
		methods[0], methods[1] = methods[1], methods[0]
	}
	var err error
	for _, method := range methods {
		var raw json.RawMessage
		if raw, err = c.Call(ctx, method, params, 60*time.Second); err == nil {
			return raw, nil
		}
		var rpcErr *Error
		if !errors.As(err, &rpcErr) || rpcErr.Code != MethodNotFound {
			return nil, err
		}
	}
	return nil, err
}

// LeaveAutoMode moves a new session out of a permission mode in which the
// agent decides by itself whether a tool may run. Claude Code's "auto" mode
// needs a safety check that does not run in an ACP session, so it denies
// every tool call; in "default" the agent asks the host. Modes chosen on
// purpose (accept edits, bypass) are left alone. It returns the mode the
// session was in, and whether it switched.
func LeaveAutoMode(ctx context.Context, c *Client, sessionID string, created json.RawMessage) (current string, switched bool, err error) {
	method, params, current := AutoModeSwitch(sessionID, created)
	if method == "" {
		return current, false, nil
	}
	_, err = c.Call(ctx, method, params, 10*time.Second)
	if err != nil && method == "session/set_config_option" {
		// Agents that report the mode only as a config option may still take set_mode.
		_, err = c.Call(ctx, "session/set_mode", map[string]any{"sessionId": sessionID, "modeId": "default"}, 10*time.Second)
	}
	return current, err == nil, err
}

// AutoModeSwitch finds how to move a new session from auto to default.
// Agents report the mode as modes (v1, many v2) or as a config option with
// category "mode" (v2), and config options come in several shapes, so each
// part is read on its own and anything unexpected is skipped.
func AutoModeSwitch(sessionID string, created json.RawMessage) (method string, params map[string]any, current string) {
	var parts struct {
		Modes         json.RawMessage   `json:"modes"`
		ConfigOptions []json.RawMessage `json:"configOptions"`
	}
	if err := json.Unmarshal(created, &parts); err != nil {
		return "", nil, "unreadable: " + err.Error()
	}
	var modes struct {
		CurrentModeID  string `json:"currentModeId"`
		AvailableModes []struct {
			ID string `json:"id"`
		} `json:"availableModes"`
	}
	if json.Unmarshal(parts.Modes, &modes) == nil && modes.CurrentModeID != "" {
		current = modes.CurrentModeID
		if modes.CurrentModeID == "auto" {
			for _, m := range modes.AvailableModes {
				if m.ID == "default" {
					return "session/set_mode", map[string]any{"sessionId": sessionID, "modeId": "default"}, current
				}
			}
		}
	}
	for _, raw := range parts.ConfigOptions {
		var opt struct {
			ID string `json:"id"`
			// Older adapters (claude-agent-acp 0.106) name it configId instead.
			ConfigID     string          `json:"configId"`
			Category     string          `json:"category"`
			CurrentValue json.RawMessage `json:"currentValue"`
			Options      json.RawMessage `json:"options"`
		}
		if json.Unmarshal(raw, &opt) != nil {
			continue
		}
		if opt.ID == "" {
			opt.ID = opt.ConfigID
		}
		if opt.ID == "" || (opt.Category != "mode" && opt.ID != "mode") {
			continue
		}
		var value string
		if json.Unmarshal(opt.CurrentValue, &value) != nil {
			continue
		}
		if current == "" {
			current = value
		}
		if value == "auto" && offersValue(opt.Options, "default") {
			// Older adapters require the value's type; newer ones accept it.
			return "session/set_config_option", map[string]any{"sessionId": sessionID, "configId": opt.ID, "type": "id", "value": "default"}, value
		}
	}
	return "", nil, current
}

// offersValue reports whether a select option lists value, flat or grouped.
func offersValue(raw json.RawMessage, value string) bool {
	var items []struct {
		Value   string          `json:"value"`
		Options json.RawMessage `json:"options"`
	}
	if json.Unmarshal(raw, &items) != nil {
		return false
	}
	for _, it := range items {
		if it.Value == value || (len(it.Options) > 0 && offersValue(it.Options, value)) {
			return true
		}
	}
	return false
}

// ErrNoIdle is a v2 prompt that never reported the agent idle again.
var ErrNoIdle = errors.New("ACP v2 prompt did not reach idle")

// Turn runs one prompt to its end. ACP v1 answers session/prompt with the
// stop reason; v2 answers at once and reports the end as a state_update to
// idle. A resumed session may report idle before the prompt is sent, so
// only an idle after it counts. Feed every update of the session to Observe.
type Turn struct {
	prompted atomic.Bool
	idle     chan string
	usage    atomic.Pointer[Usage]
}

// NewTurn prepares a turn.
func NewTurn() *Turn { return &Turn{idle: make(chan string, 1)} }

// Observe watches the session's updates for the end of a v2 turn.
func (t *Turn) Observe(u Update) {
	if u.Type == UpdateState && u.State == "idle" && t.prompted.Load() {
		if u.Usage != nil {
			t.usage.Store(u.Usage)
		}
		select {
		case t.idle <- u.StopReason:
		default:
		}
	}
}

// Prompt sends the prompt and returns the stop reason, such as "end_turn"
// or "cancelled", once the turn is over.
func (t *Turn) Prompt(ctx context.Context, c *Client, protocol int, sessionID string, blocks []any, timeout time.Duration) (string, error) {
	t.prompted.Store(true)
	raw, err := c.Call(ctx, "session/prompt", map[string]any{"sessionId": sessionID, "prompt": blocks}, timeout)
	if err != nil {
		return "", err
	}
	var result struct {
		StopReason string `json:"stopReason"`
		turnUsage
	}
	_ = json.Unmarshal(raw, &result)
	if usage := result.usage(); usage != nil {
		t.usage.Store(usage)
	}
	if protocol == 2 && result.StopReason == "" {
		select {
		case result.StopReason = <-t.idle:
		case <-ctx.Done():
			return "", ErrNoIdle
		case <-c.Done():
			return "", ErrClosed
		}
	}
	return result.StopReason, nil
}

// Usage returns what the turn spent, or nil when the agent did not say.
func (t *Turn) Usage() *Usage { return t.usage.Load() }

// Cancel asks the agent to stop the session's current turn.
func Cancel(c *Client, sessionID string) error {
	return c.Notify("session/cancel", map[string]any{"sessionId": sessionID})
}
