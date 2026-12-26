package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/omni-plugin-chat/internal/provider"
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
			f.turns[i].InputTokens, f.turns[i].OutputTokens = tf.InputTokens, tf.OutputTokens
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

func TestTicketTurnWritesCommentsAndTurns(t *testing.T) {
	ft := newFakeTickets(t)
	ft.seedTicket("tk-1", "conversations", "idle")
	prov := &fakeProvider{
		script: [][2]string{{"Hi", ""}, {"Hi there", ""}},
		gap:    400 * time.Millisecond,
		result: provider.Result{Content: "Hi there!", InputTokens: 10, OutputTokens: 5, FinishReason: "stop"},
	}
	srv := newTestServer(newFakeStore(), prov, testConfig())
	srv.tickets = ft
	pub := &fakePublisher{}
	srv.publish = pub.publish

	ctx := plugin.WithCallerToken(humanCtx("u-1", "bg-1", nil, nil), "caller-tok")
	out, err := srv.turnStart(ctx, []byte(`{"ticket_id":"tk-1","content":"hello","attachments":[{"file_id":"f-1","name":"a.png","mime":"image/png"}]}`))
	if err != nil {
		t.Fatalf("turnStart: %v", err)
	}
	var resp struct {
		MessageID string `json:"message_id"`
		TicketID  string `json:"ticket_id"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatal(err)
	}
	if resp.MessageID == "" || resp.TicketID != "tk-1" {
		t.Fatalf("response = %s", out)
	}

	// Two streamed chunks and the terminal envelope, on chat.<ticket_id>.
	waitPublished(t, pub, 3)
	waitCond(t, "ticket back to idle", func() bool { return ft.stateOf("tk-1") == "idle" })

	chunks := pub.chunks()
	if len(chunks) != 2 {
		t.Fatalf("chunks = %d, want 2", len(chunks))
	}
	wantDeltas := []string{"Hi", " there"}
	for i, ev := range chunks {
		if ev.channel != "chat.tk-1" || ev.recipient != "u-1" {
			t.Errorf("chunk %d: channel %q recipient %q, want chat.tk-1 to u-1", i, ev.channel, ev.recipient)
		}
		if ev.env.StreamID != resp.MessageID {
			t.Errorf("chunk %d stream_id %q, want %q", i, ev.env.StreamID, resp.MessageID)
		}
		if ev.env.Delta != wantDeltas[i] {
			t.Errorf("chunk %d delta %q, want %q", i, ev.env.Delta, wantDeltas[i])
		}
	}
	term := pub.terminals()
	if len(term) != 1 || !term[0].env.Done || term[0].env.StreamID != resp.MessageID {
		t.Fatalf("terminal = %+v", term)
	}

	// The person's comment as the caller; the reply comment empty-bodied
	// under the plugin's user.
	comments := ft.commentsSnapshot()
	if len(comments) != 2 {
		t.Fatalf("comments = %d, want 2", len(comments))
	}
	person, reply := comments[0], comments[1]
	if person.AuthorID != "u-1" || person.InsertBody != "hello" || person.Body != "hello" {
		t.Errorf("person comment = %+v", person)
	}
	if reply.AuthorID != ft.pluginUser || reply.InsertBody != "" {
		t.Errorf("reply comment = %+v, want inserted empty-bodied", reply)
	}

	// Two turn rows: the person's user row done, the reply's assistant row
	// streaming then done with the seat and request named.
	turns := ft.turnsSnapshot()
	if len(turns) != 2 {
		t.Fatalf("turn rows = %d, want 2", len(turns))
	}
	if turns[0].Role != "user" || turns[0].Status != "done" || turns[0].CommentID != person.ID || turns[0].Turn != 1 {
		t.Errorf("user turn = %+v", turns[0])
	}
	assistant := turns[1]
	if assistant.Role != "assistant" || assistant.Status != "done" || assistant.CommentID != reply.ID || assistant.Turn != 2 {
		t.Errorf("assistant turn = %+v", assistant)
	}
	if assistant.Model != "cfg-model" || assistant.RequestID == "" || assistant.DraftBody != "" {
		t.Errorf("assistant turn seat/draft = %+v", assistant)
	}
	if assistant.FinishReason != "stop" {
		t.Errorf("finish reason = %q, want stop", assistant.FinishReason)
	}

	// The attachment names the person's comment and is a screenshot.
	atts := ft.attsSnapshot()
	if len(atts) != 1 || atts[0].CommentID != person.ID || atts[0].FileID != "f-1" || atts[0].Kind != "screenshot" {
		t.Fatalf("attachments = %+v", atts)
	}

	// The reply comment's body is written exactly once; the person's never.
	if got := ft.bodyWritesFor(reply.ID); len(got) != 1 || got[0] != "Hi there!" {
		t.Errorf("reply body writes = %q, want one %q", got, "Hi there!")
	}
	if got := ft.bodyWritesFor(person.ID); len(got) != 0 {
		t.Errorf("person body writes = %q, want none", got)
	}

	// idle -> running -> idle through the typed mutation, model recorded.
	if got, want := ft.movesSnapshot(), []string{"tk-1:idle->running", "tk-1:running->idle"}; !reflect.DeepEqual(got, want) {
		t.Errorf("moves = %q, want %q", got, want)
	}
	if ft.modelSet["tk-1"] != "cfg-model" {
		t.Errorf("model set = %q, want cfg-model", ft.modelSet["tk-1"])
	}
	if prov.lastSession != "tk-1" {
		t.Errorf("provider session = %q, want tk-1", prov.lastSession)
	}
}

// TestTicketTurnProviderError covers the worker's error terminal path:
// a failed provider still writes the body once from the text so far,
// ends the row error, publishes the terminal envelope, and moves a
// Conversations ticket running -> idle — no path leaves the ticket
// stranded in running or the client without a done envelope.
func TestTicketTurnProviderError(t *testing.T) {
	ft := newFakeTickets(t)
	ft.seedTicket("tk-1", "conversations", "idle")
	prov := &fakeProvider{
		script: [][2]string{{"partial answer", ""}},
		err:    errors.New("provider exploded"),
	}
	srv := newTestServer(newFakeStore(), prov, testConfig())
	srv.tickets = ft
	pub := &fakePublisher{}
	srv.publish = pub.publish

	ctx := plugin.WithCallerToken(humanCtx("u-1", "bg-1", nil, nil), "caller-tok")
	out, err := srv.turnStart(ctx, []byte(`{"ticket_id":"tk-1","content":"hello"}`))
	if err != nil {
		t.Fatalf("turnStart: %v", err)
	}
	var resp struct {
		MessageID string `json:"message_id"`
		TicketID  string `json:"ticket_id"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatal(err)
	}

	// One streamed chunk and the terminal envelope on chat.<ticket_id>.
	waitPublished(t, pub, 2)
	waitCond(t, "ticket back to idle", func() bool { return ft.stateOf("tk-1") == "idle" })

	chunks := pub.chunks()
	if len(chunks) != 1 {
		t.Fatalf("chunks = %d, want 1", len(chunks))
	}
	if chunks[0].channel != "chat.tk-1" || chunks[0].recipient != "u-1" {
		t.Errorf("chunk channel %q recipient %q, want chat.tk-1 to u-1", chunks[0].channel, chunks[0].recipient)
	}
	if chunks[0].env.StreamID != resp.MessageID || chunks[0].env.Delta != "partial answer" {
		t.Errorf("chunk = %+v, want stream %q delta %q", chunks[0].env, resp.MessageID, "partial answer")
	}
	term := pub.terminals()
	if len(term) != 1 || !term[0].env.Done || term[0].env.StreamID != resp.MessageID {
		t.Fatalf("terminal = %+v", term)
	}

	// The reply turn row ends error with the provider's message, the
	// draft cleared, and the comment's body is the text so far —
	// written exactly once.
	turn := ft.turnByComment(resp.MessageID)
	if turn == nil {
		t.Fatal("no reply turn row")
	}
	if turn.Status != "error" || turn.Error != "provider exploded" || turn.DraftBody != "" {
		t.Errorf("reply turn = %+v, want error %q with the draft cleared", turn, "provider exploded")
	}
	if got := ft.bodyWritesFor(resp.MessageID); len(got) != 1 || got[0] != "partial answer" {
		t.Errorf("reply body writes = %q, want one %q", got, "partial answer")
	}

	// idle -> running -> idle: the failed turn still ends the ticket.
	if got, want := ft.movesSnapshot(), []string{"tk-1:idle->running", "tk-1:running->idle"}; !reflect.DeepEqual(got, want) {
		t.Errorf("moves = %q, want %q", got, want)
	}
	if prov.lastSession != "tk-1" {
		t.Errorf("provider session = %q, want tk-1", prov.lastSession)
	}
}

func TestTicketTurnRefusedWhenUnreadable(t *testing.T) {
	ft := newFakeTickets(t)
	srv := newTestServer(newFakeStore(), &fakeProvider{}, testConfig())
	srv.tickets = ft

	ctx := plugin.WithCallerToken(humanCtx("u-1", "bg-1", nil, nil), "caller-tok")
	_, err := srv.turnStart(ctx, []byte(`{"ticket_id":"tk-gone","content":"hi"}`))
	if codedCode(err) != plugin.CodeNotAllowed {
		t.Fatalf("err = %v (code %q), want not_allowed", err, codedCode(err))
	}
	// The read happened, and under the caller's token.
	log := ft.callLog()
	if len(log) != 1 || log[0].Method != "ReadTicket" || log[0].Key != "caller-tok" || log[0].Detail != "tk-gone" {
		t.Fatalf("calls = %+v, want one ReadTicket under the caller token", log)
	}
	// Nothing was written: no comment, no turn row, no move.
	if n := len(ft.commentsSnapshot()) + len(ft.turnsSnapshot()) + len(ft.movesSnapshot()); n != 0 {
		t.Fatalf("writes on refusal: %d rows", n)
	}
}

func TestTicketTurnRowsWrittenAsPlugin(t *testing.T) {
	ft := newFakeTickets(t)
	ft.seedTicket("tk-1", "conversations", "idle")
	prov := &fakeProvider{result: provider.Result{Content: "ok"}}
	srv := newTestServer(newFakeStore(), prov, testConfig())
	srv.tickets = ft
	pub := &fakePublisher{}
	srv.publish = pub.publish

	ctx := plugin.WithCallerToken(humanCtx("u-1", "bg-1", nil, nil), "caller-tok")
	out, err := srv.turnStart(ctx, []byte(`{"ticket_id":"tk-1","content":"hi"}`))
	if err != nil {
		t.Fatalf("turnStart: %v", err)
	}
	var resp struct {
		MessageID string `json:"message_id"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatal(err)
	}
	waitPublished(t, pub, 1)
	waitCond(t, "ticket back to idle", func() bool { return ft.stateOf("tk-1") == "idle" })

	pluginSide := map[string]bool{
		"PluginUserID": true, "TicketStateName": true, "TicketKind": true,
		"ListThread": true, "TurnState": true, "GetTurnByComment": true,
		"StreamingTurns": true, "InsertTurn": true, "UpdateTurnDraft": true,
		"FinishTurn": true, "FailTurn": true, "StopTurn": true,
		"MoveTicketState": true, "SetTicketModel": true,
	}
	callerSide := map[string]bool{
		"ReadTicket": true, "EnsurePersonalGroup": true, "CreateTicket": true,
		"InsertTicketAttachment": true,
	}
	var sawCaller, sawPluginReply bool
	for _, c := range ft.callLog() {
		switch {
		case pluginSide[c.Method]:
			if c.Key != "plugin-key" {
				t.Errorf("%s ran under %q, want the plugin key", c.Method, c.Key)
			}
		case c.Method == "InsertPersonComment":
			switch c.Detail {
			case "u-1":
				if c.Key != "caller-tok" {
					t.Errorf("person comment insert ran under %q, want the caller token", c.Key)
				}
				sawCaller = true
			case ft.pluginUser:
				if c.Key != "plugin-key" {
					t.Errorf("reply comment insert ran under %q, want the plugin key", c.Key)
				}
				sawPluginReply = true
			default:
				t.Errorf("comment insert by unknown author %q", c.Detail)
			}
		case callerSide[c.Method]:
			if c.Key != "caller-tok" {
				t.Errorf("%s ran under %q, want the caller token", c.Method, c.Key)
			}
			sawCaller = true
		default:
			t.Errorf("unclassified call %s", c.Method)
		}
	}
	if !sawCaller || !sawPluginReply {
		t.Fatalf("call log missed a side: caller=%v pluginReply=%v log=%+v", sawCaller, sawPluginReply, ft.callLog())
	}
}

func TestTicketTurnStop(t *testing.T) {
	ft := newFakeTickets(t)
	ft.seedTicket("tk-1", "conversations", "idle")
	rel := make(chan struct{})
	prov := &fakeProvider{
		script:  [][2]string{{"partial text", ""}},
		release: rel,
	}
	srv := newTestServer(newFakeStore(), prov, testConfig())
	srv.tickets = ft
	pub := &fakePublisher{}
	srv.publish = pub.publish

	ctx := plugin.WithCallerToken(humanCtx("u-1", "bg-1", nil, nil), "caller-tok")
	out, err := srv.turnStart(ctx, []byte(`{"ticket_id":"tk-1","content":"hi"}`))
	if err != nil {
		t.Fatalf("turnStart: %v", err)
	}
	var resp struct {
		MessageID string `json:"message_id"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatal(err)
	}
	replyID := resp.MessageID

	// The first draft chunk has landed; the worker now blocks on release.
	waitPublished(t, pub, 1)

	if _, err := srv.turnStop(ctx, []byte(`{"message_id":"`+replyID+`","ticket_id":"tk-1"}`)); err != nil {
		t.Fatalf("turnStop: %v", err)
	}
	close(rel) // the cancelled worker wakes and must write nothing

	waitCond(t, "stop write to land", func() bool { return len(ft.bodyWritesFor(replyID)) == 1 })

	// The body is the last draft, written once; the row is stopped with
	// the draft cleared.
	if got := ft.bodyWritesFor(replyID); got[0] != "partial text" {
		t.Errorf("stop body = %q, want the last draft", got[0])
	}
	turn := ft.turnByComment(replyID)
	if turn == nil || turn.Status != "stopped" || turn.DraftBody != "" {
		t.Fatalf("stopped turn = %+v", turn)
	}
	if got, want := ft.movesSnapshot(), []string{"tk-1:idle->running", "tk-1:running->idle"}; !reflect.DeepEqual(got, want) {
		t.Errorf("moves = %q, want %q", got, want)
	}
	// The worker woke on either release or cancel and, having lost the
	// cancel-map entry, wrote nothing: the single body write above is
	// stop's, not a late terminal write.
	// Stop ran under the plugin key; the ticket read under the caller's.
	for _, c := range ft.callLog() {
		switch c.Method {
		case "ReadTicket":
			if c.Key != "caller-tok" {
				t.Errorf("ReadTicket ran under %q, want the caller token", c.Key)
			}
		case "StopTurn", "GetTurnByComment", "MoveTicketState":
			if c.Key != "plugin-key" {
				t.Errorf("%s ran under %q, want the plugin key", c.Method, c.Key)
			}
		}
	}
}

func TestTicketTurnStopRefusesOtherTicket(t *testing.T) {
	ft := newFakeTickets(t)
	ft.seedTicket("tk-a", "conversations", "idle")
	ft.seedTicket("tk-b", "conversations", "idle")
	rel := make(chan struct{})
	prov := &fakeProvider{
		script:  [][2]string{{"half text", ""}},
		release: rel,
		result:  provider.Result{Content: "full text", FinishReason: "stop"},
	}
	srv := newTestServer(newFakeStore(), prov, testConfig())
	srv.tickets = ft
	pub := &fakePublisher{}
	srv.publish = pub.publish

	ctx := plugin.WithCallerToken(humanCtx("u-1", "bg-1", nil, nil), "caller-tok")
	out, err := srv.turnStart(ctx, []byte(`{"ticket_id":"tk-b","content":"hi"}`))
	if err != nil {
		t.Fatalf("turnStart: %v", err)
	}
	var resp struct {
		MessageID string `json:"message_id"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatal(err)
	}
	replyID := resp.MessageID
	// The first draft chunk has landed; the worker now blocks on release.
	waitPublished(t, pub, 1)

	// chat.turn.stop names ticket A and B's message id: NOT_ALLOWED,
	// and nothing is written or moved.
	_, err = srv.turnStop(ctx, []byte(`{"message_id":"`+replyID+`","ticket_id":"tk-a"}`))
	if codedCode(err) != plugin.CodeNotAllowed {
		t.Fatalf("err = %v, want not_allowed", err)
	}
	if got := ft.bodyWritesFor(replyID); len(got) != 0 {
		t.Errorf("body writes = %q, want none", got)
	}
	if got, want := ft.movesSnapshot(), []string{"tk-b:idle->running"}; !reflect.DeepEqual(got, want) {
		t.Errorf("moves = %q, want only turnStart's move", got)
	}

	// B's turn keeps running: the cancel entry was left alone, so the
	// worker still owns the terminal write.
	close(rel)
	waitCond(t, "worker terminal write", func() bool { return len(ft.bodyWritesFor(replyID)) == 1 })
	if got := ft.bodyWritesFor(replyID); got[0] != "full text" {
		t.Errorf("worker body = %q, want the provider's final content", got[0])
	}
	turn := ft.turnByComment(replyID)
	if turn == nil || turn.Status != "done" || turn.DraftBody != "" {
		t.Fatalf("turn = %+v, want done with the draft cleared", turn)
	}
	if got, want := ft.movesSnapshot(), []string{"tk-b:idle->running", "tk-b:running->idle"}; !reflect.DeepEqual(got, want) {
		t.Errorf("moves = %q, want %q", got, want)
	}
	// No stop write ran for the other ticket's turn.
	for _, c := range ft.callLog() {
		if c.Method == "StopTurn" {
			t.Errorf("StopTurn ran under %q; the other ticket's turn must not be stopped", c.Key)
		}
	}
}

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

func TestTicketThreadAnswersUnfinishedToolCalls(t *testing.T) {
	ft := newFakeTickets(t)
	ft.seedTicket("tk-1", "conversations", "idle")
	ctx := plugin.WithCallerToken(humanCtx("u-1", "bg-1", nil, nil), "caller-tok")

	// The thread so far: the person's message, an assistant message
	// with two tool calls, and the tool row answering the first call.
	cUser, err := ft.InsertPersonComment(ctx, "tk-1", "pg-1", "u-1", "read both")
	if err != nil {
		t.Fatal(err)
	}
	cAsst, err := ft.InsertPersonComment(ctx, "tk-1", "pg-1", ft.pluginUser, "let me read both files")
	if err != nil {
		t.Fatal(err)
	}
	cTool, err := ft.InsertPersonComment(ctx, "tk-1", "pg-1", "u-1", "file contents")
	if err != nil {
		t.Fatal(err)
	}
	ft.mu.Lock()
	ft.turns = append(ft.turns,
		fakeTurn{ID: "tr-1", CommentID: cUser, TicketID: "tk-1", GroupID: "bg-1", Turn: 1, Role: "user", Status: "done"},
		fakeTurn{ID: "tr-2", CommentID: cAsst, TicketID: "tk-1", GroupID: "bg-1", Turn: 2, Role: "assistant", Status: "done",
			ToolCallsJSON: `[{"id":"call-1","function":{"name":"read_file","arguments":"{}"}},{"id":"call-2","function":{"name":"read_file","arguments":"{}"}}]`},
		fakeTurn{ID: "tr-3", CommentID: cTool, TicketID: "tk-1", GroupID: "bg-1", Turn: 3, Role: "tool", Status: "done",
			ToolCallID: "call-1", ToolName: "read_file", ToolOutput: "file contents", ToolOutcome: "ok"},
	)
	ft.mu.Unlock()

	prov := &fakeProvider{result: provider.Result{Content: "done", FinishReason: "stop"}}
	srv := newTestServer(newFakeStore(), prov, testConfig())
	srv.tickets = ft
	pub := &fakePublisher{}
	srv.publish = pub.publish

	out, err := srv.turnStart(ctx, []byte(`{"ticket_id":"tk-1","content":"thanks"}`))
	if err != nil {
		t.Fatalf("turnStart: %v", err)
	}
	var resp struct {
		MessageID string `json:"message_id"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatal(err)
	}
	waitCond(t, "worker terminal write", func() bool { return len(ft.bodyWritesFor(resp.MessageID)) == 1 })

	// The provider saw the call-1 tool row, then the owed answer to
	// call-2 right after it, then the new message.
	var rows []provider.Message
	for _, m := range prov.lastMessages {
		if m.Role != "system" {
			rows = append(rows, m)
		}
	}
	if len(rows) != 5 {
		t.Fatalf("messages = %+v, want 5 rows", rows)
	}
	if rows[0].Role != "user" || rows[0].Content != "read both" {
		t.Errorf("first row = %+v", rows[0])
	}
	if rows[1].Role != "assistant" || len(rows[1].ToolCalls) != 2 {
		t.Errorf("assistant row = %+v", rows[1])
	}
	if rows[2].Role != "tool" || rows[2].ToolCallID != "call-1" || rows[2].Content != "file contents" {
		t.Errorf("tool row = %+v", rows[2])
	}
	if rows[3].Role != "tool" || rows[3].ToolCallID != "call-2" || rows[3].Content != unansweredToolCall {
		t.Errorf("owed answer = %+v", rows[3])
	}
	if rows[4].Role != "user" || rows[4].Content != "thanks" {
		t.Errorf("last row = %+v", rows[4])
	}

	// Nothing was written to the store for the owed answer: no turn
	// row carries call-2, and the thread holds only the planted rows
	// plus turnStart's two.
	for _, tr := range ft.turnsSnapshot() {
		if tr.ToolCallID == "call-2" {
			t.Errorf("turn row %+v written for the owed answer", tr)
		}
	}
	if n := len(ft.commentsSnapshot()); n != 5 {
		t.Errorf("comments = %d, want 5", n)
	}
	if n := len(ft.turnsSnapshot()); n != 5 {
		t.Errorf("turns = %d, want 5", n)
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

func TestTurnStartNeedsOneOf(t *testing.T) {
	ft := newFakeTickets(t)
	srv := newTestServer(newFakeStore(), &fakeProvider{}, testConfig())
	srv.tickets = ft

	ctx := plugin.WithCallerToken(humanCtx("u-1", "bg-1", nil, nil), "caller-tok")
	if _, err := srv.turnStart(ctx, []byte(`{}`)); err == nil ||
		!strings.Contains(err.Error(), "session_id") || !strings.Contains(err.Error(), "ticket_id") {
		t.Fatalf("no target: err = %v, want both ids named", err)
	}
	if _, err := srv.turnStart(ctx, []byte(`{"session_id":"s-1","ticket_id":"tk-1"}`)); err == nil ||
		!strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("both targets: err = %v, want mutual exclusion", err)
	}
	// session_id alone still runs the session path.
	if _, err := srv.turnStart(ctx, []byte(`{"session_id":"s-1"}`)); err == nil ||
		!strings.Contains(err.Error(), "session") {
		t.Fatalf("session_id alone: err = %v, want the session path", err)
	}
	// ticket_id alone reaches the ticket path (unreadable ticket refuses).
	if _, err := srv.turnStart(ctx, []byte(`{"ticket_id":"tk-gone"}`)); codedCode(err) != plugin.CodeNotAllowed {
		t.Fatalf("ticket_id alone: err = %v, want the ticket path to refuse", err)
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
