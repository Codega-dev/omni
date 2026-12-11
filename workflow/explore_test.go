package workflow

// Exploratory: boundary behavior as found. These pin what the code DOES
// at the edges — including two known leniencies (trailing garbage,
// unknown refs reading as empty) flagged inline. If behavior changes
// here deliberately, move the case to regression_test.go.

import (
	"strings"
	"testing"
	"time"
)

func now() time.Time { return time.Now() }

func nestNot(inner string, n int) string {
	s := inner
	for i := 0; i < n; i++ {
		s = `{"op":"not","arg":` + s + `}`
	}
	return `v2:` + s
}

func TestExplore_DepthLimitDeny(t *testing.T) {
	deep := nestNot(`{"op":"eq","ref":"ticket.a","val":"1"}`, 40)
	if _, err := ParseGuard(deep); err == nil {
		t.Fatal("40-deep must fail ParseGuard (depth 32 bound)")
	}
	// Eval itself has no bound — 40 is trivial for the call stack, and
	// 40 nots is even so the value passes through. The Parse bound is
	// the enforcement point; raw Eval callers get whatever Go handles.
	if r := Eval(deep, Context{Ticket: map[string]any{"a": "1"}}); !r.Allowed {
		t.Fatalf("40-deep eval currently allows (even nots): %+v", r)
	}
	// 5-deep is fine everywhere.
	shallow := nestNot(`{"op":"eq","ref":"ticket.a","val":"1"}`, 5)
	if _, err := ParseGuard(shallow); err != nil {
		t.Fatalf("5-deep parses: %v", err)
	}
}

func TestExplore_EvalUnknownOpDeny(t *testing.T) {
	// Bypasses ParseGuard (which would reject it) — eval itself denies.
	if r := Eval(`v2:{"op":"frob","ref":"ticket.a"}`, Context{}); r.Allowed || r.Message == "" {
		t.Fatalf("unknown op must deny with message: %+v", r)
	}
}

func TestExplore_UnknownRefReadsAsEmpty(t *testing.T) {
	// KNOWN LENIENCY: refs are validated at ParseGuard, but Eval does not
	// re-validate — an unknown ref resolves to nil (empty). Presence
	// checks must use not_empty on a KNOWN ref; eq-against-"" on a typo
	// allows. Pinned so the leniency can't widen silently.
	ctx := Context{Ticket: map[string]any{}}
	if r := Eval(`v2:{"op":"eq","ref":"bogus","val":""}`, ctx); !r.Allowed {
		t.Fatalf("unknown ref eq empty currently allows: %+v", r)
	}
}

func TestExplore_TrailingGarbageIgnored(t *testing.T) {
	// KNOWN LENIENCY: Decoder reads one JSON value; trailing bytes are
	// not rejected. Pinned; tightening means checking for trailing data.
	if _, err := ParseGuard(`v2:{"op":"eq","ref":"ticket.a","val":"1"} TRAILING`); err != nil {
		t.Fatalf("trailing garbage currently parses: %v", err)
	}
}

func TestExplore_NumericEdges(t *testing.T) {
	ctx := Context{Data: map[string]any{"n": "5"}}
	// eq trims surrounding space on both sides (glimmer Plan 130: one
	// comparison core, docs/kb/field-conditions.md in glimmer).
	if r := Eval(`v2:{"op":"eq","ref":"data.n","val":" 5 "}`, ctx); !r.Allowed {
		t.Fatalf("spaced eq must allow (values are trimmed): %q", r.Message)
	}
	// Empty string is not a number.
	if r := Eval(`v2:{"op":"gt","ref":"data.missing","val":"0"}`, ctx); r.Allowed {
		t.Fatal("missing vs 0 must deny")
	}
}

func TestExplore_EqualDatesAreNeitherBeforeNorAfter(t *testing.T) {
	ctx := Context{Data: map[string]any{"d": "2026-09-01"}}
	if r := Eval(`v2:{"op":"before","ref":"data.d","val":"2026-09-01"}`, ctx); r.Allowed {
		t.Fatal("equal dates are not before")
	}
	if r := Eval(`v2:{"op":"after","ref":"data.d","val":"2026-09-01"}`, ctx); r.Allowed {
		t.Fatal("equal dates are not after")
	}
}

func TestExplore_EmptyHistoryDeny(t *testing.T) {
	if r := Eval(`v2:{"op":"not_empty","ref":"history"}`, Context{}); r.Allowed {
		t.Fatal("empty history must deny not_empty")
	}
}

func TestExplore_ParseGuardIdempotentOnCanonical(t *testing.T) {
	c, err := ParseGuard(`v2:{"op":"and","args":[{"op":"eq","ref":"ticket.a","val":"1"}]}`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !strings.HasPrefix(c, "v2:") {
		t.Fatalf("canonical keeps version prefix: %q", c)
	}
}

func TestExplore_MergeEqualTimestampsStable(t *testing.T) {
	at := now()
	logs := []LogEntry{
		{TicketID: "t", Kind: LogTransition, Status: StatusOK, Message: "first", At: at},
		{TicketID: "t", Kind: LogRun, Status: StatusOK, Message: "second", At: at},
	}
	items := MergeTimeline(logs, nil)
	if len(items) != 2 || items[0].Body != "first" || items[1].Body != "second" {
		t.Fatalf("stable order broken: %+v", items)
	}
}

func TestExplore_UnknownFilterYieldsEmpty(t *testing.T) {
	logs := []LogEntry{{TicketID: "t", Kind: LogTransition, Status: StatusOK, Message: "x", At: now()}}
	var kept []Item
	for _, it := range MergeTimeline(logs, nil) {
		if it.Kind == "nope" {
			kept = append(kept, it)
		}
	}
	if len(kept) != 0 {
		t.Fatalf("unknown filter kept %d", len(kept))
	}
}

func TestExplore_LogValidateMatrix(t *testing.T) {
	base := LogEntry{TicketID: "t", Kind: LogRun, Status: StatusFailed, Message: "blew up"}
	if err := base.Validate(); err != nil {
		t.Fatalf("run/failed valid: %v", err)
	}
	for name, mut := range map[string]func(*LogEntry){
		"no ticket":  func(e *LogEntry) { e.TicketID = "" },
		"no message": func(e *LogEntry) { e.Message = "" },
		"bad kind":   func(e *LogEntry) { e.Kind = "chat" },
		"bad status": func(e *LogEntry) { e.Status = "maybe" },
	} {
		e := base
		mut(&e)
		if err := e.Validate(); err == nil {
			t.Fatalf("%s must fail validation", name)
		}
	}
}
