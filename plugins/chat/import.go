package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"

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
// each message's in TicketCommentTurns.source_created_at. The messages
// are copied in the order seq, then created_at, then id, and turn is
// the message's position in that order, from 1: a copied turn row is
// one with source_created_at set, and every count and decision about
// what is already copied looks at copied rows only.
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
// position in the copy order — seq, then created_at, then id — from 1.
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

// ImportState is one old session and its ticket as the copy's first
// look reads them, for many sessions in one pass: the session's message
// count and its messages' attachment files, and the ticket's copied
// turn rows and attachment files.
//
// **invariant:** TicketID is set only when exactly one Conversations
// ticket names the session; with none, or more than one, it is "" and
// the session is never settled.
type ImportState struct {
	Messages    int      // the session's ChatMessages rows
	Files       []string // file ids of those messages' attachments
	TicketID    string   // the one ticket naming the session, or ""
	Copied      int      // the ticket's copied turn rows
	TicketFiles []string // file ids of the ticket's attachments
}

// settled reports whether an earlier run finished the session: its
// ticket holds as many copied turn rows as the session has messages,
// and every attachment file of those messages. A settled session needs
// no further read or write; anything else goes through importSession,
// which decides from the rows themselves.
func (st ImportState) settled() bool {
	if st.TicketID == "" || st.Copied != st.Messages {
		return false
	}
	have := make(map[string]bool, len(st.TicketFiles))
	for _, f := range st.TicketFiles {
		have[f] = true
	}
	for _, f := range st.Files {
		if !have[f] {
			return false
		}
	}
	return true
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
	// TicketCopiedTurns reports a ticket's turn rows as the copy reads
	// them: how many are copied rows — source_created_at set — and
	// whether the ticket holds any turn row that is not a copied one,
	// a live row a continued chat on the ticket wrote.
	TicketCopiedTurns(ctx context.Context, ticketID string) (copied int, hasLive bool, err error)
	// ImportStates returns, for every given session at once, what the
	// copy needs to tell a finished session from one with work left.
	// Its cost is a fixed number of reads however many sessions are
	// asked about. A session no row mentions has the zero state.
	ImportStates(ctx context.Context, sessionIDs []string) (map[string]ImportState, error)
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

// importFailure is one session the copy could not finish: the ticket's
// copied turn rows number fewer than the session has messages, and a
// later run resumes it — or the ticket holds a turn row that is not a
// copied one, a live row a continued chat wrote, and the positions are
// taken. Copied is the ticket's copied-row count.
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
// plugin's own key. A session whose ticket already holds as many copied
// turn rows as the session has messages is skipped; a session an
// earlier run left part-way is resumed. The sessions an earlier run
// finished are found in one pass over all of them (ImportStates) and
// cost nothing more. Two imports for one person run
// one after the other inside the plugin process: the copy decides per
// session from the ticket it reads, and two runs at once would both
// find the session not copied yet and write it twice. The reply counts
// what happened: { copied, skipped, failed: [{session_id, messages,
// copied}] }.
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
	lock := s.personImportLock(userID)
	lock.Lock()
	defer lock.Unlock()

	groupID, err := s.tickets.EnsurePersonalGroup(callCtx, req.GroupID)
	if err != nil {
		return nil, err
	}
	sessions, err := s.imports.ListUserSessions(ctx, userID)
	if err != nil {
		return nil, err
	}
	reply := importReply{Failed: []importFailure{}}
	// One look at every session first: a client calls this each time it
	// lists the person's chats, and after the first run every session
	// is settled. Reading each session's rows again to learn that took
	// six reads a session, and the listing timed out.
	var states map[string]ImportState
	if len(sessions) > 0 {
		ids := make([]string, len(sessions))
		for i, sess := range sessions {
			ids[i] = sess.ID
		}
		if states, err = s.imports.ImportStates(ctx, ids); err != nil {
			return nil, err
		}
	}
	for _, sess := range sessions {
		if states[sess.ID].settled() {
			reply.Skipped++
			continue
		}
		msgs, err := s.imports.ListImportMessages(ctx, sess.ID)
		if err != nil {
			return nil, err
		}
		ref, err := s.imports.TicketBySourceSession(ctx, sess.ID)
		if err != nil {
			return nil, err
		}
		outcome, copied, err := s.importSession(ctx, callCtx, sess, groupID, userID, msgs, ref)
		if err != nil {
			return nil, err
		}
		switch outcome {
		case importDone:
			reply.Copied++
		case importSkipped:
			reply.Skipped++
		case importFailed:
			reply.Failed = append(reply.Failed, importFailure{SessionID: sess.ID, Messages: len(msgs), Copied: copied})
		}
	}
	return json.Marshal(reply)
}

// importOutcome is what the copy did with one session.
type importOutcome int

const (
	// importDone: this run copied every message of the session.
	importDone importOutcome = iota
	// importSkipped: an earlier run left the session complete.
	importSkipped
	// importFailed: the copy is incomplete and the ticket holds a turn
	// row that is not a copied one — the person has continued the chat
	// and the positions are taken; nothing more is copied.
	importFailed
)

// importSession copies one session into its Conversations ticket. The
// messages are copied in the order seq, then created_at, then id, and
// turn is the message's position in that order, from 1. A copied turn
// row is one with source_created_at set; the ticket's copied-row count
// decides what is already done: a session whose copied rows already
// number its messages is skipped, and a session an earlier run left
// part-way continues with the first message not yet copied. A comment
// an earlier run left without a turn row is given its turn row, not
// written a second time, and the attachments of an already-copied
// message are finished when an earlier run broke off before them. When
// the ticket holds a turn row that is not a copied one and the copy is
// incomplete, nothing more is copied. It returns what happened and,
// for the failed report, the ticket's copied-row count.
func (s *server) importSession(ctx, callCtx context.Context, sess ImportSession, groupID, userID string, msgs []ImportMessage, ref *ImportTicketRef) (importOutcome, int, error) {
	// The copy order: seq, then created_at, then id.
	sort.SliceStable(msgs, func(i, j int) bool {
		if msgs[i].Seq != msgs[j].Seq {
			return msgs[i].Seq < msgs[j].Seq
		}
		if msgs[i].CreatedAt != msgs[j].CreatedAt {
			return msgs[i].CreatedAt < msgs[j].CreatedAt
		}
		return msgs[i].ID < msgs[j].ID
	})

	ticketID, ticketGroup, copied := "", groupID, 0
	skip := false
	if ref != nil {
		ticketID, ticketGroup = ref.ID, ref.GroupID
		var hasLive bool
		var err error
		copied, hasLive, err = s.imports.TicketCopiedTurns(ctx, ticketID)
		if err != nil {
			return importFailed, 0, err
		}
		if hasLive && copied < len(msgs) {
			// The person has continued the chat and the positions are
			// taken: nothing more is copied.
			return importFailed, copied, nil
		}
		// A complete copy is skipped — but only after the thread scan
		// below has finished the already-copied messages'
		// attachments: an earlier run may have broken off after the
		// last message's turn row and before its attachments.
		skip = copied == len(msgs)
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
			return importFailed, 0, err
		}
	}

	// The thread as the earlier runs left it: the copied messages'
	// comments — their attachments finished when an earlier run broke
	// off before writing them — and at most one comment without a turn
	// row, the one an earlier run wrote and left without its turn row.
	thread, err := s.tickets.ListThread(ctx, ticketID)
	if err != nil {
		return importFailed, copied, err
	}
	var orphan *ThreadItem
	for i := range thread {
		item := &thread[i]
		if item.TurnID == "" {
			orphan = item
			continue
		}
		// The thread's order is the comments' created_at, which need
		// not be the copy order; a copied turn is one of 1..copied in
		// copy order, so its message is msgs[item.Turn-1]. A live
		// turn — a continued chat's — sits past the copied rows and
		// is left alone.
		if item.Turn >= 1 && item.Turn <= copied && item.Turn <= len(msgs) {
			if err := s.importAttachments(callCtx, ticketID, ticketGroup, item.CommentID, item.Attachments, msgs[item.Turn-1]); err != nil {
				return importFailed, copied, err
			}
		}
	}
	if skip {
		return importSkipped, copied, nil
	}

	// The first message not yet copied sits at the ticket's
	// copied-row count. The orphan comment, when the thread holds one,
	// is that message's comment already.
	for i := copied; i < len(msgs); i++ {
		m := msgs[i]
		commentID, existing := "", []TicketAttachment(nil)
		if orphan != nil && i == copied {
			commentID, existing = orphan.CommentID, orphan.Attachments
			orphan = nil
		} else {
			var err error
			commentID, err = s.importComment(ctx, callCtx, ticketID, ticketGroup, userID, m)
			if err != nil {
				return importFailed, copied, err
			}
		}
		if err := s.importTurn(ctx, ticketID, ticketGroup, commentID, m, i+1); err != nil {
			return importFailed, copied, err
		}
		if err := s.importAttachments(callCtx, ticketID, ticketGroup, commentID, existing, m); err != nil {
			return importFailed, copied, err
		}
	}
	return importDone, len(msgs), nil
}

// importAttachments writes the message's attachments the comment does
// not hold yet: a run that broke off between a message's turn row and
// its attachments leaves the rest to the next run, written once. Kind
// is screenshot for an image and other otherwise.
func (s *server) importAttachments(callCtx context.Context, ticketID, groupID, commentID string, existing []TicketAttachment, m ImportMessage) error {
	have := make(map[string]bool, len(existing))
	for _, a := range existing {
		have[a.FileID] = true
	}
	for _, att := range m.Attachments {
		if have[att.FileID] {
			continue
		}
		kind := "other"
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(att.MIME)), "image/") {
			kind = "screenshot"
		}
		if err := s.tickets.InsertTicketAttachment(callCtx, ticketID, groupID, commentID, att.FileID, kind); err != nil {
			return err
		}
	}
	return nil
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
// plugin's own key: turn is the message's position in the copy order —
// seq, then created_at, then id — from 1, a message still streaming is
// copied as stopped — a row still streaming is not a live turn — and
// every other fact is copied as it stands.
func (s *server) importTurn(ctx context.Context, ticketID, groupID, commentID string, m ImportMessage, turn int) error {
	status := m.Status
	if status == "streaming" {
		status = "stopped"
	}
	_, err := s.imports.InsertImportTurn(ctx, ImportTurn{
		CommentID:         commentID,
		TicketID:          ticketID,
		GroupID:           groupID,
		Turn:              turn,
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

// personImportLock returns the mutex one person's imports serialize on:
// two imports for one person run one after the other inside the plugin
// process, imports for different people do not wait on each other.
func (s *server) personImportLock(userID string) *sync.Mutex {
	s.importMu.Lock()
	defer s.importMu.Unlock()
	if s.importLocks == nil {
		s.importLocks = map[string]*sync.Mutex{}
	}
	lock, ok := s.importLocks[userID]
	if !ok {
		lock = &sync.Mutex{}
		s.importLocks[userID] = lock
	}
	return lock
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
// names it in source_session_id and holds as many copied turn rows —
// source_created_at set — as the session has messages. It is not in
// roles.txt: operators run it.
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
			copiedRows, _, err := s.imports.TicketCopiedTurns(ctx, ref.ID)
			if err != nil {
				return nil, err
			}
			msgs, err := s.imports.ListImportMessages(ctx, sess.ID)
			if err != nil {
				return nil, err
			}
			if copiedRows == len(msgs) {
				copied++
			}
		}
		if pending := len(ss) - copied; pending > 0 {
			people = append(people, pendingPerson{UserID: uid, Sessions: len(ss), Copied: copied, Pending: pending})
		}
	}
	return json.Marshal(map[string]any{"people": people})
}
