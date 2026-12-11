package acp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"testing"
	"time"
)

// fakeAgent answers requests with answer(method, params) and lets the test
// send notifications; it returns the client connected to it.
func fakeAgent(t *testing.T, h Handlers, answer func(method string, params json.RawMessage, notify func(string)) (string, string)) *Client {
	t.Helper()
	toAgent, fromClient := io.Pipe()
	toClient, fromAgent := io.Pipe()
	go func() {
		dec := json.NewDecoder(toAgent)
		for {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if dec.Decode(&req) != nil {
				return
			}
			if req.ID == nil {
				continue
			}
			notify := func(update string) {
				fmt.Fprintf(fromAgent, `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":%s}}`+"\n", update)
			}
			result, rpcErr := answer(req.Method, req.Params, notify)
			if rpcErr != "" {
				fmt.Fprintf(fromAgent, `{"jsonrpc":"2.0","id":%s,"error":%s}`+"\n", req.ID, rpcErr)
				continue
			}
			fmt.Fprintf(fromAgent, `{"jsonrpc":"2.0","id":%s,"result":%s}`+"\n", req.ID, result)
		}
	}()
	t.Cleanup(func() { fromClient.Close(); fromAgent.Close() })
	return NewClient(fromClient, toClient, h)
}

func initializeWith(t *testing.T, result string) (int, Capabilities) {
	t.Helper()
	c := fakeAgent(t, Handlers{}, func(string, json.RawMessage, func(string)) (string, string) { return result, "" })
	version, caps, err := Initialize(context.Background(), c, "auto", ClientInfo{Name: "test"})
	if err != nil {
		t.Fatal(err)
	}
	return version, caps
}

func TestInitializeReadsBothProtocols(t *testing.T) {
	if _, caps := initializeWith(t, `{"protocolVersion":2,"capabilities":{"session":{"mcp":{"stdio":{},"http":{}}}}}`); !caps.MCPHTTP || !caps.LoadSession {
		t.Fatalf("v2 caps = %+v", caps)
	}
	if v, caps := initializeWith(t, `{"protocolVersion":1,"agentCapabilities":{"loadSession":true,"mcpCapabilities":{"http":true}}}`); v != 1 || !caps.MCPHTTP || !caps.LoadSession {
		t.Fatalf("v1 = %d %+v", v, caps)
	}
	if _, caps := initializeWith(t, `{"protocolVersion":2,"capabilities":{"session":{"mcp":{"stdio":{}}}}}`); caps.MCPHTTP {
		t.Fatal("stdio-only agent read as http")
	}
}

func TestResumeFallsBackToTheOtherMethod(t *testing.T) {
	var tried []string
	c := fakeAgent(t, Handlers{}, func(method string, _ json.RawMessage, _ func(string)) (string, string) {
		tried = append(tried, method)
		if method == "session/load" {
			return "", `{"code":-32601,"message":"Method not found"}`
		}
		return `{}`, ""
	})
	if _, err := ResumeSession(context.Background(), c, 1, "s", "/w", nil); err != nil {
		t.Fatal(err)
	}
	if len(tried) != 2 || tried[1] != "session/resume" {
		t.Fatalf("tried %v", tried)
	}
}

func TestTurnWaitsForIdleInProtocolTwo(t *testing.T) {
	turn := NewTurn()
	var texts []string
	c := fakeAgent(t, Handlers{Notify: func(method string, params json.RawMessage) {
		if u, ok := DecodeUpdate(params); ok {
			turn.Observe(u)
			if u.Type == UpdateMessage {
				texts = append(texts, u.Text)
			}
		}
	}}, func(method string, _ json.RawMessage, notify func(string)) (string, string) {
		go func() {
			time.Sleep(20 * time.Millisecond)
			notify(`{"sessionUpdate":"agent_message","content":[{"type":"text","text":"he"},{"type":"text","text":"llo"}]}`)
			notify(`{"sessionUpdate":"state_update","state":"idle","stopReason":"end_turn"}`)
		}()
		return `{"messageId":"m"}`, ""
	})
	stop, err := turn.Prompt(context.Background(), c, 2, "s", PromptBlocks("hi"), 5*time.Second)
	if err != nil || stop != "end_turn" {
		t.Fatalf("stop %q err %v", stop, err)
	}
	if len(texts) != 1 || texts[0] != "hello" {
		t.Fatalf("texts %v", texts)
	}
}

func TestUnhandledRequestIsMethodNotFound(t *testing.T) {
	toAgent, fromClient := io.Pipe()
	toClient, fromAgent := io.Pipe()
	t.Cleanup(func() { fromClient.Close(); fromAgent.Close() })
	NewClient(fromClient, toClient, Handlers{})
	go fmt.Fprintln(fromAgent, `{"jsonrpc":"2.0","id":7,"method":"terminal/create","params":{}}`)
	var resp struct {
		ID    int    `json:"id"`
		Error *Error `json:"error"`
	}
	if err := json.NewDecoder(toAgent).Decode(&resp); err != nil {
		t.Fatal(err)
	}
	if resp.ID != 7 || resp.Error == nil || resp.Error.Code != MethodNotFound {
		t.Fatalf("resp %+v", resp)
	}
}

func TestDecodeUpdate(t *testing.T) {
	u, ok := DecodeUpdate(json.RawMessage(`{"sessionId":"s","update":{"sessionUpdate":"tool_call","toolCallId":"t1","title":"Run tests","kind":"execute","rawInput":{"command":"go test ./..."}}}`))
	if !ok || u.Type != UpdateToolCall || u.ToolName != "Run tests" || u.ToolArgs != "go test ./..." || u.ToolKind != "execute" {
		t.Fatalf("tool call = %+v", u)
	}
	u, _ = DecodeUpdate(json.RawMessage(`{"update":{"sessionUpdate":"tool_call_update","toolCallId":"t1","status":"completed","content":[{"type":"content","content":{"type":"text","text":"ok"}}]}}`))
	if u.ToolOutput != "ok" || u.Status != "completed" {
		t.Fatalf("tool result = %+v", u)
	}
	u, _ = DecodeUpdate(json.RawMessage(`{"update":{"sessionUpdate":"agent_message_chunk","messageId":"m","content":{"type":"text","text":"hi"}}}`))
	if u.Text != "hi" || u.MessageID != "m" {
		t.Fatalf("chunk = %+v", u)
	}
	if _, ok := DecodeUpdate(json.RawMessage(`{}`)); ok {
		t.Fatal("empty update decoded")
	}
}

func TestErrorIncludesDetails(t *testing.T) {
	e := &Error{Code: -32603, Message: "Internal error", Data: json.RawMessage(`{"details":"failed to load configuration"}`)}
	if got := e.Error(); got != "rpc error -32603: Internal error: failed to load configuration" {
		t.Fatalf("error = %q", got)
	}
}

func TestMCPServersPayload(t *testing.T) {
	out := MCPServersPayload([]MCPServer{
		{Name: "fs", Command: "npx", Args: []string{"-y", "server-fs"}, Env: map[string]string{"B": "2", "A": "1"}},
		{Name: "web", URL: "https://mcp.example.com/sse"},
		{Name: "plane", URL: "http://127.0.0.1/api/v1/mcp", Headers: map[string]string{"Authorization": "Bearer x"}},
		{Name: ""},
	}, 1)
	if len(out) != 3 {
		t.Fatalf("payload = %+v", out)
	}
	fs := out[0].(map[string]any)
	env, _ := fs["env"].([]map[string]string)
	if fs["command"] != "npx" || len(env) != 2 || env[0]["name"] != "A" {
		t.Fatalf("stdio = %+v", fs)
	}
	if _, typed := fs["type"]; typed {
		t.Fatal("v1 stdio server carries a type")
	}
	if web := out[1].(map[string]any); web["type"] != "sse" {
		t.Fatalf("an /sse server = %+v", web)
	}
	plane := out[2].(map[string]any)
	headers, _ := plane["headers"].([]map[string]string)
	if plane["type"] != "http" || len(headers) != 1 || headers[0]["value"] != "Bearer x" {
		t.Fatalf("http server = %+v", plane)
	}
	if got := MCPServersPayload([]MCPServer{{Name: "fs", Command: "npx"}}, 2)[0].(map[string]any)["type"]; got != "stdio" {
		t.Fatalf("v2 stdio type = %v", got)
	}
}

func TestAutoModeIsFoundInEveryShape(t *testing.T) {
	tests := map[string]struct {
		created, method string
	}{
		"modes":             {`{"modes":{"currentModeId":"auto","availableModes":[{"id":"default"},{"id":"auto"}]}}`, "session/set_mode"},
		"config option":     {`{"configOptions":[{"id":"mode","category":"mode","currentValue":"auto","options":[{"value":"default"}]}]}`, "session/set_config_option"},
		"mixed options":     {`{"configOptions":[{"id":"thinking","type":"boolean","currentValue":true},{"id":"mode","category":"mode","currentValue":"auto","options":[{"value":"default"}]}]}`, "session/set_config_option"},
		"configId (0.106)":  {`{"configOptions":[{"configId":"mode","category":"mode","type":"select","currentValue":"auto","options":[{"value":"default"}]}]}`, "session/set_config_option"},
		"grouped options":   {`{"configOptions":[{"id":"mode","currentValue":"auto","options":[{"group":"Ask","options":[{"value":"default"}]}]}]}`, "session/set_config_option"},
		"chosen on purpose": {`{"modes":{"currentModeId":"acceptEdits","availableModes":[{"id":"default"}]}}`, ""},
	}
	for name, tc := range tests {
		if method, _, _ := AutoModeSwitch("s", json.RawMessage(tc.created)); method != tc.method {
			t.Errorf("%s: method = %q, want %q", name, method, tc.method)
		}
	}
	_, params, _ := AutoModeSwitch("s", json.RawMessage(`{"configOptions":[{"configId":"mode","category":"mode","currentValue":"auto","options":[{"value":"default"}]}]}`))
	if params["configId"] != "mode" || params["type"] != "id" || params["value"] != "default" {
		t.Fatalf("params = %v", params)
	}
}

func TestPermissionOutcome(t *testing.T) {
	params := json.RawMessage(`{"options":[{"optionId":"allow_once","kind":"allow_once"},{"optionId":"reject_once","kind":"reject_once"}]}`)
	if got := PermissionOutcome(params, true)["outcome"].(map[string]any)["optionId"]; got != "allow_once" {
		t.Fatalf("allow = %v", got)
	}
	if got := PermissionOutcome(params, false)["outcome"].(map[string]any)["optionId"]; got != "reject_once" {
		t.Fatalf("deny = %v", got)
	}
	if got := PermissionOutcome(nil, false)["outcome"].(map[string]any)["outcome"]; got != "cancelled" {
		t.Fatalf("empty deny = %v", got)
	}
}

func TestPermissionQuestion(t *testing.T) {
	params := json.RawMessage(`{"toolCall":{"title":"AskUserQuestion","rawInput":{"questions":[{"question":"Which branch?","options":[{"label":"main"},{"label":"release"}]}]}},"options":[{"optionId":"allow_once","kind":"allow_once"}]}`)
	question, options, ok := PermissionQuestion(params)
	if !ok || question != "Which branch?" || len(options) != 2 || options[1] != "release" {
		t.Fatalf("question=%q options=%v ok=%v", question, options, ok)
	}
	if got := PermissionQuestionOutcome(params, "release")["outcome"].(map[string]any)["optionId"]; got != "allow_once" {
		t.Fatalf("outcome = %v", got)
	}
}

func TestPromptBlocksImages(t *testing.T) {
	blocks := PromptBlocks("look\n\n![shot](data:image/png;base64,aGVsbG8=)")
	if len(blocks) != 2 || blocks[0].(map[string]any)["text"] != "look\n\n[image: shot]" {
		t.Fatalf("blocks = %+v", blocks)
	}
	if image := blocks[1].(map[string]any); image["mimeType"] != "image/png" || image["data"] != "aGVsbG8=" {
		t.Fatalf("image = %+v", image)
	}
}

func TestTurnReportsUsage(t *testing.T) {
	const spent = `"usage":{"totalTokens":100,"inputTokens":10,"outputTokens":20,"cachedReadTokens":65,"cachedWriteTokens":5},"_meta":{"quota":{"model_usage":[{"model":"small","token_count":{"totalTokens":1}},{"model":"big","token_count":{"totalTokens":99}}]}}`
	want := Usage{InputTokens: 10, OutputTokens: 20, CachedReadTokens: 65, CachedWriteTokens: 5, Model: "big"}
	for name, tc := range map[string]struct {
		protocol     int
		result, idle string
		want         *Usage
	}{
		"v1":         {1, `{"stopReason":"end_turn",` + spent + `}`, "", &want},
		"v2":         {2, `{"messageId":"m"}`, `{"sessionUpdate":"state_update","state":"idle","stopReason":"end_turn",` + spent + `}`, &want},
		"not given":  {1, `{"stopReason":"end_turn"}`, "", nil},
		"null":       {1, `{"stopReason":"end_turn","usage":null,"_meta":null}`, "", nil},
		"unreadable": {1, `{"usage":"lots","_meta":[],"stopReason":"end_turn"}`, "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			turn := NewTurn()
			c := fakeAgent(t, Handlers{Notify: func(_ string, params json.RawMessage) {
				if u, ok := DecodeUpdate(params); ok {
					turn.Observe(u)
				}
			}}, func(_ string, _ json.RawMessage, notify func(string)) (string, string) {
				if tc.idle != "" {
					go notify(tc.idle)
				}
				return tc.result, ""
			})
			stop, err := turn.Prompt(context.Background(), c, tc.protocol, "s", PromptBlocks("hi"), 5*time.Second)
			if err != nil || stop != "end_turn" {
				t.Fatalf("stop %q err %v", stop, err)
			}
			got := turn.Usage()
			if (got == nil) != (tc.want == nil) || got != nil && *got != *tc.want {
				t.Fatalf("usage = %+v", got)
			}
		})
	}
}
