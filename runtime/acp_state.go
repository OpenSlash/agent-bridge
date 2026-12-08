package remote

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/OpenSlash/agent-bridge/protocol"
)

// acpState is what an ACP agent advertises about its session: the slash
// commands it accepts and the models it can switch between. Agents report
// models either as the `models` object or as a config option of category
// "model"; the config option wins because it is the newer protocol.
type acpState struct {
	commands      []protocol.SlashCommandEntry
	models        []protocol.RuntimeModelInfo
	currentModel  string
	modelConfigID string
}

type acpModelsField struct {
	CurrentModelID  string `json:"currentModelId"`
	AvailableModels []struct {
		ModelID     string `json:"modelId"`
		Name        string `json:"name"`
		Description string `json:"description"`
	} `json:"availableModels"`
}

type acpConfigOption struct {
	ID           string          `json:"id"`
	Category     string          `json:"category"`
	Type         string          `json:"type"`
	CurrentValue json.RawMessage `json:"currentValue"`
	Options      json.RawMessage `json:"options"`
}

type acpSelectValue struct {
	Value       string `json:"value"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

// applySession reads a session/new or session/load result.
func (st *acpState) applySession(raw json.RawMessage) {
	var result struct {
		Models        *acpModelsField   `json:"models"`
		ConfigOptions []acpConfigOption `json:"configOptions"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return
	}
	if result.Models != nil {
		st.applyModels(*result.Models)
	}
	st.applyConfigOptions(result.ConfigOptions)
}

func (st *acpState) applyModels(field acpModelsField) {
	if st.modelConfigID != "" {
		return
	}
	models := make([]protocol.RuntimeModelInfo, 0, len(field.AvailableModels))
	for _, model := range field.AvailableModels {
		if strings.TrimSpace(model.ModelID) == "" {
			continue
		}
		models = append(models, protocol.RuntimeModelInfo{ID: model.ModelID, Title: model.Name, Detail: model.Description})
	}
	st.models = models
	st.currentModel = field.CurrentModelID
}

func (st *acpState) applyConfigOptions(options []acpConfigOption) {
	for _, option := range options {
		if option.Category != "model" || option.Type != "select" {
			continue
		}
		var current string
		_ = json.Unmarshal(option.CurrentValue, &current)
		st.modelConfigID = option.ID
		st.currentModel = current
		st.models = st.models[:0]
		for _, value := range flattenSelectOptions(option.Options) {
			st.models = append(st.models, protocol.RuntimeModelInfo{ID: value.Value, Title: value.Name, Detail: value.Description})
		}
		return
	}
}

// flattenSelectOptions accepts both a flat option list and groups of options.
func flattenSelectOptions(raw json.RawMessage) []acpSelectValue {
	var items []struct {
		acpSelectValue
		Options []acpSelectValue `json:"options"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil
	}
	out := []acpSelectValue{}
	for _, item := range items {
		if item.Value != "" {
			out = append(out, item.acpSelectValue)
		}
		out = append(out, item.Options...)
	}
	return out
}

func (st *acpState) applyCommands(raw json.RawMessage) {
	var commands []struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Input       *struct {
			Hint string `json:"hint"`
		} `json:"input"`
	}
	if err := json.Unmarshal(raw, &commands); err != nil {
		return
	}
	st.commands = st.commands[:0]
	for _, command := range commands {
		name := strings.TrimPrefix(strings.TrimSpace(command.Name), "/")
		if name == "" {
			continue
		}
		entry := protocol.SlashCommandEntry{Name: name, Summary: command.Description, Source: "agent"}
		if command.Input != nil {
			entry.ArgumentHint = command.Input.Hint
		}
		st.commands = append(st.commands, entry)
	}
	sort.Slice(st.commands, func(i, j int) bool { return st.commands[i].Name < st.commands[j].Name })
}

// Commands returns the slash commands the agent advertised, filtered by a
// name prefix or substring.
func (s *ACPSession) Commands(query string) []protocol.SlashCommandEntry {
	query = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(query), "/"))
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []protocol.SlashCommandEntry{}
	for _, command := range s.state.commands {
		if query == "" || strings.Contains(strings.ToLower(command.Name), query) {
			out = append(out, command)
		}
	}
	return out
}

// Models returns the models the agent offers and the one in use.
func (s *ACPSession) Models() ([]protocol.RuntimeModelInfo, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]protocol.RuntimeModelInfo(nil), s.state.models...), s.state.currentModel
}

// SetModel switches the session's model.
func (s *ACPSession) SetModel(model string) error {
	model = strings.TrimSpace(model)
	s.mu.Lock()
	sessionID, configID := s.sessionID, s.state.modelConfigID
	s.mu.Unlock()
	if sessionID == "" {
		return fmt.Errorf("session not started")
	}
	if model == "" {
		return fmt.Errorf("model is required")
	}
	if configID != "" {
		raw, err := s.call("session/set_config_option", map[string]any{"sessionId": sessionID, "configId": configID, "value": model}, 30*time.Second)
		if err != nil {
			return err
		}
		var result struct {
			ConfigOptions []acpConfigOption `json:"configOptions"`
		}
		_ = json.Unmarshal(raw, &result)
		s.mu.Lock()
		s.state.applyConfigOptions(result.ConfigOptions)
		s.state.currentModel = model
		s.mu.Unlock()
	} else {
		if _, err := s.call("session/set_model", map[string]any{"sessionId": sessionID, "modelId": model}, 30*time.Second); err != nil {
			return err
		}
		s.mu.Lock()
		s.state.currentModel = model
		s.mu.Unlock()
	}
	s.emitState()
	return nil
}

// emitState tells clients the current model and the models on offer.
func (s *ACPSession) emitState() {
	s.mu.Lock()
	sink := s.sink
	models := append([]protocol.RuntimeModelInfo(nil), s.state.models...)
	current := s.state.currentModel
	s.mu.Unlock()
	if sink == nil {
		return
	}
	_ = sink(protocol.Message{
		Type: protocol.TypeKeepalive,
		Payload: protocol.KeepalivePayload{
			Mode:           "live",
			Model:          current,
			RuntimeCatalog: []protocol.RuntimeCapability{{ID: s.RuntimeID(), Models: models, DefaultModel: current}},
		},
	})
}
