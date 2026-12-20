package remote

import (
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/OpenSlash/agent-bridge/protocol"
)

type acpModes struct {
	Current   string                                   `json:"currentModeId"`
	Available []struct{ ID, Name, Description string } `json:"availableModes"`
}

func (st *acpState) setModes(m acpModes) {
	mode := protocol.ACPSetting{Kind: "mode", Category: "mode", ID: "mode", Current: m.Current}
	for _, v := range m.Available {
		if v.ID != "" {
			mode.Options = append(mode.Options, protocol.RuntimeModelInfo{ID: v.ID, Title: v.Name, Detail: v.Description})
		}
	}
	st.legacyMode = mode
}

func (st *acpState) setMode(id string) {
	st.modeRevision++
	st.legacyMode.Current = id
	for i := range st.settings {
		if st.settings[i].Category == "mode" {
			st.settings[i].Current = id
		}
	}
}

// Config options replace the whole catalog. Fall back to legacy models and
// modes if the agent later withdraws the equivalent config option.
func (st *acpState) applyConfigOptions(options []acpConfigOption) {
	st.configRevision++
	st.settings = nil
	if st.modelConfigID != "" {
		st.modelConfigID = ""
		st.models = nil
		st.currentModel = ""
		if st.legacyModels != nil {
			st.applyModels(*st.legacyModels)
		}
	}
	seen := map[string]bool{}
	for _, opt := range options {
		if opt.ID == "" {
			opt.ID = opt.ConfigID
		}
		if opt.ID == "" || seen[opt.ID] {
			continue
		}
		item := protocol.ACPSetting{ID: opt.ID, Kind: opt.Type, Category: opt.Category, Name: opt.Name, Description: opt.Description}
		if item.Category == "" && item.ID == "mode" {
			item.Category = "mode"
		}
		switch opt.Type {
		case "select":
			if json.Unmarshal(opt.CurrentValue, &item.Current) != nil || item.Current == "" {
				continue
			}
			for _, v := range flattenSelectOptions(opt.Options) {
				if v.Value != "" {
					item.Options = append(item.Options, protocol.RuntimeModelInfo{ID: v.Value, Title: v.Name, Detail: v.Description})
				}
			}
		case "boolean":
			var current *bool
			if json.Unmarshal(opt.CurrentValue, &current) != nil || current == nil {
				continue
			}
			item.Current = strconv.FormatBool(*current)
			item.Options = []protocol.RuntimeModelInfo{{ID: "true"}, {ID: "false"}}
		default:
			continue
		}
		seen[item.ID] = true
		if item.Category == "model" {
			if item.Kind == "select" && st.modelConfigID == "" {
				st.modelConfigID = item.ID
				st.currentModel = item.Current
				st.models = item.Options
			}
			continue
		}
		if len(item.Options) == 0 {
			continue
		}
		if item.Category == "mode" {
			st.legacyMode.Current = item.Current
			st.modeRevision++
		}
		st.settings = append(st.settings, item)
	}
}

func (st *acpState) snapshotSettings() []protocol.ACPSetting {
	out := append([]protocol.ACPSetting{}, st.settings...)
	for _, item := range out {
		if item.Category == "mode" {
			return out
		}
	}
	if len(st.legacyMode.Options) > 0 {
		out = append(out, st.legacyMode)
	}
	return out
}

// SetACPSetting accepts only a choice currently offered by this session.
// A stale selection must not silently become a different kind of request.
func (s *ACPSession) SetACPSetting(kind, id, value string) error {
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	s.mu.Lock()
	sid, rev, settings := s.sessionID, s.state.modeRevision, s.state.snapshotSettings()
	s.mu.Unlock()
	if sid == "" {
		return fmt.Errorf("session not started")
	}
	allowed := false
	for _, item := range settings {
		if item.Kind == kind && item.ID == id {
			for _, choice := range item.Options {
				if choice.ID == value {
					allowed = true
					break
				}
			}
		}
	}
	if !allowed {
		return fmt.Errorf("ACP setting or value no longer offered")
	}
	switch kind {
	case "mode":
		if _, err := s.call("session/set_mode", map[string]string{"sessionId": sid, "modeId": value}, 30*time.Second); err != nil {
			return fmt.Errorf("set ACP mode: %w", err)
		}
		s.mu.Lock()
		// Keep a mode notification that arrived while waiting for the RPC.
		if rev == s.state.modeRevision {
			s.state.setMode(value)
		}
		s.mu.Unlock()
		s.emitState()
		return nil
	case "boolean":
		return s.setOption(sid, id, value == "true")
	default:
		return s.setOption(sid, id, value)
	}
}

func (s *ACPSession) setOption(sid, id string, value any) error {
	s.mu.Lock()
	rev := s.state.configRevision
	s.mu.Unlock()
	// ACP discriminates option values by wire type ("id" for select),
	// not by the setting kind displayed to the user.
	valueType := "id"
	if _, ok := value.(bool); ok {
		valueType = "boolean"
	}
	raw, err := s.call("session/set_config_option", map[string]any{
		"sessionId": sid, "configId": id, "type": valueType, "value": value,
	}, 30*time.Second)
	if err != nil {
		return fmt.Errorf("set ACP option: %w", err)
	}
	var result struct {
		Options []acpConfigOption `json:"configOptions"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return fmt.Errorf("read ACP settings: %w", err)
	}
	s.mu.Lock()
	if rev == s.state.configRevision {
		if result.Options == nil {
			s.mu.Unlock()
			return fmt.Errorf("agent did not confirm ACP settings")
		}
		s.state.applyConfigOptions(result.Options)
	}
	s.mu.Unlock()
	s.emitState()
	return nil
}
