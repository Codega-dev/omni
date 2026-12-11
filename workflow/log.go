package workflow

import (
	"fmt"
	"sort"
	"time"
)

// Log kinds and statuses for the TicketLog table. Audit records what the
// server committed; comments record what people said; the log records what
// workers attempted (transitions + AI runs, ok or error) — including
// attempts that mutated nothing and therefore appear nowhere else.
const (
	LogTransition = "transition"
	LogRun        = "run"
	LogError      = "error"

	StatusOK     = "ok"
	StatusDenied = "denied"
	StatusFailed = "failed"
)

// LogEntry is one TicketLog row (before persistence). Data carries the
// machine context: guard_result, model/backend, run_dir, and the
// audit_event_id of the commit when one happened.
type LogEntry struct {
	TicketID   string
	Kind       string
	ActorID    string
	FromState  string
	ToState    string
	Transition string
	Status     string
	Message    string
	Data       map[string]any
	At         time.Time
}

// Validate enforces the append-only contract shape. The server checks
// shape only (like DSL validators); semantics stay plugin-side.
func (e LogEntry) Validate() error {
	switch e.Kind {
	case LogTransition, LogRun, LogError:
	default:
		return fmt.Errorf("log kind %q must be transition|run|error", e.Kind)
	}
	switch e.Status {
	case StatusOK, StatusDenied, StatusFailed:
	default:
		return fmt.Errorf("log status %q must be ok|denied|failed", e.Status)
	}
	if e.TicketID == "" {
		return fmt.Errorf("log needs a ticket id")
	}
	if e.Message == "" {
		return fmt.Errorf("log needs a human message")
	}
	return nil
}

// Item is one row of the merged timeline: either a log entry or a human
// comment. The GUI renders one date-sorted feed with kind filters.
type Item struct {
	At      time.Time
	Kind    string // comment | transition | run | error
	Actor   string
	Body    string
	Data    map[string]any
	FromLog bool
}

// Comment is the human half of the merge input.
type Comment struct {
	At    time.Time
	Actor string
	Body  string
	Data  map[string]any
}

// MergeTimeline combines log entries and comments into one date-sorted
// feed. Filter by kind client-side (all | transitions | runs | errors |
// comments); combined is the default.
func MergeTimeline(logs []LogEntry, comments []Comment) []Item {
	out := make([]Item, 0, len(logs)+len(comments))
	for _, l := range logs {
		out = append(out, Item{At: l.At, Kind: l.Kind, Actor: l.ActorID, Body: l.Message, Data: l.Data, FromLog: true})
	}
	for _, c := range comments {
		out = append(out, Item{At: c.At, Kind: "comment", Actor: c.Actor, Body: c.Body, Data: c.Data})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}
