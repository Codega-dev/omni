package workflow

import (
	"strings"
	"time"

	"github.com/ricochet2200/glimmer/predicate"
)

// Context is everything a v1 guard may read. Callers build it from the
// ticket row, its data side-channel, the acting user, visited-state
// history, and link counts. Nothing else is visible to guards.
type Context struct {
	Ticket  map[string]any
	Data    map[string]any
	Actor   Actor
	History []string
	Links   map[string]int
	Now     time.Time
}

// Actor is the caller attempting the transition.
type Actor struct {
	Kind  string // human | plugin | system
	ID    string
	Email string
	Agent string // the agent acting for the caller (a plugin's user id, or "client:<name>"); "" when by hand
}

// Result is the outcome of evaluating one guard.
type Result struct {
	Allowed bool
	Message string
}

// ParseGuard validates syntax only (server-side shape check). It returns
// the predicate's own canonical text: a literal comparison keeps the v2
// envelope, a field comparison (val_ref) carries v3. Empty text means
// "no guard" and is valid.
func ParseGuard(text string) (string, error) {
	t := strings.TrimSpace(text)
	if t == "" {
		return "", nil
	}
	n, err := predicate.Parse(t, validRef)
	if err != nil {
		return "", err
	}
	return n.Canonical(), nil
}

func validRef(r string) bool {
	switch {
	case strings.HasPrefix(r, "ticket."):
		return len(r) > len("ticket.")
	case strings.HasPrefix(r, "data."):
		return len(r) > len("data.")
	case r == "actor.kind" || r == "actor.id" || r == "actor.email" || r == "actor.agent":
		return true
	case r == "history":
		return true
	case strings.HasPrefix(r, "links."):
		return len(r) > len("links.")
	default:
		return false
	}
}

// Eval evaluates a guard against ctx. Fail-closed: any error denies with
// a message. Empty guard allows. Refs are not re-validated here (the
// documented leniency): unknown refs resolve nil and evaluate as absent.
func Eval(text string, ctx Context) Result {
	t := strings.TrimSpace(text)
	if t == "" {
		return Result{Allowed: true}
	}
	if !strings.HasPrefix(t, predicate.Version+":") && !strings.HasPrefix(t, predicate.VersionRefs+":") {
		return Result{Allowed: false, Message: "unknown guard version"}
	}
	n, err := predicate.Decode(t)
	if err != nil {
		return Result{Allowed: false, Message: "guard does not parse: " + err.Error()}
	}
	ok, msg := predicate.Evaluate(n, resolver(ctx))
	if !ok && msg == "" {
		msg = "guard blocked the transition"
	}
	return Result{Allowed: ok, Message: msg}
}

// resolver adapts a guard Context to the shared evaluator. Ref namespaces
// stay server knowledge: ticket and data rows, the acting user, visited
// history, link counts.
func resolver(ctx Context) predicate.Resolver {
	return func(r string) any {
		switch {
		case strings.HasPrefix(r, "ticket."):
			return ctx.Ticket[strings.TrimPrefix(r, "ticket.")]
		case strings.HasPrefix(r, "data."):
			return lookupPath(ctx.Data, strings.TrimPrefix(r, "data."))
		case r == "actor.kind":
			return ctx.Actor.Kind
		case r == "actor.id":
			return ctx.Actor.ID
		case r == "actor.email":
			return ctx.Actor.Email
		case r == "actor.agent":
			return ctx.Actor.Agent
		case r == "history":
			return ctx.History
		case strings.HasPrefix(r, "links."):
			if ctx.Links == nil {
				return 0
			}
			return ctx.Links[strings.TrimPrefix(r, "links.")]
		}
		return nil
	}
}

func lookupPath(m map[string]any, path string) any {
	var cur any = m
	for _, seg := range strings.Split(path, ".") {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = mm[seg]
	}
	return cur
}
