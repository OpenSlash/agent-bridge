package remote

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OpenSlash/agent-bridge/protocol"
)

const (
	fakeClaudeEnv = "AGENT_BRIDGE_FAKE_CLAUDE"
	claudeSession = "4f1f7d1e-52f6-4a55-9a3e-0c6c2f0d7a11"
)

// fakeClaude speaks the stream-json protocol of `claude --input-format
// stream-json`. The prompt says what the turn does.
func fakeClaude() {
	out := json.NewEncoder(os.Stdout)
	in := bufio.NewScanner(os.Stdin)
	say := func(text string) {
		_ = out.Encode(map[string]any{"type": "assistant", "message": map[string]any{
			"role": "assistant", "content": []any{map[string]any{"type": "text", "text": text}}}})
	}
	result := func(subtype string, isError bool) {
		_ = out.Encode(map[string]any{"type": "result", "subtype": subtype, "is_error": isError})
	}
	for in.Scan() {
		var msg struct {
			Type      string `json:"type"`
			RequestID string `json:"request_id"`
			Request   struct {
				Subtype string `json:"subtype"`
			} `json:"request"`
			Response struct {
				RequestID string          `json:"request_id"`
				Response  json.RawMessage `json:"response"`
			} `json:"response"`
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(in.Bytes(), &msg) != nil {
			continue
		}
		switch msg.Type {
		case "control_request":
			if msg.Request.Subtype == "interrupt" {
				_ = out.Encode(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": msg.RequestID}})
				result("error_during_execution", true)
			}
		case "control_response":
			say(fmt.Sprintf("%s %s", msg.Response.RequestID, msg.Response.Response))
			result("success", false)
		case "user":
			switch msg.Message.Content {
			case "args":
				raw, _ := json.Marshal(os.Args[1:])
				say(string(raw))
				result("success", false)
			case "folder":
				dir, _ := os.Getwd()
				say(dir)
				result("success", false)
			case "tool":
				_ = out.Encode(map[string]any{"type": "control_request", "request_id": "ask-1", "request": map[string]any{
					"subtype": "can_use_tool", "tool_name": "Bash", "input": map[string]any{"command": "rm a.txt"}}})
			case "fail":
				result("success", true)
			case "wait":
				say("working")
			case "crash":
				os.Exit(3)
			default:
				fmt.Println("not JSON")
				say(msg.Message.Role + ": " + msg.Message.Content)
				result("success", false)
			}
		}
	}
	os.Exit(0)
}

func writeFile(t *testing.T, path, line string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// startFakeClaude starts a native session on fakeClaude and returns its frames.
func startFakeClaude(t *testing.T, cfg Config) (*Service, chan protocol.Message) {
	t.Helper()
	home := t.TempDir()
	setHome(t, home)
	if cfg.Resume { // only a conversation that has a transcript is resumed
		writeFile(t, filepath.Join(home, ".claude", "projects", "p", cfg.SessionID+".jsonl"), "{}")
	}
	t.Setenv(fakeClaudeEnv, "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Command = exe
	if cfg.WorkingDir == "" {
		cfg.WorkingDir = t.TempDir()
	}
	frames := make(chan protocol.Message, 64)
	s := NewService()
	if _, err := s.StartLocal(&cfg, func(m protocol.Message) error { frames <- m; return nil }); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.StopWithReason("test over") })
	return s, frames
}

// waitFrame returns the next frame of a type, skipping the others.
func waitFrame(t *testing.T, frames chan protocol.Message, kind string) protocol.Message {
	t.Helper()
	deadline := time.After(20 * time.Second)
	for {
		select {
		case m := <-frames:
			if m.Type == kind {
				return m
			}
		case <-deadline:
			t.Fatalf("no %s frame", kind)
		}
	}
}

// claudeSaid is the text of the next assistant line.
func claudeSaid(t *testing.T, frames chan protocol.Message) string {
	t.Helper()
	var line struct {
		Message struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"message"`
	}
	data := waitFrame(t, frames, protocol.TypeText).Payload.(protocol.TextPayload).Data
	if err := json.Unmarshal([]byte(data), &line); err != nil || len(line.Message.Content) != 1 {
		t.Fatalf("line %q: %v", data, err)
	}
	return line.Message.Content[0].Text
}

func turnEnd(t *testing.T, frames chan protocol.Message) string {
	t.Helper()
	return waitFrame(t, frames, protocol.TypeTurnEnd).Payload.(protocol.TurnEndPayload).Status
}

func send(t *testing.T, s *Service, text string) {
	t.Helper()
	if err := s.SendInput(text); err != nil {
		t.Fatal(err)
	}
}

// One process answers turn after turn; a line that is no JSON is dropped.
func TestClaudeNativeAnswersEachTurn(t *testing.T) {
	s, frames := startFakeClaude(t, Config{})
	for _, text := range []string{"hello", "again, \"quoted\"\nand more"} {
		send(t, s, text)
		waitFrame(t, frames, protocol.TypeTurnStart)
		if got := claudeSaid(t, frames); got != "user: "+text {
			t.Errorf("got %q", got)
		}
		if got := turnEnd(t, frames); got != protocol.TurnCompleted {
			t.Errorf("turn ended %q", got)
		}
	}
}

func TestClaudeNativeRunsInTheFolder(t *testing.T) {
	dir := t.TempDir()
	s, frames := startFakeClaude(t, Config{WorkingDir: dir})
	send(t, s, "folder")
	got, err := filepath.EvalSymlinks(claudeSaid(t, frames))
	if err != nil {
		t.Fatal(err)
	}
	if want, _ := filepath.EvalSymlinks(dir); got != want {
		t.Errorf("ran in %q, want %q", got, want)
	}
}

func TestClaudeNativeArguments(t *testing.T) {
	stream := []string{"--output-format", "stream-json", "--input-format", "stream-json", "--permission-prompt-tool", "stdio", "--verbose"}
	for _, tc := range []struct {
		name string
		cfg  Config
		want []string
	}{
		{"new", Config{SessionID: claudeSession}, []string{"--permission-mode", "default", "--session-id", claudeSession}},
		{"resumed", Config{SessionID: claudeSession, Resume: true}, []string{"--permission-mode", "default", "--resume", claudeSession}},
		{"model and mode", Config{SessionID: claudeSession, Model: "opus", PermissionMode: protocol.PermissionModePlan, Args: []string{"--add-dir", "x"}},
			[]string{"--add-dir", "x", "--model", "opus", "--permission-mode", "plan", "--session-id", claudeSession}},
		{"no questions", Config{SessionID: claudeSession, PermissionMode: protocol.PermissionModeBypassPermissions},
			[]string{"--permission-mode", "bypassPermissions", "--allow-dangerously-skip-permissions", "--session-id", claudeSession}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, frames := startFakeClaude(t, tc.cfg)
			send(t, s, "args")
			var got []string
			if err := json.Unmarshal([]byte(claudeSaid(t, frames)), &got); err != nil {
				t.Fatal(err)
			}
			if want := append(slices.Clone(stream), tc.want...); !slices.Equal(got, want) {
				t.Errorf("got  %q\nwant %q", got, want)
			}
		})
	}
}

// What the user decides about a tool reaches the CLI in its own words.
func TestClaudeNativePermission(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response protocol.PermissionResponsePayload
		want     []string
	}{
		{"allowed", protocol.PermissionResponsePayload{Approved: true}, []string{`"behavior":"allow"`, `"command":"rm a.txt"`}},
		{"changed", protocol.PermissionResponsePayload{Approved: true, UpdatedInput: map[string]any{"command": "ls"}}, []string{`"behavior":"allow"`, `"command":"ls"`}},
		{"denied", protocol.PermissionResponsePayload{}, []string{`"behavior":"deny"`, `"message":`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, frames := startFakeClaude(t, Config{})
			send(t, s, "tool")
			asked := waitFrame(t, frames, protocol.TypePermissionRequest).Payload.(protocol.PermissionRequestPayload)
			if asked.RequestID != "ask-1" || asked.Tool != "Bash" || permissionRequestInputMap(asked.Input)["command"] != "rm a.txt" {
				t.Fatalf("asked %+v", asked)
			}
			tc.response.RequestID = asked.RequestID
			if err := s.RespondPermission(tc.response); err != nil {
				t.Fatal(err)
			}
			got := claudeSaid(t, frames)
			for _, want := range append(tc.want, "ask-1 ") {
				if !strings.Contains(got, want) {
					t.Errorf("the CLI got %s, without %s", got, want)
				}
			}
			if got := turnEnd(t, frames); got != protocol.TurnCompleted {
				t.Errorf("turn ended %q", got)
			}
		})
	}
}

// Stopping cancels the turn and leaves the session ready for the next one.
func TestClaudeNativeInterrupt(t *testing.T) {
	s, frames := startFakeClaude(t, Config{})
	if err := s.Interrupt(); err == nil {
		t.Error("there was no turn to stop")
	}
	send(t, s, "wait")
	claudeSaid(t, frames)
	if err := s.Interrupt(); err != nil {
		t.Fatal(err)
	}
	if got := turnEnd(t, frames); got != protocol.TurnCancelled {
		t.Errorf("turn ended %q", got)
	}
	send(t, s, "hello")
	if got := claudeSaid(t, frames); got != "user: hello" {
		t.Errorf("got %q", got)
	}
	if got := turnEnd(t, frames); got != protocol.TurnCompleted {
		t.Errorf("turn ended %q", got)
	}
}

func TestClaudeNativeFailures(t *testing.T) {
	for _, prompt := range []string{"fail", "crash"} {
		t.Run(prompt, func(t *testing.T) {
			s, frames := startFakeClaude(t, Config{})
			send(t, s, prompt)
			if got := turnEnd(t, frames); got != protocol.TurnFailed {
				t.Errorf("turn ended %q", got)
			}
			if prompt == "crash" {
				waitFrame(t, frames, protocol.TypeSessionLifecycle)
				if err := s.SendInput("hello"); err == nil {
					t.Error("a dead session took a message")
				}
			}
		})
	}
}

// A message that does not reach the agent ends the turn it began.
func TestClaudeNativeSendFails(t *testing.T) {
	s, frames := startFakeClaude(t, Config{})
	s.mu.Lock()
	stdin := s.stdin
	s.stdin = nil
	s.mu.Unlock()
	if err := s.SendInput("hello"); err == nil {
		t.Error("the message went nowhere")
	}
	if got := turnEnd(t, frames); got != protocol.TurnFailed {
		t.Errorf("turn ended %q", got)
	}
	s.mu.Lock()
	s.stdin = stdin
	s.mu.Unlock()
	send(t, s, "hello")
	if got := turnEnd(t, frames); got != protocol.TurnCompleted {
		t.Errorf("turn ended %q", got)
	}
}
