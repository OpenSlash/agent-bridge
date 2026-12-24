package remote

import (
	"bufio"
	"encoding/json"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/OpenSlash/agent-bridge/protocol"
)

// TestACPAgentProcess is a minimal ACP agent, run by the tests below with
// ACP_TEST_AGENT set; ACP_TEST_PROMPT says how session/prompt answers.
func TestACPAgentProcess(t *testing.T) {
	if os.Getenv("ACP_TEST_AGENT") != "1" {
		return
	}
	enc := json.NewEncoder(os.Stdout)
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if json.Unmarshal(sc.Bytes(), &msg) != nil || msg.ID == nil {
			continue
		}
		reply := map[string]any{"jsonrpc": "2.0", "id": msg.ID}
		switch msg.Method {
		case "initialize":
			reply["result"] = map[string]any{"protocolVersion": 1}
		case "session/new":
			reply["result"] = map[string]any{"sessionId": "s1", "configOptions": []any{map[string]any{
				"id": "model", "category": "model", "type": "select", "currentValue": "m1",
				"options": []any{map[string]any{"value": "m1", "name": "M1"}, map[string]any{"value": "m2", "name": "M2"}},
			}}}
		case "session/prompt":
			switch os.Getenv("ACP_TEST_PROMPT") {
			case "permission":
				// Ask, then report what the client chose.
				_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": 900, "method": "session/request_permission", "params": map[string]any{
					"sessionId": "s1", "toolCall": map[string]any{"title": "Run rm"},
					"options": []any{map[string]any{"optionId": "yes", "kind": "allow_once"}, map[string]any{"optionId": "no", "kind": "reject_once"}},
				}})
				var answer struct {
					Result struct {
						Outcome struct {
							OptionID string `json:"optionId"`
						} `json:"outcome"`
					} `json:"result"`
				}
				if sc.Scan() {
					_ = json.Unmarshal(sc.Bytes(), &answer)
				}
				update(enc, map[string]any{"sessionUpdate": "agent_message_chunk", "messageId": "m", "content": map[string]any{"type": "text", "text": "chose " + answer.Result.Outcome.OptionID}})
				// v2 agents repeat a streamed message whole; it is not shown twice.
				update(enc, map[string]any{"sessionUpdate": "agent_message", "messageId": "m", "content": []any{map[string]any{"type": "text", "text": "chose " + answer.Result.Outcome.OptionID}}})
				reply["result"] = map[string]any{"stopReason": "end_turn"}
			case "pieces":
				for _, text := range []string{"one", " ", "two", "\n\n", "", "three"} {
					update(enc, map[string]any{"sessionUpdate": "agent_message_chunk", "messageId": "m", "content": map[string]any{"type": "text", "text": text}})
				}
				reply["result"] = map[string]any{"stopReason": "end_turn"}
			case "error":
				reply["error"] = map[string]any{"code": -32603, "message": "Authentication Fails"}
			case "cancelled":
				reply["result"] = map[string]any{"stopReason": "cancelled"}
			default:
				reply["result"] = map[string]any{"stopReason": "end_turn"}
			}
		default:
			reply["result"] = map[string]any{}
		}
		_ = enc.Encode(reply)
	}
	os.Exit(0)
}

func update(enc *json.Encoder, u map[string]any) {
	_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": "s1", "update": u}})
}

// The session reports the agent's models, asks the user before a tool runs
// and passes the answer back, and shows a repeated message once.
func TestACPSessionAsksAndReportsModels(t *testing.T) {
	var mu sync.Mutex
	var texts []string
	var model string
	asked := make(chan string, 1)
	ended := make(chan struct{}, 1)
	s := NewACPSession()
	_, err := s.Start(ACPConfig{
		Command:    os.Args[0],
		Args:       []string{"-test.run=TestACPAgentProcess"},
		WorkingDir: t.TempDir(),
		Env:        []string{"ACP_TEST_AGENT=1", "ACP_TEST_PROMPT=permission"},
	}, func(msg protocol.Message) error {
		mu.Lock()
		defer mu.Unlock()
		switch payload := msg.Payload.(type) {
		case protocol.KeepalivePayload:
			model = payload.Model
		case protocol.PermissionRequestPayload:
			asked <- payload.RequestID
		case protocol.TextPayload:
			texts = append(texts, payload.Data)
		case protocol.TurnEndPayload:
			ended <- struct{}{}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	if models, current := s.Models(); len(models) != 2 || current != "m1" {
		t.Fatalf("models %v current %q", models, current)
	}
	if err := s.SendInput("rm it"); err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-asked:
		_ = s.RespondPermission(protocol.PermissionResponsePayload{RequestID: id, Approved: false})
	case <-time.After(10 * time.Second):
		t.Fatal("no permission request")
	}
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("no turn-end")
	}
	mu.Lock()
	defer mu.Unlock()
	if model != "m1" || len(texts) != 1 || texts[0] != "chose no" {
		t.Fatalf("model %q texts %v", model, texts)
	}
}

func TestACPPromptOutcomeReachesClient(t *testing.T) {
	for _, tc := range []struct {
		prompt, status, errText string
	}{
		{"ok", "completed", ""},
		{"cancelled", "cancelled", ""},
		{"error", "failed", "rpc error -32603: Authentication Fails"},
	} {
		t.Run(tc.prompt, func(t *testing.T) {
			var mu sync.Mutex
			var errText string
			ended := make(chan string, 1)
			s := NewACPSession()
			_, err := s.Start(ACPConfig{
				Command:    os.Args[0],
				Args:       []string{"-test.run=TestACPAgentProcess"},
				WorkingDir: t.TempDir(),
				Env:        []string{"ACP_TEST_AGENT=1", "ACP_TEST_PROMPT=" + tc.prompt},
			}, func(msg protocol.Message) error {
				switch payload := msg.Payload.(type) {
				case protocol.ErrorPayload:
					mu.Lock()
					errText = payload.Message
					mu.Unlock()
				case protocol.TurnEndPayload:
					ended <- payload.Status
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Stop()
			if err := s.SendInput("hi"); err != nil {
				t.Fatal(err)
			}
			select {
			case status := <-ended:
				mu.Lock()
				defer mu.Unlock()
				if status != tc.status || errText != tc.errText {
					t.Fatalf("turn-end %q error %q, want %q %q", status, errText, tc.status, tc.errText)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("no turn-end")
			}
		})
	}
}

func TestACPSessionKeepsBlankPieces(t *testing.T) {
	var mu sync.Mutex
	var texts []string
	ended := make(chan struct{}, 1)
	s := NewACPSession()
	_, err := s.Start(ACPConfig{
		Command:    os.Args[0],
		Args:       []string{"-test.run=TestACPAgentProcess"},
		WorkingDir: t.TempDir(),
		Env:        []string{"ACP_TEST_AGENT=1", "ACP_TEST_PROMPT=pieces"},
	}, func(msg protocol.Message) error {
		mu.Lock()
		defer mu.Unlock()
		switch payload := msg.Payload.(type) {
		case protocol.TextPayload:
			texts = append(texts, payload.Data)
		case protocol.TurnEndPayload:
			ended <- struct{}{}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()
	if err := s.SendInput("go"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ended:
	case <-time.After(10 * time.Second):
		t.Fatal("no turn-end")
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"one", " ", "two", "\n\n", "three"}; !slices.Equal(texts, want) {
		t.Fatalf("texts %q", texts)
	}
}
