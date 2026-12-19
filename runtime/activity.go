package remote

import (
	"encoding/json"
	"sync"
)

// activityObserver lets an embedding project explicit lifecycle notifications
// before translation drops their ids or status. The handler must not retain the
// raw notification. A true return replaces the legacy title or plan text only.
type activityObserver struct {
	mu      sync.RWMutex
	handler func(string, json.RawMessage) bool
}

func (o *activityObserver) set(h func(string, json.RawMessage) bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.handler = h
}
func (o *activityObserver) notify(method string, raw json.RawMessage) bool {
	o.mu.RLock()
	h := o.handler
	o.mu.RUnlock()
	return h != nil && h(method, raw)
}

// SetActivityHandler observes local Codex item and plan notifications. Set it
// before StartLocal. Params can contain private input and output.
func (s *Service) SetActivityHandler(h func(string, json.RawMessage) bool) { s.activity.set(h) }

// SetActivityHandler observes ACP tool and plan update objects before rendering.
func (s *ACPSession) SetActivityHandler(h func(string, json.RawMessage) bool) { s.activity.set(h) }
