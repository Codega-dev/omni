package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// Session is the ChatSessions row a turn belongs to.
type Session struct {
	ID     string
	UserID string
}

// Attachment is one file sent with a user message: a Files row.
type Attachment struct {
	FileID string `json:"file_id"`
	Name   string `json:"name"`
	MIME   string `json:"mime"`
}

// ChatMessage is one ChatMessages transcript row.
type ChatMessage struct {
	ID          string
	SessionID   string
	UserID      string
	Seq         int
	Role        string
	Status      string
	Content     string
	Thinking    string
	ToolCalls   string // raw JSON array, "" = none
	ToolCallID  string
	InputTokens int
	// CachedInputTokens is the part of InputTokens the provider served
	// from its cache.
	CachedInputTokens int
	OutputTokens      int
	CostCents         int
	Error             string
	// Model and Tier name the seat an assistant row's turn ran on.
	Model string
	Tier  string
	// RequestID is the ChatTurnRequests row the turn sent; "" when none.
	RequestID string
	// FinishReason is the provider's finish reason on a finished row.
	FinishReason string
	// Attachments are the files a user row was sent with; none when the
	// column is null or does not decode.
	Attachments []Attachment
}

// NewMessage is the assistant row a turn inserts before streaming.
//
// **invariant:** Model and Tier are written with the row, never later, so
// every assistant row names the seat it ran on whatever its end.
type NewMessage struct {
	SessionID string
	UserID    string
	Seq       int
	Role      string
	Status    string
	Content   string
	Thinking  string
	// Model is the model id the turn runs on; Tier is "" for the default
	// seat and "strong" for the strong seat.
	Model string
	Tier  string
	// RequestID is the ChatTurnRequests row the turn sent; "" leaves
	// request_id null.
	RequestID string
}

// Store is the transcript persistence behind the handlers: omni's
// ChatSessions, ChatMessages and ChatTurnRequests tables plus the AiCalls
// spend ledger.
// The production implementation is GraphQL over the plugin connection;
// tests fake it in memory.
type Store interface {
	// GetSession returns the session row, or nil when there is none.
	GetSession(ctx context.Context, id string) (*Session, error)
	// SetSessionModel records the model id a turn of the session runs on.
	SetSessionModel(ctx context.Context, sessionID, model string) error
	// GetMessage returns one message row, or nil when there is none.
	GetMessage(ctx context.Context, id string) (*ChatMessage, error)
	// SessionState reports whether the session already has a streaming
	// row and the highest seq taken, in one round trip.
	SessionState(ctx context.Context, sessionID string) (hasStreaming bool, maxSeq int, err error)
	// ListSessionMessages returns the session's rows ordered by seq.
	ListSessionMessages(ctx context.Context, sessionID string) ([]ChatMessage, error)
	// CreateMessage inserts one row and returns its id.
	CreateMessage(ctx context.Context, m NewMessage) (string, error)
	// FindTurnRequest returns the id of the person's ChatTurnRequests row
	// with digest, or "" when there is none.
	FindTurnRequest(ctx context.Context, userID, digest string) (string, error)
	// CreateTurnRequest inserts one ChatTurnRequests row and returns its id.
	CreateTurnRequest(ctx context.Context, r TurnRequest) (string, error)
	// UpdateProgress rewrites the streaming row's in-place text.
	UpdateProgress(ctx context.Context, id, content, thinking string) error
	// FinishMessage writes the terminal completion in one update.
	// cachedInputTokens is the part of inputTokens served from the
	// provider's cache; finishReason is the provider's finish reason.
	FinishMessage(ctx context.Context, id, content, thinking, toolCallsJSON string, inputTokens, cachedInputTokens, outputTokens, costCents int, finishReason string) error
	// FailMessage marks the row error with the message.
	FailMessage(ctx context.Context, id, errMsg string) error
	// StopMessage marks the row stopped, keeping the text so far.
	StopMessage(ctx context.Context, id string) error
	// InterruptStreaming marks every row still streaming as error.
	// It runs once at startup, for turns a restart orphaned.
	InterruptStreaming(ctx context.Context) (int, error)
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

func (s *graphQLStore) GetSession(ctx context.Context, id string) (*Session, error) {
	var out struct {
		ChatSession *struct {
			ID     string `json:"id"`
			UserID string `json:"userId"`
		} `json:"chatSessionsByID"`
	}
	if err := s.mutate(ctx,
		`query($id: ID!) { chatSessionsByID(id: $id) { id userId } }`,
		map[string]any{"id": id}, &out); err != nil {
		return nil, fmt.Errorf("chat: get session: %w", err)
	}
	if out.ChatSession == nil {
		return nil, nil
	}
	return &Session{ID: out.ChatSession.ID, UserID: out.ChatSession.UserID}, nil
}

func (s *graphQLStore) SetSessionModel(ctx context.Context, sessionID, model string) error {
	var out struct {
		UpdateChatSessions struct {
			ID string `json:"id"`
		} `json:"updateChatSessions"`
	}
	if err := s.mutate(ctx,
		`mutation($id: ID!, $in: ChatSessionsUpdateInput!) { updateChatSessions(id: $id, input: $in) { id } }`,
		map[string]any{"id": sessionID, "in": map[string]any{"model": model}}, &out); err != nil {
		return fmt.Errorf("chat: set session model: %w", err)
	}
	return nil
}

func (s *graphQLStore) GetMessage(ctx context.Context, id string) (*ChatMessage, error) {
	var out struct {
		ChatMessage *struct {
			ID        string `json:"id"`
			SessionID string `json:"sessionId"`
			UserID    string `json:"userId"`
			Status    string `json:"status"`
		} `json:"chatMessagesByID"`
	}
	if err := s.mutate(ctx,
		`query($id: ID!) { chatMessagesByID(id: $id) { id sessionId userId status } }`,
		map[string]any{"id": id}, &out); err != nil {
		return nil, fmt.Errorf("chat: get message: %w", err)
	}
	if out.ChatMessage == nil {
		return nil, nil
	}
	return &ChatMessage{
		ID:        out.ChatMessage.ID,
		SessionID: out.ChatMessage.SessionID,
		UserID:    out.ChatMessage.UserID,
		Status:    out.ChatMessage.Status,
	}, nil
}

func (s *graphQLStore) SessionState(ctx context.Context, sessionID string) (bool, int, error) {
	var out struct {
		ChatMessages []struct {
			Seq    int    `json:"seq"`
			Status string `json:"status"`
		} `json:"chatMessages"`
	}
	if err := s.mutate(ctx,
		`query($sid: UUID!) { chatMessages(filter: {sessionId: {_eq: $sid}}) { seq status } }`,
		map[string]any{"sid": sessionID}, &out); err != nil {
		return false, 0, fmt.Errorf("chat: session state: %w", err)
	}
	var hasStreaming bool
	maxSeq := -1
	for _, m := range out.ChatMessages {
		if m.Status == "streaming" {
			hasStreaming = true
		}
		if m.Seq > maxSeq {
			maxSeq = m.Seq
		}
	}
	return hasStreaming, maxSeq, nil
}

func (s *graphQLStore) ListSessionMessages(ctx context.Context, sessionID string) ([]ChatMessage, error) {
	var out struct {
		ChatMessages []struct {
			ID           string          `json:"id"`
			SessionID    string          `json:"sessionId"`
			UserID       string          `json:"userId"`
			Seq          int             `json:"seq"`
			Role         string          `json:"role"`
			Status       string          `json:"status"`
			Content      *string         `json:"content"`
			Thinking     *string         `json:"thinking"`
			ToolCalls    json.RawMessage `json:"toolCalls"`
			ToolCallID   *string         `json:"toolCallId"`
			InputTokens  *int            `json:"inputTokens"`
			OutputTokens *int            `json:"outputTokens"`
			CostCents    *int            `json:"costCents"`
			Error        *string         `json:"error"`
			Attachments  json.RawMessage `json:"attachments"`
		} `json:"chatMessages"`
	}
	if err := s.mutate(ctx,
		`query($sid: UUID!) { chatMessages(filter: {sessionId: {_eq: $sid}}) { id sessionId userId seq role status content thinking toolCalls toolCallId inputTokens outputTokens costCents error attachments } }`,
		map[string]any{"sid": sessionID}, &out); err != nil {
		return nil, fmt.Errorf("chat: list messages: %w", err)
	}
	msgs := make([]ChatMessage, 0, len(out.ChatMessages))
	for _, m := range out.ChatMessages {
		msgs = append(msgs, ChatMessage{
			ID:           m.ID,
			SessionID:    m.SessionID,
			UserID:       m.UserID,
			Seq:          m.Seq,
			Role:         m.Role,
			Status:       m.Status,
			Content:      deref(m.Content),
			Thinking:     deref(m.Thinking),
			ToolCalls:    string(m.ToolCalls),
			ToolCallID:   deref(m.ToolCallID),
			InputTokens:  derefInt(m.InputTokens),
			OutputTokens: derefInt(m.OutputTokens),
			CostCents:    derefInt(m.CostCents),
			Error:        deref(m.Error),
			Attachments:  decodeAttachments(m.Attachments),
		})
	}
	// Order by seq: the transcript reads in write order.
	for i := 1; i < len(msgs); i++ {
		for j := i; j > 0 && msgs[j].Seq < msgs[j-1].Seq; j-- {
			msgs[j], msgs[j-1] = msgs[j-1], msgs[j]
		}
	}
	return msgs, nil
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

func (s *graphQLStore) CreateMessage(ctx context.Context, m NewMessage) (string, error) {
	var out struct {
		CreateChatMessages struct {
			ID string `json:"id"`
		} `json:"createChatMessages"`
	}
	in := map[string]any{
		"sessionId": m.SessionID,
		"userId":    m.UserID,
		"seq":       m.Seq,
		"role":      m.Role,
		"status":    m.Status,
		"content":   m.Content,
		"thinking":  m.Thinking,
		"model":     m.Model,
		"tier":      m.Tier,
	}
	if m.RequestID != "" {
		in["requestId"] = m.RequestID
	}
	if err := s.mutate(ctx,
		`mutation($in: ChatMessagesCreateInput!) { createChatMessages(input: $in) { id } }`,
		map[string]any{"in": in}, &out); err != nil {
		return "", fmt.Errorf("chat: create message: %w", err)
	}
	return out.CreateChatMessages.ID, nil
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

func (s *graphQLStore) UpdateProgress(ctx context.Context, id, content, thinking string) error {
	return s.updateMessage(ctx, id, map[string]any{
		"content":  content,
		"thinking": thinking,
	})
}

func (s *graphQLStore) FinishMessage(ctx context.Context, id, content, thinking, toolCallsJSON string, inputTokens, cachedInputTokens, outputTokens, costCents int, finishReason string) error {
	in := map[string]any{
		"content":           content,
		"thinking":          thinking,
		"inputTokens":       inputTokens,
		"cachedInputTokens": cachedInputTokens,
		"outputTokens":      outputTokens,
		"costCents":         costCents,
		"finishReason":      finishReason,
		"status":            "done",
	}
	if strings.TrimSpace(toolCallsJSON) != "" && strings.TrimSpace(toolCallsJSON) != "null" {
		in["toolCalls"] = json.RawMessage(toolCallsJSON)
	}
	return s.updateMessage(ctx, id, in)
}

func (s *graphQLStore) FailMessage(ctx context.Context, id, errMsg string) error {
	return s.updateMessage(ctx, id, map[string]any{
		"status": "error",
		"error":  errMsg,
	})
}

func (s *graphQLStore) StopMessage(ctx context.Context, id string) error {
	return s.updateMessage(ctx, id, map[string]any{
		"status": "stopped",
	})
}

func (s *graphQLStore) updateMessage(ctx context.Context, id string, in map[string]any) error {
	var out struct {
		UpdateChatMessages struct {
			ID string `json:"id"`
		} `json:"updateChatMessages"`
	}
	if err := s.mutate(ctx,
		`mutation($id: ID!, $in: ChatMessagesUpdateInput!) { updateChatMessages(id: $id, input: $in) { id } }`,
		map[string]any{"id": id, "in": in}, &out); err != nil {
		return fmt.Errorf("chat: update message: %w", err)
	}
	return nil
}

func (s *graphQLStore) InterruptStreaming(ctx context.Context) (int, error) {
	var out struct {
		ChatMessages []struct {
			ID string `json:"id"`
		} `json:"chatMessages"`
	}
	if err := s.mutate(ctx,
		`query { chatMessages(filter: {status: {_eq: "streaming"}}) { id } }`,
		nil, &out); err != nil {
		return 0, fmt.Errorf("chat: list streaming: %w", err)
	}
	for _, m := range out.ChatMessages {
		if err := s.updateMessage(ctx, m.ID, map[string]any{
			"status": "error",
			"error":  "interrupted by a restart",
		}); err != nil {
			return 0, err
		}
	}
	return len(out.ChatMessages), nil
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
