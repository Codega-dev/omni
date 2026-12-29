package logtail

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestTail(t *testing.T) {
	tail := New(3)
	if got := tail.Read(Request{}); got.Lines == nil || len(got.Lines) != 0 {
		t.Errorf("nothing logged: %#v", got)
	}
	_, _ = fmt.Fprint(tail, "one\ntw")
	_, _ = fmt.Fprint(tail, "o\nnot en")
	if got := tail.Read(Request{}).Lines; !slices.Equal(got, []string{"one", "two"}) {
		t.Errorf("before it is full: %q", got)
	}
	_, _ = fmt.Fprint(tail, "ded\nFOUR\nfive\n")
	if got := tail.Read(Request{}).Lines; !slices.Equal(got, []string{"not ended", "FOUR", "five"}) {
		t.Errorf("a full one: %q", got)
	}
	if got := tail.Read(Request{Lines: 2}).Lines; !slices.Equal(got, []string{"FOUR", "five"}) {
		t.Errorf("the last two: %q", got)
	}
	if got := tail.Read(Request{Lines: 1, Contains: "four"}).Lines; !slices.Equal(got, []string{"FOUR"}) {
		t.Errorf("with a text: %q", got)
	}
}

func TestTailCutsLongLines(t *testing.T) {
	tail := New(2)
	_, _ = fmt.Fprintln(tail, strings.Repeat("x", 3*maxLine))
	_, _ = fmt.Fprintln(tail, "after")
	got := tail.Read(Request{}).Lines
	if len(got) != 2 || len(got[0]) != maxLine || got[1] != "after" {
		t.Errorf("%d lines, the first of %d bytes", len(got), len(got[0]))
	}
}
