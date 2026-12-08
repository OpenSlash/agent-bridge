package acp

import (
	"encoding/json"
	"strings"
)

// PermissionRequest reads a session/request_permission request: the tool's
// name and the command it would run, or the name again when it has none.
func PermissionRequest(params json.RawMessage) (tool, command string) {
	var req struct {
		ToolCall struct {
			Title    string         `json:"title"`
			Kind     string         `json:"kind"`
			RawInput map[string]any `json:"rawInput"`
		} `json:"toolCall"`
	}
	_ = json.Unmarshal(params, &req)
	tool = strings.TrimSpace(req.ToolCall.Title)
	if tool == "" {
		tool = strings.TrimSpace(req.ToolCall.Kind)
	}
	command = tool
	if cmd, ok := req.ToolCall.RawInput["command"].(string); ok && cmd != "" {
		command = cmd
	}
	return tool, command
}

// PermissionOutcome answers a permission request: the first allow (or
// reject) option it offers, or a cancel when there is none to reject with.
func PermissionOutcome(params json.RawMessage, allow bool) map[string]any {
	var req struct {
		Options []struct {
			OptionID string `json:"optionId"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	if err := json.Unmarshal(params, &req); err != nil || len(req.Options) == 0 {
		if allow {
			return selected("allow_once")
		}
		return map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
	}
	prefix := "allow"
	if !allow {
		prefix = "reject"
	}
	for _, o := range req.Options {
		if strings.HasPrefix(o.Kind, prefix) {
			return selected(o.OptionID)
		}
	}
	if allow {
		return selected(req.Options[0].OptionID)
	}
	return map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
}

// PermissionQuestion reads a permission request that is really a question
// for the user (Claude Code's AskUserQuestion tool): the question and the
// answers it offers.
func PermissionQuestion(params json.RawMessage) (string, []string, bool) {
	var req struct {
		ToolCall struct {
			RawInput map[string]any `json:"rawInput"`
		} `json:"toolCall"`
	}
	if json.Unmarshal(params, &req) != nil {
		return "", nil, false
	}
	if question, ok := req.ToolCall.RawInput["question"].(string); ok && strings.TrimSpace(question) != "" {
		return strings.TrimSpace(question), nil, true
	}
	raw, ok := req.ToolCall.RawInput["questions"].([]any)
	if !ok || len(raw) == 0 {
		return "", nil, false
	}
	first, ok := raw[0].(map[string]any)
	if !ok {
		return "", nil, false
	}
	question, _ := first["question"].(string)
	if question == "" {
		question, _ = first["text"].(string)
	}
	options := []string{}
	if list, ok := first["options"].([]any); ok {
		for _, item := range list {
			switch value := item.(type) {
			case string:
				options = append(options, value)
			case map[string]any:
				if label, ok := value["label"].(string); ok && label != "" {
					options = append(options, label)
				} else if name, ok := value["name"].(string); ok && name != "" {
					options = append(options, name)
				}
			}
		}
	}
	question = strings.TrimSpace(question)
	return question, options, question != ""
}

// PermissionQuestionOutcome answers a question request with the option the
// answer names, else the first allow option.
func PermissionQuestionOutcome(params json.RawMessage, answer string) map[string]any {
	var req struct {
		Options []struct {
			OptionID string `json:"optionId"`
			Name     string `json:"name"`
			Label    string `json:"label"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	if json.Unmarshal(params, &req) == nil {
		for _, option := range req.Options {
			if option.OptionID == answer || option.Name == answer || option.Label == answer {
				return selected(option.OptionID)
			}
		}
		for _, option := range req.Options {
			if strings.HasPrefix(option.Kind, "allow") {
				return selected(option.OptionID)
			}
		}
	}
	return selected("allow_once")
}

func selected(optionID string) map[string]any {
	return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": optionID}}
}
