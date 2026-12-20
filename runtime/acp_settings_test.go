package remote

import (
	"encoding/json"
	"io"
	"testing"

	"github.com/OpenSlash/agent-bridge/acp"
	"github.com/OpenSlash/agent-bridge/protocol"
)

const catalog = `{"modes":{"currentModeId":"ask","availableModes":[{"id":"ask"},{"id":"plan"}]},"configOptions":[
 {"id":"model","category":"model","type":"select","currentValue":"m1","options":[{"value":"m1"}]},
 {"configId":"style","category":"mode","type":"select","currentValue":"ask","options":[{"group":"one","options":[{"value":"plan","name":"Plan"},{"value":"ask"}]}]},
 {"id":"intro","type":"boolean","currentValue":false},
 {"id":"unknown","type":"text","currentValue":"foo"}]}`

func TestACPSettingsReplacement(t *testing.T) {
	s := NewACPSession()
	s.sessionID = "s"
	s.state.applySession(json.RawMessage(catalog))
	var frames []protocol.KeepalivePayload
	s.sink = func(m protocol.Message) error {
		frames = append(frames, m.Payload.(protocol.KeepalivePayload))
		return nil
	}
	s.emitState()
	first := *frames[0].ACPSettings
	if len(first) != 2 || first[0].ID != "style" || first[0].Options[0].Title != "Plan" || first[1].Current != "false" || frames[0].Model != "m1" {
		t.Fatal(first)
	}
	s.handleNotification("session/update", json.RawMessage(`{"sessionId":"other","update":{"sessionUpdate":"current_mode_update","currentModeId":"plan"}}`))
	s.handleNotification("session/update", json.RawMessage(`{"sessionId":"s","update":{"sessionUpdate":"current_mode_update","currentModeId":"plan"}}`))
	s.handleNotification("session/update", json.RawMessage(`{"sessionId":"s","update":{"sessionUpdate":"config_option_update","configOptions":[]}}`))
	if len(frames) != 3 || first[0].Current != "ask" || (*frames[1].ACPSettings)[0].Current != "plan" {
		t.Fatal(frames)
	}
	last := *frames[2].ACPSettings
	if len(last) != 1 || last[0].Kind != "mode" || last[0].Current != "plan" || frames[2].Model != "" {
		t.Fatal(last)
	}
	if err := s.SetACPSetting("select", "style", "plan"); err == nil {
		t.Fatal("accepted withdrawn option")
	}
}

func TestACPSettingsRPC(t *testing.T) {
	for _, tc := range []struct{ kind, id, value, method, params, notification, reply, want string }{
		{"boolean", "intro", "true", "session/set_config_option", `{"configId":"intro","sessionId":"s","type":"boolean","value":true}`, "", `{"configOptions":[{"id":"intro","type":"boolean","currentValue":true}]}`, "true"},
		{"select", "style", "plan", "session/set_config_option", `{"configId":"style","sessionId":"s","type":"id","value":"plan"}`, "", catalog, "ask"},
		{"mode", "mode", "plan", "session/set_mode", `{"modeId":"plan","sessionId":"s"}`, `{"sessionUpdate":"current_mode_update","currentModeId":"ask"}`, `{}`, "ask"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			s := NewACPSession()
			s.sessionID = "s"
			s.ctx = t.Context()
			s.state.applySession(json.RawMessage(catalog))
			if tc.kind == "mode" {
				s.state.applyConfigOptions(nil)
			}
			req, w := io.Pipe()
			r, res := io.Pipe()
			defer req.Close()
			defer res.Close()
			s.client = acp.NewClient(w, r, acp.Handlers{Notify: s.handleNotification})
			done := make(chan error, 1)
			go func() { done <- s.SetACPSetting(tc.kind, tc.id, tc.value) }()
			var m struct {
				ID     int
				Method string
				Params json.RawMessage
			}
			if err := json.NewDecoder(req).Decode(&m); err != nil {
				t.Fatal(err)
			}
			if m.Method != tc.method || string(m.Params) != tc.params {
				t.Fatalf("%s %s", m.Method, m.Params)
			}
			enc := json.NewEncoder(res)
			if tc.notification != "" {
				if err := enc.Encode(map[string]any{"method": "session/update", "params": map[string]any{"sessionId": "s", "update": json.RawMessage(tc.notification)}}); err != nil {
					t.Fatal(err)
				}
			}
			if err := enc.Encode(map[string]any{"id": m.ID, "result": json.RawMessage(tc.reply)}); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if got := s.state.snapshotSettings()[0].Current; got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
}
