// Package acp is a client for the Agent Client Protocol (ACP) over stdio:
// JSON-RPC 2.0, one JSON object per line. It covers what every host needs
// to drive an ACP agent — the connection, protocol negotiation (v1 and v2),
// opening and resuming sessions, prompting, and reading session updates and
// permission requests — and leaves policy (which tools to allow, where
// files may be written) to the host.
package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ErrClosed is the agent closing its output, usually by exiting.
var ErrClosed = errors.New("agent connection closed")

// MethodNotFound is the JSON-RPC code for a method the peer does not know.
const MethodNotFound = -32601

// Error is a JSON-RPC error.
type Error struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// Error includes data.details because agents put the actionable cause there
// (codex-acp answers a broken config with a bare "Internal error" message).
func (e *Error) Error() string {
	msg := fmt.Sprintf("rpc error %d: %s", e.Code, e.Message)
	var data struct {
		Details string `json:"details"`
	}
	switch {
	case len(e.Data) == 0 || string(e.Data) == "null":
	case json.Unmarshal(e.Data, &data) == nil && strings.TrimSpace(data.Details) != "":
		msg += ": " + strings.TrimSpace(data.Details)
	default:
		// Validation errors carry the offending fields here; "Invalid params"
		// alone says nothing about which.
		msg += ": " + truncate(string(e.Data), 600)
	}
	return msg
}

// Handlers receive what the agent sends on its own: notifications such as
// session/update, and requests such as session/request_permission or
// fs/read_text_file. A nil Request answers every request "method not found".
type Handlers struct {
	Notify  func(method string, params json.RawMessage)
	Request func(method string, params json.RawMessage) (any, *Error)
}

// Client is one JSON-RPC connection to an agent.
type Client struct {
	mu        sync.Mutex
	enc       *json.Encoder
	nextID    atomic.Int64
	pending   sync.Map // int64 -> chan message
	closed    chan struct{}
	closeOnce sync.Once
	readErr   error
	handlers  atomic.Pointer[Handlers]
}

type message struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      *json.RawMessage `json:"id,omitempty"`
	Method  string           `json:"method,omitempty"`
	Params  json.RawMessage  `json:"params,omitempty"`
	Result  json.RawMessage  `json:"result,omitempty"`
	Error   *Error           `json:"error,omitempty"`
}

// NewClient talks to an agent that reads w and writes r, typically its
// stdin and stdout. It starts reading at once, with h in place.
func NewClient(w io.Writer, r io.Reader, h Handlers) *Client {
	c := &Client{enc: json.NewEncoder(w), closed: make(chan struct{})}
	c.handlers.Store(&h)
	go func() {
		dec := json.NewDecoder(bufio.NewReader(r))
		for {
			var msg message
			if err := dec.Decode(&msg); err != nil {
				c.fail(err)
				return
			}
			c.dispatch(msg)
		}
	}()
	return c
}

// SetHandlers replaces the handlers, for a connection kept across turns
// that serve different callers.
func (c *Client) SetHandlers(h Handlers) { c.handlers.Store(&h) }

// Done is closed once the agent's output ends.
func (c *Client) Done() <-chan struct{} { return c.closed }

func (c *Client) dispatch(msg message) {
	h := c.handlers.Load()
	switch {
	case msg.Method == "" && msg.ID != nil:
		var id int64
		if err := json.Unmarshal(*msg.ID, &id); err != nil {
			return
		}
		if ch, ok := c.pending.LoadAndDelete(id); ok {
			ch.(chan message) <- msg
		}
	case msg.Method != "" && msg.ID != nil:
		go func(m message) {
			if h.Request == nil {
				c.respond(*m.ID, nil, &Error{Code: MethodNotFound, Message: "method not supported: " + m.Method})
				return
			}
			result, rerr := h.Request(m.Method, m.Params)
			c.respond(*m.ID, result, rerr)
		}(msg)
	case msg.Method != "":
		if h.Notify != nil {
			h.Notify(msg.Method, msg.Params)
		}
	}
}

func (c *Client) respond(id json.RawMessage, result any, rerr *Error) {
	resp := map[string]any{"jsonrpc": "2.0", "id": id}
	if rerr != nil {
		resp["error"] = rerr
	} else {
		resp["result"] = result
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = c.enc.Encode(resp)
}

// Call sends a request and waits for its answer, ctx, the timeout or the
// agent going away, whichever comes first. An error answer is an *Error.
func (c *Client) Call(ctx context.Context, method string, params any, timeout time.Duration) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	ch := make(chan message, 1)
	c.pending.Store(id, ch)
	defer c.pending.Delete(id)

	req := map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}
	c.mu.Lock()
	err := c.enc.Encode(req)
	c.mu.Unlock()
	if err != nil {
		return nil, err
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.closed:
		return nil, fmt.Errorf("%w: %v", ErrClosed, c.readErr)
	case <-timer.C:
		return nil, fmt.Errorf("timeout waiting for %s", method)
	case msg := <-ch:
		if msg.Error != nil {
			return nil, msg.Error
		}
		return msg.Result, nil
	}
}

// Notify sends a notification, such as session/cancel.
func (c *Client) Notify(method string, params any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.enc.Encode(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (c *Client) fail(err error) {
	c.closeOnce.Do(func() {
		c.readErr = err
		close(c.closed)
	})
}

func truncate(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return value[:limit] + "…"
}
