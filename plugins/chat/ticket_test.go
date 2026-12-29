package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/omni/plugin"
)

// ---- the recording fake TicketStore -------------------------------------------------

// fakeCall is one TicketStore call with the key it carried: the caller
// token when the handler switched with plugin.AsCaller, the plugin's own
// API key otherwise. The fake's bearer client resolves it exactly the way
// the real store would.
type fakeCall struct {
	Method string
	Key    string
	Detail string
}

type fakeComment struct {
	ID       string
	TicketID string
	AuthorID string
	Body     string
	// InsertBody is the body the comment was inserted with; Body is
	// whatever the last terminal write left there.
	InsertBody string
}

type fakeTurn struct {
	ID        string
	CommentID string
	TicketID  string
	GroupID   string
	Turn      int
	Role      string
	Status    string
	Model     string
	Tier      string
	RequestID string
	// DraftBody is the streaming text; Thinking the reasoning.
	DraftBody     string
	Thinking      string
	ToolCallID    string
	ToolName      string
	ToolOutput    string
	ToolOutcome   string
	ToolCallsJSON string
	Error         string
	InputTokens   int
	CachedTokens  int
	OutputTokens  int
	CostCents     int
	FinishReason  string
	// SourceCreatedAt is the original message's time on an imported
	// turn row; "" on a row the ticket path wrote. The copy reads a row
	// as copied when it is set.
	SourceCreatedAt string
}

type fakeAtt struct {
	ID        string
	TicketID  string
	GroupID   string
	CommentID string
	FileID    string
	Kind      string
}

// fakeTickets is the in-memory TicketStore: it records every call with
// the bearer the context carried, and holds the ticket, its comments,
// the turn rows beside them, and the attachments.
type fakeTickets struct {
	mu     sync.Mutex
	bearer *plugin.Client

	tickets     map[string]*Ticket
	ticketState map[string]string // ticket id → current state name
	stateNames  map[string]string // WorkflowStates id → state name

	comments   []fakeComment // insert order; the insert log
	turns      []fakeTurn
	atts       []fakeAtt
	moves      []string            // "ticketID:from->to"
	bodyWrites map[string][]string // comment id → bodies written, in order
	modelSet   map[string]string   // ticket id → model
	summaries  map[string]string   // ticket id → notes

	createdTicket NewTicket
	pluginUser    string
	groupResponse string

	calls []fakeCall
}

func newFakeTickets(t *testing.T) *fakeTickets {
	t.Helper()
	client, err := plugin.NewClient(plugin.Credentials{
		Endpoint: "http://localhost:1/query", APIKey: "plugin-key",
	})
	if err != nil {
		t.Fatalf("fake bearer client: %v", err)
	}
	return &fakeTickets{
		bearer:        client,
		tickets:       map[string]*Ticket{},
		ticketState:   map[string]string{},
		stateNames:    map[string]string{},
		bodyWrites:    map[string][]string{},
		modelSet:      map[string]string{},
		pluginUser:    "plugin-user-1",
		groupResponse: "pg-1",
	}
}

// rec appends one call to the log; key is the bearer the context carries.
func (f *fakeTickets) rec(method string, ctx context.Context, detail string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, fakeCall{Method: method, Key: f.bearer.Bearer(ctx), Detail: detail})
}

func (f *fakeTickets) seedTicket(id, kind, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tickets[id] = &Ticket{ID: id, Kind: kind, GroupID: "bg-1", Title: "seed", StateID: "st-" + state}
	f.ticketState[id] = state
	f.stateNames["st-"+state] = state
}

// seedStreamingTurn plants an orphaned streaming row on a comment by
// the plugin's own user: the restart sweep's work list.
func (f *fakeTickets) seedStreamingTurn(ticketID, draft string) (string, string) {
	return f.seedStreamingTurnAs(ticketID, draft, f.pluginUser)
}

// seedStreamingTurnAs plants an orphaned streaming row on a comment by
// the given author.
func (f *fakeTickets) seedStreamingTurnAs(ticketID, draft, authorID string) (string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	commentID := fmt.Sprintf("c-%d", len(f.comments)+1)
	turnID := fmt.Sprintf("tr-%d", len(f.turns)+1)
	f.comments = append(f.comments, fakeComment{
		ID: commentID, TicketID: ticketID, AuthorID: authorID, Body: "",
	})
	f.turns = append(f.turns, fakeTurn{
		ID: turnID, CommentID: commentID, TicketID: ticketID, GroupID: "bg-1",
		Turn: 1, Role: "assistant", Status: "streaming", DraftBody: draft,
	})
	return commentID, turnID
}

func (f *fakeTickets) callLog() []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeCall(nil), f.calls...)
}

func (f *fakeTickets) commentsSnapshot() []fakeComment {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeComment(nil), f.comments...)
}

func (f *fakeTickets) turnsSnapshot() []fakeTurn {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeTurn(nil), f.turns...)
}

func (f *fakeTickets) attsSnapshot() []fakeAtt {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeAtt(nil), f.atts...)
}

func (f *fakeTickets) movesSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.moves...)
}

func (f *fakeTickets) bodyWritesFor(commentID string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.bodyWrites[commentID]...)
}

func (f *fakeTickets) stateOf(ticketID string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ticketState[ticketID]
}

func (f *fakeTickets) turnByID(id string) *fakeTurn {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, tr := range f.turns {
		if tr.ID == id {
			cp := tr
			return &cp
		}
	}
	return nil
}

func (f *fakeTickets) turnByComment(commentID string) *fakeTurn {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, tr := range f.turns {
		if tr.CommentID == commentID {
			cp := tr
			return &cp
		}
	}
	return nil
}

// ---- caller side ---------------------------------------------------------------------

func (f *fakeTickets) ReadTicket(ctx context.Context, ticketID string) (*Ticket, error) {
	f.rec("ReadTicket", ctx, ticketID)
	f.mu.Lock()
	defer f.mu.Unlock()
	tk, ok := f.tickets[ticketID]
	if !ok {
		return nil, nil
	}
	cp := *tk
	return &cp, nil
}

func (f *fakeTickets) EnsurePersonalGroup(ctx context.Context, groupID string) (string, error) {
	f.rec("EnsurePersonalGroup", ctx, groupID)
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.groupResponse, nil
}

func (f *fakeTickets) CreateTicket(ctx context.Context, t NewTicket) (string, error) {
	f.rec("CreateTicket", ctx, t.Title)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createdTicket = t
	id := fmt.Sprintf("t-%d", len(f.tickets)+1)
	f.tickets[id] = &Ticket{ID: id, Kind: "conversations", GroupID: t.GroupID, Title: t.Title, StateID: "st-idle"}
	f.ticketState[id] = "idle"
	f.stateNames["st-idle"] = "idle"
	return id, nil
}

func (f *fakeTickets) InsertPersonComment(ctx context.Context, ticketID, groupID, authorID, body string) (string, error) {
	f.rec("InsertPersonComment", ctx, authorID)
	f.mu.Lock()
	defer f.mu.Unlock()
	id := fmt.Sprintf("c-%d", len(f.comments)+1)
	f.comments = append(f.comments, fakeComment{ID: id, TicketID: ticketID, AuthorID: authorID, Body: body, InsertBody: body})
	return id, nil
}

func (f *fakeTickets) InsertTicketAttachment(ctx context.Context, ticketID, groupID, commentID, fileID, kind string) error {
	f.rec("InsertTicketAttachment", ctx, fileID)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.atts = append(f.atts, fakeAtt{
		ID: fmt.Sprintf("a-%d", len(f.atts)+1), TicketID: ticketID, GroupID: groupID,
		CommentID: commentID, FileID: fileID, Kind: kind,
	})
	return nil
}

// ---- plugin side ---------------------------------------------------------------------

func (f *fakeTickets) PluginUserID(ctx context.Context) (string, error) {
	f.rec("PluginUserID", ctx, "")
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pluginUser, nil
}

func (f *fakeTickets) TicketStateName(ctx context.Context, stateID string) (string, error) {
	f.rec("TicketStateName", ctx, stateID)
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stateNames[stateID], nil
}

func (f *fakeTickets) TicketKind(ctx context.Context, ticketID string) (string, error) {
	f.rec("TicketKind", ctx, ticketID)
	f.mu.Lock()
	defer f.mu.Unlock()
	if tk, ok := f.tickets[ticketID]; ok {
		return tk.Kind, nil
	}
	return "", nil
}

func (f *fakeTickets) ListThread(ctx context.Context, ticketID string) ([]ThreadItem, error) {
	f.rec("ListThread", ctx, ticketID)
	f.mu.Lock()
	defer f.mu.Unlock()
	turnByComment := map[string]fakeTurn{}
	for _, tr := range f.turns {
		if tr.TicketID == ticketID {
			turnByComment[tr.CommentID] = tr
		}
	}
	var items []ThreadItem
	base := time.Unix(1700000000, 0)
	for i, c := range f.comments {
		if c.TicketID != ticketID {
			continue
		}
		item := ThreadItem{
			CommentID: c.ID, Body: c.Body,
			CreatedAt: base.Add(time.Duration(i) * time.Millisecond),
		}
		if tr, ok := turnByComment[c.ID]; ok {
			item.TurnID, item.Turn, item.Role, item.Status = tr.ID, tr.Turn, tr.Role, tr.Status
			item.ToolCalls, item.ToolCallID = tr.ToolCallsJSON, tr.ToolCallID
			item.Model, item.FinishReason = tr.Model, tr.FinishReason
			item.InputTokens, item.CachedInputTokens, item.OutputTokens = tr.InputTokens, tr.CachedTokens, tr.OutputTokens
		}
		for _, a := range f.atts {
			if a.TicketID == ticketID && a.CommentID == c.ID {
				item.Attachments = append(item.Attachments, TicketAttachment{FileID: a.FileID, Kind: a.Kind})
			}
		}
		items = append(items, item)
	}
	return items, nil
}

func (f *fakeTickets) TurnState(ctx context.Context, ticketID string) (bool, int, error) {
	f.rec("TurnState", ctx, ticketID)
	f.mu.Lock()
	defer f.mu.Unlock()
	var hasStreaming bool
	maxTurn := 0
	for _, tr := range f.turns {
		if tr.TicketID != ticketID {
			continue
		}
		if tr.Status == "streaming" {
			hasStreaming = true
		}
		if tr.Turn > maxTurn {
			maxTurn = tr.Turn
		}
	}
	return hasStreaming, maxTurn, nil
}

func (f *fakeTickets) GetTurnByComment(ctx context.Context, commentID string) (*TurnRow, error) {
	f.rec("GetTurnByComment", ctx, commentID)
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, tr := range f.turns {
		if tr.CommentID == commentID {
			return &TurnRow{ID: tr.ID, TicketID: tr.TicketID, DraftBody: tr.DraftBody, Status: tr.Status}, nil
		}
	}
	return nil, nil
}

func (f *fakeTickets) StreamingTurns(ctx context.Context) ([]StreamingTurn, error) {
	f.rec("StreamingTurns", ctx, "")
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []StreamingTurn
	for _, tr := range f.turns {
		if tr.Status == "streaming" {
			author := ""
			for _, c := range f.comments {
				if c.ID == tr.CommentID {
					author = c.AuthorID
					break
				}
			}
			out = append(out, StreamingTurn{
				ID: tr.ID, CommentID: tr.CommentID, TicketID: tr.TicketID,
				GroupID: tr.GroupID, DraftBody: tr.DraftBody, AuthorID: author,
			})
		}
	}
	return out, nil
}

func (f *fakeTickets) InsertTurn(ctx context.Context, t NewTurn) (string, error) {
	f.rec("InsertTurn", ctx, fmt.Sprintf("%s:%s", t.Role, t.Status))
	f.mu.Lock()
	defer f.mu.Unlock()
	id := fmt.Sprintf("tr-%d", len(f.turns)+1)
	f.turns = append(f.turns, fakeTurn{
		ID: id, CommentID: t.CommentID, TicketID: t.TicketID, GroupID: t.GroupID,
		Turn: t.Turn, Role: t.Role, Status: t.Status, Model: t.Model, Tier: t.Tier,
		RequestID: t.RequestID, DraftBody: t.DraftBody,
		ToolCallID: t.ToolCallID, ToolName: t.ToolName, ToolOutput: t.ToolOutput,
		ToolOutcome: t.ToolOutcome,
	})
	return id, nil
}

func (f *fakeTickets) UpdateTurnDraft(ctx context.Context, turnID, draftBody, thinking string) error {
	f.rec("UpdateTurnDraft", ctx, turnID)
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.turns {
		if f.turns[i].ID == turnID {
			f.turns[i].DraftBody, f.turns[i].Thinking = draftBody, thinking
			return nil
		}
	}
	return nil
}

func (f *fakeTickets) FinishTurn(ctx context.Context, tf TurnFinish) error {
	f.rec("FinishTurn", ctx, tf.TurnID)
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.turns {
		if f.turns[i].ID == tf.TurnID {
			f.turns[i].Status, f.turns[i].DraftBody = "done", ""
			f.turns[i].ToolCallsJSON = tf.ToolCallsJSON
			f.turns[i].InputTokens, f.turns[i].CachedTokens, f.turns[i].OutputTokens = tf.InputTokens, tf.CachedInputTokens, tf.OutputTokens
			f.turns[i].CostCents, f.turns[i].FinishReason = tf.CostCents, tf.FinishReason
		}
	}
	for i := range f.comments {
		if f.comments[i].ID == tf.CommentID {
			f.comments[i].Body = tf.Body
		}
	}
	f.bodyWrites[tf.CommentID] = append(f.bodyWrites[tf.CommentID], tf.Body)
	return nil
}

func (f *fakeTickets) FailTurn(ctx context.Context, turnID, commentID, body, errMsg string) error {
	f.rec("FailTurn", ctx, turnID)
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.turns {
		if f.turns[i].ID == turnID {
			f.turns[i].Status, f.turns[i].DraftBody, f.turns[i].Error = "error", "", errMsg
		}
	}
	for i := range f.comments {
		if f.comments[i].ID == commentID {
			f.comments[i].Body = body
		}
	}
	f.bodyWrites[commentID] = append(f.bodyWrites[commentID], body)
	return nil
}

func (f *fakeTickets) StopTurn(ctx context.Context, turnID, commentID, body string) error {
	f.rec("StopTurn", ctx, turnID)
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.turns {
		if f.turns[i].ID == turnID {
			f.turns[i].Status, f.turns[i].DraftBody = "stopped", ""
		}
	}
	for i := range f.comments {
		if f.comments[i].ID == commentID {
			f.comments[i].Body = body
		}
	}
	f.bodyWrites[commentID] = append(f.bodyWrites[commentID], body)
	return nil
}

func (f *fakeTickets) MoveTicketState(ctx context.Context, ticketID, kind, toState string) error {
	f.rec("MoveTicketState", ctx, fmt.Sprintf("%s->%s", ticketID, toState))
	f.mu.Lock()
	defer f.mu.Unlock()
	f.moves = append(f.moves, fmt.Sprintf("%s:%s->%s", ticketID, f.ticketState[ticketID], toState))
	f.ticketState[ticketID] = toState
	return nil
}

func (f *fakeTickets) TicketSummary(_ context.Context, ticketID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.summaries[ticketID], nil
}

func (f *fakeTickets) SetTicketSummary(_ context.Context, ticketID, notes string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.summaries == nil {
		f.summaries = map[string]string{}
	}
	f.summaries[ticketID] = notes
	return nil
}

func (f *fakeTickets) SetTicketModel(ctx context.Context, ticketID, model string) error {
	f.rec("SetTicketModel", ctx, ticketID)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.modelSet[ticketID] = model
	return nil
}

// waitCond polls until cond holds, so a test can wait for a worker's
// terminal state without racing it.
func waitCond(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ---- tests ----------------------------------------------------------------------------

func TestTicketRestartSweep(t *testing.T) {
	ft := newFakeTickets(t)
	ft.seedTicket("tk-1", "conversations", "running")
	ft.seedTicket("tk-2", "requirements", "running")
	c1, t1 := ft.seedStreamingTurn("tk-1", "half text")
	c2, t2 := ft.seedStreamingTurn("tk-2", "other draft")

	srv := newTestServer(newFakeStore(), &fakeProvider{}, testConfig())
	srv.tickets = ft

	srv.interruptTicketTurns(context.Background())

	for _, tc := range []struct{ comment, turn, draft string }{
		{c1, t1, "half text"},
		{c2, t2, "other draft"},
	} {
		turn := ft.turnByID(tc.turn)
		if turn == nil || turn.Status != "error" || turn.Error != "interrupted by restart" || turn.DraftBody != "" {
			t.Errorf("turn %s = %+v, want error/interrupted by restart/cleared draft", tc.turn, turn)
		}
		if got := ft.bodyWritesFor(tc.comment); len(got) != 1 || got[0] != tc.draft {
			t.Errorf("comment %s body writes = %q, want one %q", tc.comment, got, tc.draft)
		}
	}
	// Only the Conversations ticket crosses End turn back to idle.
	if got, want := ft.movesSnapshot(), []string{"tk-1:running->idle"}; !reflect.DeepEqual(got, want) {
		t.Errorf("moves = %q, want %q", got, want)
	}
	for _, c := range ft.callLog() {
		if c.Key != "plugin-key" {
			t.Errorf("%s ran under %q, want the plugin key", c.Method, c.Key)
		}
	}
}

func TestTicketRestartSweepLeavesOtherAuthors(t *testing.T) {
	ft := newFakeTickets(t)
	ft.seedTicket("tk-1", "conversations", "running")
	ft.seedTicket("tk-2", "conversations", "running")
	// One streaming row on a comment by the plugin's own user, one on a
	// comment by another user.
	c1, t1 := ft.seedStreamingTurn("tk-1", "mine")
	c2, t2 := ft.seedStreamingTurnAs("tk-2", "theirs", "u-9")

	srv := newTestServer(newFakeStore(), &fakeProvider{}, testConfig())
	srv.tickets = ft

	srv.interruptTicketTurns(context.Background())

	// The plugin's own row ends error; its ticket moves back to idle.
	turn1 := ft.turnByID(t1)
	if turn1 == nil || turn1.Status != "error" || turn1.Error != ticketInterruptedByRestart || turn1.DraftBody != "" {
		t.Errorf("turn %s = %+v, want error/interrupted by restart/cleared draft", t1, turn1)
	}
	if got := ft.bodyWritesFor(c1); len(got) != 1 || got[0] != "mine" {
		t.Errorf("comment %s body writes = %q, want one %q", c1, got, "mine")
	}
	// The other author's row is left as it is: no terminal write, the
	// draft stands, and its ticket is not moved.
	turn2 := ft.turnByID(t2)
	if turn2 == nil || turn2.Status != "streaming" || turn2.DraftBody != "theirs" {
		t.Errorf("turn %s = %+v, want untouched streaming", t2, turn2)
	}
	if got := ft.bodyWritesFor(c2); len(got) != 0 {
		t.Errorf("comment %s body writes = %q, want none", c2, got)
	}
	if got, want := ft.movesSnapshot(), []string{"tk-1:running->idle"}; !reflect.DeepEqual(got, want) {
		t.Errorf("moves = %q, want only the plugin's own ticket", got)
	}
	for _, c := range ft.callLog() {
		if c.Key != "plugin-key" {
			t.Errorf("%s ran under %q, want the plugin key", c.Method, c.Key)
		}
	}
}

// The column of the calls is JSON: the server answers with an array, or null.
func TestListThreadReadsToolCalls(t *testing.T) {
	s := newGraphQLTicketStore(func(_ context.Context, query string, _ map[string]any, into any) error {
		answer := `{}`
		switch {
		case strings.Contains(query, "ticketComments("):
			answer = `{"ticketComments":[{"id":"c1","createdAt":"2026-01-01T00:00:00Z"},{"id":"c2","createdAt":"2026-01-01T00:00:01Z"}]}`
		case strings.Contains(query, "ticketCommentTurns("):
			answer = `{"ticketCommentTurns":[{"id":"t1","commentId":"c1","turn":1,"role":"user","toolCalls":null},
				{"id":"t2","commentId":"c2","turn":2,"role":"assistant","toolCalls":[{"id":"call-1"}]}]}`
		}
		return json.Unmarshal([]byte(answer), into)
	})
	items, err := s.ListThread(t.Context(), "ticket")
	if err != nil || len(items) != 2 {
		t.Fatalf("%+v, %v", items, err)
	}
	if items[0].ToolCalls != "" || items[1].ToolCalls != `[{"id":"call-1"}]` {
		t.Errorf("calls %q and %q", items[0].ToolCalls, items[1].ToolCalls)
	}
}

func TestConversationCreate(t *testing.T) {
	ft := newFakeTickets(t)
	srv := newTestServer(newFakeStore(), &fakeProvider{}, testConfig())
	srv.tickets = ft

	ctx := plugin.WithCallerToken(humanCtx("u-1", "bg-1", nil, nil), "caller-tok")
	out, err := srv.conversationCreate(ctx, []byte(`{"model":"cfg-model"}`))
	if err != nil {
		t.Fatalf("conversationCreate: %v", err)
	}
	var resp struct {
		TicketID string `json:"ticket_id"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatal(err)
	}
	if resp.TicketID != "t-1" {
		t.Fatalf("ticket_id = %q, want t-1", resp.TicketID)
	}

	log := ft.callLog()
	if len(log) != 2 {
		t.Fatalf("calls = %+v, want EnsurePersonalGroup then CreateTicket", log)
	}
	if log[0].Method != "EnsurePersonalGroup" || log[0].Key != "caller-tok" || log[0].Detail != "" {
		t.Errorf("first call = %+v, want the personal group under the caller token", log[0])
	}
	if log[1].Method != "CreateTicket" || log[1].Key != "caller-tok" {
		t.Errorf("second call = %+v, want CreateTicket under the caller token", log[1])
	}
	if ft.createdTicket.GroupID != "pg-1" || ft.createdTicket.Title != "New chat" || ft.createdTicket.Model != "cfg-model" {
		t.Errorf("created ticket = %+v", ft.createdTicket)
	}

	// A group_id names the personal group.
	ft2 := newFakeTickets(t)
	srv.tickets = ft2
	if _, err := srv.conversationCreate(ctx, []byte(`{"group_id":"g-2"}`)); err != nil {
		t.Fatalf("conversationCreate with group_id: %v", err)
	}
	if log := ft2.callLog(); len(log) != 2 || log[0].Detail != "g-2" {
		t.Errorf("group_id not passed through: %+v", log)
	}

	// No caller token: NOT_ALLOWED, and nothing is written.
	ft3 := newFakeTickets(t)
	srv.tickets = ft3
	if _, err := srv.conversationCreate(humanCtx("u-1", "bg-1", nil, nil), []byte(`{}`)); codedCode(err) != plugin.CodeNotAllowed {
		t.Fatalf("err = %v, want not_allowed", err)
	}
	if n := len(ft3.callLog()); n != 0 {
		t.Errorf("calls without a caller token: %+v", ft3.callLog())
	}

	// A non-human caller is refused as caller() does.
	pluginCtx := plugin.WithIdentity(context.Background(), plugin.Identity{Kind: "plugin", UserID: "p-1"})
	if _, err := srv.conversationCreate(plugin.WithCallerToken(pluginCtx, "caller-tok"), []byte(`{}`)); codedCode(err) != plugin.CodeNotAllowed {
		t.Fatalf("non-human err = %v, want not_allowed", err)
	}
}

func TestChatUserRoleGrants(t *testing.T) {
	raw, err := os.ReadFile("roles.txt")
	if err != nil {
		t.Fatal(err)
	}
	roles, err := plugin.ParseRoles(raw)
	if err != nil {
		t.Fatal(err)
	}
	var grants []plugin.Grant
	for _, r := range roles {
		if r.Name == "chat_user" {
			grants = r.Grants
		}
	}
	if grants == nil {
		t.Fatal("roles.txt has no [chat_user] section")
	}
	has := func(action, resource string) bool {
		for _, g := range grants {
			if g.Action == action && g.Resource == resource {
				return true
			}
		}
		return false
	}
	want := [][2]string{
		{"invoke", "handler:chat.conversation.create"},
		{"read", "tickets"}, {"read", "workflowstates"},
		{"read", "conversations"}, {"write", "conversations"}, {"subscribe", "conversations"},
		{"transition", "conversations"},
		{"read", "ticketcomments"}, {"write", "ticketcomments"}, {"subscribe", "ticketcomments"},
		{"read", "ticketcommentturns"}, {"subscribe", "ticketcommentturns"},
		{"read", "ticketattachments"}, {"write", "ticketattachments"}, {"subscribe", "ticketattachments"},
	}
	for _, w := range want {
		if !has(w[0], w[1]) {
			t.Errorf("[chat_user] lacks %s %s", w[0], w[1])
		}
	}
	if has("write", "ticketcommentturns") {
		t.Errorf("[chat_user] must not hold write ticketcommentturns")
	}
}
