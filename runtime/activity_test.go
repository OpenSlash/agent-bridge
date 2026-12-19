package remote

import (
	"encoding/json"
	"github.com/OpenSlash/agent-bridge/protocol"
	"testing"
)

func TestActivityObserverACP(t *testing.T) {
	s := NewACPSession()
	titles := 0
	s.sink = func(protocol.Message) error { titles++; return nil }
	raw := json.RawMessage(`{"update":{"sessionUpdate":"tool_call","toolCallId":"t","title":"Read"}}`)
	s.handleNotification("session/update", raw)
	var methods []string
	s.SetActivityHandler(func(method string, data json.RawMessage) bool {
		methods = append(methods, method)
		return json.Valid(data)
	})
	s.handleNotification("session/update", raw)
	s.handleNotification("session/update", json.RawMessage(`{"update":{"sessionUpdate":"tool_call_update","toolCallId":"t","status":"completed"}}`))
	s.handleNotification("session/update", json.RawMessage(`{"update":{"sessionUpdate":"plan","entries":[]}}`))
	if titles != 1 || len(methods) != 3 || methods[1] != "tool_call_update" || methods[2] != "plan" {
		t.Fatalf("titles=%d, methods=%v", titles, methods)
	}
}
