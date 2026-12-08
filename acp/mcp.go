package acp

import (
	"maps"
	"slices"
	"strings"
)

// MCPServer is an MCP server handed to an agent session: a command it
// starts (stdio) or a URL it connects to.
type MCPServer struct {
	Name    string            `json:"name"`
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	URL     string            `json:"url,omitempty"`
	// Headers go with every request to a URL server (Streamable HTTP).
	Headers map[string]string `json:"headers,omitempty"`
}

// MCPServersPayload converts MCP servers into the ACP session shape for
// the negotiated protocol: v2 tags stdio servers with type "stdio", v1 does
// not. Servers without a name are left out.
func MCPServersPayload(servers []MCPServer, protocol int) []any {
	out := make([]any, 0, len(servers))
	for _, s := range servers {
		if s.Name == "" {
			continue
		}
		if s.URL != "" {
			// ACP takes HTTP servers with a type and headers as name/value pairs.
			headers := make([]map[string]string, 0, len(s.Headers))
			for _, k := range slices.Sorted(maps.Keys(s.Headers)) {
				headers = append(headers, map[string]string{"name": k, "value": s.Headers[k]})
			}
			// The older SSE transport conventionally lives at /sse.
			kind := "http"
			if strings.HasSuffix(strings.TrimRight(s.URL, "/"), "/sse") {
				kind = "sse"
			}
			out = append(out, map[string]any{"type": kind, "name": s.Name, "url": s.URL, "headers": headers})
			continue
		}
		// ACP requires args and env, with env as name/value pairs.
		args := s.Args
		if args == nil {
			args = []string{}
		}
		env := make([]map[string]string, 0, len(s.Env))
		for _, k := range slices.Sorted(maps.Keys(s.Env)) {
			env = append(env, map[string]string{"name": k, "value": s.Env[k]})
		}
		entry := map[string]any{"name": s.Name, "command": s.Command, "args": args, "env": env}
		if protocol >= 2 {
			entry["type"] = "stdio"
		}
		out = append(out, entry)
	}
	return out
}
