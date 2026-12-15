package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"example.com/omni/plugin"
)

// The conversations import: each person's old chats become Conversations
// tickets, once.
//
// The old transcript tables (ChatSessions, ChatMessages) are the session
// path's; the ticket path keeps a chat as a Conversations ticket with its
// thread in TicketComments and TicketCommentTurns. Personal groups are
// created only for the caller, so the copy runs as the person, from a
// handler their client calls. The old rows stay in place: the copy never
// writes or deletes ChatSessions or ChatMessages, and dropping them and
// the session_id path is a later Plan that needs the owner's approval.
//
// created_at cannot be set on create, so the copy records the original
// times instead: the session's in Conversations.source_created_at and
// each message's in TicketCommentTurns.source_created_at, and sets
// turn = seq, so the thread order is the old order.
//
// Turn rows are written only under the plugin's own key: [chat_user]
// has no write ticketcommentturns, and this copy must not add one.

// ImportSession is one ChatSessions row the import reads: the old chat
// the copy turns into a ticket. TabOrder is nil when the column is null.
type ImportSession struct {
	ID        string
	UserID    string
	Title     string
	Model     string
	OpenScope string
	TabOrder  *int
	CreatedAt string
}

// ImportMessage is one ChatMessages row the import reads, with every
// fact the turn row copies. CreatedAt is the row's original time, in the
// server's RFC 3339 form.
type ImportMessage struct {
	ID                string
	SessionID         string
	Seq               int
	Role              string
	Status            string
	Content           string
	Thinking          string
	ToolCalls         string // raw JSON array, "" = none
	ToolCallID        string
	Attachments       []Attachment
	InputTokens       int
	CachedInputTokens int
	OutputTokens      int
	CostCents         int
	Error             string
	Model             string
	Tier              string
	RequestID         string
	FinishReason      string
	Outcome           string
	CreatedAt         string
}

// ImportTicketRef is the Conversations ticket an earlier import run
// already created for a session: its id and the group it sits in.
type ImportTicketRef struct {
	ID      string
	GroupID string
}

// ImportTicket is the Conversations ticket the import creates as the
// caller for one old session.
type ImportTicket struct {
	GroupID         string
	Title           string
	Model           string
	OpenScope       string
	TabOrder        *int
	SourceSessionID string
	SourceCreatedAt string
}

// ImportTurn is one TicketCommentTurns row the import writes, under the
// plugin's own key — never as the caller: turn rows are the model's
// facts, and [chat_user] holds no write on them. Turn is the message's
// seq, so the thread order is the old order.
type ImportTurn struct {
	CommentID         string
	TicketID          string
	GroupID           string
	Turn              int
	Role              string
	Status            string
	Thinking          string
	ToolCalls         string // raw JSON array, "" = none
	ToolCallID        string
	ToolOutcome       string
	InputTokens       int
	CachedInputTokens int
	OutputTokens      int
	CostCents         int
	Model             string
	Tier              string
	FinishReason      string
	Error             string
	RequestID         string
	SourceCreatedAt   string
}

// importStore is what the import and the pending report add to the
// ticket path's persistence: the old transcript tables' reads and the
// ticket-side writes the copy makes beyond TicketStore's methods. Every
// method runs under the plugin's own key except CreateImportTicket,
// which the handler calls as the caller.
// The production implementation is the GraphQL ticket store; tests fake
// it in memory.
type importStore interface {
	// ListUserSessions returns one person's ChatSessions rows,
	// filtered by user_id.
	ListUserSessions(ctx context.Context, userID string) ([]ImportSession, error)
	// ListAllSessions returns every ChatSessions row, across every
	// person: the pending report's work list.
	ListAllSessions(ctx context.Context) ([]ImportSession, error)
	// TicketBySourceSession returns the Conversations ticket naming
	// sessionID in source_session_id, or nil when there is none.
	TicketBySourceSession(ctx context.Context, sessionID string) (*ImportTicketRef, error)
	// TicketTurns returns a ticket's turn-row count and its highest
	// turn number.
	TicketTurns(ctx context.Context, ticketID string) (count, maxTurn int, err error)
	// ListImportMessages returns the session's ChatMessages rows in
	// seq order, with every fact the turn row copies.
	ListImportMessages(ctx context.Context, sessionID string) ([]ImportMessage, error)
	// CreateImportTicket inserts the Conversations ticket as the caller
	// and returns its id.
	CreateImportTicket(ctx context.Context, t ImportTicket) (string, error)
	// InsertImportTurn inserts one copied turn row and returns its id.
	InsertImportTurn(ctx context.Context, t ImportTurn) (string, error)
}

// ---- chat.conversations.import ---------------------------------------------------

// importRequest is chat.conversations.import's body.
type importRequest struct {
	GroupID string `json:"group_id"`
}

// importFailure is one session the copy could not finish: the ticket
// holds fewer turn rows than the session has messages, and a later run
// resumes it.
type importFailure struct {
	SessionID string `json:"session_id"`
	Messages  int    `json:"messages"`
	Copied    int    `json:"copied"`
}

// importReply is chat.conversations.import's reply.
type importReply struct {
	Copied  int             `json:"copied"`
	Skipped int             `json:"skipped"`
	Failed  []importFailure `json:"failed"`
}

// conversationsImport copies the caller's old chat sessions into
// Conversations tickets in their personal group, once per session: the
// ticket, the person's comments and their attachments run as the caller;
// the assistant and system comments and every turn row run under the
// plugin's own key. A session whose ticket already holds as many turn
// rows as the session has messages is skipped; a session an earlier run
// left part-way is resumed. The reply counts what happened:
// { copied, skipped, failed: [{session_id, messages, copied}] }.
func (s *server) conversationsImport(ctx context.Context, body []byte) ([]byte, error) {
	var req importRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	userID, _, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	if s.tickets == nil || s.imports == nil {
		return nil, fmt.Errorf("chat: ticket path is not configured")
	}
	callCtx, err := plugin.AsCaller(ctx)
	if err != nil {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "chat: this handler answers only a request with a caller token")
	}
	groupID, err := s.tickets.EnsurePersonalGroup(callCtx, req.GroupID)
	if err != nil {
		return nil, err
	}
	sessions, err := s.imports.ListUserSessions(ctx, userID)
	if err != nil {
		return nil, err
	}
	reply := importReply{Failed: []importFailure{}}
	for _, sess := range sessions {
		msgs, err := s.imports.ListImportMessages(ctx, sess.ID)
		if err != nil {
			return nil, err
		}
		ref, err := s.imports.TicketBySourceSession(ctx, sess.ID)
		if err != nil {
			return nil, err
		}
		if ref != nil {
			count, _, err := s.imports.TicketTurns(ctx, ref.ID)
			if err != nil {
				return nil, err
			}
			if count == len(msgs) {
				reply.Skipped++
				continue
			}
		}
		copied, err := s.importSession(ctx, callCtx, sess, groupID, userID, msgs, ref)
		if err != nil {
			return nil, err
		}
		if copied == len(msgs) {
			reply.Copied++
		} else {
			reply.Failed = append(reply.Failed, importFailure{SessionID: sess.ID, Messages: len(msgs), Copied: copied})
		}
	}
	return json.Marshal(reply)
}

// importSession copies one session into its Conversations ticket: it
// creates the ticket as the caller when no earlier run made one, reuses
// the ticket source_session_id names when an earlier run stopped
// part-way, then writes every message whose seq is past the ticket's
// highest copied turn as one group-audience comment with one turn row
// and its attachments beside it. It returns the ticket's turn-row count
// afterwards; the caller compares it with the session's message count.
func (s *server) importSession(ctx, callCtx context.Context, sess ImportSession, groupID, userID string, msgs []ImportMessage, ref *ImportTicketRef) (int, error) {
	ticketID, ticketGroup := "", groupID
	if ref != nil {
		ticketID, ticketGroup = ref.ID, ref.GroupID
	} else {
		title := strings.TrimSpace(sess.Title)
		if title == "" {
			title = "Untitled chat"
		}
		var err error
		ticketID, err = s.imports.CreateImportTicket(callCtx, ImportTicket{
			GroupID:         groupID,
			Title:           title,
			Model:           sess.Model,
			OpenScope:       sess.OpenScope,
			TabOrder:        sess.TabOrder,
			SourceSessionID: sess.ID,
			SourceCreatedAt: sess.CreatedAt,
		})
		if err != nil {
			return 0, err
		}
	}
	_, maxTurn, err := s.imports.TicketTurns(ctx, ticketID)
	if err != nil {
		return 0, err
	}
	for _, m := range msgs {
		if m.Seq <= maxTurn {
			continue
		}
		commentID, err := s.importComment(ctx, callCtx, ticketID, ticketGroup, userID, m)
		if err != nil {
			return 0, err
		}
		if err := s.importTurn(ctx, ticketID, ticketGroup, commentID, m); err != nil {
			return 0, err
		}
		for _, att := range m.Attachments {
			kind := "other"
			if strings.HasPrefix(strings.ToLower(strings.TrimSpace(att.MIME)), "image/") {
				kind = "screenshot"
			}
			if err := s.tickets.InsertTicketAttachment(callCtx, ticketID, ticketGroup, commentID, att.FileID, kind); err != nil {
				return 0, err
			}
		}
	}
	count, _, err := s.imports.TicketTurns(ctx, ticketID)
	return count, err
}

// importComment writes one message as a group-audience comment: the
// person's own messages (user, tool) as the caller with author_id the
// caller; the model's and the system's (assistant, system) under the
// plugin's key with author_id the plugin's user. The body is the
// message's content, or "" when it has none.
func (s *server) importComment(ctx, callCtx context.Context, ticketID, groupID, userID string, m ImportMessage) (string, error) {
	body := m.Content
	if m.Role == "user" || m.Role == "tool" {
		return s.tickets.InsertPersonComment(callCtx, ticketID, groupID, userID, body)
	}
	pluginUser, err := s.tickets.PluginUserID(ctx)
	if err != nil {
		return "", err
	}
	return s.tickets.InsertPersonComment(ctx, ticketID, groupID, pluginUser, body)
}

// importTurn writes one message's facts as a turn row under the
// plugin's own key: turn is the message's seq, a message still
// streaming is copied as stopped — a row still streaming is not a live
// turn — and every other fact is copied as it stands.
func (s *server) importTurn(ctx context.Context, ticketID, groupID, commentID string, m ImportMessage) error {
	status := m.Status
	if status == "streaming" {
		status = "stopped"
	}
	_, err := s.imports.InsertImportTurn(ctx, ImportTurn{
		CommentID:         commentID,
		TicketID:          ticketID,
		GroupID:           groupID,
		Turn:              m.Seq,
		Role:              m.Role,
		Status:            status,
		Thinking:          m.Thinking,
		ToolCalls:         m.ToolCalls,
		ToolCallID:        m.ToolCallID,
		ToolOutcome:       m.Outcome,
		InputTokens:       m.InputTokens,
		CachedInputTokens: m.CachedInputTokens,
		OutputTokens:      m.OutputTokens,
		CostCents:         m.CostCents,
		Model:             m.Model,
		Tier:              m.Tier,
		FinishReason:      m.FinishReason,
		Error:             m.Error,
		RequestID:         m.RequestID,
		SourceCreatedAt:   m.CreatedAt,
	})
	return err
}

// ---- chat.conversations.pending ---------------------------------------------------

// pendingPerson is one person in the pending report's reply.
type pendingPerson struct {
	UserID   string `json:"user_id"`
	Sessions int    `json:"sessions"`
	Copied   int    `json:"copied"`
	Pending  int    `json:"pending"`
}

// conversationsPending is chat.conversations.pending, the operator
// report on the import: every person with old sessions, how many the
// copy has finished and how many are still pending. It reads under the
// plugin's own key — no caller token — and lists only people with
// pending > 0. A session counts as copied when a Conversations ticket
// names it in source_session_id and holds as many turn rows as the
// session has messages. It is not in roles.txt: operators run it.
func (s *server) conversationsPending(ctx context.Context, _ []byte) ([]byte, error) {
	if s.imports == nil {
		return nil, fmt.Errorf("chat: ticket path is not configured")
	}
	sessions, err := s.imports.ListAllSessions(ctx)
	if err != nil {
		return nil, err
	}
	var order []string
	byUser := map[string][]ImportSession{}
	for _, sess := range sessions {
		if _, ok := byUser[sess.UserID]; !ok {
			order = append(order, sess.UserID)
		}
		byUser[sess.UserID] = append(byUser[sess.UserID], sess)
	}
	people := []pendingPerson{}
	for _, uid := range order {
		ss := byUser[uid]
		copied := 0
		for _, sess := range ss {
			ref, err := s.imports.TicketBySourceSession(ctx, sess.ID)
			if err != nil {
				return nil, err
			}
			if ref == nil {
				continue
			}
			count, _, err := s.imports.TicketTurns(ctx, ref.ID)
			if err != nil {
				return nil, err
			}
			msgs, err := s.imports.ListImportMessages(ctx, sess.ID)
			if err != nil {
				return nil, err
			}
			if count == len(msgs) {
				copied++
			}
		}
		if pending := len(ss) - copied; pending > 0 {
			people = append(people, pendingPerson{UserID: uid, Sessions: len(ss), Copied: copied, Pending: pending})
		}
	}
	return json.Marshal(map[string]any{"people": people})
}
