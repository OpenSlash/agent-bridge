package remote

import (
	"bufio"
	"encoding/json"
	"os"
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
			reply["result"] = map[string]any{"sessionId": "s1"}
		case "session/prompt":
			switch os.Getenv("ACP_TEST_PROMPT") {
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

func TestACPPromptOutcomeReachesClient(t *testing.T) {
	for _, tc := range []struct {
		prompt, status, errText string
	}{
		{"ok", "completed", ""},
		{"cancelled", "cancelled", ""},
		{"error", "failed", "rpc session/prompt: Authentication Fails"},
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
