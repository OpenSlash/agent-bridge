package remote

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OpenSlash/agent-bridge/protocol"

	"github.com/gorilla/websocket"
)

const (
	fakeCodexEnv = "AGENT_BRIDGE_FAKE_CODEX"
	testThread   = "01a2b2b1-f4b0-71a3-952c-5e6d83362c55"
)

func TestMain(m *testing.M) {
	if mode := os.Getenv(fakeCodexEnv); mode != "" {
		fakeCodex(mode)
		return
	}
	if os.Getenv(fakeClaudeEnv) != "" {
		fakeClaude()
		return
	}
	os.Exit(m.Run())
}

type oneConn struct {
	conn chan net.Conn
}

func (l *oneConn) Accept() (net.Conn, error) {
	c, ok := <-l.conn
	if !ok {
		select {}
	}
	return c, nil
}
func (l *oneConn) Close() error   { return nil }
func (l *oneConn) Addr() net.Addr { return pipeAddr{} }

// fakeCodex plays both servers: its own app-server, where the thread is
// always taken, and the shared one behind the proxy.
func fakeCodex(mode string) {
	proxied := slices.Contains(os.Args, "proxy")
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		for {
			var in struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params map[string]any  `json:"params"`
				Result any             `json:"result"`
			}
			if conn.ReadJSON(&in) != nil {
				os.Exit(0)
			}
			reply := func(result any) { _ = conn.WriteJSON(map[string]any{"id": in.ID, "result": result}) }
			note := func(method string, params any) {
				_ = conn.WriteJSON(map[string]any{"method": method, "params": params})
			}
			switch {
			case in.Method == "initialize":
				reply(map[string]any{})
			case in.Method == "thread/resume" && !proxied:
				_ = conn.WriteJSON(map[string]any{"id": in.ID, "error": map[string]any{"message": "thread already has an active writer"}})
			case in.Method == "thread/resume":
				turn := map[string]any{"id": "pc-turn", "status": "inProgress"}
				if mode == "idle" {
					turn["status"] = "completed"
				}
				reply(map[string]any{
					"thread": map[string]any{"id": testThread}, "model": "m1", "cwd": os.Getenv("FAKE_CWD"),
					"approvalPolicy": "never", "sandbox": map[string]any{"type": "dangerFullAccess"},
					"initialTurnsPage": map[string]any{"data": []any{turn}},
				})
				if mode == "approval" {
					ask := func(id int, thread string) {
						_ = conn.WriteJSON(map[string]any{"id": id, "method": "item/commandExecution/requestApproval", "params": map[string]any{"threadId": thread, "command": "ls"}})
					}
					ask(8, "other")
					ask(7, testThread)
					time.Sleep(300 * time.Millisecond)
					note("serverRequest/resolved", map[string]any{"threadId": testThread, "requestId": 7})
				}
			case in.Method == "turn/start" || in.Method == "turn/interrupt":
				data, _ := json.Marshal(in.Params)
				f, _ := os.OpenFile(os.Getenv("FAKE_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
				fmt.Fprintf(f, "%s %s\n", in.Method, data)
				_ = f.Close()
				reply(map[string]any{"turn": map[string]any{"id": "turn-1"}})
				note("thread/status/changed", map[string]any{"threadId": "other", "status": map[string]any{"type": "active"}})
			}
		}
	})
	if proxied {
		if mode == "noserver" {
			os.Exit(1)
		}
		l := &oneConn{conn: make(chan net.Conn, 1)}
		// The server needs read deadlines, which stdin does not have.
		near, far := net.Pipe()
		go func() { _, _ = io.Copy(near, os.Stdin); os.Exit(0) }()
		go func() { _, _ = io.Copy(os.Stdout, near) }()
		l.conn <- far
		_ = http.Serve(l, handler)
		return
	}
	addr := strings.TrimPrefix(os.Args[len(os.Args)-1], "ws://")
	_ = http.ListenAndServe(addr, handler)
}

func startShared(t *testing.T, mode string, share bool) (*Service, chan protocol.Message, func() string, error) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake codex is a shell script")
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := filepath.Join(dir, "codex")
	if err := os.WriteFile(command, []byte("#!/bin/sh\nexec '"+exe+"' \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	// The bridge resumes only a thread whose file it finds.
	t.Setenv("HOME", dir)
	sessions := filepath.Join(dir, ".codex", "sessions", "2026", "01", "01")
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatal(err)
	}
	meta := fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"timestamp":"2026-01-01T00:00:00Z","cwd":%q,"source":"cli"}}`+"\n", testThread, dir)
	if err := os.WriteFile(filepath.Join(sessions, "rollout-2026-01-01T00-00-00-"+testThread+".jsonl"), []byte(meta), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(fakeCodexEnv, mode)
	t.Setenv("FAKE_LOG", log)
	t.Setenv("FAKE_CWD", dir)
	messages := make(chan protocol.Message, 100)
	s := NewService()
	_, err = s.StartLocal(&Config{Command: command, WorkingDir: dir, SessionID: testThread, RuntimeSessionID: testThread, Resume: true, SharedCodex: share},
		func(m protocol.Message) error { messages <- m; return nil })
	t.Cleanup(func() { _ = s.Stop() })
	return s, messages, func() string { data, _ := os.ReadFile(log); return string(data) }, err
}

func waitMessage(t *testing.T, messages chan protocol.Message, kind string) protocol.Message {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case m := <-messages:
			if m.Type == kind {
				return m
			}
		case <-timeout:
			t.Fatalf("no %s message", kind)
		}
	}
}

func TestSharedCodexKeepsTheOtherClientsSettings(t *testing.T) {
	s, _, log, err := startShared(t, "idle", true)
	if err != nil {
		t.Fatal(err)
	}
	if s.CurrentPermissionMode() != protocol.PermissionModeBypassPermissions || s.CurrentSandboxMode() != protocol.SandboxModeDangerFullAccess || s.CurrentModel() != "m1" {
		t.Fatalf("settings = %s %s %s", s.CurrentPermissionMode(), s.CurrentSandboxMode(), s.CurrentModel())
	}
	if err := s.SendInput("hello"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"approvalPolicy", "sandboxPolicy", "cwd", "model"} {
		if strings.Contains(log(), name) {
			t.Fatalf("turn overrides %s: %s", name, log())
		}
	}
	time.Sleep(100 * time.Millisecond)
	if got := s.RuntimeSessionID(); got != testThread {
		t.Fatalf("moved to another thread: %s", got)
	}
	if err := s.ApplySessionConfig(protocol.SessionConfigPayload{Model: "m2", ApplyModel: true, SandboxMode: protocol.SandboxModeReadOnly}); err != nil {
		t.Fatal(err)
	}
	if err := s.SendInput("again"); err != nil {
		t.Fatal(err)
	}
	if last := log()[strings.Index(log(), "\n"):]; !strings.Contains(last, `"model":"m2"`) || !strings.Contains(last, "readOnly") || strings.Contains(last, "approvalPolicy") {
		t.Fatalf("second turn = %s", last)
	}
}

func TestSharedCodexInterruptsTheTurnItJoined(t *testing.T) {
	s, messages, log, err := startShared(t, "running", true)
	if err != nil {
		t.Fatal(err)
	}
	waitMessage(t, messages, protocol.TypeTurnStart)
	if err := s.Interrupt(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log(), "pc-turn") {
		t.Fatalf("log = %s", log())
	}
}

func TestSharedCodexApprovalAnsweredElsewhere(t *testing.T) {
	_, messages, _, err := startShared(t, "approval", true)
	if err != nil {
		t.Fatal(err)
	}
	asked := waitMessage(t, messages, protocol.TypePermissionRequest).Payload.(protocol.PermissionRequestPayload)
	if asked.RequestID != "7" {
		t.Fatalf("asked about request %s of another thread", asked.RequestID)
	}
	waitMessage(t, messages, protocol.TypePermissionCleared)
}

func TestBusyCodexThreadStaysAnErrorWithoutASharedServer(t *testing.T) {
	for _, tc := range []struct {
		mode  string
		share bool
	}{{"noserver", true}, {"idle", false}} {
		if _, _, _, err := startShared(t, tc.mode, tc.share); !isCodexThreadBusy(err) {
			t.Fatalf("%s share=%t: err = %v", tc.mode, tc.share, err)
		}
	}
}
