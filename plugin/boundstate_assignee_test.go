package plugin

// Bound-state runner assignee tests: BoundTicket carries assignee/owner ids;
// with Assignee set the runner skips tickets assigned to other users both by
// event and by sweep, the sweep filter asks only for that user's or
// unassigned tickets, and reassignment drops the runner's own claim.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"example.com/omni/plugin/marks"
)

func assigneeTestPlugin(t *testing.T, h http.HandlerFunc) *Plugin {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	p, err := New(Credentials{Endpoint: srv.URL, APIKey: "test"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p
}

// assigneeSpyStore counts marks writes so a skip can be shown to leave no
// row and take no claim.
type assigneeSpyStore struct {
	marks.Store
	claims atomic.Int32
	writes atomic.Int32
}

func (s *assigneeSpyStore) Claim(ctx context.Context, plugin, ticket, state, owner string, lease time.Duration) (marks.Claim, bool, error) {
	s.claims.Add(1)
	return s.Store.Claim(ctx, plugin, ticket, state, owner, lease)
}

func (s *assigneeSpyStore) Defer(ctx context.Context, c marks.Claim, until time.Time, reason string) error {
	s.writes.Add(1)
	return s.Store.Defer(ctx, c, until, reason)
}

func (s *assigneeSpyStore) Fail(ctx context.Context, c marks.Claim, maxAttempts int, problem error) (bool, error) {
	s.writes.Add(1)
	return s.Store.Fail(ctx, c, maxAttempts, problem)
}

func (s *assigneeSpyStore) Complete(ctx context.Context, c marks.Claim) error {
	s.writes.Add(1)
	return s.Store.Complete(ctx, c)
}

func TestBoundRunnerPassesAssigneeAndOwner(t *testing.T) {
	f := &boundStub{t: t,
		byID: map[string]map[string]any{
			"t1": {"id": "t1", "kind": "bugs", "groupId": "g1", "stateId": "st-work", "assigneeId": "user-a", "ownerUserId": "user-owner"},
			"t2": {"id": "t2", "kind": "bugs", "groupId": "g1", "stateId": "st-work"},
		},
		edge:     map[string]any{"name": "Finish"},
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
	}
	p := boundTestPlugin(t, f)
	var got []BoundTicket
	cfg := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		got = append(got, bt)
		return "done", nil
	})
	if cfg.Assignee != "" {
		t.Fatalf("boundTestConfig Assignee = %q, want empty", cfg.Assignee)
	}
	r, err := p.OnBoundState(marks.NewMemStore(), cfg)
	if err != nil {
		t.Fatalf("OnBoundState: %v", err)
	}
	ctx := context.Background()
	for _, id := range []string{"t1", "t2"} {
		if err := r.handleTicket(ctx, id); err != nil {
			t.Fatalf("handleTicket %s: %v", id, err)
		}
	}
	if len(got) != 2 {
		t.Fatalf("Do ran %d times, want 2", len(got))
	}
	if got[0].AssigneeID != "user-a" || got[0].OwnerUserID != "user-owner" {
		t.Errorf("t1 ids = assignee %q owner %q, want user-a/user-owner", got[0].AssigneeID, got[0].OwnerUserID)
	}
	if got[1].AssigneeID != "" || got[1].OwnerUserID != "" {
		t.Errorf("t2 ids = assignee %q owner %q, want empty/empty", got[1].AssigneeID, got[1].OwnerUserID)
	}
}

func TestBoundRunnerAssigneeSkipsOthersTickets(t *testing.T) {
	cases := []struct {
		name     string
		assignee string
		want     bool
	}{
		{"assigned to me", "user-a", true},
		{"unassigned", "", true},
		{"assigned to other", "user-b", false},
	}
	for _, arrival := range []string{"event", "sweep"} {
		for _, c := range cases {
			t.Run(arrival+"/"+c.name, func(t *testing.T) {
				row := map[string]any{"id": "t1", "kind": "bugs", "groupId": "g1", "stateId": "st-work", "ownerUserId": "owner-1"}
				if c.assignee != "" {
					row["assigneeId"] = c.assignee
				}
				f := &boundStub{t: t,
					byID:     map[string]map[string]any{"t1": row},
					edge:     map[string]any{"name": "Finish"},
					stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
					sweepIDs: []string{"t1"},
				}
				p := boundTestPlugin(t, f)
				store := &assigneeSpyStore{Store: marks.NewMemStore()}
				var calls atomic.Int32
				var exhausted atomic.Int32
				cfg := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
					calls.Add(1)
					return "done", nil
				})
				cfg.Assignee = "user-a"
				cfg.OnExhausted = func(ctx context.Context, bt BoundTicket, attempts int, lastErr error) {
					exhausted.Add(1)
				}
				r, err := p.OnBoundState(store, cfg)
				if err != nil {
					t.Fatalf("OnBoundState: %v", err)
				}
				ctx := context.Background()
				if err := r.Resolve(ctx); err != nil {
					t.Fatalf("Resolve: %v", err)
				}
				switch arrival {
				case "event":
					if err := r.handleEvent(ctx, Event{EventType: "tickets.updated", ResourceID: "t1"}); err != nil {
						t.Fatalf("handleEvent: %v", err)
					}
				case "sweep":
					if err := r.sweepOnce(ctx); err != nil {
						t.Fatalf("sweepOnce: %v", err)
					}
				}
				r.wg.Wait()
				if c.want {
					if calls.Load() != 1 {
						t.Fatalf("Do ran %d times, want 1", calls.Load())
					}
					if f.moveCount() != 1 {
						t.Errorf("moves = %d, want 1", f.moveCount())
					}
					return
				}
				if calls.Load() != 0 {
					t.Errorf("Do ran %d times, want 0", calls.Load())
				}
				if exhausted.Load() != 0 {
					t.Errorf("OnExhausted ran %d times, want 0", exhausted.Load())
				}
				if f.moveCount() != 0 {
					t.Errorf("moves = %d, want 0", f.moveCount())
				}
				if f.logCount() != 0 {
					t.Errorf("TicketLog rows = %d, want 0", f.logCount())
				}
				if store.claims.Load() != 0 {
					t.Errorf("marks Claim called %d times, want 0", store.claims.Load())
				}
				if store.writes.Load() != 0 {
					t.Errorf("marks writes = %d, want 0", store.writes.Load())
				}
				if _, found, err := store.OpenClaim(ctx, "t1", "st-work", time.Minute); err != nil || found {
					t.Errorf("OpenClaim = found %v err %v, want no row", found, err)
				}
			})
		}
	}
}

type assigneeSweepRequest struct {
	query string
	vars  map[string]any
}

type assigneeSweepStub struct {
	t        *testing.T
	mu       sync.Mutex
	rows     []map[string]any // oldest update first
	stateIDs map[string]string
	edge     string
	sweeps   []assigneeSweepRequest
	moves    int
	logs     int
}

func copyAssigneeRow(row map[string]any) map[string]any {
	out := make(map[string]any, len(row))
	for k, v := range row {
		out[k] = v
	}
	return out
}

func (f *assigneeSweepStub) serve(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		f.t.Errorf("decoding request: %v", err)
		w.WriteHeader(400)
		return
	}
	f.mu.Lock()
	var data map[string]any
	switch {
	case strings.Contains(req.Query, "ticketsByID"):
		id, _ := req.Variables["id"].(string)
		var row map[string]any
		for _, cand := range f.rows {
			if cand["id"] == id {
				row = copyAssigneeRow(cand)
				break
			}
		}
		if row == nil {
			data = map[string]any{"ticketsByID": nil}
		} else {
			data = map[string]any{"ticketsByID": row}
		}
	case strings.Contains(req.Query, "workflowStates("):
		name, _ := req.Variables["n"].(string)
		if id, ok := f.stateIDs[name]; ok {
			data = map[string]any{"workflowStates": []any{map[string]any{"id": id}}}
		} else {
			data = map[string]any{"workflowStates": []any{}}
		}
	case strings.Contains(req.Query, "workflowTransitions("):
		if f.edge == "" {
			data = map[string]any{"workflowTransitions": []any{}}
		} else {
			data = map[string]any{"workflowTransitions": []any{map[string]any{"name": f.edge}}}
		}
	case strings.Contains(req.Query, "updateTickets"):
		f.moves++
		if in, _ := req.Variables["in"].(map[string]any); in != nil {
			if id, _ := req.Variables["id"].(string); id != "" {
				for _, row := range f.rows {
					if row["id"] == id {
						if sid, ok := in["stateId"].(string); ok {
							row["stateId"] = sid
						}
					}
				}
			}
		}
		data = map[string]any{"updateTickets": map[string]any{"id": "t1"}}
	case strings.Contains(req.Query, "createTicketLog"):
		f.logs++
		data = map[string]any{"createTicketLog": map[string]any{"id": "log1"}}
	case strings.Contains(req.Query, "ticketLog("):
		data = map[string]any{"ticketLog": []any{}}
	case strings.Contains(req.Query, "tickets(filter"):
		vars := map[string]any{}
		for k, v := range req.Variables {
			vars[k] = v
		}
		f.sweeps = append(f.sweeps, assigneeSweepRequest{query: req.Query, vars: vars})
		s, _ := req.Variables["s"].(string)
		a, hasA := req.Variables["a"].(string)
		limit, hasLimit := req.Variables["n"].(float64)
		filterAssignee := strings.Contains(req.Query, "assigneeId")
		rows := []any{}
		for _, row := range f.rows {
			if sid, _ := row["stateId"].(string); sid != s {
				continue
			}
			if filterAssignee {
				assignee, _ := row["assigneeId"].(string)
				if assignee != "" && (!hasA || assignee != a) {
					continue
				}
			}
			if hasLimit && len(rows) >= int(limit) {
				break
			}
			rows = append(rows, map[string]any{"id": row["id"]})
		}
		data = map[string]any{"tickets": rows}
	default:
		f.t.Errorf("unexpected document: %.100s", req.Query)
		data = map[string]any{}
	}
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

func TestBoundRunnerAssigneeSweepFilter(t *testing.T) {
	const (
		userA = "user-a"
		userB = "user-b"
	)
	rows := make([]map[string]any, 0, 151)
	for i := 0; i < 150; i++ {
		rows = append(rows, map[string]any{
			"id": fmt.Sprintf("t-b-%03d", i), "kind": "bugs", "groupId": "g1",
			"stateId": "st-work", "assigneeId": userB,
		})
	}
	rows = append(rows, map[string]any{
		"id": "t-a", "kind": "bugs", "groupId": "g1",
		"stateId": "st-work", "assigneeId": userA,
	})
	f := &assigneeSweepStub{
		t:        t,
		rows:     rows,
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
		edge:     "Finish",
	}
	p := assigneeTestPlugin(t, f.serve)
	var got []string
	cfg := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		got = append(got, bt.ID)
		return "done", nil
	})
	cfg.Assignee = userA
	cfg.SweepLimit = 100
	r, err := p.OnBoundState(marks.NewMemStore(), cfg)
	if err != nil {
		t.Fatalf("OnBoundState: %v", err)
	}
	ctx := context.Background()
	if err := r.Resolve(ctx); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if err := r.sweepOnce(ctx); err != nil {
		t.Fatalf("sweepOnce: %v", err)
	}
	r.wg.Wait()

	f.mu.Lock()
	sweeps := append([]assigneeSweepRequest(nil), f.sweeps...)
	moves, logs := f.moves, f.logs
	tAState := ""
	for _, row := range f.rows {
		if row["id"] == "t-a" {
			tAState, _ = row["stateId"].(string)
		}
	}
	f.mu.Unlock()

	if len(sweeps) == 0 {
		t.Fatal("sweep made no tickets(filter...) query")
	}
	q, vars := sweeps[0].query, sweeps[0].vars
	for _, want := range []string{"assigneeId", "_eq: $a", "_is_null: true", "_or"} {
		if !strings.Contains(q, want) {
			t.Errorf("sweep query %q missing %q", q, want)
		}
	}
	if v, _ := vars["a"].(string); v != userA {
		t.Errorf("sweep filter variable a = %q, want %q", v, userA)
	}
	if len(got) != 1 || got[0] != "t-a" {
		t.Fatalf("Do ran for %v, want [t-a]", got)
	}
	if moves != 1 || logs != 1 {
		t.Errorf("moves = %d logs = %d, want 1/1", moves, logs)
	}
	if tAState != "st-done" {
		t.Errorf("t-a state = %q, want st-done", tAState)
	}
}

func TestBoundRunnerAssigneeDropsClaimAfterReassignment(t *testing.T) {
	row := map[string]any{"id": "t1", "kind": "bugs", "groupId": "g1", "stateId": "st-work", "assigneeId": "user-a", "ownerUserId": "owner-1"}
	f := &boundStub{t: t,
		byID:     map[string]map[string]any{"t1": row},
		edge:     map[string]any{"name": "Finish"},
		stateIDs: map[string]string{"work": "st-work", "done": "st-done"},
	}
	p := boundTestPlugin(t, f)
	store := &assigneeSpyStore{Store: marks.NewMemStore()}
	var calls atomic.Int32
	cfg := boundTestConfig(func(ctx context.Context, bt BoundTicket) (string, error) {
		calls.Add(1)
		return "", Defer(time.Now().Add(time.Hour), "later")
	})
	cfg.Assignee = "user-a"
	r, err := p.OnBoundState(store, cfg)
	if err != nil {
		t.Fatalf("OnBoundState: %v", err)
	}
	ctx := context.Background()
	if err := r.handleTicket(ctx, "t1"); err != nil {
		t.Fatalf("first handleTicket: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("Do ran %d times, want 1", calls.Load())
	}
	if _, found, err := store.OpenClaim(ctx, "t1", "st-work", time.Minute); err != nil || !found {
		t.Fatalf("before reassignment OpenClaim = found %v err %v, want the deferred claim", found, err)
	}
	f.mu.Lock()
	row["assigneeId"] = "user-b"
	f.mu.Unlock()
	if err := r.handleTicket(ctx, "t1"); err != nil {
		t.Fatalf("second handleTicket: %v", err)
	}
	if calls.Load() != 1 {
		t.Errorf("Do ran %d times after reassignment, want 1 (skipped)", calls.Load())
	}
	if store.claims.Load() != 1 {
		t.Errorf("marks Claim called %d times, want 1 (no claim for the skipped look)", store.claims.Load())
	}
	if store.writes.Load() != 1 {
		t.Errorf("marks writes = %d, want 1 (the first deferral only)", store.writes.Load())
	}
	if _, found, err := store.OpenClaim(ctx, "t1", "st-work", time.Minute); err != nil || found {
		t.Errorf("after reassignment OpenClaim = found %v err %v, want no claim", found, err)
	}
	if f.moveCount() != 0 || f.logCount() != 0 {
		t.Errorf("moves = %d logs = %d, want 0/0", f.moveCount(), f.logCount())
	}
}
