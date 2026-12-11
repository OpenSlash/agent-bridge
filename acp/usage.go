package acp

import "encoding/json"

// Usage is the tokens one turn spent. Agents count the prompt's cached
// tokens apart from InputTokens. ACP still drafts this report, so agents
// may leave it out.
type Usage struct {
	InputTokens       int
	OutputTokens      int
	CachedReadTokens  int
	CachedWriteTokens int
	// Model is the model that spent the most, when the agent names it.
	Model string
}

// usageReport reads a usage report. One of an unexpected shape is as good
// as none: it must not fail the turn it came with.
type usageReport struct{ *Usage }

func (r *usageReport) UnmarshalJSON(raw []byte) error {
	var usage *struct {
		InputTokens       int `json:"inputTokens"`
		OutputTokens      int `json:"outputTokens"`
		CachedReadTokens  int `json:"cachedReadTokens"`
		CachedWriteTokens int `json:"cachedWriteTokens"`
	}
	if json.Unmarshal(raw, &usage) == nil && usage != nil {
		r.Usage = &Usage{
			InputTokens: usage.InputTokens, OutputTokens: usage.OutputTokens,
			CachedReadTokens: usage.CachedReadTokens, CachedWriteTokens: usage.CachedWriteTokens,
		}
	}
	return nil
}

// usageModel reads the model from the quota report agents send with usage.
type usageModel struct{ name string }

func (m *usageModel) UnmarshalJSON(raw []byte) error {
	var meta struct {
		Quota struct {
			ModelUsage []struct {
				Model      string `json:"model"`
				TokenCount struct {
					TotalTokens int `json:"totalTokens"`
				} `json:"token_count"`
			} `json:"model_usage"`
		} `json:"quota"`
	}
	if json.Unmarshal(raw, &meta) != nil {
		return nil
	}
	most := -1
	for _, used := range meta.Quota.ModelUsage {
		if used.TokenCount.TotalTokens > most {
			most, m.name = used.TokenCount.TotalTokens, used.Model
		}
	}
	return nil
}

// turnUsage is the usage fields of the message that ends a turn.
type turnUsage struct {
	Usage usageReport `json:"usage"`
	Meta  usageModel  `json:"_meta"`
}

func (u turnUsage) usage() *Usage {
	if u.Usage.Usage != nil {
		u.Usage.Usage.Model = u.Meta.name
	}
	return u.Usage.Usage
}
