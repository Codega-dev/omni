package main

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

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

	// holdNext makes the next ListUserSessions call for u-1 signal
	// holdEntered and block until holdRelease closes, with the person's
	// import lock taken: a test holds one import inside its copy while
	// another runs. One-shot.
	holdNext    bool
	holdEntered chan struct{}
	holdRelease chan struct{}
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
	hold := f.holdNext && userID == "u-1"
	if hold {
		f.holdNext = false
	}
	f.mu.Unlock()
	if hold {
		// Held outside the fake's lock: the other runs go on while
		// this one waits.
		close(f.holdEntered)
		<-f.holdRelease
	}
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

// TicketTurns is the test-side read of a ticket's turn rows: the copy
// itself reads them through TicketCopiedTurns, and a test asserts the
// rows a run left with this.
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

func (f *fakeImports) TicketCopiedTurns(ctx context.Context, ticketID string) (copied int, hasLive bool, err error) {
	f.rec("TicketCopiedTurns", ctx, ticketID)
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, tr := range f.turns {
		if tr.TicketID == ticketID {
			if strings.TrimSpace(tr.SourceCreatedAt) != "" {
				copied++
			} else {
				hasLive = true
			}
		}
	}
	return copied, hasLive, nil
}

func (f *fakeImports) ImportStates(ctx context.Context, sessionIDs []string) (map[string]ImportState, error) {
	f.rec("ImportStates", ctx, strings.Join(sessionIDs, ","))
	f.mu.Lock()
	defer f.mu.Unlock()
	states := make(map[string]ImportState, len(sessionIDs))
	for _, sid := range sessionIDs {
		st := ImportState{Messages: len(f.messages[sid])}
		for _, m := range f.messages[sid] {
			for _, a := range m.Attachments {
				st.Files = append(st.Files, a.FileID)
			}
		}
		if ref, ok := f.ticketsBySource[sid]; ok {
			st.TicketID = ref.ID
			for _, tr := range f.turns {
				if tr.TicketID == ref.ID && strings.TrimSpace(tr.SourceCreatedAt) != "" {
					st.Copied++
				}
			}
			for _, a := range f.atts {
				if a.TicketID == ref.ID {
					st.TicketFiles = append(st.TicketFiles, a.FileID)
				}
			}
		}
		states[sid] = st
	}
	return states, nil
}

// TestImportSettledSessionsCostOneLook: once every session is copied,
// a later import learns that from ImportStates alone and reads no
// session's messages, ticket, turn rows or thread again. A client runs
// the import each time it lists the person's chats, so this is the
// cost of opening the chat list.
func TestImportSettledSessionsCostOneLook(t *testing.T) {
	fi := newFakeImports(t)
	for i := 1; i <= 3; i++ {
		sid := fmt.Sprintf("s-%d", i)
		fi.seedSession(ImportSession{ID: sid, UserID: "u-1", Title: "old chat", CreatedAt: "2024-01-01T00:00:00Z"},
			ImportMessage{ID: sid + "-m1", SessionID: sid, Seq: 1, Role: "user", Status: "done", Content: "hello", CreatedAt: "2024-01-01T00:00:00Z",
				Attachments: []Attachment{{FileID: sid + "-f", Name: "a.png", MIME: "image/png"}}},
			ImportMessage{ID: sid + "-m2", SessionID: sid, Seq: 2, Role: "assistant", Status: "done", Content: "hi", CreatedAt: "2024-01-01T00:00:01Z"},
		)
	}
	srv, _ := newImportServer(t, fi)
	if reply := runImport(t, srv); reply.Copied != 3 || reply.Skipped != 0 || len(reply.Failed) != 0 {
		t.Fatalf("first reply = %+v, want 3 copied", reply)
	}

	before := len(fi.callLog())
	if reply := runImport(t, srv); reply.Copied != 0 || reply.Skipped != 3 || len(reply.Failed) != 0 {
		t.Fatalf("second reply = %+v, want 3 skipped", reply)
	}
	second := fi.callLog()[before:]
	if n := countCalls(second, "ImportStates"); n != 1 {
		t.Errorf("ImportStates calls = %d, want 1", n)
	}
	for _, method := range []string{"ListImportMessages", "TicketBySourceSession", "TicketCopiedTurns", "ListThread", "InsertTicketAttachment"} {
		if n := countCalls(second, method); n != 0 {
			t.Errorf("%s calls in the second run = %d, want 0", method, n)
		}
	}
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
		SourceCreatedAt: t.SourceCreatedAt,
	})
	f.importTurns = append(f.importTurns, t)
	return id, nil
}

// ---- test helpers ----------------------------------------------------------------------

// newImportServer wires one server with the ticket path and the import
// both faked by the same fake.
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

	srv, _ := newImportServer(t, fi)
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

	// The turn rows: turn is the message's position in the copy order
	// — seq, then created_at, then id — and every fact copied.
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
	// ChatSessions nor ChatMessages. The fake's rows are unchanged.
	afterSess, afterMsgs := fi.transcriptSnapshot()
	if !reflect.DeepEqual(beforeSess, afterSess) || !reflect.DeepEqual(beforeMsgs, afterMsgs) {
		t.Errorf("the copy changed the old rows: %v %v → %v %v", beforeSess, beforeMsgs, afterSess, afterMsgs)
	}
}

func TestImportIsIdempotent(t *testing.T) {
	fi := newFakeImports(t)
	fi.seedSession(ImportSession{ID: "s-1", UserID: "u-1", Title: "old chat", CreatedAt: "2024-01-01T00:00:00Z"},
		ImportMessage{ID: "m-1", SessionID: "s-1", Seq: 1, Role: "user", Status: "done", Content: "hello", CreatedAt: "2024-01-01T00:00:00Z"},
		ImportMessage{ID: "m-2", SessionID: "s-1", Seq: 2, Role: "assistant", Status: "done", Content: "hi", CreatedAt: "2024-01-01T00:00:01Z"},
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
		ImportMessage{ID: "m-1", SessionID: "s-1", Seq: 1, Role: "user", Status: "done", Content: "one", CreatedAt: "2024-01-01T00:00:00Z"},
		ImportMessage{ID: "m-2", SessionID: "s-1", Seq: 2, Role: "assistant", Status: "done", Content: "two", CreatedAt: "2024-01-01T00:00:01Z"},
		ImportMessage{ID: "m-3", SessionID: "s-1", Seq: 3, Role: "user", Status: "done", Content: "three", CreatedAt: "2024-01-01T00:00:02Z"},
	)
	// An earlier run copied seq 1 before stopping part-way: its turn
	// row carries the original time, a copied row.
	fi.plantTicket("s-1", "tk-x", "pg-1", fakeTurn{
		ID: "tr-old", TicketID: "tk-x", Turn: 1, Role: "user", Status: "done",
		SourceCreatedAt: "2024-01-01T00:00:00Z",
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
	// A copied turn row carries the original time.
	fi.plantTicket("s-1", "tk-1", "pg-1",
		fakeTurn{ID: "tr-1", TicketID: "tk-1", Turn: 1, Role: "user", Status: "done", SourceCreatedAt: "2024-01-01T00:00:00Z"},
		fakeTurn{ID: "tr-2", TicketID: "tk-1", Turn: 2, Role: "assistant", Status: "done", SourceCreatedAt: "2024-01-01T00:00:01Z"},
	)
	fi.plantTicket("s-4", "tk-4", "pg-3",
		fakeTurn{ID: "tr-4", TicketID: "tk-4", Turn: 1, Role: "user", Status: "done", SourceCreatedAt: "2024-01-04T00:00:00Z"},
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

// TestImportCopiesSeqZeroAndSharedSeqs: the copy order is seq, then
// created_at, then id. Seq 0 is a message like any other, and messages
// sharing a seq keep the old order by time and then by id. Turn is the
// message's position in that order, from 1.
func TestImportCopiesSeqZeroAndSharedSeqs(t *testing.T) {
	fi := newFakeImports(t)
	fi.seedSession(ImportSession{ID: "s-1", UserID: "u-1", Title: "old chat", CreatedAt: "2024-01-01T00:00:00Z"},
		ImportMessage{ID: "m-b", SessionID: "s-1", Seq: 0, Role: "user", Status: "done", Content: "zero", CreatedAt: "2024-01-01T00:00:00Z"},
		ImportMessage{ID: "m-a", SessionID: "s-1", Seq: 1, Role: "user", Status: "done", Content: "one", CreatedAt: "2024-01-01T00:00:02Z"},
		ImportMessage{ID: "m-c", SessionID: "s-1", Seq: 1, Role: "assistant", Status: "done", Content: "shared early", CreatedAt: "2024-01-01T00:00:01Z"},
		ImportMessage{ID: "m-d", SessionID: "s-1", Seq: 1, Role: "user", Status: "done", Content: "shared late", CreatedAt: "2024-01-01T00:00:02Z"},
	)
	srv, _ := newImportServer(t, fi)
	if reply := runImport(t, srv); reply.Copied != 1 || reply.Skipped != 0 || len(reply.Failed) != 0 {
		t.Fatalf("reply = %+v", reply)
	}
	// The copy order: m-b (seq 0), m-c (seq 1, earlier), m-a (seq 1,
	// 00:00:02, id m-a), m-d (seq 1, 00:00:02, id m-d).
	want := []struct {
		body string
		turn int
	}{
		{"zero", 1},
		{"shared early", 2},
		{"one", 3},
		{"shared late", 4},
	}
	comments := fi.commentsSnapshot()
	if len(comments) != 4 || len(fi.importTurns) != 4 {
		t.Fatalf("comments = %d, turns = %d, want 4 each", len(comments), len(fi.importTurns))
	}
	for i, w := range want {
		if comments[i].Body != w.body {
			t.Errorf("comment %d = %q, want %q", i, comments[i].Body, w.body)
		}
		tr := fi.importTurns[i]
		if tr.Turn != w.turn || tr.CommentID != comments[i].ID {
			t.Errorf("turn %d = %+v, want turn %d on comment %s", i, tr, w.turn, comments[i].ID)
		}
	}
	if fi.importTurns[0].SourceCreatedAt != "2024-01-01T00:00:00Z" {
		t.Errorf("seq 0 turn source_created_at = %q", fi.importTurns[0].SourceCreatedAt)
	}
}

// TestImportAfterContinuedChat: a session fully copied, then the person
// continues the chat on the ticket — the ticket path writes a live turn
// row with no source_created_at. A later import finds the copy complete
// and skips: the live row is left where it is and nothing is written
// again.
func TestImportAfterContinuedChat(t *testing.T) {
	fi := newFakeImports(t)
	fi.seedSession(ImportSession{ID: "s-1", UserID: "u-1", Title: "old chat", CreatedAt: "2024-01-01T00:00:00Z"},
		ImportMessage{ID: "m-1", SessionID: "s-1", Seq: 1, Role: "user", Status: "done", Content: "one", CreatedAt: "2024-01-01T00:00:00Z"},
		ImportMessage{ID: "m-2", SessionID: "s-1", Seq: 2, Role: "assistant", Status: "done", Content: "two", CreatedAt: "2024-01-01T00:00:01Z"},
	)
	srv, _ := newImportServer(t, fi)
	if reply := runImport(t, srv); reply.Copied != 1 || reply.Skipped != 0 || len(reply.Failed) != 0 {
		t.Fatalf("first reply = %+v", reply)
	}
	tk := fi.ticketsBySource["s-1"].ID
	// The person continues the chat: a live turn row, no source time.
	fi.mu.Lock()
	fi.turns = append(fi.turns, fakeTurn{ID: "tr-live", TicketID: tk, Turn: 3, Role: "user", Status: "done"})
	fi.mu.Unlock()

	reply := runImport(t, srv)
	if reply.Copied != 0 || reply.Skipped != 1 || len(reply.Failed) != 0 {
		t.Fatalf("second reply = %+v, want skipped", reply)
	}
	if n := countCalls(fi.callLog(), "CreateImportTicket"); n != 1 {
		t.Errorf("CreateImportTicket calls = %d, want 1", n)
	}
	if n := len(fi.importTurns); n != 2 {
		t.Errorf("import turns = %d, want 2: nothing written again", n)
	}
	if n := len(fi.commentsSnapshot()); n != 2 {
		t.Errorf("comments = %d, want 2: nothing written again", n)
	}
}

// TestImportFinishesAttachmentsAfterCompleteCopy: an earlier run copied
// every message but broke off after the last message's turn row and
// before its attachments. The next run finds the copy complete,
// finishes the attachment that is missing, and skips — it does not
// lose it.
func TestImportFinishesAttachmentsAfterCompleteCopy(t *testing.T) {
	fi := newFakeImports(t)
	fi.seedSession(ImportSession{ID: "s-1", UserID: "u-1", Title: "old chat", CreatedAt: "2024-01-01T00:00:00Z"},
		ImportMessage{ID: "m-1", SessionID: "s-1", Seq: 1, Role: "user", Status: "done", Content: "one", CreatedAt: "2024-01-01T00:00:00Z"},
		ImportMessage{ID: "m-2", SessionID: "s-1", Seq: 2, Role: "user", Status: "done", Content: "two", CreatedAt: "2024-01-01T00:00:01Z",
			Attachments: []Attachment{{FileID: "f-1", Name: "a.png", MIME: "image/png"}}},
	)
	// An earlier run wrote both comments and both turn rows — the
	// second copied, so the copy counts complete — and broke off
	// before the second message's attachment.
	fi.plantTicket("s-1", "tk-x", "pg-1",
		fakeTurn{ID: "tr-1", CommentID: "c-1", TicketID: "tk-x", Turn: 1, Role: "user", Status: "done", SourceCreatedAt: "2024-01-01T00:00:00Z"},
		fakeTurn{ID: "tr-2", CommentID: "c-2", TicketID: "tk-x", Turn: 2, Role: "user", Status: "done", SourceCreatedAt: "2024-01-01T00:00:01Z"},
	)
	fi.mu.Lock()
	fi.comments = append(fi.comments,
		fakeComment{ID: "c-1", TicketID: "tk-x", AuthorID: "u-1", Body: "one", InsertBody: "one"},
		fakeComment{ID: "c-2", TicketID: "tk-x", AuthorID: "u-1", Body: "two", InsertBody: "two"},
	)
	fi.mu.Unlock()

	srv, _ := newImportServer(t, fi)
	reply := runImport(t, srv)
	if reply.Copied != 0 || reply.Skipped != 1 || len(reply.Failed) != 0 {
		t.Fatalf("reply = %+v, want skipped", reply)
	}
	// The attachment the earlier run left unfinished is written here,
	// on the second message's comment.
	atts := fi.attsSnapshot()
	if len(atts) != 1 || atts[0].FileID != "f-1" || atts[0].Kind != "screenshot" ||
		atts[0].CommentID != "c-2" {
		t.Errorf("attachments = %+v, want f-1 (screenshot) on c-2", atts)
	}
	// Nothing else is written: no new ticket, comment or turn row.
	if n := countCalls(fi.callLog(), "CreateImportTicket"); n != 0 {
		t.Errorf("CreateImportTicket calls = %d, want 0", n)
	}
	if n := len(fi.commentsSnapshot()); n != 2 {
		t.Errorf("comments = %d, want 2", n)
	}
	if n := len(fi.importTurns); n != 0 {
		t.Errorf("import turns = %d, want 0", n)
	}
}

// TestImportIncompleteAndContinued: an earlier run copied part of a
// session, then the person continued the chat on the ticket and the
// ticket path wrote a live turn row at the next position. The copy can
// no longer place the remaining messages, so it fails without writing
// anything, and the report carries the ticket's copied-row count.
func TestImportIncompleteAndContinued(t *testing.T) {
	fi := newFakeImports(t)
	fi.seedSession(ImportSession{ID: "s-1", UserID: "u-1", Title: "old chat", CreatedAt: "2024-01-01T00:00:00Z"},
		ImportMessage{ID: "m-1", SessionID: "s-1", Seq: 1, Role: "user", Status: "done", Content: "one", CreatedAt: "2024-01-01T00:00:00Z"},
		ImportMessage{ID: "m-2", SessionID: "s-1", Seq: 2, Role: "assistant", Status: "done", Content: "two", CreatedAt: "2024-01-01T00:00:01Z"},
		ImportMessage{ID: "m-3", SessionID: "s-1", Seq: 3, Role: "user", Status: "done", Content: "three", CreatedAt: "2024-01-01T00:00:02Z"},
	)
	// An earlier run copied message 1 before stopping part-way; the
	// person then continued the chat.
	fi.plantTicket("s-1", "tk-x", "pg-1",
		fakeTurn{ID: "tr-old", TicketID: "tk-x", Turn: 1, Role: "user", Status: "done", SourceCreatedAt: "2024-01-01T00:00:00Z"},
		fakeTurn{ID: "tr-live", TicketID: "tk-x", Turn: 2, Role: "user", Status: "done"},
	)
	srv, _ := newImportServer(t, fi)
	reply := runImport(t, srv)
	if reply.Copied != 0 || reply.Skipped != 0 || len(reply.Failed) != 1 {
		t.Fatalf("reply = %+v, want the session failed", reply)
	}
	if f := reply.Failed[0]; f.SessionID != "s-1" || f.Messages != 3 || f.Copied != 1 {
		t.Errorf("failure = %+v, want {s-1, 3 messages, 1 copied}", f)
	}
	if n := len(fi.importTurns); n != 0 {
		t.Errorf("import turns = %d, want 0: nothing written", n)
	}
	if n := len(fi.commentsSnapshot()); n != 0 {
		t.Errorf("comments = %d, want 0: nothing written", n)
	}
}

// TestImportReusesCommentWithoutTurn: an earlier run wrote a message's
// comment and stopped before its turn row. The next run gives that
// comment its turn row instead of writing the comment a second time.
func TestImportReusesCommentWithoutTurn(t *testing.T) {
	fi := newFakeImports(t)
	fi.seedSession(ImportSession{ID: "s-1", UserID: "u-1", Title: "old chat", CreatedAt: "2024-01-01T00:00:00Z"},
		ImportMessage{ID: "m-1", SessionID: "s-1", Seq: 1, Role: "user", Status: "done", Content: "one", CreatedAt: "2024-01-01T00:00:00Z"},
		ImportMessage{ID: "m-2", SessionID: "s-1", Seq: 2, Role: "assistant", Status: "done", Content: "two", CreatedAt: "2024-01-01T00:00:01Z"},
	)
	// An earlier run created the ticket and wrote message 1's comment
	// but died before its turn row: the ticket exists, no copied turn
	// row, and the thread holds one comment without a turn row.
	fi.plantTicket("s-1", "tk-x", "pg-1")
	fi.mu.Lock()
	fi.comments = append(fi.comments, fakeComment{ID: "c-orphan", TicketID: "tk-x", AuthorID: "u-1", Body: "one", InsertBody: "one"})
	fi.mu.Unlock()

	srv, _ := newImportServer(t, fi)
	if reply := runImport(t, srv); reply.Copied != 1 || reply.Skipped != 0 || len(reply.Failed) != 0 {
		t.Fatalf("reply = %+v", reply)
	}
	// The orphan comment got its turn row; message 2's comment is new.
	// Two comments in all, not three.
	comments := fi.commentsSnapshot()
	if len(comments) != 2 {
		t.Fatalf("comments = %d, want 2: the orphan is reused, not rewritten", len(comments))
	}
	if comments[0].ID != "c-orphan" || comments[0].Body != "one" {
		t.Errorf("first comment = %+v, want the orphan", comments[0])
	}
	if len(fi.importTurns) != 2 {
		t.Fatalf("import turns = %d, want 2", len(fi.importTurns))
	}
	if fi.importTurns[0].Turn != 1 || fi.importTurns[0].CommentID != "c-orphan" {
		t.Errorf("first turn = %+v, want turn 1 on the orphan comment", fi.importTurns[0])
	}
	if fi.importTurns[1].Turn != 2 || fi.importTurns[1].CommentID != comments[1].ID {
		t.Errorf("second turn = %+v, want turn 2 on the new comment", fi.importTurns[1])
	}
}

// TestImportSerializedPerPerson: two imports for one person run one
// after the other inside the plugin process — the second waits for the
// first to finish and then sees the copy it made — while an import for
// another person runs while the first is still held.
func TestImportSerializedPerPerson(t *testing.T) {
	fi := newFakeImports(t)
	fi.holdNext = true
	fi.holdEntered = make(chan struct{})
	fi.holdRelease = make(chan struct{})
	fi.seedSession(ImportSession{ID: "s-1", UserID: "u-1", Title: "old chat", CreatedAt: "2024-01-01T00:00:00Z"},
		ImportMessage{ID: "m-1", SessionID: "s-1", Seq: 1, Role: "user", Status: "done", Content: "hello", CreatedAt: "2024-01-01T00:00:00Z"},
	)
	fi.seedSession(ImportSession{ID: "s-2", UserID: "u-2", Title: "other chat", CreatedAt: "2024-01-02T00:00:00Z"},
		ImportMessage{ID: "m-2", SessionID: "s-2", Seq: 1, Role: "user", Status: "done", Content: "hi", CreatedAt: "2024-01-02T00:00:00Z"},
	)
	srv, _ := newImportServer(t, fi)

	// Run A: u-1's import, held inside the copy with the person's
	// import lock taken.
	doneA := make(chan importReply, 1)
	go func() {
		out, err := srv.conversationsImport(importCtx(), []byte(`{}`))
		if err != nil {
			t.Errorf("import A: %v", err)
			return
		}
		var r importReply
		if err := json.Unmarshal(out, &r); err != nil {
			t.Errorf("import A reply: %v", err)
			return
		}
		doneA <- r
	}()
	<-fi.holdEntered

	// Run B: the same person. It waits on the person's lock, not on
	// the copy: the one-shot hold is spent, so once it gets the lock it
	// reads and copies freely.
	doneB := make(chan importReply, 1)
	go func() {
		out, err := srv.conversationsImport(importCtx(), []byte(`{}`))
		if err != nil {
			t.Errorf("import B: %v", err)
			return
		}
		var r importReply
		if err := json.Unmarshal(out, &r); err != nil {
			t.Errorf("import B reply: %v", err)
			return
		}
		doneB <- r
	}()

	// While A holds the copy, B has not read u-1's sessions: it waits
	// on the lock.
	time.Sleep(100 * time.Millisecond)
	u1Reads := 0
	for _, c := range fi.callLog() {
		if c.Method == "ListUserSessions" && c.Detail == "u-1" {
			u1Reads++
		}
	}
	if u1Reads != 1 {
		t.Errorf("u-1 session reads while A holds the copy = %d, want 1: B is not waiting on the person's lock", u1Reads)
	}

	// Run C: another person runs while A is still held.
	doneC := make(chan importReply, 1)
	go func() {
		ctx := plugin.WithCallerToken(humanCtx("u-2", "bg-1", nil, nil), "caller-tok-2")
		out, err := srv.conversationsImport(ctx, []byte(`{}`))
		if err != nil {
			t.Errorf("import C: %v", err)
			return
		}
		var r importReply
		if err := json.Unmarshal(out, &r); err != nil {
			t.Errorf("import C reply: %v", err)
			return
		}
		doneC <- r
	}()
	select {
	case r := <-doneC:
		if r.Copied != 1 || r.Skipped != 0 || len(r.Failed) != 0 {
			t.Errorf("import C reply = %+v, want it to copy s-2 while A is held", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("another person's import waits on the held one")
	}

	// Release A; B then finishes on the copy A made.
	close(fi.holdRelease)
	select {
	case r := <-doneA:
		if r.Copied != 1 || r.Skipped != 0 || len(r.Failed) != 0 {
			t.Errorf("import A reply = %+v, want it to copy s-1", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("import A did not finish")
	}
	select {
	case r := <-doneB:
		if r.Copied != 0 || r.Skipped != 1 || len(r.Failed) != 0 {
			t.Errorf("import B reply = %+v, want skipped: A's copy is done", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("import B did not finish")
	}
	// One ticket per session, none twice: without the lock B would
	// have created a second ticket for s-1 beside A's.
	if n := countCalls(fi.callLog(), "CreateImportTicket"); n != 2 {
		t.Errorf("tickets created = %d, want 2: one per session, none twice", n)
	}
}
