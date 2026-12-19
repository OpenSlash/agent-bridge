package acp

import (
	"encoding/json"
	"regexp"
	"strings"
)

// Session update types a host usually acts on.
const (
	UpdateMessageChunk = "agent_message_chunk"
	// UpdateMessage is a whole message; v2 agents send it after its chunks.
	UpdateMessage        = "agent_message"
	UpdateThoughtChunk   = "agent_thought_chunk"
	UpdateToolCall       = "tool_call"
	UpdateToolCallUpdate = "tool_call_update"
	UpdatePlan           = "plan"
	UpdateState          = "state_update"
	UpdateCommands       = "available_commands_update"
	UpdateConfigOptions  = "config_option_update"
	UpdateCurrentMode    = "current_mode_update"
	UpdateCurrentModel   = "current_model_update"
)

// Update is one session/update notification, read into the fields hosts
// use. Raw keeps the update object for the rest.
type Update struct {
	SessionID string
	Type      string // the sessionUpdate value
	MessageID string
	// Text is the message or thought text, whatever shape its content had.
	Text string
	// Tool calls.
	ToolCallID string
	ToolName   string // toolName, else title
	Title      string
	ToolKind   string
	ToolArgs   string // a one-line summary of the input
	ToolOutput string
	Status     string
	// State updates (v2).
	State      string
	StopReason string
	// Usage is what the turn that ended spent, when the agent says.
	Usage *Usage
	Raw   json.RawMessage
}

// DecodeUpdate reads the params of a session/update notification.
func DecodeUpdate(params json.RawMessage) (Update, bool) {
	var msg struct {
		SessionID string          `json:"sessionId"`
		Update    json.RawMessage `json:"update"`
	}
	if json.Unmarshal(params, &msg) != nil || len(msg.Update) == 0 {
		return Update{}, false
	}
	var u struct {
		SessionUpdate string          `json:"sessionUpdate"`
		Content       json.RawMessage `json:"content"`
		RawInput      json.RawMessage `json:"rawInput"`
		Title         string          `json:"title"`
		Kind          string          `json:"kind"`
		ToolName      string          `json:"toolName"`
		Status        string          `json:"status"`
		ToolCallID    string          `json:"toolCallId"`
		MessageID     string          `json:"messageId"`
		State         string          `json:"state"`
		StopReason    string          `json:"stopReason"`
		turnUsage
	}
	if json.Unmarshal(msg.Update, &u) != nil {
		return Update{}, false
	}
	out := Update{
		SessionID: msg.SessionID, Type: u.SessionUpdate, MessageID: u.MessageID,
		ToolCallID: u.ToolCallID, ToolName: u.ToolName, Title: u.Title, ToolKind: u.Kind, Status: u.Status,
		State: u.State, StopReason: u.StopReason, Usage: u.usage(), Raw: msg.Update,
	}
	if out.ToolName == "" {
		out.ToolName = u.Title
	}
	switch u.SessionUpdate {
	case UpdateMessageChunk, UpdateMessage, UpdateThoughtChunk:
		out.Text = ContentText(u.Content)
	case UpdateToolCall:
		out.ToolArgs = ToolArgs(u.RawInput)
	case UpdateToolCallUpdate:
		out.ToolOutput = ToolOutput(u.Content)
	}
	return out, true
}

// ContentText reads the text of a content block, a list of blocks or a
// bare string.
func ContentText(raw json.RawMessage) string {
	var block struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &block) == nil {
		return block.Text
	}
	var blocks []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		var b strings.Builder
		for _, item := range blocks {
			b.WriteString(item.Text)
		}
		return b.String()
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	return ""
}

// ToolArgs summarizes a tool call's input: its command, path, query or
// URL when it has one, else the input itself, cut short.
func ToolArgs(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var args map[string]any
	if json.Unmarshal(raw, &args) == nil {
		for _, key := range []string{"command", "cmd", "path", "query", "url"} {
			if value, ok := args[key].(string); ok && value != "" {
				return value
			}
		}
		compact, err := json.Marshal(args)
		if err == nil {
			return truncate(string(compact), 500)
		}
	}
	return truncate(string(raw), 500)
}

// ToolOutput reads the text of a tool call's result, cut short.
func ToolOutput(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var blocks []struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Content struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		parts := make([]string, 0, len(blocks))
		for _, block := range blocks {
			if block.Text != "" {
				parts = append(parts, block.Text)
			} else if block.Content.Text != "" {
				parts = append(parts, block.Content.Text)
			}
		}
		if len(parts) > 0 {
			return truncate(strings.Join(parts, "\n"), 1200)
		}
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return truncate(text, 1200)
	}
	return truncate(string(raw), 1200)
}

var inlineImage = regexp.MustCompile(`!\[([^\]]*)\]\(data:(image/[a-zA-Z0-9.+-]+);base64,([A-Za-z0-9+/=]+)\)`)

// PromptBlocks turns a prompt into ACP content blocks; markdown images
// given as data URLs (up to four) become image blocks.
func PromptBlocks(prompt string) []any {
	matches := inlineImage.FindAllStringSubmatch(prompt, 4)
	if len(matches) == 0 {
		return []any{map[string]any{"type": "text", "text": prompt}}
	}
	text := inlineImage.ReplaceAllString(prompt, "[image: $1]")
	blocks := []any{}
	if strings.TrimSpace(text) != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": text})
	}
	for _, match := range matches {
		blocks = append(blocks, map[string]any{"type": "image", "mimeType": match[2], "data": match[3]})
	}
	return blocks
}
