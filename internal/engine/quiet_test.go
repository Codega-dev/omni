package engine

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/graphql-go/graphql"
)

// nextEvent reads one result from a subscription stream and returns the
// event object under field. It fails the test on an errored result, a
// closed stream, or no delivery within 2s; the deadline only bounds an
// expected delivery, so it costs nothing when the test passes.
//
// It is the building block for proving silence with a fence: publish a
// later event the subscriber may see, then assert nextEvent returns the
// fence. Delivery to one subscriber is strictly ordered, so an earlier
// event that was filtered would otherwise have been returned first.
func nextEvent(t *testing.T, ch <-chan *graphql.Result, field string) map[string]any {
	t.Helper()
	select {
	case res, ok := <-ch:
		if !ok {
			t.Fatalf("subscription closed while waiting for a %s event", field)
		}
		if len(res.Errors) > 0 {
			t.Fatalf("subscription errors: %v", res.Errors)
		}
		ev, _ := res.Data.(map[string]any)[field].(map[string]any)
		if ev == nil {
			t.Fatalf("no %s event in %+v", field, res.Data)
		}
		return ev
	case <-time.After(2 * time.Second):
		t.Fatalf("no %s event delivered within 2s", field)
		return nil
	}
}

// wsFence proves that every frame the client sent before it was fully
// handled by the server. wsConn.serve handles one frame at a time and
// answers a ping only after the frames before it, so the pong arriving as
// the next frame means nothing earlier produced a reply and every
// synchronous side effect (registry calls included) has already happened.
// A second reply to an earlier frame would arrive before the pong and fail
// the assertion, naming the unexpected frame.
func wsFence(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	mustWrite(t, conn, wsMessage{Type: msgPing})
	if got := mustRead(t, conn); got.Type != msgPong {
		t.Fatalf("fence: got %q (%s) before the pong", got.Type, got.Payload)
	}
}

// mustNotHaveFired fails if ch holds a value right now. It never waits: call
// it after a fence (wsFence, nextEvent) that proves the sender had its
// chance.
func mustNotHaveFired[T any](t *testing.T, ch <-chan T, what string) {
	t.Helper()
	select {
	case v := <-ch:
		t.Errorf("%s: %+v", what, v)
	default:
	}
}

// timedSilence returns the positions in one parsed test file where a timer
// is the pass condition: a select comm clause that receives from
// time.After(...) and has an empty body, or a top-level function named
// expectSilence.
func timedSilence(fset *token.FileSet, f *ast.File) []string {
	var found []string
	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "expectSilence" {
			found = append(found, fmt.Sprintf("%s: function expectSilence", fset.Position(fn.Pos())))
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		cc, ok := n.(*ast.CommClause)
		if !ok || cc.Comm == nil || len(cc.Body) != 0 {
			return true
		}
		var recv ast.Expr
		switch c := cc.Comm.(type) {
		case *ast.ExprStmt:
			recv = c.X
		case *ast.AssignStmt:
			if len(c.Rhs) == 1 {
				recv = c.Rhs[0]
			}
		}
		u, ok := recv.(*ast.UnaryExpr)
		if !ok || u.Op != token.ARROW {
			return true
		}
		call, ok := u.X.(*ast.CallExpr)
		if !ok {
			return true
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "After" {
			if id, ok := sel.X.(*ast.Ident); ok && id.Name == "time" {
				found = append(found, fmt.Sprintf("%s: empty time.After select arm", fset.Position(cc.Pos())))
			}
		}
		return true
	})
	return found
}

// isIntegrationFile reports whether the file's //go:build line names the
// integration tag.
func isIntegrationFile(f *ast.File) bool {
	for _, cg := range f.Comments {
		for _, c := range cg.List {
			if strings.HasPrefix(c.Text, "//go:build") && strings.Contains(c.Text, "integration") {
				return true
			}
		}
	}
	return false
}

// TestNoTimedSilenceWaits is the regression guard for bug 879.1: a test in
// this package may not prove "nothing was delivered" by waiting out a
// clock. A select arm that receives from time.After and does nothing makes
// the timeout the pass condition: it costs its full duration on every run
// and still proves nothing about a slow machine. Silence is proved with a
// fence instead (nextEvent for subscriptions, wsFence for a WebSocket
// connection): send something the quiet side must answer or deliver next,
// and assert that it is the next thing seen. The guard fails on any empty
// time.After select arm in the package's non-integration test files and on
// any function named expectSilence.
func TestNoTimedSilenceWaits(t *testing.T) {
	t.Run("detector", func(t *testing.T) {
		const header = "package p\nimport (\n\t\"testing\"\n\t\"time\"\n)\n"
		cases := []struct {
			name, src string
			want      int
		}{
			{"empty time.After arm is flagged", header + `func f(t *testing.T, ch chan int) {
	select {
	case <-ch:
		t.Fatal("x")
	case <-time.After(time.Second):
	}
}`, 1},
			{"empty time.After arm with a comment is flagged", header + `func f(t *testing.T, ch chan int) {
	select {
	case v := <-ch:
		_ = v
	case <-time.After(time.Second):
		// silence is the pass condition
	}
}`, 1},
			{"time.After arm that fails the test is not flagged", header + `func f(t *testing.T, ch chan int) {
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal("timed out")
	}
}`, 0},
			{"empty arm on another channel is not flagged", header + `func f(ch, done chan int) {
	select {
	case <-ch:
	case <-done:
	}
}`, 0},
			{"expectSilence is flagged", header + `func expectSilence(t *testing.T) {}`, 1},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fset := token.NewFileSet()
				f, err := parser.ParseFile(fset, "x_test.go", tc.src, parser.ParseComments)
				if err != nil {
					t.Fatalf("parse: %v", err)
				}
				if got := timedSilence(fset, f); len(got) != tc.want {
					t.Errorf("flagged %d, want %d: %v", len(got), tc.want, got)
				}
			})
		}
	})

	files, err := filepath.Glob("*_test.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("no test files found: %v", err)
	}
	fset := token.NewFileSet()
	for _, name := range files {
		f, err := parser.ParseFile(fset, name, nil, parser.ParseComments)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		if isIntegrationFile(f) {
			continue
		}
		for _, hit := range timedSilence(fset, f) {
			t.Errorf("%s: prove silence with a fence (nextEvent / wsFence), not by waiting out a timer", hit)
		}
	}
}
