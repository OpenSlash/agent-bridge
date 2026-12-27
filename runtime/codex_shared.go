package remote

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"os/exec"
	"strings"
	"time"

	"github.com/OpenSlash/agent-bridge/internal/applog"
	"github.com/OpenSlash/agent-bridge/protocol"

	"github.com/gorilla/websocket"
)

// codexProxyTimeout bounds how long the shared app-server may take to answer.
const codexProxyTimeout = 20 * time.Second

// codexShared marks a session joined on Codex's shared app-server, where
// another client has the same thread open. It holds the settings the thread
// runs with, so that a turn sent from here names only what was changed here
// and leaves the other client's choices alone.
type codexShared struct {
	model, permissionMode, sandboxMode string
}

type codexThreadSettings struct {
	Model          string          `json:"model"`
	ApprovalPolicy json.RawMessage `json:"approvalPolicy"`
	Sandbox        json.RawMessage `json:"sandbox"`
	SandboxPolicy  json.RawMessage `json:"sandboxPolicy"`
}

func (t codexThreadSettings) shared() codexShared {
	out := codexShared{model: strings.TrimSpace(t.Model), permissionMode: protocol.PermissionModeDefault, sandboxMode: protocol.SandboxModeWorkspaceWrite}
	var approval string // granular policies are objects and ask, like the default
	_ = json.Unmarshal(t.ApprovalPolicy, &approval)
	switch approval {
	case "never":
		out.permissionMode = protocol.PermissionModeBypassPermissions
	case "untrusted":
		out.permissionMode = protocol.PermissionModeDontAsk
	}
	raw := t.Sandbox
	if len(raw) == 0 {
		raw = t.SandboxPolicy
	}
	var sandbox struct {
		Type string `json:"type"`
	}
	_ = json.Unmarshal(raw, &sandbox)
	switch sandbox.Type {
	case "dangerFullAccess":
		out.sandboxMode = protocol.SandboxModeDangerFullAccess
	case "readOnly":
		out.sandboxMode = protocol.SandboxModeReadOnly
	}
	return out
}

type codexSharedResume struct {
	codexThreadSettings
	Thread           codexThreadSnapshot `json:"thread"`
	Cwd              string              `json:"cwd"`
	InitialTurnsPage struct {
		Data []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"data"`
	} `json:"initialTurnsPage"`
}

func isCodexThreadBusy(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "already has an active writer")
}

// codexJoin is a connection to a thread on the shared app-server.
type codexJoin struct {
	cmd      *exec.Cmd
	stdin    io.WriteCloser
	stdout   io.ReadCloser
	reader   *bufio.Reader
	settings codexShared
	threadID string
	cwd      string
	turnID   string // the turn that was running when we joined, if any
}

func (j *codexJoin) close() {
	_ = j.stdin.Close()
	terminateProcess(j.cmd)
}

// joinSharedCodex opens a thread through `codex app-server proxy`, which
// relays to the app-server Codex's own terminals share. The proxy is the only
// process this session owns: ending it leaves the thread to the others.
func (s *Service) joinSharedCodex(workingDir, threadID string) (*codexJoin, error) {
	args := append(append([]string{}, s.cfg.Args...), "app-server", "proxy")
	cmd := exec.Command(s.cfg.Command, args...)
	hideBackgroundConsole(cmd)
	cmd.Dir = workingDir
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	// Pipes have no deadlines everywhere, so a server that never answers is
	// left by ending the proxy.
	timer := time.AfterFunc(codexProxyTimeout, func() { terminateProcess(cmd) })
	defer timer.Stop()

	conn, _, err := websocket.NewClient(&pipeConn{ReadCloser: out, in: in}, &url.URL{Scheme: "ws", Host: "localhost", Path: "/"}, nil, 0, 0)
	if err != nil {
		_ = in.Close()
		terminateProcess(cmd)
		_ = cmd.Wait()
		return nil, fmt.Errorf("connect to the shared codex app-server: %w", err)
	}
	stdin, stdout := s.startCodexWSBridge(cmd, conn)
	join := &codexJoin{cmd: cmd, stdin: stdin, stdout: stdout, reader: bufio.NewReader(stdout), threadID: threadID}
	if err := join.resume(); err != nil {
		join.close()
		_ = cmd.Wait()
		return nil, err
	}
	return join, nil
}

func (j *codexJoin) resume() error {
	if err := codexCallSync(j.stdin, j.reader, "initialize", map[string]any{
		"clientInfo":   map[string]any{"name": "acw2a", "version": "0.0.0"},
		"capabilities": map[string]any{"experimentalApi": true},
	}, nil); err != nil {
		return err
	}
	if err := writeCodexRPCEnvelope(j.stdin, map[string]any{"method": "initialized"}); err != nil {
		return err
	}
	// Only the latest turn is asked for: a long thread runs to hundreds of
	// megabytes, and local mode does not use the history.
	var result codexSharedResume
	if err := codexCallSync(j.stdin, j.reader, "thread/resume", map[string]any{
		"threadId":         j.threadID,
		"excludeTurns":     true,
		"initialTurnsPage": map[string]any{"limit": 1},
	}, &result); err != nil {
		return err
	}
	if got := strings.TrimSpace(result.Thread.ID); got != j.threadID {
		return fmt.Errorf("codex resumed thread %q instead of %q", got, j.threadID)
	}
	j.settings = result.codexThreadSettings.shared()
	if j.cwd = strings.TrimSpace(result.Cwd); j.cwd == "" {
		j.cwd = strings.TrimSpace(result.Thread.Cwd)
	}
	for _, turn := range result.InitialTurnsPage.Data {
		if turn.Status == "inProgress" {
			j.turnID = turn.ID
		}
	}
	applog.Info.Printf("[Remote] codex joined shared thread: thread=%s running_turn=%s", j.threadID, j.turnID)
	return nil
}

func (s *Service) isCodexShared() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.codexShared != nil
}

// foreignCodexThread reports whether a message from the shared app-server is
// about a thread other than this session's.
func (s *Service) foreignCodexThread(params json.RawMessage) bool {
	if !s.isCodexShared() {
		return false
	}
	threadID := codexNotificationThreadID(params)
	return threadID != "" && threadID != s.getCodexThreadID()
}

// addSharedTurnSettings names in params the settings changed here since the
// thread's own were last seen.
func (s *Service) addSharedTurnSettings(params map[string]any) {
	model, permission, sandbox := s.getCurrentModel(), s.getCurrentPermissionMode(), s.getCurrentSandboxMode()
	s.mu.Lock()
	shared := *s.codexShared
	s.mu.Unlock()
	if model != "" && model != shared.model {
		params["model"] = model
	}
	if permission != shared.permissionMode {
		params["approvalPolicy"] = codexApprovalPolicy(permission)
	}
	if sandbox != shared.sandboxMode {
		params["sandboxPolicy"] = codexSandboxPolicy(s.getCurrentDir(), sandbox)
	}
}

// noteSharedSettings records the settings the thread now runs with and tells
// the client, whichever side changed them.
func (s *Service) noteSharedSettings(sessionID string, params json.RawMessage) {
	var update struct {
		Settings codexThreadSettings `json:"threadSettings"`
	}
	if err := json.Unmarshal(params, &update); err != nil {
		return
	}
	settings := update.Settings.shared()
	s.mu.Lock()
	if s.codexShared == nil {
		s.mu.Unlock()
		return
	}
	s.codexShared = &settings
	s.currentModel = settings.model
	s.currentPermissionMode = settings.permissionMode
	s.currentSandboxMode = settings.sandboxMode
	s.mu.Unlock()
	if err := s.sendCurrentKeepalive(sessionID); err != nil {
		applog.Errorf("[Remote] codex shared settings keepalive failed: session=%s err=%v", sessionID, err)
	}
}

// codexResolvedRequestID names the request a serverRequest/resolved is about.
func codexResolvedRequestID(params json.RawMessage) string {
	var resolved struct {
		RequestID json.RawMessage `json:"requestId"`
	}
	if err := json.Unmarshal(params, &resolved); err != nil {
		return ""
	}
	return codexRPCEnvelope{ID: resolved.RequestID}.idString()
}

func codexStartedTurnID(params json.RawMessage) string {
	var started struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	_ = json.Unmarshal(params, &started)
	return strings.TrimSpace(started.Turn.ID)
}

// pipeConn is a child process's stdin and stdout as one connection.
type pipeConn struct {
	io.ReadCloser
	in io.WriteCloser
}

func (p *pipeConn) Write(b []byte) (int, error) { return p.in.Write(b) }
func (p *pipeConn) Close() error {
	err := p.in.Close()
	if readErr := p.ReadCloser.Close(); err == nil {
		err = readErr
	}
	return err
}
func (p *pipeConn) LocalAddr() net.Addr              { return pipeAddr{} }
func (p *pipeConn) RemoteAddr() net.Addr             { return pipeAddr{} }
func (p *pipeConn) SetDeadline(time.Time) error      { return nil }
func (p *pipeConn) SetReadDeadline(time.Time) error  { return nil }
func (p *pipeConn) SetWriteDeadline(time.Time) error { return nil }

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }
