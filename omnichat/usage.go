package omnichat

import "context"

// Usage says how full a conversation is and what it took.
type Usage struct {
	// ContextTokens is the conversation's size as the model saw it last, 0 when that
	// is not known.
	ContextTokens int `json:"context_tokens"`
	// ContextLimit is the size it may reach, 0 for no limit, and CompactAt the size
	// from which the next question has its earlier messages summarised.
	ContextLimit int `json:"context_limit"`
	CompactAt    int `json:"compact_at"`
	// Compactions counts how often that was done.
	Compactions int `json:"compactions"`
	// Turn is what the last question took, Conversation what all of them did.
	Turn         Spent `json:"turn"`
	Conversation Spent `json:"conversation"`
}

// Spent is what a number of model calls took. InputTokens has CachedInputTokens in it.
type Spent struct {
	InputTokens       int `json:"input_tokens"`
	CachedInputTokens int `json:"cached_input_tokens"`
	OutputTokens      int `json:"output_tokens"`
	Calls             int `json:"calls"`
	// CostUSD is nil when one of the calls was made on a model without a price.
	CostUSD *float64 `json:"cost_usd"`
}

// Usage asks the chat plugin about the conversation id.
func (s *Store) Usage(ctx context.Context, id string) (Usage, error) {
	var out Usage
	err := pluginCall(ctx, s.cfg.Transport, "chat.conversation.usage", map[string]any{"ticket_id": id}, &out)
	return out, err
}
