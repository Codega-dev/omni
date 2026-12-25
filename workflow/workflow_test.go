package workflow

import (
	"strings"
	"testing"
	"time"
)

func TestParseGuard_ActorAgent(t *testing.T) {
	g := `v2:{"op":"empty","ref":"actor.agent","msg":"only by hand"}`
	if _, err := ParseGuard(g); err != nil {
		t.Fatalf("ParseGuard(actor.agent) error: %v", err)
	}
	if r := Eval(g, Context{Actor: Actor{ID: "u1", Agent: ""}}); !r.Allowed {
		t.Fatalf("by hand should allow: %q", r.Message)
	}
	if r := Eval(g, Context{Actor: Actor{ID: "u1", Agent: "u-plugin"}}); r.Allowed {
		t.Fatal("agent should deny")
	}
}

func TestParseGuard_Empty(t *testing.T) {
	if s, err := ParseGuard(""); err != nil || s != "" {
		t.Fatalf("empty = %q, %v", s, err)
	}
}

func TestParseGuard_BadVersion(t *testing.T) {
	if _, err := ParseGuard(`{"op":"and","args":[]}`); err == nil {
		t.Fatal("expected version error")
	}
}

func TestParseGuard_UnknownOp(t *testing.T) {
	if _, err := ParseGuard(`v2:{"op":"frob"}`); err == nil {
		t.Fatal("expected unknown-op error")
	}
}

func TestParseGuard_BadRegex(t *testing.T) {
	if _, err := ParseGuard(`v2:{"op":"regex","ref":"ticket.title","val":"(["}`); err == nil {
		t.Fatal("expected regex error")
	}
}

func TestEval_FieldSet(t *testing.T) {
	g := `v2:{"op":"not_empty","ref":"ticket.test_ref","msg":"need a covering test"}`
	if r := Eval(g, Context{Ticket: map[string]any{}}); r.Allowed {
		t.Fatal("empty should deny")
	} else if !strings.Contains(r.Message, "covering test") {
		t.Fatalf("message = %q", r.Message)
	}
	if r := Eval(g, Context{Ticket: map[string]any{"test_ref": "a_test.go:TestX"}}); !r.Allowed {
		t.Fatalf("set should allow: %q", r.Message)
	}
}

func TestEval_AndOr(t *testing.T) {
	g := `v2:{"op":"and","args":[{"op":"eq","ref":"ticket.component","val":"glimmer/inputs/alert"},{"op":"gte","ref":"data.score","val":"3"}]}`
	ctx := Context{Ticket: map[string]any{"component": "glimmer/inputs/alert"}, Data: map[string]any{"score": "5"}}
	if r := Eval(g, ctx); !r.Allowed {
		t.Fatalf("should allow: %q", r.Message)
	}
	ctx.Data["score"] = "1"
	if r := Eval(g, ctx); r.Allowed {
		t.Fatal("low score should deny")
	}
}

func TestEval_FailClosed(t *testing.T) {
	if r := Eval(`v1:{bad json`, Context{}); r.Allowed {
		t.Fatal("malformed guard must deny")
	}
	if r := Eval(`v9:{"op":"and","args":[]}`, Context{}); r.Allowed {
		t.Fatal("unknown version must deny")
	}
}

func TestEval_LinksHistory(t *testing.T) {
	g := `v2:{"op":"gte","ref":"links.validates","val":"1"}`
	if r := Eval(g, Context{Links: map[string]int{}}); r.Allowed {
		t.Fatal("no links should deny")
	}
	if r := Eval(g, Context{Links: map[string]int{"validates": 2}}); !r.Allowed {
		t.Fatalf("should allow: %q", r.Message)
	}
}

func TestLogValidate(t *testing.T) {
	e := LogEntry{TicketID: "t", Kind: LogTransition, Status: StatusOK, Message: "Confirmed", At: time.Now()}
	if err := e.Validate(); err != nil {
		t.Fatalf("valid: %v", err)
	}
	bad := e
	bad.Kind = "chat"
	if err := bad.Validate(); err == nil {
		t.Fatal("expected kind error")
	}
}

func TestMergeTimeline_Sorted(t *testing.T) {
	base := time.Now()
	logs := []LogEntry{{TicketID: "t", Kind: LogTransition, Status: StatusOK, Message: "moved", At: base.Add(2 * time.Second)}}
	comments := []Comment{{Actor: "rick", Body: "looks good", At: base}}
	items := MergeTimeline(logs, comments)
	if len(items) != 2 || items[0].Kind != "comment" || items[1].Kind != LogTransition {
		t.Fatalf("order = %+v", items)
	}
}
