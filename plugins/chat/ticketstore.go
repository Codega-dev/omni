package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// The ticket path keeps the chat transcript in core's ticket tables
// instead of the plugin's own ChatSessions/ChatMessages: a chat is a
// Conversations ticket, every message is a TicketComments row, and the
// model facts beside a comment live in one TicketCommentTurns row. This
// file is the ticket path's persistence behind its own interface.
//
// **invariant:** every method names the key it runs under. The
// caller-side methods (ReadTicket, EnsurePersonalGroup, CreateTicket,
// InsertPersonComment, InsertTicketAttachment) are invoked with a
// plugin.AsCaller context, so the person's own grant decides each write
// — inserting the person's comment is the check that the person may
// comment on the ticket. The rest run under the plugin's own key: the
// thread, every turn row, every state move and the restart sweep are
// the plugin's facts to write, and no caller-side write ever touches a
// TicketCommentTurns row.

// Ticket is the ticket a chat turn runs on, read as the caller.
type Ticket struct {
	ID      string
	Kind    string
	GroupID string
	Title   string
	// StateID is the ticket's WorkflowStates row; the state's name is
	// resolved plugin-side with TicketStateName, because the caller's
	// grant need not reach the workflow tables.
	StateID string
}

// ThreadItem is one comment on the ticket's thread, with the turn row
// beside it when a model or tool wrote the comment.
type ThreadItem struct {
	CommentID string
	Body      string
	CreatedAt time.Time
	// TurnID is "" when the comment carries no turn row; the thread
	// then reads the comment as a plain user message.
	TurnID     string
	Turn       int
	Role       string
	Status     string
	ToolCalls  string // raw JSON array, "" = none
	ToolCallID string
	// What a model's row took, on which model, and how it ended; zero on others.
	Model             string
	InputTokens       int
	CachedInputTokens int
	OutputTokens      int
	FinishReason      string
	// Attachments are the files that rode along with the comment.
	Attachments []TicketAttachment
}

// TicketAttachment is one TicketAttachments row: a file that rode along
// with a comment. Kind is the row's kind — screenshot, audio or other.
type TicketAttachment struct {
	FileID string
	Kind   string
}

// NewTicket is the Conversations ticket chat.conversation.create
// inserts as the caller. The engine stamps the kind and the workflow's
// entry state; the create names no state.
type NewTicket struct {
	GroupID string
	Title   string
	Model   string
}

// NewTurn is one TicketCommentTurns row the plugin inserts under its
// own key. Turn is the thread position; every new comment of a turn
// start takes the next number in order.
type NewTurn struct {
	CommentID string
	TicketID  string
	GroupID   string
	Turn      int
	Role      string
	Status    string
	// Model, Tier and RequestID name the seat the turn ran on; ""
	// leaves the column null.
	Model     string
	Tier      string
	RequestID string
	// DraftBody is the live streaming text; "" for a finished row.
	DraftBody string
	// Tool-row facts for a role tool row.
	ToolCallID  string
	ToolName    string
	ToolOutput  string
	ToolOutcome string
}

// TurnFinish is the terminal completion of one turn row: the comment's
// body is written once here, the row ends done, and the draft is
// cleared in the same pass.
type TurnFinish struct {
	TurnID    string
	CommentID string
	Body      string
	// ToolCallsJSON is the raw JSON array of the turn's calls, ""
	// when the turn made none.
	ToolCallsJSON     string
	InputTokens       int
	CachedInputTokens int
	OutputTokens      int
	CostCents         int
	FinishReason      string
}

// TurnRow is one turn row as the stop path reads it.
type TurnRow struct {
	ID string
	// TicketID is the ticket the turn belongs to: the stop path
	// refuses a request whose message_id names a turn on a different
	// ticket than the one it names.
	TicketID  string
	DraftBody string
	Status    string
}

// StreamingTurn is a turn row a restart found still streaming.
type StreamingTurn struct {
	ID        string
	CommentID string
	TicketID  string
	GroupID   string
	DraftBody string
	// AuthorID is the comment's author: the restart sweep ends only
	// the rows the plugin's own user wrote, and a row whose comment
	// has another author is left as it is.
	AuthorID string
}

// TicketStore is the ticket path's persistence: the Conversations
// ticket, its thread of comments, the turn rows beside them, and the
// files that rode along.
// The production implementation is GraphQL over the plugin connection;
// tests fake it in memory.
type TicketStore interface {
	// --- caller side: invoked with a plugin.AsCaller context ---

	// ReadTicket returns the ticket row, or nil when the caller cannot
	// see it.
	ReadTicket(ctx context.Context, ticketID string) (*Ticket, error)
	// EnsurePersonalGroup returns the caller's personal group id,
	// naming groupID when the request carried one.
	EnsurePersonalGroup(ctx context.Context, groupID string) (string, error)
	// CreateTicket inserts the Conversations ticket and returns its id.
	CreateTicket(ctx context.Context, t NewTicket) (string, error)
	// InsertPersonComment inserts one group-audience comment authored
	// by authorID and returns its id.
	InsertPersonComment(ctx context.Context, ticketID, groupID, authorID, body string) (string, error)
	// InsertTicketAttachment files one attachment under commentID; kind
	// is screenshot for an image and other otherwise.
	InsertTicketAttachment(ctx context.Context, ticketID, groupID, commentID, fileID, kind string) error

	// --- plugin side: invoked under the plugin's own key ---

	// PluginUserID returns the plugin's own users row id, the author
	// of the plugin's reply comments.
	PluginUserID(ctx context.Context) (string, error)
	// TicketStateName resolves a WorkflowStates id to its name.
	TicketStateName(ctx context.Context, stateID string) (string, error)
	// TicketKind returns the ticket's kind discriminator.
	TicketKind(ctx context.Context, ticketID string) (string, error)
	// ListThread returns the ticket's comments in thread order, each
	// with its turn row and attachments.
	ListThread(ctx context.Context, ticketID string) ([]ThreadItem, error)
	// TurnState reports whether the ticket has a streaming turn row and
	// the highest turn number taken.
	TurnState(ctx context.Context, ticketID string) (hasStreaming bool, maxTurn int, err error)
	// GetTurnByComment returns the turn row naming commentID, or nil.
	GetTurnByComment(ctx context.Context, commentID string) (*TurnRow, error)
	// StreamingTurns returns every turn row still streaming, across
	// every group: the restart sweep's work list.
	StreamingTurns(ctx context.Context) ([]StreamingTurn, error)
	// InsertTurn inserts one turn row and returns its id.
	InsertTurn(ctx context.Context, t NewTurn) (string, error)
	// UpdateTurnDraft rewrites the streaming row's draft_body and
	// thinking; it never touches the comment.
	UpdateTurnDraft(ctx context.Context, turnID, draftBody, thinking string) error
	// FinishTurn writes the comment's body once, ends the row done
	// with the turn's facts, and clears the draft.
	FinishTurn(ctx context.Context, f TurnFinish) error
	// FailTurn writes the comment's body once (the text so far), ends
	// the row error with the message, and clears the draft.
	FailTurn(ctx context.Context, turnID, commentID, body, errMsg string) error
	// StopTurn writes the comment's body once from the draft, ends the
	// row stopped, and clears the draft.
	StopTurn(ctx context.Context, turnID, commentID, body string) error
	// MoveTicketState moves the ticket to a named state of its kind's
	// workflow, through the Conversations typed mutation so the
	// plugin's transition grant decides; the server enforces the edge.
	MoveTicketState(ctx context.Context, ticketID, kind, toState string) error
	// SetTicketModel records the model id the next turn runs on,
	// through the same typed mutation and the plugin's write grant.
	SetTicketModel(ctx context.Context, ticketID, model string) error
	// TicketSummary returns the notes that stand for a conversation's earlier messages.
	TicketSummary(ctx context.Context, ticketID string) (string, error)
	// SetTicketSummary writes them.
	SetTicketSummary(ctx context.Context, ticketID, notes string) error
}

// graphQLTicketStore is the TicketStore over omni's GraphQL API. Field
// names follow the engine's conventions: camelCase filter keys, camelCase
// input keys, <table>ByID for single-row reads (the same rules
// store.go's docs test pins).
type graphQLTicketStore struct {
	mutate func(ctx context.Context, query string, vars map[string]any, into any) error

	mu         sync.Mutex
	pluginUser string
	stateNames map[string]string
	stateIDs   map[string]string
}

func newGraphQLTicketStore(mutate func(ctx context.Context, query string, vars map[string]any, into any) error) *graphQLTicketStore {
	return &graphQLTicketStore{
		mutate:     mutate,
		stateNames: map[string]string{},
		stateIDs:   map[string]string{},
	}
}

// ---- caller side -----------------------------------------------------------------

func (s *graphQLTicketStore) ReadTicket(ctx context.Context, ticketID string) (*Ticket, error) {
	var out struct {
		Ticket *struct {
			ID      string `json:"id"`
			Kind    string `json:"kind"`
			GroupID string `json:"groupId"`
			Title   string `json:"title"`
			StateID string `json:"stateId"`
		} `json:"ticketsByID"`
	}
	if err := s.mutate(ctx,
		`query($id: ID!) { ticketsByID(id: $id) { id kind groupId title stateId } }`,
		map[string]any{"id": ticketID}, &out); err != nil {
		return nil, fmt.Errorf("chat: read ticket: %w", err)
	}
	if out.Ticket == nil {
		return nil, nil
	}
	return &Ticket{
		ID:      out.Ticket.ID,
		Kind:    out.Ticket.Kind,
		GroupID: out.Ticket.GroupID,
		Title:   out.Ticket.Title,
		StateID: out.Ticket.StateID,
	}, nil
}

func (s *graphQLTicketStore) EnsurePersonalGroup(ctx context.Context, groupID string) (string, error) {
	var out struct {
		Group string `json:"ensurePersonalGroup"`
	}
	if strings.TrimSpace(groupID) == "" {
		if err := s.mutate(ctx, `mutation { ensurePersonalGroup }`, nil, &out); err != nil {
			return "", fmt.Errorf("chat: ensure personal group: %w", err)
		}
	} else {
		if err := s.mutate(ctx,
			`mutation($g: ID!) { ensurePersonalGroup(groupId: $g) }`,
			map[string]any{"g": groupID}, &out); err != nil {
			return "", fmt.Errorf("chat: ensure personal group: %w", err)
		}
	}
	if out.Group == "" {
		return "", fmt.Errorf("chat: ensure personal group: server returned no group")
	}
	return out.Group, nil
}

func (s *graphQLTicketStore) CreateTicket(ctx context.Context, t NewTicket) (string, error) {
	in := map[string]any{
		"groupId": t.GroupID,
		"title":   t.Title,
	}
	if strings.TrimSpace(t.Model) != "" {
		in["model"] = t.Model
	}
	var out struct {
		Create struct {
			ID string `json:"id"`
		} `json:"createConversations"`
	}
	if err := s.mutate(ctx,
		`mutation($in: ConversationsCreateInput!) { createConversations(input: $in) { id } }`,
		map[string]any{"in": in}, &out); err != nil {
		return "", fmt.Errorf("chat: create conversation: %w", err)
	}
	if out.Create.ID == "" {
		return "", fmt.Errorf("chat: create conversation: no id in response")
	}
	return out.Create.ID, nil
}

func (s *graphQLTicketStore) InsertPersonComment(ctx context.Context, ticketID, groupID, authorID, body string) (string, error) {
	in := map[string]any{
		"ticketId": ticketID,
		"groupId":  groupID,
		"authorId": authorID,
		"body":     body,
		"audience": "group",
	}
	var out struct {
		Create struct {
			ID string `json:"id"`
		} `json:"createTicketComments"`
	}
	if err := s.mutate(ctx,
		`mutation($in: TicketCommentsCreateInput!) { createTicketComments(input: $in) { id } }`,
		map[string]any{"in": in}, &out); err != nil {
		return "", fmt.Errorf("chat: insert comment: %w", err)
	}
	if out.Create.ID == "" {
		return "", fmt.Errorf("chat: insert comment: no id in response")
	}
	return out.Create.ID, nil
}

func (s *graphQLTicketStore) InsertTicketAttachment(ctx context.Context, ticketID, groupID, commentID, fileID, kind string) error {
	in := map[string]any{
		"ticketId":  ticketID,
		"groupId":   groupID,
		"commentId": commentID,
		"fileId":    fileID,
		"kind":      kind,
	}
	var out struct {
		Create struct {
			ID string `json:"id"`
		} `json:"createTicketAttachments"`
	}
	if err := s.mutate(ctx,
		`mutation($in: TicketAttachmentsCreateInput!) { createTicketAttachments(input: $in) { id } }`,
		map[string]any{"in": in}, &out); err != nil {
		return fmt.Errorf("chat: insert attachment: %w", err)
	}
	return nil
}

// ---- plugin side -----------------------------------------------------------------

func (s *graphQLTicketStore) PluginUserID(ctx context.Context) (string, error) {
	s.mu.Lock()
	cached := s.pluginUser
	s.mu.Unlock()
	if cached != "" {
		return cached, nil
	}
	var out struct {
		Viewer *struct {
			ID string `json:"id"`
		} `json:"viewer"`
	}
	if err := s.mutate(ctx, `query { viewer { id } }`, nil, &out); err != nil {
		return "", fmt.Errorf("chat: plugin identity: %w", err)
	}
	if out.Viewer == nil || out.Viewer.ID == "" {
		return "", fmt.Errorf("chat: plugin identity: the server vouched no user for this plugin")
	}
	s.mu.Lock()
	s.pluginUser = out.Viewer.ID
	s.mu.Unlock()
	return out.Viewer.ID, nil
}

func (s *graphQLTicketStore) TicketStateName(ctx context.Context, stateID string) (string, error) {
	s.mu.Lock()
	cached := s.stateNames[stateID]
	s.mu.Unlock()
	if cached != "" {
		return cached, nil
	}
	var out struct {
		State *struct {
			Name string `json:"name"`
		} `json:"workflowStatesByID"`
	}
	if err := s.mutate(ctx,
		`query($id: ID!) { workflowStatesByID(id: $id) { name } }`,
		map[string]any{"id": stateID}, &out); err != nil {
		return "", fmt.Errorf("chat: read state: %w", err)
	}
	if out.State == nil {
		return "", fmt.Errorf("chat: state %s not found", stateID)
	}
	s.mu.Lock()
	s.stateNames[stateID] = out.State.Name
	s.mu.Unlock()
	return out.State.Name, nil
}

func (s *graphQLTicketStore) TicketKind(ctx context.Context, ticketID string) (string, error) {
	var out struct {
		Ticket *struct {
			Kind string `json:"kind"`
		} `json:"ticketsByID"`
	}
	if err := s.mutate(ctx,
		`query($id: ID!) { ticketsByID(id: $id) { kind } }`,
		map[string]any{"id": ticketID}, &out); err != nil {
		return "", fmt.Errorf("chat: read ticket kind: %w", err)
	}
	if out.Ticket == nil {
		return "", fmt.Errorf("chat: ticket %s not found", ticketID)
	}
	return out.Ticket.Kind, nil
}

func (s *graphQLTicketStore) ListThread(ctx context.Context, ticketID string) ([]ThreadItem, error) {
	var comments struct {
		Rows []struct {
			ID        string `json:"id"`
			Body      string `json:"body"`
			CreatedAt string `json:"createdAt"`
		} `json:"ticketComments"`
	}
	if err := s.mutate(ctx,
		`query($t: UUID!) { ticketComments(filter: {ticketId: {_eq: $t}}) { id body createdAt } }`,
		map[string]any{"t": ticketID}, &comments); err != nil {
		return nil, fmt.Errorf("chat: list thread: %w", err)
	}

	var turns struct {
		Rows []struct {
			ID         string          `json:"id"`
			CommentID  string          `json:"commentId"`
			Turn       int             `json:"turn"`
			Role       string          `json:"role"`
			Status     string          `json:"status"`
			ToolCalls  json.RawMessage `json:"toolCalls"`
			ToolCallID string          `json:"toolCallId"`

			Model             string `json:"model"`
			InputTokens       int    `json:"inputTokens"`
			CachedInputTokens int    `json:"cachedInputTokens"`
			OutputTokens      int    `json:"outputTokens"`
			FinishReason      string `json:"finishReason"`
		} `json:"ticketCommentTurns"`
	}
	if err := s.mutate(ctx,
		`query($t: UUID!) { ticketCommentTurns(filter: {ticketId: {_eq: $t}}) { id commentId turn role status toolCalls toolCallId model inputTokens cachedInputTokens outputTokens finishReason } }`,
		map[string]any{"t": ticketID}, &turns); err != nil {
		return nil, fmt.Errorf("chat: list thread turns: %w", err)
	}

	var attachments struct {
		Rows []struct {
			FileID    string `json:"fileId"`
			Kind      string `json:"kind"`
			CommentID string `json:"commentId"`
		} `json:"ticketAttachments"`
	}
	if err := s.mutate(ctx,
		`query($t: UUID!) { ticketAttachments(filter: {ticketId: {_eq: $t}}) { fileId kind commentId } }`,
		map[string]any{"t": ticketID}, &attachments); err != nil {
		return nil, fmt.Errorf("chat: list thread attachments: %w", err)
	}

	turnByComment := map[string]int{}
	turnsByComment := map[string]ThreadItem{}
	for _, row := range turns.Rows {
		toolCalls := string(row.ToolCalls)
		if toolCalls == "null" {
			toolCalls = ""
		}
		turnsByComment[row.CommentID] = ThreadItem{
			TurnID: row.ID, Turn: row.Turn, Role: row.Role, Status: row.Status,
			ToolCalls: toolCalls, ToolCallID: row.ToolCallID, Model: row.Model,
			InputTokens: row.InputTokens, CachedInputTokens: row.CachedInputTokens, OutputTokens: row.OutputTokens,
			FinishReason: row.FinishReason,
		}
		turnByComment[row.CommentID] = row.Turn
	}
	attByComment := map[string][]TicketAttachment{}
	for _, a := range attachments.Rows {
		attByComment[a.CommentID] = append(attByComment[a.CommentID], TicketAttachment{FileID: a.FileID, Kind: a.Kind})
	}

	items := make([]ThreadItem, 0, len(comments.Rows))
	for _, c := range comments.Rows {
		item := turnsByComment[c.ID]
		item.CommentID, item.Body = c.ID, c.Body
		item.CreatedAt, item.Attachments = parseTicketTime(c.CreatedAt), attByComment[c.ID]
		items = append(items, item)
	}
	// Thread order is the comment order; the stable sort keeps the
	// server's response order among equal timestamps.
	sort.SliceStable(items, func(i, j int) bool { return items[i].CreatedAt.Before(items[j].CreatedAt) })
	return items, nil
}

func parseTicketTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

func (s *graphQLTicketStore) TurnState(ctx context.Context, ticketID string) (bool, int, error) {
	var out struct {
		Rows []struct {
			Turn   int    `json:"turn"`
			Status string `json:"status"`
		} `json:"ticketCommentTurns"`
	}
	if err := s.mutate(ctx,
		`query($t: UUID!) { ticketCommentTurns(filter: {ticketId: {_eq: $t}}) { turn status } }`,
		map[string]any{"t": ticketID}, &out); err != nil {
		return false, 0, fmt.Errorf("chat: turn state: %w", err)
	}
	var hasStreaming bool
	maxTurn := 0
	for _, row := range out.Rows {
		if row.Status == "streaming" {
			hasStreaming = true
		}
		if row.Turn > maxTurn {
			maxTurn = row.Turn
		}
	}
	return hasStreaming, maxTurn, nil
}

func (s *graphQLTicketStore) GetTurnByComment(ctx context.Context, commentID string) (*TurnRow, error) {
	var out struct {
		Rows []struct {
			ID        string `json:"id"`
			TicketID  string `json:"ticketId"`
			DraftBody string `json:"draftBody"`
			Status    string `json:"status"`
		} `json:"ticketCommentTurns"`
	}
	if err := s.mutate(ctx,
		`query($c: UUID!) { ticketCommentTurns(filter: {commentId: {_eq: $c}}) { id ticketId draftBody status } }`,
		map[string]any{"c": commentID}, &out); err != nil {
		return nil, fmt.Errorf("chat: turn by comment: %w", err)
	}
	if len(out.Rows) == 0 {
		return nil, nil
	}
	return &TurnRow{ID: out.Rows[0].ID, TicketID: out.Rows[0].TicketID, DraftBody: out.Rows[0].DraftBody, Status: out.Rows[0].Status}, nil
}

func (s *graphQLTicketStore) StreamingTurns(ctx context.Context) ([]StreamingTurn, error) {
	var out struct {
		Rows []struct {
			ID        string `json:"id"`
			CommentID string `json:"commentId"`
			TicketID  string `json:"ticketId"`
			GroupID   string `json:"groupId"`
			DraftBody string `json:"draftBody"`
		} `json:"ticketCommentTurns"`
	}
	if err := s.mutate(ctx,
		`query { ticketCommentTurns(filter: {status: {_eq: streaming}}) { id commentId ticketId groupId draftBody } }`,
		nil, &out); err != nil {
		return nil, fmt.Errorf("chat: streaming turns: %w", err)
	}
	if len(out.Rows) == 0 {
		return []StreamingTurn{}, nil
	}
	// The comment's author: the sweep ends only the rows the plugin's
	// own user wrote.
	ids := make([]string, 0, len(out.Rows))
	for _, r := range out.Rows {
		ids = append(ids, r.CommentID)
	}
	var comments struct {
		Rows []struct {
			ID       string `json:"id"`
			AuthorID string `json:"authorId"`
		} `json:"ticketComments"`
	}
	if err := s.mutate(ctx,
		`query($ids: [UUID!]!) { ticketComments(filter: {id: {_in: $ids}}) { id authorId } }`,
		map[string]any{"ids": ids}, &comments); err != nil {
		return nil, fmt.Errorf("chat: streaming turns authors: %w", err)
	}
	authorByComment := make(map[string]string, len(comments.Rows))
	for _, c := range comments.Rows {
		authorByComment[c.ID] = c.AuthorID
	}
	rows := make([]StreamingTurn, 0, len(out.Rows))
	for _, r := range out.Rows {
		rows = append(rows, StreamingTurn{
			ID: r.ID, CommentID: r.CommentID, TicketID: r.TicketID,
			GroupID: r.GroupID, DraftBody: r.DraftBody, AuthorID: authorByComment[r.CommentID],
		})
	}
	return rows, nil
}

func (s *graphQLTicketStore) InsertTurn(ctx context.Context, t NewTurn) (string, error) {
	in := map[string]any{
		"commentId": t.CommentID,
		"ticketId":  t.TicketID,
		"groupId":   t.GroupID,
		"turn":      t.Turn,
		"role":      t.Role,
		"status":    t.Status,
	}
	if strings.TrimSpace(t.Model) != "" {
		in["model"] = t.Model
	}
	if strings.TrimSpace(t.Tier) != "" {
		in["tier"] = t.Tier
	}
	if strings.TrimSpace(t.RequestID) != "" {
		in["requestId"] = t.RequestID
	}
	if t.DraftBody != "" || t.Status == "streaming" {
		in["draftBody"] = t.DraftBody
	}
	if strings.TrimSpace(t.ToolCallID) != "" {
		in["toolCallId"] = t.ToolCallID
	}
	if strings.TrimSpace(t.ToolName) != "" {
		in["toolName"] = t.ToolName
	}
	if strings.TrimSpace(t.ToolOutput) != "" {
		in["toolOutput"] = t.ToolOutput
	}
	if strings.TrimSpace(t.ToolOutcome) != "" {
		in["toolOutcome"] = t.ToolOutcome
	}
	var out struct {
		Create struct {
			ID string `json:"id"`
		} `json:"createTicketCommentTurns"`
	}
	if err := s.mutate(ctx,
		`mutation($in: TicketCommentTurnsCreateInput!) { createTicketCommentTurns(input: $in) { id } }`,
		map[string]any{"in": in}, &out); err != nil {
		return "", fmt.Errorf("chat: create turn: %w", err)
	}
	if out.Create.ID == "" {
		return "", fmt.Errorf("chat: create turn: no id in response")
	}
	return out.Create.ID, nil
}

func (s *graphQLTicketStore) UpdateTurnDraft(ctx context.Context, turnID, draftBody, thinking string) error {
	in := map[string]any{"draftBody": draftBody, "thinking": thinking}
	var out struct {
		Update struct {
			ID string `json:"id"`
		} `json:"updateTicketCommentTurns"`
	}
	if err := s.mutate(ctx,
		`mutation($id: ID!, $in: TicketCommentTurnsUpdateInput!) { updateTicketCommentTurns(id: $id, input: $in) { id } }`,
		map[string]any{"id": turnID, "in": in}, &out); err != nil {
		return fmt.Errorf("chat: turn draft write: %w", err)
	}
	return nil
}

// updateCommentBody writes a comment's body exactly once; every
// terminal turn write funnels through it.
func (s *graphQLTicketStore) updateCommentBody(ctx context.Context, commentID, body string) error {
	var out struct {
		Update struct {
			ID string `json:"id"`
		} `json:"updateTicketComments"`
	}
	if err := s.mutate(ctx,
		`mutation($id: ID!, $in: TicketCommentsUpdateInput!) { updateTicketComments(id: $id, input: $in) { id } }`,
		map[string]any{"id": commentID, "in": map[string]any{"body": body}}, &out); err != nil {
		return fmt.Errorf("chat: comment body write: %w", err)
	}
	return nil
}

func (s *graphQLTicketStore) FinishTurn(ctx context.Context, f TurnFinish) error {
	if err := s.updateCommentBody(ctx, f.CommentID, f.Body); err != nil {
		return err
	}
	in := map[string]any{
		"status":            "done",
		"inputTokens":       f.InputTokens,
		"cachedInputTokens": f.CachedInputTokens,
		"outputTokens":      f.OutputTokens,
		"costCents":         f.CostCents,
		"draftBody":         nil,
	}
	if strings.TrimSpace(f.FinishReason) != "" {
		in["finishReason"] = f.FinishReason
	}
	if strings.TrimSpace(f.ToolCallsJSON) != "" && strings.TrimSpace(f.ToolCallsJSON) != "null" {
		in["toolCalls"] = json.RawMessage(f.ToolCallsJSON)
	}
	var out struct {
		Update struct {
			ID string `json:"id"`
		} `json:"updateTicketCommentTurns"`
	}
	if err := s.mutate(ctx,
		`mutation($id: ID!, $in: TicketCommentTurnsUpdateInput!) { updateTicketCommentTurns(id: $id, input: $in) { id } }`,
		map[string]any{"id": f.TurnID, "in": in}, &out); err != nil {
		return fmt.Errorf("chat: finish turn: %w", err)
	}
	return nil
}

func (s *graphQLTicketStore) FailTurn(ctx context.Context, turnID, commentID, body, errMsg string) error {
	if err := s.updateCommentBody(ctx, commentID, body); err != nil {
		return err
	}
	in := map[string]any{"status": "error", "error": errMsg, "draftBody": nil}
	var out struct {
		Update struct {
			ID string `json:"id"`
		} `json:"updateTicketCommentTurns"`
	}
	if err := s.mutate(ctx,
		`mutation($id: ID!, $in: TicketCommentTurnsUpdateInput!) { updateTicketCommentTurns(id: $id, input: $in) { id } }`,
		map[string]any{"id": turnID, "in": in}, &out); err != nil {
		return fmt.Errorf("chat: fail turn: %w", err)
	}
	return nil
}

func (s *graphQLTicketStore) StopTurn(ctx context.Context, turnID, commentID, body string) error {
	if err := s.updateCommentBody(ctx, commentID, body); err != nil {
		return err
	}
	in := map[string]any{"status": "stopped", "draftBody": nil}
	var out struct {
		Update struct {
			ID string `json:"id"`
		} `json:"updateTicketCommentTurns"`
	}
	if err := s.mutate(ctx,
		`mutation($id: ID!, $in: TicketCommentTurnsUpdateInput!) { updateTicketCommentTurns(id: $id, input: $in) { id } }`,
		map[string]any{"id": turnID, "in": in}, &out); err != nil {
		return fmt.Errorf("chat: stop turn: %w", err)
	}
	return nil
}

func (s *graphQLTicketStore) MoveTicketState(ctx context.Context, ticketID, kind, toState string) error {
	stateID, err := s.stateIDFor(ctx, kind, toState)
	if err != nil {
		return err
	}
	var out struct {
		Update struct {
			ID string `json:"id"`
		} `json:"updateConversations"`
	}
	// The typed mutation, not updateTickets: a ticket update authorizes
	// per changed column on the kind's resource, so the state move
	// checks `transition conversations` — the grant the manifest states.
	if err := s.mutate(ctx,
		`mutation($id: ID!, $in: ConversationsUpdateInput!) { updateConversations(id: $id, input: $in) { id } }`,
		map[string]any{"id": ticketID, "in": map[string]any{"stateId": stateID}}, &out); err != nil {
		return fmt.Errorf("chat: move ticket to %s: %w", toState, err)
	}
	return nil
}

func (s *graphQLTicketStore) SetTicketModel(ctx context.Context, ticketID, model string) error {
	return s.updateConversation(ctx, ticketID, map[string]any{"model": model})
}

func (s *graphQLTicketStore) SetTicketSummary(ctx context.Context, ticketID, notes string) error {
	return s.updateConversation(ctx, ticketID, map[string]any{"summary": notes})
}

func (s *graphQLTicketStore) TicketSummary(ctx context.Context, ticketID string) (string, error) {
	var out struct {
		Conversation struct {
			Summary string `json:"summary"`
		} `json:"conversationsByID"`
	}
	if err := s.mutate(ctx, `query($id: ID!) { conversationsByID(id: $id) { summary } }`,
		map[string]any{"id": ticketID}, &out); err != nil {
		return "", fmt.Errorf("chat: read ticket summary: %w", err)
	}
	return out.Conversation.Summary, nil
}

func (s *graphQLTicketStore) updateConversation(ctx context.Context, ticketID string, in map[string]any) error {
	var out struct {
		Update struct {
			ID string `json:"id"`
		} `json:"updateConversations"`
	}
	if err := s.mutate(ctx,
		`mutation($id: ID!, $in: ConversationsUpdateInput!) { updateConversations(id: $id, input: $in) { id } }`,
		map[string]any{"id": ticketID, "in": in}, &out); err != nil {
		return fmt.Errorf("chat: update conversation: %w", err)
	}
	return nil
}

// stateIDFor resolves a workflow state id by kind and name, caching the
// answer: the states of a kind do not move.
func (s *graphQLTicketStore) stateIDFor(ctx context.Context, kind, name string) (string, error) {
	cacheKey := kind + "/" + name
	s.mu.Lock()
	cached := s.stateIDs[cacheKey]
	s.mu.Unlock()
	if cached != "" {
		return cached, nil
	}
	var out struct {
		States []struct {
			ID string `json:"id"`
		} `json:"workflowStates"`
	}
	if err := s.mutate(ctx,
		`query($k: String!, $n: String!) { workflowStates(filter: {ticketKind: {_eq: $k}, name: {_eq: $n}}) { id } }`,
		map[string]any{"k": kind, "n": name}, &out); err != nil {
		return "", fmt.Errorf("chat: resolve state %s: %w", name, err)
	}
	if len(out.States) == 0 {
		return "", fmt.Errorf("chat: no %s state for kind %s", name, kind)
	}
	s.mu.Lock()
	s.stateIDs[cacheKey] = out.States[0].ID
	s.mu.Unlock()
	return out.States[0].ID, nil
}

// ---- import: the old transcript tables' reads and the copy's writes -----------------

// sessionRow is one ChatSessions row as the import reads it.
type sessionRow struct {
	ID        string  `json:"id"`
	UserID    string  `json:"userId"`
	Title     *string `json:"title"`
	Model     *string `json:"model"`
	OpenScope *string `json:"openScope"`
	TabOrder  *int    `json:"tabOrder"`
	CreatedAt string  `json:"createdAt"`
}

func importSessions(rows []sessionRow) []ImportSession {
	out := make([]ImportSession, 0, len(rows))
	for _, r := range rows {
		out = append(out, ImportSession{
			ID:        r.ID,
			UserID:    r.UserID,
			Title:     deref(r.Title),
			Model:     deref(r.Model),
			OpenScope: deref(r.OpenScope),
			TabOrder:  r.TabOrder,
			CreatedAt: r.CreatedAt,
		})
	}
	return out
}

func (s *graphQLTicketStore) ListUserSessions(ctx context.Context, userID string) ([]ImportSession, error) {
	var out struct {
		Sessions []sessionRow `json:"chatSessions"`
	}
	if err := s.mutate(ctx,
		`query($u: UUID!) { chatSessions(filter: {userId: {_eq: $u}}) { id userId title model openScope tabOrder createdAt } }`,
		map[string]any{"u": userID}, &out); err != nil {
		return nil, fmt.Errorf("chat: list user sessions: %w", err)
	}
	return importSessions(out.Sessions), nil
}

func (s *graphQLTicketStore) ListAllSessions(ctx context.Context) ([]ImportSession, error) {
	var out struct {
		Sessions []sessionRow `json:"chatSessions"`
	}
	if err := s.mutate(ctx,
		`query { chatSessions { id userId title model openScope tabOrder createdAt } }`,
		nil, &out); err != nil {
		return nil, fmt.Errorf("chat: list sessions: %w", err)
	}
	return importSessions(out.Sessions), nil
}

func (s *graphQLTicketStore) TicketBySourceSession(ctx context.Context, sessionID string) (*ImportTicketRef, error) {
	var out struct {
		Tickets []struct {
			ID      string `json:"id"`
			GroupID string `json:"groupId"`
		} `json:"conversations"`
	}
	if err := s.mutate(ctx,
		`query($s: UUID!) { conversations(filter: {sourceSessionId: {_eq: $s}}) { id groupId } }`,
		map[string]any{"s": sessionID}, &out); err != nil {
		return nil, fmt.Errorf("chat: ticket by source session: %w", err)
	}
	if len(out.Tickets) == 0 {
		return nil, nil
	}
	return &ImportTicketRef{ID: out.Tickets[0].ID, GroupID: out.Tickets[0].GroupID}, nil
}

// ImportStates reads the sessions' messages, their tickets, and the
// tickets' turn rows and attachments: four reads for any number of
// sessions, two when no ticket names any of them.
func (s *graphQLTicketStore) ImportStates(ctx context.Context, sessionIDs []string) (map[string]ImportState, error) {
	states := make(map[string]ImportState, len(sessionIDs))
	if len(sessionIDs) == 0 {
		return states, nil
	}
	var msgs struct {
		Rows []struct {
			SessionID   string          `json:"sessionId"`
			Attachments json.RawMessage `json:"attachments"`
		} `json:"chatMessages"`
	}
	if err := s.mutate(ctx,
		`query($ids: [UUID!]!) { chatMessages(filter: {sessionId: {_in: $ids}}) { sessionId attachments } }`,
		map[string]any{"ids": sessionIDs}, &msgs); err != nil {
		return nil, fmt.Errorf("chat: import states: messages: %w", err)
	}
	for _, row := range msgs.Rows {
		st := states[row.SessionID]
		st.Messages++
		for _, a := range decodeAttachments(row.Attachments) {
			st.Files = append(st.Files, a.FileID)
		}
		states[row.SessionID] = st
	}

	var tickets struct {
		Rows []struct {
			ID              string `json:"id"`
			SourceSessionID string `json:"sourceSessionId"`
		} `json:"conversations"`
	}
	if err := s.mutate(ctx,
		`query($ids: [UUID!]!) { conversations(filter: {sourceSessionId: {_in: $ids}}) { id sourceSessionId } }`,
		map[string]any{"ids": sessionIDs}, &tickets); err != nil {
		return nil, fmt.Errorf("chat: import states: tickets: %w", err)
	}
	// A session two tickets name is left without a ticket id: it is
	// never settled, and the copy reads its rows the long way.
	named := map[string]int{}
	for _, row := range tickets.Rows {
		named[row.SourceSessionID]++
	}
	sessionByTicket := map[string]string{}
	var ticketIDs []string
	for _, row := range tickets.Rows {
		if named[row.SourceSessionID] != 1 {
			continue
		}
		st := states[row.SourceSessionID]
		st.TicketID = row.ID
		states[row.SourceSessionID] = st
		sessionByTicket[row.ID] = row.SourceSessionID
		ticketIDs = append(ticketIDs, row.ID)
	}
	if len(ticketIDs) == 0 {
		return states, nil
	}

	var turns struct {
		Rows []struct {
			TicketID        string `json:"ticketId"`
			SourceCreatedAt string `json:"sourceCreatedAt"`
		} `json:"ticketCommentTurns"`
	}
	if err := s.mutate(ctx,
		`query($ids: [UUID!]!) { ticketCommentTurns(filter: {ticketId: {_in: $ids}}) { ticketId sourceCreatedAt } }`,
		map[string]any{"ids": ticketIDs}, &turns); err != nil {
		return nil, fmt.Errorf("chat: import states: turns: %w", err)
	}
	for _, row := range turns.Rows {
		if strings.TrimSpace(row.SourceCreatedAt) == "" {
			continue
		}
		sid := sessionByTicket[row.TicketID]
		st := states[sid]
		st.Copied++
		states[sid] = st
	}

	var atts struct {
		Rows []struct {
			TicketID string `json:"ticketId"`
			FileID   string `json:"fileId"`
		} `json:"ticketAttachments"`
	}
	if err := s.mutate(ctx,
		`query($ids: [UUID!]!) { ticketAttachments(filter: {ticketId: {_in: $ids}}) { ticketId fileId } }`,
		map[string]any{"ids": ticketIDs}, &atts); err != nil {
		return nil, fmt.Errorf("chat: import states: attachments: %w", err)
	}
	for _, row := range atts.Rows {
		sid := sessionByTicket[row.TicketID]
		st := states[sid]
		st.TicketFiles = append(st.TicketFiles, row.FileID)
		states[sid] = st
	}
	return states, nil
}

func (s *graphQLTicketStore) TicketCopiedTurns(ctx context.Context, ticketID string) (copied int, hasLive bool, err error) {
	var out struct {
		Turns []struct {
			SourceCreatedAt string `json:"sourceCreatedAt"`
		} `json:"ticketCommentTurns"`
	}
	if err := s.mutate(ctx,
		`query($t: UUID!) { ticketCommentTurns(filter: {ticketId: {_eq: $t}}) { sourceCreatedAt } }`,
		map[string]any{"t": ticketID}, &out); err != nil {
		return 0, false, fmt.Errorf("chat: ticket turns: %w", err)
	}
	for _, row := range out.Turns {
		if strings.TrimSpace(row.SourceCreatedAt) != "" {
			copied++
		} else {
			hasLive = true
		}
	}
	return copied, hasLive, nil
}

func (s *graphQLTicketStore) ListImportMessages(ctx context.Context, sessionID string) ([]ImportMessage, error) {
	var out struct {
		Messages []struct {
			ID                string          `json:"id"`
			SessionID         string          `json:"sessionId"`
			Seq               int             `json:"seq"`
			Role              string          `json:"role"`
			Status            string          `json:"status"`
			Content           *string         `json:"content"`
			Thinking          *string         `json:"thinking"`
			ToolCalls         json.RawMessage `json:"toolCalls"`
			ToolCallID        *string         `json:"toolCallId"`
			Attachments       json.RawMessage `json:"attachments"`
			InputTokens       *int            `json:"inputTokens"`
			CachedInputTokens *int            `json:"cachedInputTokens"`
			OutputTokens      *int            `json:"outputTokens"`
			CostCents         *int            `json:"costCents"`
			Error             *string         `json:"error"`
			Model             *string         `json:"model"`
			Tier              *string         `json:"tier"`
			RequestID         *string         `json:"requestId"`
			FinishReason      *string         `json:"finishReason"`
			Outcome           *string         `json:"outcome"`
			CreatedAt         string          `json:"createdAt"`
		} `json:"chatMessages"`
	}
	if err := s.mutate(ctx,
		`query($sid: UUID!) { chatMessages(filter: {sessionId: {_eq: $sid}}) { id sessionId seq role status content thinking toolCalls toolCallId attachments inputTokens cachedInputTokens outputTokens costCents error model tier requestId finishReason outcome createdAt } }`,
		map[string]any{"sid": sessionID}, &out); err != nil {
		return nil, fmt.Errorf("chat: list import messages: %w", err)
	}
	msgs := make([]ImportMessage, 0, len(out.Messages))
	for _, m := range out.Messages {
		msgs = append(msgs, ImportMessage{
			ID:                m.ID,
			SessionID:         m.SessionID,
			Seq:               m.Seq,
			Role:              m.Role,
			Status:            m.Status,
			Content:           deref(m.Content),
			Thinking:          deref(m.Thinking),
			ToolCalls:         string(m.ToolCalls),
			ToolCallID:        deref(m.ToolCallID),
			Attachments:       decodeAttachments(m.Attachments),
			InputTokens:       derefInt(m.InputTokens),
			CachedInputTokens: derefInt(m.CachedInputTokens),
			OutputTokens:      derefInt(m.OutputTokens),
			CostCents:         derefInt(m.CostCents),
			Error:             deref(m.Error),
			Model:             deref(m.Model),
			Tier:              deref(m.Tier),
			RequestID:         deref(m.RequestID),
			FinishReason:      deref(m.FinishReason),
			Outcome:           deref(m.Outcome),
			CreatedAt:         m.CreatedAt,
		})
	}
	// Order by seq: the copy writes the thread in the old order.
	for i := 1; i < len(msgs); i++ {
		for j := i; j > 0 && msgs[j].Seq < msgs[j-1].Seq; j-- {
			msgs[j], msgs[j-1] = msgs[j-1], msgs[j]
		}
	}
	return msgs, nil
}

func (s *graphQLTicketStore) CreateImportTicket(ctx context.Context, t ImportTicket) (string, error) {
	in := map[string]any{
		"groupId":         t.GroupID,
		"title":           t.Title,
		"sourceSessionId": t.SourceSessionID,
	}
	if strings.TrimSpace(t.Model) != "" {
		in["model"] = t.Model
	}
	if strings.TrimSpace(t.OpenScope) != "" {
		in["openScope"] = t.OpenScope
	}
	if t.TabOrder != nil {
		in["tabOrder"] = *t.TabOrder
	}
	if strings.TrimSpace(t.SourceCreatedAt) != "" {
		in["sourceCreatedAt"] = t.SourceCreatedAt
	}
	var out struct {
		Create struct {
			ID string `json:"id"`
		} `json:"createConversations"`
	}
	if err := s.mutate(ctx,
		`mutation($in: ConversationsCreateInput!) { createConversations(input: $in) { id } }`,
		map[string]any{"in": in}, &out); err != nil {
		return "", fmt.Errorf("chat: create imported conversation: %w", err)
	}
	if out.Create.ID == "" {
		return "", fmt.Errorf("chat: create imported conversation: no id in response")
	}
	return out.Create.ID, nil
}

func (s *graphQLTicketStore) InsertImportTurn(ctx context.Context, t ImportTurn) (string, error) {
	in := map[string]any{
		"commentId":         t.CommentID,
		"ticketId":          t.TicketID,
		"groupId":           t.GroupID,
		"turn":              t.Turn,
		"role":              t.Role,
		"status":            t.Status,
		"inputTokens":       t.InputTokens,
		"cachedInputTokens": t.CachedInputTokens,
		"outputTokens":      t.OutputTokens,
		"costCents":         t.CostCents,
	}
	if strings.TrimSpace(t.Thinking) != "" {
		in["thinking"] = t.Thinking
	}
	if tc := strings.TrimSpace(t.ToolCalls); tc != "" && tc != "null" {
		in["toolCalls"] = json.RawMessage(tc)
	}
	if strings.TrimSpace(t.ToolCallID) != "" {
		in["toolCallId"] = t.ToolCallID
	}
	if strings.TrimSpace(t.ToolOutcome) != "" {
		in["toolOutcome"] = t.ToolOutcome
	}
	if strings.TrimSpace(t.Model) != "" {
		in["model"] = t.Model
	}
	if strings.TrimSpace(t.Tier) != "" {
		in["tier"] = t.Tier
	}
	if strings.TrimSpace(t.FinishReason) != "" {
		in["finishReason"] = t.FinishReason
	}
	if strings.TrimSpace(t.Error) != "" {
		in["error"] = t.Error
	}
	if strings.TrimSpace(t.RequestID) != "" {
		in["requestId"] = t.RequestID
	}
	if strings.TrimSpace(t.SourceCreatedAt) != "" {
		in["sourceCreatedAt"] = t.SourceCreatedAt
	}
	var out struct {
		Create struct {
			ID string `json:"id"`
		} `json:"createTicketCommentTurns"`
	}
	if err := s.mutate(ctx,
		`mutation($in: TicketCommentTurnsCreateInput!) { createTicketCommentTurns(input: $in) { id } }`,
		map[string]any{"in": in}, &out); err != nil {
		return "", fmt.Errorf("chat: create imported turn: %w", err)
	}
	if out.Create.ID == "" {
		return "", fmt.Errorf("chat: create imported turn: no id in response")
	}
	return out.Create.ID, nil
}
