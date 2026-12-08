package remote

import (
	"encoding/json"
	"testing"
)

func TestACPStateReadsModelsObject(t *testing.T) {
	var st acpState
	st.applySession(json.RawMessage(`{"sessionId":"s","models":{"currentModelId":"b","availableModels":[{"modelId":"a","name":"A"},{"modelId":"b","name":"B"}]}}`))
	if len(st.models) != 2 || st.currentModel != "b" || st.modelConfigID != "" {
		t.Fatalf("state = %+v", st)
	}
}

func TestACPStatePrefersModelConfigOption(t *testing.T) {
	var st acpState
	st.applySession(json.RawMessage(`{"models":{"currentModelId":"x","availableModels":[{"modelId":"x"}]},
		"configOptions":[{"id":"mode","category":"mode","type":"select","currentValue":"ask","options":[]},
		{"id":"model","category":"model","type":"select","currentValue":"m2","options":[{"group":"g","name":"G","options":[{"value":"m1","name":"M1"},{"value":"m2","name":"M2"}]}]}]}`))
	if st.modelConfigID != "model" || st.currentModel != "m2" || len(st.models) != 2 || st.models[0].ID != "m1" {
		t.Fatalf("state = %+v", st)
	}
}

func TestACPStateReadsCommands(t *testing.T) {
	var st acpState
	st.applyCommands(json.RawMessage(`[{"name":"web","description":"Search","input":{"hint":"query"}},{"name":"/clear","description":"Reset"}]`))
	if len(st.commands) != 2 || st.commands[0].Name != "clear" || st.commands[1].ArgumentHint != "query" {
		t.Fatalf("commands = %+v", st.commands)
	}
}
