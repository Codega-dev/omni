package main

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"example.com/omni/plugin"
)

// ---- the fake importStore -------------------------------------------------------------

// fakeImports is the in-memory importStore: the old transcript tables
// (ChatSessions, ChatMessages) and the ticket-side writes the copy makes
// beyond TicketStore's methods. It embeds the recording fake TicketStore,
// so one fake serves both interfaces and every call — import or ticket —
// lands in the same log with the bearer the context carried.
type fakeImports struct {
	*fakeTickets

	sessions []ImportSession
	// messages maps a session id to its ChatMessages rows, in seq
	// order.
	messages map[string][]ImportMessage
	// ticketsBySource maps a session id to the ticket an import run
	// already created for it.
	ticketsBySource map[string]*ImportTicketRef

	// lastImportTicket is the ticket the most recent CreateImportTicket
	// was asked for.
	lastImportTicket ImportTicket
	// importTurns are the turn rows the copy wrote, in insert order,
	// with every fact the handler handed down.
	importTurns []ImportTurn
}

func newFakeImports(t *testing.T) *fakeImports {
	t.Helper()
	return &fakeImports{
		fakeTickets:     newFakeTickets(t),
		messages:        map[string][]ImportMessage{},
		ticketsBySource: map[string]*ImportTicketRef{},
	}
}

// seedSession plants one old session with its messages.
func (f *fakeImports) seedSession(sess ImportSession, msgs ...ImportMessage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions = append(f.sessions, sess)
	f.messages[sess.ID] = msgs
}

// plantTicket plants a ticket an earlier import run already created for
// sessionID, holding the given turn rows.
func (f *fakeImports) plantTicket(sessionID, ticketID, groupID string, turns ...fakeTurn) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ticketsBySource[sessionID] = &ImportTicketRef{ID: ticketID, GroupID: groupID}
	f.turns = append(f.turns, turns...)
}

// transcriptSnapshot returns the old rows as the fake holds them — the
// sessions and every message — so a test can show the copy left them
// in place.
func (f *fakeImports) transcriptSnapshot() ([]ImportSession, map[string][]ImportMessage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sessions := append([]ImportSession(nil), f.sessions...)
	messages := make(map[string][]ImportMessage, len(f.messages))
	for id, msgs := range f.messages {
		messages[id] = append([]ImportMessage(nil), msgs...)
	}
	return sessions, messages
}

func (f *fakeImports) ListUserSessions(ctx context.Context, userID string) ([]ImportSession, error) {
	f.rec("ListUserSessions", ctx, userID)
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []ImportSession
	for _, s := range f.sessions {
		if s.UserID == userID {
			out = append(out, s)
		}
	}
	return out, nil
}

func (f *fakeImports) ListAllSessions(ctx context.Context) ([]ImportSession, error) {
	f.rec("ListAllSessions", ctx, "")
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ImportSession(nil), f.sessions...), nil
}

func (f *fakeImports) TicketBySourceSession(ctx context.Context, sessionID string) (*ImportTicketRef, error) {
	f.rec("TicketBySourceSession", ctx, sessionID)
	f.mu.Lock()
	defer f.mu.Unlock()
	ref, ok := f.ticketsBySource[sessionID]
	if !ok {
		return nil, nil
	}
	cp := *ref
	return &cp, nil
}

func (f *fakeImports) TicketTurns(ctx context.Context, ticketID string) (count, maxTurn int, err error) {
	f.rec("TicketTurns", ctx, ticketID)
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, tr := range f.turns {
		if tr.TicketID == ticketID {
			count++
			if tr.Turn > maxTurn {
				maxTurn = tr.Turn
			}
		}
	}
	return count, maxTurn, nil
}

func (f *fakeImports) ListImportMessages(ctx context.Context, sessionID string) ([]ImportMessage, error) {
	f.rec("ListImportMessages", ctx, sessionID)
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ImportMessage(nil), f.messages[sessionID]...), nil
}

func (f *fakeImports) CreateImportTicket(ctx context.Context, t ImportTicket) (string, error) {
	f.rec("CreateImportTicket", ctx, t.SourceSessionID)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lastImportTicket = t
	id := fmt.Sprintf("t-%d", len(f.tickets)+1)
	f.tickets[id] = &Ticket{ID: id, Kind: "conversations", GroupID: t.GroupID, Title: t.Title, StateID: "st-idle"}
	f.ticketState[id] = "idle"
	f.stateNames["st-idle"] = "idle"
	f.ticketsBySource[t.SourceSessionID] = &ImportTicketRef{ID: id, GroupID: t.GroupID}
	return id, nil
}

func (f *fakeImports) InsertImportTurn(ctx context.Context, t ImportTurn) (string, error) {
	f.rec("InsertImportTurn", ctx, t.TicketID)
	f.mu.Lock()
	defer f.mu.Unlock()
	id := fmt.Sprintf("tr-%d", len(f.turns)+1)
	f.turns = append(f.turns, fakeTurn{
		ID: id, CommentID: t.CommentID, TicketID: t.TicketID, GroupID: t.GroupID,
		Turn: t.Turn, Role: t.Role, Status: t.Status,
		Model: t.Model, Tier: t.Tier, RequestID: t.RequestID,
		ToolCallID: t.ToolCallID, ToolOutcome: t.ToolOutcome,
		Error: t.Error, InputTokens: t.InputTokens, OutputTokens: t.OutputTokens,
		CostCents: t.CostCents, FinishReason: t.FinishReason,
	})
	f.importTurns = append(f.importTurns, t)
	return id, nil
}

// ---- test helpers ----------------------------------------------------------------------

// newImportServer wires one server with the ticket path and the import
// both faked by the same fake, and returns the session-path store too:
// a test that must show the copy left the old tables alone inspects it.
func newImportServer(t *testing.T, fi *fakeImports) (*server, *fakeStore) {
	t.Helper()
	fs := newFakeStore()
	srv := newTestServer(fs, &fakeProvider{}, testConfig())
	srv.tickets = fi
	srv.imports = fi
	return srv, fs
}

// importCtx is the caller's context: a human identity with a caller
// token, the way a client's request arrives.
func importCtx() context.Context {
	return plugin.WithCallerToken(humanCtx("u-1", "bg-1", nil, nil), "caller-tok")
}

// callKey returns the bearer of the first call to method.
func callKey(t *testing.T, log []fakeCall, method string) string {
	t.Helper()
	for _, c := range log {
		if c.Method == method {
			return c.Key
		}
	}
	t.Fatalf("no %s call in the log", method)
	return ""
}

// callKeys returns the bearer of every call to method, in log order.
func callKeys(t *testing.T, log []fakeCall, method string) []string {
	t.Helper()
	var keys []string
	for _, c := range log {
		if c.Method == method {
			keys = append(keys, c.Key)
		}
	}
	if len(keys) == 0 {
		t.Fatalf("no %s call in the log", method)
	}
	return keys
}

// countCalls counts the calls to method in the log.
func countCalls(log []fakeCall, method string) int {
	n := 0
	for _, c := range log {
		if c.Method == method {
			n++
		}
	}
	return n
}

// hasCall reports whether the log holds a call to method with detail.
func hasCall(log []fakeCall, method, detail string) bool {
	for _, c := range log {
		if c.Method == method && c.Detail == detail {
			return true
		}
	}
	return false
}

// runImport runs chat.conversations.import and decodes its reply.
func runImport(t *testing.T, srv *server) importReply {
	t.Helper()
	out, err := srv.conversationsImport(importCtx(), []byte(`{}`))
	if err != nil {
		t.Fatalf("conversationsImport: %v", err)
	}
	var reply importReply
	if err := json.Unmarshal(out, &reply); err != nil {
		t.Fatalf("decode reply %s: %v", out, err)
	}
	return reply
}

// ---- tests ----------------------------------------------------------------------------

func TestImportCopiesSession(t *testing.T) {
	tabOrder := 2
	fi := newFakeImports(t)
	fi.seedSession(ImportSession{
		ID: "s-1", UserID: "u-1", Title: "old chat", Model: "m-1",
		OpenScope: "designer:proj", TabOrder: &tabOrder, CreatedAt: "2024-01-01T00:00:00Z",
	},
		ImportMessage{ID: "m-1", SessionID: "s-1", Seq: 1, Role: "user", Status: "done",
			Content: "hello", Attachments: []Attachment{{FileID: "f-1", Name: "a.png", MIME: "image/png"}}},
		ImportMessage{ID: "m-2", SessionID: "s-1", Seq: 2, Role: "assistant", Status: "done",
			Content: "hi there", Model: "m-1", InputTokens: 10, CachedInputTokens: 4,
			OutputTokens: 5, CostCents: 2, FinishReason: "stop", CreatedAt: "2024-01-01T00:00:01Z",
			ToolCalls: `[{"id":"call-1","function":{"name":"read_file"}}]`,
			RequestID: "b7a1c2d3-4e5f-6a7b-8c9d-0e1f2a3b4c5d"},
		ImportMessage{ID: "m-3", SessionID: "s-1", Seq: 3, Role: "user", Status: "done",
			Content: "thanks", CreatedAt: "2024-01-01T00:00:02Z"},
	)
	// Another person's session: the import reads only the caller's.
	fi.seedSession(ImportSession{ID: "s-2", UserID: "u-2", Title: "other", CreatedAt: "2024-01-02T00:00:00Z"},
		ImportMessage{ID: "m-4", SessionID: "s-2", Seq: 1, Role: "user", Status: "done", Content: "x"},
	)
	// The old rows as they stand: the copy must leave them in place.
	beforeSess, beforeMsgs := fi.transcriptSnapshot()

	srv, fs := newImportServer(t, fi)
	reply := runImport(t, srv)
	if reply.Copied != 1 || reply.Skipped != 0 || len(reply.Failed) != 0 {
		t.Fatalf("reply = %+v", reply)
	}

	// The ticket: created as the caller, naming the session and its
	// original facts.
	tk := fi.lastImportTicket
	if tk.GroupID != "pg-1" || tk.Title != "old chat" || tk.Model != "m-1" ||
		tk.OpenScope != "designer:proj" || tk.SourceSessionID != "s-1" ||
		tk.SourceCreatedAt != "2024-01-01T00:00:00Z" || tk.TabOrder == nil || *tk.TabOrder != 2 {
		t.Errorf("imported ticket = %+v", tk)
	}

	// The comments: the person's under the caller, the assistant's
	// under the plugin's key with the plugin's user as author.
	comments := fi.commentsSnapshot()
	if len(comments) != 3 {
		t.Fatalf("comments = %d, want 3", len(comments))
	}
	if comments[0].AuthorID != "u-1" || comments[0].Body != "hello" {
		t.Errorf("person comment = %+v", comments[0])
	}
	if comments[1].AuthorID != fi.pluginUser || comments[1].Body != "hi there" {
		t.Errorf("assistant comment = %+v", comments[1])
	}
	if comments[2].AuthorID != "u-1" || comments[2].Body != "thanks" {
		t.Errorf("second person comment = %+v", comments[2])
	}

	// The turn rows: turn is the message's seq, so the thread order
	// is the old order, and every fact copied.
	if len(fi.importTurns) != 3 {
		t.Fatalf("import turns = %d, want 3", len(fi.importTurns))
	}
	u, a, u2 := fi.importTurns[0], fi.importTurns[1], fi.importTurns[2]
	if u.Turn != 1 || u.Role != "user" || u.Status != "done" || u.CommentID != comments[0].ID {
		t.Errorf("user turn = %+v", u)
	}
	if a.Turn != 2 || a.Role != "assistant" || a.Status != "done" || a.Model != "m-1" ||
		a.InputTokens != 10 || a.CachedInputTokens != 4 || a.OutputTokens != 5 ||
		a.CostCents != 2 || a.FinishReason != "stop" ||
		a.SourceCreatedAt != "2024-01-01T00:00:01Z" || a.CommentID != comments[1].ID {
		t.Errorf("assistant turn = %+v", a)
	}
	if a.ToolCalls != `[{"id":"call-1","function":{"name":"read_file"}}]` {
		t.Errorf("assistant turn tool_calls = %q", a.ToolCalls)
	}
	if a.RequestID != "b7a1c2d3-4e5f-6a7b-8c9d-0e1f2a3b4c5d" {
		t.Errorf("assistant turn request_id = %q", a.RequestID)
	}
	if u2.Turn != 3 || u2.Role != "user" || u2.Status != "done" ||
		u2.SourceCreatedAt != "2024-01-01T00:00:02Z" || u2.CommentID != comments[2].ID {
		t.Errorf("second user turn = %+v", u2)
	}

	// The attachment rides the person's comment, kind screenshot.
	atts := fi.attsSnapshot()
	if len(atts) != 1 || atts[0].FileID != "f-1" || atts[0].Kind != "screenshot" ||
		atts[0].CommentID != comments[0].ID {
		t.Errorf("attachments = %+v", atts)
	}

	// The keys: the person's writes under the caller token, the
	// plugin's under its own. Every turn-row write runs under the
	// plugin's key, never the caller's.
	log := fi.callLog()
	if k := callKey(t, log, "CreateImportTicket"); k != "caller-tok" {
		t.Errorf("CreateImportTicket key = %q, want caller-tok", k)
	}
	if k := callKey(t, log, "InsertTicketAttachment"); k != "caller-tok" {
		t.Errorf("InsertTicketAttachment key = %q, want caller-tok", k)
	}
	turnKeys := callKeys(t, log, "InsertImportTurn")
	if len(turnKeys) != 3 {
		t.Errorf("InsertImportTurn calls = %d, want 3", len(turnKeys))
	}
	for _, k := range turnKeys {
		if k != "plugin-key" {
			t.Errorf("InsertImportTurn key = %q, want plugin-key", k)
		}
	}
	personKey, assistantKey := "", ""
	for _, c := range log {
		if c.Method == "InsertPersonComment" {
			if c.Detail == "u-1" {
				personKey = c.Key
			} else {
				assistantKey = c.Key
			}
		}
	}
	if personKey != "caller-tok" || assistantKey != "plugin-key" {
		t.Errorf("comment keys: person %q, assistant %q", personKey, assistantKey)
	}
	// The other person's session is untouched.
	if hasCall(log, "ListImportMessages", "s-2") {
		t.Errorf("the import read another person's session")
	}

	// The old rows stay in place: the copy writes and deletes neither
	// ChatSessions nor ChatMessages. The fake's rows are unchanged, and
	// the session-path store — the one place a ChatSessions or
	// ChatMessages write could land — holds nothing.
	afterSess, afterMsgs := fi.transcriptSnapshot()
	if !reflect.DeepEqual(beforeSess, afterSess) || !reflect.DeepEqual(beforeMsgs, afterMsgs) {
		t.Errorf("the copy changed the old rows: %v %v → %v %v", beforeSess, beforeMsgs, afterSess, afterMsgs)
	}
	fs.mu.Lock()
	fsSessions, fsMessages := len(fs.sessions), len(fs.messages)
	fs.mu.Unlock()
	if fsSessions != 0 || fsMessages != 0 {
		t.Errorf("session-path store holds %d sessions, %d messages after the copy", fsSessions, fsMessages)
	}
}

func TestImportIsIdempotent(t *testing.T) {
	fi := newFakeImports(t)
	fi.seedSession(ImportSession{ID: "s-1", UserID: "u-1", Title: "old chat", CreatedAt: "2024-01-01T00:00:00Z"},
		ImportMessage{ID: "m-1", SessionID: "s-1", Seq: 1, Role: "user", Status: "done", Content: "hello"},
		ImportMessage{ID: "m-2", SessionID: "s-1", Seq: 2, Role: "assistant", Status: "done", Content: "hi"},
	)
	srv, _ := newImportServer(t, fi)

	if reply := runImport(t, srv); reply.Copied != 1 || reply.Skipped != 0 || len(reply.Failed) != 0 {
		t.Fatalf("first reply = %+v", reply)
	}
	out, err := srv.conversationsImport(importCtx(), []byte(`{}`))
	if err != nil {
		t.Fatalf("second conversationsImport: %v", err)
	}
	var reply importReply
	if err := json.Unmarshal(out, &reply); err != nil {
		t.Fatal(err)
	}
	if reply.Copied != 0 || reply.Skipped != 1 || len(reply.Failed) != 0 {
		t.Fatalf("second reply = %+v", reply)
	}

	// Nothing written twice: one ticket, two comments, two turns.
	if n := countCalls(fi.callLog(), "CreateImportTicket"); n != 1 {
		t.Errorf("CreateImportTicket calls = %d, want 1", n)
	}
	if n := len(fi.commentsSnapshot()); n != 2 {
		t.Errorf("comments = %d, want 2", n)
	}
	if n := len(fi.importTurns); n != 2 {
		t.Errorf("import turns = %d, want 2", n)
	}
}

func TestImportResumesPartialCopy(t *testing.T) {
	fi := newFakeImports(t)
	fi.seedSession(ImportSession{ID: "s-1", UserID: "u-1", Title: "old chat", CreatedAt: "2024-01-01T00:00:00Z"},
		ImportMessage{ID: "m-1", SessionID: "s-1", Seq: 1, Role: "user", Status: "done", Content: "one"},
		ImportMessage{ID: "m-2", SessionID: "s-1", Seq: 2, Role: "assistant", Status: "done", Content: "two"},
		ImportMessage{ID: "m-3", SessionID: "s-1", Seq: 3, Role: "user", Status: "done", Content: "three"},
	)
	// An earlier run copied seq 1 before stopping part-way.
	fi.plantTicket("s-1", "tk-x", "pg-1", fakeTurn{
		ID: "tr-old", TicketID: "tk-x", Turn: 1, Role: "user", Status: "done",
	})

	srv, _ := newImportServer(t, fi)
	reply := runImport(t, srv)
	if reply.Copied != 1 || reply.Skipped != 0 || len(reply.Failed) != 0 {
		t.Fatalf("reply = %+v", reply)
	}

	// The resumed ticket, not a new one.
	if n := countCalls(fi.callLog(), "CreateImportTicket"); n != 0 {
		t.Errorf("CreateImportTicket calls = %d, want 0", n)
	}
	// seq 2 and 3 copied; seq 1 not rewritten.
	if len(fi.importTurns) != 2 {
		t.Fatalf("import turns = %d, want 2", len(fi.importTurns))
	}
	if fi.importTurns[0].Turn != 2 || fi.importTurns[0].Role != "assistant" {
		t.Errorf("resumed turn 1 = %+v", fi.importTurns[0])
	}
	if fi.importTurns[1].Turn != 3 || fi.importTurns[1].Role != "user" {
		t.Errorf("resumed turn 2 = %+v", fi.importTurns[1])
	}
	// Comments only for the copied messages.
	if n := len(fi.commentsSnapshot()); n != 2 {
		t.Errorf("comments = %d, want 2", n)
	}
	// The ticket holds all three turns now.
	if count, maxTurn, err := fi.TicketTurns(context.Background(), "tk-x"); err != nil || count != 3 || maxTurn != 3 {
		t.Errorf("ticket turns = (%d, %d, %v), want (3, 3, nil)", count, maxTurn, err)
	}
}

func TestImportStreamingCopiedAsStopped(t *testing.T) {
	fi := newFakeImports(t)
	fi.seedSession(ImportSession{ID: "s-1", UserID: "u-1", Title: "old chat", CreatedAt: "2024-01-01T00:00:00Z"},
		ImportMessage{ID: "m-1", SessionID: "s-1", Seq: 1, Role: "assistant", Status: "streaming", Content: "half"},
	)
	srv, _ := newImportServer(t, fi)
	reply := runImport(t, srv)
	if reply.Copied != 1 || reply.Skipped != 0 || len(reply.Failed) != 0 {
		t.Fatalf("reply = %+v", reply)
	}
	// A row still streaming is not a live turn: copied as stopped.
	if len(fi.importTurns) != 1 {
		t.Fatalf("import turns = %d, want 1", len(fi.importTurns))
	}
	if fi.importTurns[0].Status != "stopped" {
		t.Errorf("copied status = %q, want stopped", fi.importTurns[0].Status)
	}
}

func TestImportRefusedWithoutCaller(t *testing.T) {
	fi := newFakeImports(t)
	srv, _ := newImportServer(t, fi)
	// A human identity without a caller token: the copy needs the
	// person's own grants, so the handler refuses.
	ctx := humanCtx("u-1", "bg-1", nil, nil)
	if _, err := srv.conversationsImport(ctx, []byte(`{}`)); codedCode(err) != plugin.CodeNotAllowed {
		t.Fatalf("err = %v, want a NOT_ALLOWED refusal", err)
	}
}

func TestPendingReport(t *testing.T) {
	fi := newFakeImports(t)
	fi.seedSession(ImportSession{ID: "s-1", UserID: "u-1", Title: "done chat", CreatedAt: "2024-01-01T00:00:00Z"},
		ImportMessage{ID: "m-1", SessionID: "s-1", Seq: 1, Role: "user", Status: "done", Content: "a"},
		ImportMessage{ID: "m-2", SessionID: "s-1", Seq: 2, Role: "assistant", Status: "done", Content: "b"},
	)
	fi.seedSession(ImportSession{ID: "s-2", UserID: "u-1", Title: "pending chat", CreatedAt: "2024-01-02T00:00:00Z"},
		ImportMessage{ID: "m-3", SessionID: "s-2", Seq: 1, Role: "user", Status: "done", Content: "c"},
	)
	fi.seedSession(ImportSession{ID: "s-3", UserID: "u-2", Title: "never imported", CreatedAt: "2024-01-03T00:00:00Z"},
		ImportMessage{ID: "m-4", SessionID: "s-3", Seq: 1, Role: "user", Status: "done", Content: "d"},
	)
	fi.seedSession(ImportSession{ID: "s-4", UserID: "u-3", Title: "all done", CreatedAt: "2024-01-04T00:00:00Z"},
		ImportMessage{ID: "m-5", SessionID: "s-4", Seq: 1, Role: "user", Status: "done", Content: "e"},
	)
	// u-1's s-1 is fully copied; u-3's session is fully copied too.
	fi.plantTicket("s-1", "tk-1", "pg-1",
		fakeTurn{ID: "tr-1", TicketID: "tk-1", Turn: 1, Role: "user", Status: "done"},
		fakeTurn{ID: "tr-2", TicketID: "tk-1", Turn: 2, Role: "assistant", Status: "done"},
	)
	fi.plantTicket("s-4", "tk-4", "pg-3",
		fakeTurn{ID: "tr-4", TicketID: "tk-4", Turn: 1, Role: "user", Status: "done"},
	)

	srv, _ := newImportServer(t, fi)
	// The report reads under the plugin's own key: no caller token.
	out, err := srv.conversationsPending(context.Background(), nil)
	if err != nil {
		t.Fatalf("conversationsPending: %v", err)
	}
	var reply struct {
		People []pendingPerson `json:"people"`
	}
	if err := json.Unmarshal(out, &reply); err != nil {
		t.Fatalf("decode reply %s: %v", out, err)
	}
	// Only the people with pending > 0 are listed: u-3 is done.
	if len(reply.People) != 2 {
		t.Fatalf("people = %+v, want u-1 and u-2", reply.People)
	}
	u1, u2 := reply.People[0], reply.People[1]
	if u1.UserID != "u-1" || u1.Sessions != 2 || u1.Copied != 1 || u1.Pending != 1 {
		t.Errorf("u-1 row = %+v", u1)
	}
	if u2.UserID != "u-2" || u2.Sessions != 1 || u2.Copied != 0 || u2.Pending != 1 {
		t.Errorf("u-2 row = %+v", u2)
	}
}
