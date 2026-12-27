package main

import (
	"context"
	"encoding/json"
	"fmt"
)

// Attachment is one file sent with a user message: a Files row.
type Attachment struct {
	FileID string `json:"file_id"`
	Name   string `json:"name"`
	MIME   string `json:"mime"`
}

// Store is the ChatTurnRequests and AiCalls persistence behind the
// saving handlers: the request rows a turn records and the spend ledger.
// The production implementation is GraphQL over the plugin connection;
// tests fake it in memory.
type Store interface {
	// FindTurnRequest returns the id of the person's ChatTurnRequests row
	// with digest, or "" when there is none.
	FindTurnRequest(ctx context.Context, userID, digest string) (string, error)
	// CreateTurnRequest inserts one ChatTurnRequests row and returns its id.
	CreateTurnRequest(ctx context.Context, r TurnRequest) (string, error)
	// RecordAISpend writes one AiCalls row for a finished turn.
	RecordAISpend(ctx context.Context, userID, groupID string, amountCents int) error
}

// addAISpendMutation inserts one row into omni's aicalls table so the
// server can accumulate the caller's monthly AI spend for quota tracking.
// group_id is the server-vouched billing group from the request envelope
// (empty stamps NULL: excluded from group sums). Copied from the search
// plugin's spend report.
const addAISpendMutation = `
mutation($userId: UUID!, $groupId: UUID, $amountCents: Int!) {
    createAiCalls(input: { user_id: $userId, group_id: $groupId, amount_cents: $amountCents }) { id }
}`

// graphQLStore is the Store over omni's GraphQL API. Field names follow
// the engine's conventions: snake_case columns in filters, camelCase
// everywhere else (see the comms plugin's thread store).
type graphQLStore struct {
	mutate func(ctx context.Context, query string, vars map[string]any, into any) error
}

func newGraphQLStore(mutate func(ctx context.Context, query string, vars map[string]any, into any) error) *graphQLStore {
	return &graphQLStore{mutate: mutate}
}

func (s *graphQLStore) FindTurnRequest(ctx context.Context, userID, digest string) (string, error) {
	var out struct {
		ChatTurnRequests []struct {
			ID string `json:"id"`
		} `json:"chatTurnRequests"`
	}
	if err := s.mutate(ctx,
		`query($uid: UUID!, $d: String!) { chatTurnRequests(filter: {userId: {_eq: $uid}, digest: {_eq: $d}}, limit: 1) { id } }`,
		map[string]any{"uid": userID, "d": digest}, &out); err != nil {
		return "", fmt.Errorf("chat: find turn request: %w", err)
	}
	if len(out.ChatTurnRequests) == 0 {
		return "", nil
	}
	return out.ChatTurnRequests[0].ID, nil
}

func (s *graphQLStore) CreateTurnRequest(ctx context.Context, r TurnRequest) (string, error) {
	var out struct {
		CreateChatTurnRequests struct {
			ID string `json:"id"`
		} `json:"createChatTurnRequests"`
	}
	in := map[string]any{
		"userId":          r.UserID,
		"digest":          r.Digest,
		"systemPrompt":    r.SystemPrompt,
		"turnSystem":      r.TurnSystem,
		"toolsDigest":     r.ToolsDigest,
		"reasoningEffort": r.ReasoningEffort,
	}
	// tools stays null when the turn sent none.
	if r.ToolsDigest != "" {
		in["tools"] = r.Tools
	}
	if err := s.mutate(ctx,
		`mutation($in: ChatTurnRequestsCreateInput!) { createChatTurnRequests(input: $in) { id } }`,
		map[string]any{"in": in}, &out); err != nil {
		return "", fmt.Errorf("chat: create turn request: %w", err)
	}
	return out.CreateChatTurnRequests.ID, nil
}

func (s *graphQLStore) RecordAISpend(ctx context.Context, userID, groupID string, amountCents int) error {
	var group any
	if groupID != "" {
		group = groupID
	}
	var out struct{}
	if err := s.mutate(ctx, addAISpendMutation, map[string]any{
		"userId": userID, "groupId": group, "amountCents": amountCents,
	}, &out); err != nil {
		return fmt.Errorf("chat: report ai spend: %w", err)
	}
	return nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func derefInt(n *int) int {
	if n == nil {
		return 0
	}
	return *n
}

// decodeAttachments reads the attachments column; null, empty or
// undecodable JSON gives none.
func decodeAttachments(raw json.RawMessage) []Attachment {
	if len(raw) == 0 {
		return nil
	}
	var a []Attachment
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil
	}
	return a
}
