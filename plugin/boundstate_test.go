package plugin

// Bound-state runner tests: validation, entry match/mismatch, duplicate
// collapse, outcome/edge constraint, re-entry generations, sweep catch-up,
// stuck accounting, and concurrent-entry serialization. GraphQL is a stub
// HTTP server (client_test.go pattern); claims are the memory marks store.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"example.com/omni/plugin/marks"
)

type boundStub struct {
	t           *testing.T
	ticket      map[string]any            // default ticketsByID row
	byID        map[string]map[string]any // per-id rows (nil entry = deleted); overrides ticket
	edge        map[string]any            // workflowTransitions row; nil = no edge
	sweepIDs    []string
	moves       []map[string]any
	logs        []map[string]any
	logRows     []map[string]any
	stateIDs    map[string]string
	failTickets bool
	failMove    bool
	// moveErr answers updateTickets with a GraphQL errors payload, as
	// the server does when it refuses a move the caller may not make.
	moveErr string
	// idempotent replays the stored success for a repeated
	// X-Idempotency-Key without applying the move, as the real server does.
	idempotent bool
	seenKeys   map[string]bool
	// dropMoves accepts updateTickets but never applies it (a lost move).
	dropMoves bool
	// sweeps counts sweep listings served (tickets(filter ...)).
	sweeps int
	// fetched records the ids read through ticketsByID, in order.
	fetched []string
	// mu guards moves, logs, logRows, seenKeys, sweepIDs and the ticket
	// rows: async worker pools (Plan 379) serve concurrent updateTickets
	// from several handler goroutines at once.
	mu sync.Mutex
}

// moveCount, moveAt, logCount, logAt and setSweepIDs are the race-clean
// accessors for stub state shared with async workers: every serve-side
// access holds mu, so test-side reads must too.
func (f *boundStub) moveCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.moves)
}

func (f *boundStub) moveAt(i int) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.moves[i]
}

func (f *boundStub) logCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.logs)
}

func (f *boundStub) logAt(i int) map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.logs[i]
}

func (f *boundStub) setSweepIDs(ids []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sweepIDs = ids
}

// fetchedIDs returns a copy of the ids read through ticketsByID.
func (f *boundStub) fetchedIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.fetched...)
}

func (f *boundStub) rowFor(id string) map[string]any {
	if f.byID != nil {
		return f.byID[id]
	}
	if f.ticket != nil {
		if tid, _ := f.ticket["id"].(string); tid == id || id == "" {
			return f.ticket
		}
	}
	return nil
}

func (f *boundStub) serve(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		f.t.Fatalf("decoding request: %v", err)
	}
	// Serialize stub state: worker pools serve concurrent updateTickets
	// (and concurrent reads of the rows they mutate) from several
	// handler goroutines at once.
	f.mu.Lock()
	defer f.mu.Unlock()
	var data map[string]any
	switch {
	case strings.Contains(req.Query, "ticketsByID"):
		if f.failTickets {
			w.WriteHeader(500)
			return
		}
		row := f.ticket
		id, _ := req.Variables["id"].(string)
		f.fetched = append(f.fetched, id)
		if f.byID != nil {
			row = f.byID[id]
		}
		if row == nil {
			data = map[string]any{"ticketsByID": nil}
		} else {
			data = map[string]any{"ticketsByID": row}
		}
	case strings.Contains(req.Query, "workflowStates("):
		name, _ := req.Variables["n"].(string)
		id, ok := f.stateIDs[name]
		if !ok {
			data = map[string]any{"workflowStates": []any{}}
		} else {
			data = map[string]any{"workflowStates": []any{map[string]any{"id": id}}}
		}
	case strings.Contains(req.Query, "workflowTransitions("):
		if f.edge == nil {
			data = map[string]any{"workflowTransitions": []any{}}
		} else {
			data = map[string]any{"workflowTransitions": []any{f.edge}}
		}
	case strings.Contains(req.Query, "updateTickets"):
		if f.failMove {
			w.WriteHeader(500)
			return
		}
		if f.moveErr != "" {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"errors": []any{map[string]any{"message": f.moveErr}}})
			return
		}
		if key := r.Header.Get("X-Idempotency-Key"); f.idempotent && key != "" {
			if f.seenKeys == nil {
				f.seenKeys = map[string]bool{}
			}
			seen := f.seenKeys[key]
			f.seenKeys[key] = true
			if seen {
				data = map[string]any{"updateTickets": map[string]any{"id": "t1"}}
				break
			}
		}
		f.moves = append(f.moves, req.Variables)
		// Apply the move like the real store: later refetches observe
		// the new state, so redelivery collapses instead of re-firing.
		if in, _ := req.Variables["in"].(map[string]any); in != nil && !f.dropMoves {
			if id, _ := req.Variables["id"].(string); id != "" {
				if row := f.rowFor(id); row != nil {
					if sid, ok := in["stateId"].(string); ok {
						row["stateId"] = sid
					}
				}
			}
		}
		data = map[string]any{"updateTickets": map[string]any{"id": "t1"}}
	case strings.Contains(req.Query, "createTicketLog"):
		f.logs = append(f.logs, req.Variables)
		if in, _ := req.Variables["in"].(map[string]any); in != nil {
			f.logRows = append(f.logRows, map[string]any{
				"kind": in["kind"], "status": in["status"],
				"fromStateId": in["fromStateId"], "data": in["data"],
			})
		}
		data = map[string]any{"createTicketLog": map[string]any{"id": "log1"}}
	case strings.Contains(req.Query, "ticketLog("):
		rows := []any{}
		for _, l := range f.logRows {
			rows = append(rows, l)
		}
		data = map[string]any{"ticketLog": rows}
	case strings.Contains(req.Query, "tickets(filter"):
		f.sweeps++
		// Honour the listing limit as the server does.
		rows := []any{}
		limit, hasLimit := req.Variables["n"].(float64)
		for _, id := range f.sweepIDs {
			if hasLimit && len(rows) >= int(limit) {
				break
			}
			rows = append(rows, map[string]any{"id": id})
		}
		data = map[string]any{"tickets": rows}
	default:
		f.t.Fatalf("unexpected document: %.100s", req.Query)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"data": data})
}

func boundTestPlugin(t *testing.T, f *boundStub) *Plugin {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	p, err := New(Credentials{Endpoint: srv.URL, APIKey: "test"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p
}

func boundTestConfig(do func(ctx context.Context, t BoundTicket) (string, error)) BoundConfig {
	return BoundConfig{
		Kind: "bugs", State: "work",
		Outcomes:          map[string]string{"done": "done"},
		CompletionTimeout: time.Hour, MaxAttempts: 3,
		SweepInterval: time.Minute, SweepLimit: 10, Lease: time.Minute,
		Plugin: "test-plugin", Do: do,
	}
}

func TestBound_Validation(t *testing.T) {
	p, _ := New(Credentials{Endpoint: "http://localhost/query", APIKey: "k"})
	store := marks.NewMemStore()
	do := func(ctx context.Context, t BoundTicket) (string, error) { return "done", nil }
	base := boundTestConfig(do)
	if _, err := p.OnBoundState(nil, base); err == nil {
		t.Error("nil store accepted")
	}
	bad := base
	bad.Plugin = ""
	if _, err := p.OnBoundState(store, bad); err == nil {
		t.Error("empty plugin accepted")
	}
	bad = base
	bad.Template = "T"
	if _, err := p.OnBoundState(store, bad); err == nil {
		t.Error("kind+template accepted")
	}
	bad = base
	bad.Kind = ""
	if _, err := p.OnBoundState(store, bad); err == nil {
		t.Error("no scope accepted")
	}
	bad = base
	bad.Do = nil
	if _, err := p.OnBoundState(store, bad); err == nil {
		t.Error("nil Do accepted")
	}
}

func TestBound_EntryMovesOnce(t *testing.T) {
	f := &boundStub{t: t,
		ticket:   map[string]any{"id": "t1", "kind": "bugs", "groupId": "g1", "stateId": "st-work"},
		edge:     map[string]any{"name": "Finish"},
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
	}
	p := boundTestPlugin(t, f)
	var calls atomic.Int32
	r, err := p.OnBoundState(marks.NewMemStore(), boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		calls.Add(1)
		if bt.Attempt != 0 {
			t.Errorf("attempt = %d, want 0", bt.Attempt)
		}
		return "done", nil
	}))
	if err != nil {
		t.Fatalf("OnBoundState: %v", err)
	}
	ctx := context.Background()
	if err := r.Resolve(ctx); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	for i := 0; i < 3; i++ {
		if err := r.handleTicket(ctx, "t1"); err != nil {
			t.Fatalf("handleTicket: %v", err)
		}
	}
	if calls.Load() != 1 {
		t.Errorf("Do called %d times, want 1 (duplicate deliveries collapse)", calls.Load())
	}
	if len(f.moves) != 1 {
		t.Fatalf("moves = %d, want 1", len(f.moves))
	}
	in, _ := f.moves[0]["in"].(map[string]any)
	if in["stateId"] != "st-done" {
		t.Errorf("move stateId = %v, want st-done", in["stateId"])
	}
	if len(f.logs) != 1 {
		t.Fatalf("logs = %d, want 1", len(f.logs))
	}
	login, _ := f.logs[0]["in"].(map[string]any)
	if login["transition"] != "Finish" || login["groupId"] != "g1" || login["status"] != "ok" {
		t.Errorf("log = %v, want Finish/g1/ok", login)
	}
}

func TestBound_WrongStateNoOp(t *testing.T) {
	f := &boundStub{t: t,
		ticket:   map[string]any{"id": "t1", "kind": "bugs", "groupId": "g1", "stateId": "st-other"},
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
	}
	p := boundTestPlugin(t, f)
	called := false
	r, _ := p.OnBoundState(marks.NewMemStore(), boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		called = true
		return "done", nil
	}))
	if err := r.handleTicket(context.Background(), "t1"); err != nil {
		t.Fatalf("handleTicket: %v", err)
	}
	if called {
		t.Error("Do ran for a ticket outside the bound state")
	}
	if len(f.moves) != 0 {
		t.Errorf("moves = %d, want 0", len(f.moves))
	}
}

func TestBound_UnknownOutcomeRefuses(t *testing.T) {
	f := &boundStub{t: t,
		ticket:   map[string]any{"id": "t1", "kind": "bugs", "groupId": "g1", "stateId": "st-work"},
		edge:     map[string]any{"name": "Finish"},
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
	}
	p := boundTestPlugin(t, f)
	store := marks.NewMemStore()
	r, _ := p.OnBoundState(store, boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		return "sideways", nil
	}))
	if err := r.handleTicket(context.Background(), "t1"); err != nil {
		t.Fatalf("handleTicket: %v", err)
	}
	if len(f.moves) != 0 {
		t.Error("moved on undeclared outcome, want refusal")
	}
}

func TestBound_MissingEdgeRefuses(t *testing.T) {
	f := &boundStub{t: t,
		ticket:   map[string]any{"id": "t1", "kind": "bugs", "groupId": "g1", "stateId": "st-work"},
		edge:     nil,
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
	}
	p := boundTestPlugin(t, f)
	r, _ := p.OnBoundState(marks.NewMemStore(), boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		return "done", nil
	}))
	if err := r.handleTicket(context.Background(), "t1"); err != nil {
		t.Fatalf("handleTicket: %v", err)
	}
	if len(f.moves) != 0 {
		t.Error("moved with no transition edge, want refusal")
	}
}

func TestBound_ServerRefusalIsMoveError(t *testing.T) {
	// findEdge no longer decides who may cross: it only finds the edge's
	// name for the runner's own TicketLog row. The server refuses a move
	// the plugin may not make, and MoveTo returns that refusal as its
	// error.
	f := &boundStub{t: t,
		ticket:   map[string]any{"id": "t1", "kind": "bugs", "groupId": "g1", "stateId": "st-work"},
		edge:     map[string]any{"name": "Approve"},
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
		moveErr:  `ticket move denied (rule 3: caller admitted): transition "Approve" needs one of: approver`,
	}
	p := boundTestPlugin(t, f)
	r, _ := p.OnBoundState(marks.NewMemStore(), boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		return "done", nil
	}))
	ctx := context.Background()
	if err := r.Resolve(ctx); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	moved, err := r.MoveTo(ctx, BoundTicket{ID: "t1", Kind: "bugs", GroupID: "g1", StateID: "st-work", State: "work"}, "done")
	if err == nil || !strings.Contains(err.Error(), "rule 3") {
		t.Fatalf("expected the server refusal as the move error, got moved=%v err=%v", moved, err)
	}
	if moved {
		t.Error("refused move reported moved=true")
	}
}

func TestBound_ReentryIsNewWork(t *testing.T) {
	f := &boundStub{t: t,
		ticket:   map[string]any{"id": "t1", "kind": "bugs", "groupId": "g1", "stateId": "st-work"},
		edge:     map[string]any{"name": "Finish"},
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
	}
	p := boundTestPlugin(t, f)
	var attempts []int
	r, _ := p.OnBoundState(marks.NewMemStore(), boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		attempts = append(attempts, bt.Attempt)
		return "done", nil
	}))
	ctx := context.Background()
	if err := r.handleTicket(ctx, "t1"); err != nil {
		t.Fatalf("first: %v", err)
	}
	// The ticket left (moved to st-done) and came back: model the return
	// explicitly, then verify it counts as new work.
	f.ticket["stateId"] = "st-work"
	if err := r.handleTicket(ctx, "t1"); err != nil {
		t.Fatalf("second: %v", err)
	}
	if len(attempts) != 2 {
		t.Fatalf("Do ran %d times, want 2 (re-entry is new work)", len(attempts))
	}
	if len(f.moves) != 2 {
		t.Errorf("moves = %d, want 2", len(f.moves))
	}
}

func TestBound_SweepCatchesUpAndSkips(t *testing.T) {
	f := &boundStub{t: t,
		byID: map[string]map[string]any{
			"t9": {"id": "t9", "kind": "bugs", "groupId": "g1", "stateId": "st-work"},
		},
		edge:     map[string]any{"name": "Finish"},
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
		sweepIDs: []string{"t9", "t-gone"},
	}
	p := boundTestPlugin(t, f)
	var calls atomic.Int32
	r, _ := p.OnBoundState(marks.NewMemStore(), boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		calls.Add(1)
		return "done", nil
	}))
	ctx := context.Background()
	if err := r.Resolve(ctx); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	// t9 is resting in the bound state (missed while down): caught up.
	// t-gone vanished between list and read: skipped without error.
	if err := r.sweepOnce(ctx); err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	// The sweep dispatches to the worker pool and returns: wait for the worker.
	deadline := time.Now().Add(5 * time.Second)
	for calls.Load() != 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	r.wg.Wait()
	if calls.Load() != 1 {
		t.Errorf("Do ran %d times, want 1", calls.Load())
	}
	if f.moveCount() != 1 {
		t.Errorf("moves = %d, want 1", f.moveCount())
	}
}

func TestBound_StuckParksAndPages(t *testing.T) {
	f := &boundStub{t: t,
		ticket:   map[string]any{"id": "t1", "kind": "bugs", "groupId": "g1", "stateId": "st-work"},
		edge:     map[string]any{"name": "Finish"},
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
	}
	p := boundTestPlugin(t, f)
	var calls atomic.Int32
	var paged atomic.Int32
	cfg := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		calls.Add(1)
		return "", errors.New("always fails")
	})
	cfg.CompletionTimeout = time.Nanosecond
	cfg.MaxAttempts = 2
	cfg.OnExhausted = func(ctx context.Context, bt BoundTicket, attempts int, lastErr error) {
		paged.Add(1)
	}
	r, _ := p.OnBoundState(marks.NewMemStore(), cfg)
	// Manual clock: residence accounting must not depend on platform
	// clock granularity (a frozen coarse tick once starved the timeout
	// check across all four entries — same-tick reads are 0s old).
	base := time.Now()
	step := 0
	r.now = func() time.Time {
		step++
		return base.Add(time.Duration(step) * time.Minute)
	}
	ctx := context.Background()
	for i := 0; i < 4; i++ {
		if err := r.handleTicket(ctx, "t1"); err != nil {
			t.Fatalf("handleTicket: %v", err)
		}
	}
	if calls.Load() != 1 {
		t.Errorf("Do ran %d times, want 1 (stuck accounting, not re-execution)", calls.Load())
	}
	if paged.Load() != 1 {
		t.Errorf("paged %d times, want 1", paged.Load())
	}
	if len(f.moves) != 0 {
		t.Errorf("moves = %d, want 0", len(f.moves))
	}
}

func TestBound_ConcurrentEntriesSerialize(t *testing.T) {
	f := &boundStub{t: t,
		ticket:   map[string]any{"id": "t1", "kind": "bugs", "groupId": "g1", "stateId": "st-work"},
		edge:     map[string]any{"name": "Finish"},
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
	}
	p := boundTestPlugin(t, f)
	var calls atomic.Int32
	r, _ := p.OnBoundState(marks.NewMemStore(), boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		calls.Add(1)
		time.Sleep(5 * time.Millisecond)
		return "done", nil
	}))
	ctx := context.Background()
	if err := r.Resolve(ctx); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = r.handleTicket(ctx, "t1")
		}()
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Errorf("Do ran %d times over 16 concurrent entries, want 1", calls.Load())
	}
}

func TestBound_ResolveFailureIsBenign(t *testing.T) {
	f := &boundStub{t: t,
		ticket:   map[string]any{"id": "t1", "kind": "bugs", "groupId": "g1", "stateId": "st-work"},
		stateIDs: map[string]string{},
	}
	p := boundTestPlugin(t, f)
	called := false
	r, _ := p.OnBoundState(marks.NewMemStore(), boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		called = true
		return "done", nil
	}))
	// Unresolvable scope: entry logs and skips (retried on next trigger),
	// never calls Do, never crashes.
	if err := r.handleTicket(context.Background(), "t1"); err != nil {
		t.Fatalf("handleTicket: %v", err)
	}
	if called {
		t.Error("Do ran with unresolvable scope")
	}
}

func TestBound_EventFilterGuardsFetch(t *testing.T) {
	f := &boundStub{t: t, failTickets: true,
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
	}
	p := boundTestPlugin(t, f)
	called := false
	r, _ := p.OnBoundState(marks.NewMemStore(), boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		called = true
		return "done", nil
	}))
	// An event other than an insert or update never reaches the fetch:
	// no fetch means no transport error despite failTickets, and no Do.
	if err := r.handleEvent(context.Background(), Event{EventType: "tickets.deleted", ResourceID: "t1"}); err != nil {
		t.Fatalf("handleEvent: %v", err)
	}
	r.wg.Wait()
	if called {
		t.Error("Do ran for a non-insert, non-update event")
	}
	if err := r.handleEvent(context.Background(), Event{EventType: "tickets.updated", ResourceID: ""}); err != nil {
		t.Fatalf("handleEvent empty id: %v", err)
	}
}

// TestBound_InsertedInStateStartsAtOnce: a ticket created directly in
// the bound state runs its handler from the tickets.inserted event, with
// no sweep tick. The runner subscribes to inserts as well as updates,
// and the event goes through the registered subscription handler.
func TestBound_InsertedInStateStartsAtOnce(t *testing.T) {
	f := &boundStub{t: t,
		ticket:   map[string]any{"id": "t1", "kind": "bugs", "groupId": "g1", "stateId": "st-work"},
		edge:     map[string]any{"name": "Finish"},
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
	}
	p := boundTestPlugin(t, f)
	ran := make(chan string, 1)
	cfg := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		ran <- bt.ID
		return "done", nil
	})
	cfg.SweepInterval = time.Hour
	r, err := p.OnBoundState(marks.NewMemStore(), cfg)
	if err != nil {
		t.Fatalf("OnBoundState: %v", err)
	}
	if len(p.handlers) != 1 {
		t.Fatalf("handlers = %d, want 1", len(p.handlers))
	}
	h := p.handlers[0]
	if q := h.subscriber.buildQuery(); !strings.Contains(q, `"tickets.inserted"`) || !strings.Contains(q, `"tickets.updated"`) {
		t.Fatalf("subscription %q does not ask for tickets.inserted and tickets.updated", q)
	}
	ctx := context.Background()
	if err := r.Resolve(ctx); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if err := h.handler(ctx, Event{EventType: "tickets.inserted", ResourceID: "t1"}); err != nil {
		t.Fatalf("handler: %v", err)
	}
	select {
	case id := <-ran:
		if id != "t1" {
			t.Errorf("handler ran for %q, want t1", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handler never ran for a ticket inserted in the bound state")
	}
	waitFor(t, "move after insert", 5*time.Second, func() bool { return f.moveCount() == 1 })
	r.wg.Wait()
	f.mu.Lock()
	sweeps := f.sweeps
	f.mu.Unlock()
	if sweeps != 0 {
		t.Errorf("sweeps = %d, want 0: the insert event alone must start the ticket", sweeps)
	}
}

func TestBound_SelfLoopReplaySkipsWrite(t *testing.T) {
	row := func(kind, status string, data map[string]any) map[string]any {
		return map[string]any{"kind": kind, "status": status, "fromStateId": "st-work", "data": data}
	}
	data := func(gen any) map[string]any {
		d := map[string]any{"handler": "test-plugin", "outcome": "again"}
		if gen != nil {
			d["generation"] = gen
		}
		return d
	}
	cases := []struct {
		name      string
		rows      []map[string]any
		wantMoves int
	}{
		{"same generation skips", []map[string]any{row("transition", "ok", data(0))}, 0},
		{"another generation writes", []map[string]any{row("transition", "ok", data(1))}, 1},
		{"no generation writes", []map[string]any{row("transition", "ok", data(nil))}, 1},
		{"denied and non-transition rows do not match", []map[string]any{
			row("transition", "denied", data(0)), row("run", "ok", data(0))}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &boundStub{t: t,
				ticket:   map[string]any{"id": "t1", "kind": "bugs", "groupId": "g1", "stateId": "st-work"},
				edge:     map[string]any{"name": "Again"},
				stateIDs: map[string]string{"work": "st-work"},
				logRows:  tc.rows,
			}
			p := boundTestPlugin(t, f)
			var calls atomic.Int32
			cfg := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
				calls.Add(1)
				return "again", nil
			})
			cfg.Outcomes = map[string]string{"again": "work"}
			r, _ := p.OnBoundState(marks.NewMemStore(), cfg)
			if err := r.handleTicket(context.Background(), "t1"); err != nil {
				t.Fatalf("handleTicket: %v", err)
			}
			if calls.Load() != 1 {
				t.Fatalf("Do ran %d times, want 1", calls.Load())
			}
			if len(f.moves) != tc.wantMoves {
				t.Errorf("moves = %d, want %d", len(f.moves), tc.wantMoves)
			}
			if tc.wantMoves == 0 && len(f.logs) != 0 {
				t.Errorf("replayed outcome re-logged: %v", f.logs)
			}
			if tc.wantMoves == 1 {
				if len(f.logs) != 1 {
					t.Fatalf("logs = %d, want 1", len(f.logs))
				}
				login, _ := f.logs[0]["in"].(map[string]any)
				d, _ := login["data"].(map[string]any)
				if g, ok := d["generation"].(float64); !ok || g != 0 {
					t.Errorf("logged generation = %v, want 0", d["generation"])
				}
			}
		})
	}
}

func reentryStub(t *testing.T) *boundStub {
	return &boundStub{t: t,
		ticket:     map[string]any{"id": "t1", "kind": "bugs", "groupId": "g1", "stateId": "st-work"},
		edge:       map[string]any{"name": "Finish"},
		stateIDs:   map[string]string{"work": "st-work", "done": "st-done"},
		idempotent: true,
	}
}

func TestBound_ReentryAfterBounceMovesAgain(t *testing.T) {
	f := reentryStub(t)
	p := boundTestPlugin(t, f)
	var gens []int
	r, _ := p.OnBoundState(marks.NewMemStore(), boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		gens = append(gens, bt.Generation)
		return "done", nil
	}))
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := r.handleTicket(ctx, "t1"); err != nil {
			t.Fatalf("entry %d: %v", i, err)
		}
		if got := f.ticket["stateId"]; got != "st-done" {
			t.Fatalf("entry %d: ticket in %v, want st-done", i, got)
		}
		f.ticket["stateId"] = "st-work" // a later state sent it back
	}
	if len(gens) != 2 || gens[0] != 0 || gens[1] != 1 {
		t.Errorf("generations = %v, want [0 1]", gens)
	}
	if len(f.moves) != 2 {
		t.Errorf("moves = %d, want 2", len(f.moves))
	}
}

func TestBound_ReentryAfterResetMovesAgain(t *testing.T) {
	f := reentryStub(t)
	p := boundTestPlugin(t, f)
	var gens []int
	r, _ := p.OnBoundState(marks.NewMemStore(), boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		gens = append(gens, bt.Generation)
		return "done", nil
	}))
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := r.handleTicket(ctx, "t1"); err != nil {
			t.Fatalf("entry %d: %v", i, err)
		}
		if got := f.ticket["stateId"]; got != "st-done" {
			t.Fatalf("entry %d: ticket in %v, want st-done", i, got)
		}
		// The event path: seeing the ticket outside the state resets the
		// lineage, so the next entry is generation 0 again.
		if err := r.handleTicket(ctx, "t1"); err != nil {
			t.Fatalf("exit observation %d: %v", i, err)
		}
		f.ticket["stateId"] = "st-work"
	}
	if len(gens) != 2 || gens[0] != 0 || gens[1] != 0 {
		t.Errorf("generations = %v, want [0 0]", gens)
	}
	if len(f.moves) != 2 {
		t.Errorf("moves = %d, want 2", len(f.moves))
	}
}

// retryStore fails without backoff so a test can spend attempts back to
// back; the real backoff curve is covered in the marks package.
type retryStore struct {
	marks.Store
	fails, completes int
	dead             bool
}

func (s *retryStore) Claim(ctx context.Context, plugin, ticket, state, owner string, lease time.Duration) (marks.Claim, bool, error) {
	if s.dead {
		return marks.Claim{}, false, nil
	}
	return s.Store.Claim(ctx, plugin, ticket, state, owner, lease)
}

func (s *retryStore) Complete(ctx context.Context, c marks.Claim) error {
	s.completes++
	return s.Store.Complete(ctx, c)
}

func (s *retryStore) Fail(ctx context.Context, c marks.Claim, maxAttempts int, problem error) (bool, error) {
	s.fails++
	if s.fails >= maxAttempts {
		s.dead = true
		return true, nil
	}
	return false, s.Store.Reset(ctx, c.Key.Plugin, c.Key.Ticket, c.Key.State)
}

func TestBound_LostMoveSpendsAttempts(t *testing.T) {
	f := reentryStub(t)
	f.dropMoves = true
	p := boundTestPlugin(t, f)
	var calls atomic.Int32
	var paged atomic.Int32
	cfg := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		calls.Add(1)
		return "done", nil
	})
	cfg.OnExhausted = func(ctx context.Context, bt BoundTicket, attempts int, lastErr error) {
		paged.Add(1)
		if lastErr == nil || !strings.Contains(lastErr.Error(), "still in work") {
			t.Errorf("lastErr = %v, want the still-in-state error", lastErr)
		}
	}
	store := &retryStore{Store: marks.NewMemStore()}
	r, _ := p.OnBoundState(store, cfg)
	ctx := context.Background()
	for i := 0; i < cfg.MaxAttempts+2; i++ {
		if err := r.handleTicket(ctx, "t1"); err != nil {
			t.Fatalf("handleTicket %d: %v", i, err)
		}
	}
	if int(calls.Load()) != cfg.MaxAttempts {
		t.Errorf("Do ran %d times, want %d (parked after MaxAttempts)", calls.Load(), cfg.MaxAttempts)
	}
	if store.completes != 0 {
		t.Errorf("claim completed %d times, want 0 (the ticket never left)", store.completes)
	}
	if store.fails != cfg.MaxAttempts {
		t.Errorf("fails = %d, want %d", store.fails, cfg.MaxAttempts)
	}
	if paged.Load() != 1 {
		t.Errorf("OnExhausted called %d times, want 1", paged.Load())
	}
}

func TestBound_MoveFailureSpendsAttempt(t *testing.T) {
	f := &boundStub{t: t,
		ticket:   map[string]any{"id": "t1", "kind": "bugs", "groupId": "g1", "stateId": "st-work"},
		edge:     map[string]any{"name": "Finish"},
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
		failMove: true,
	}
	p := boundTestPlugin(t, f)
	var calls atomic.Int32
	r, _ := p.OnBoundState(marks.NewMemStore(), boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		calls.Add(1)
		return "done", nil
	}))
	ctx := context.Background()
	if err := r.handleTicket(ctx, "t1"); err != nil {
		t.Fatalf("handleTicket: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("Do ran %d times, want 1", calls.Load())
	}
	if len(f.logs) != 0 {
		t.Errorf("log written for a failed move, want none: %v", f.logs)
	}
	// The failed move spent the attempt into backoff: immediate retry
	// collapses without re-running Do.
	if err := r.handleTicket(ctx, "t1"); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if calls.Load() != 1 {
		t.Errorf("Do ran %d times, want still 1", calls.Load())
	}
}
