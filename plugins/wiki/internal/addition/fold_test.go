package addition

import (
	"errors"
	"reflect"
	"testing"
)

func TestChangedIsWholeWords(t *testing.T) {
	const old = "Cards allow 3 books and CSV export."
	for _, tc := range []struct {
		new      string
		from, to int
		text     string
	}{
		{old + "\n\nNew.", len(old), len(old), "\n\nNew."},
		{"Cards allow 5 books and CSV export.", 12, 13, "5"},
		{"Cards allow 30 books and CSV export.", 12, 13, "30"},
		{"Cards allow 3 books and PDF export.", 24, 27, "PDF"},
		{"Cards allow 3 books, and CSV export.", 19, 19, ","},
	} {
		from, to, text := changed(old, tc.new)
		if from != tc.from || to != tc.to || text != tc.text || old[:from]+text+old[to:] != tc.new {
			t.Errorf("%q: [%d,%d) %q", tc.new, from, to, text)
		}
	}
}

func TestFold(t *testing.T) {
	const line = "Cards allow 3 books and CSV export."
	const body = "# Cards\n\n" + line + "\n\nLast line.\n"
	replace := func(new string) Change { return Change{Operation: Replace, Anchor: line, New: new} }
	edits, clash, err := Fold(body, []Change{
		replace("Cards allow 5 books and CSV export."),
		replace("Cards allow 3 books and PDF export."),
		{Anchor: line, New: "Inserted fact."},
		replace("Cards allow up to 7 books and CSV export."),
		{Anchor: "Last line.", New: "The end."},
		{Anchor: line, New: "Second fact."},
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []Collision{{Index: 3, With: 0}}; !reflect.DeepEqual(clash, want) {
		t.Errorf("collisions = %v, want %v", clash, want)
	}
	var folded [][]int
	for _, e := range edits {
		folded = append(folded, e.Changes)
	}
	if want := [][]int{{0, 1}, {2, 5}, {4}}; !reflect.DeepEqual(folded, want) {
		t.Errorf("folded = %v, want %v", folded, want)
	}
	const want = "# Cards\n\nCards allow 5 books and PDF export.\n\nInserted fact.\n\nSecond fact.\n\nLast line.\n\nThe end.\n"
	if got := Apply(body, edits); got != want {
		t.Errorf("applied:\n%s", got)
	}
	_, _, err = Fold(body, []Change{{Anchor: line, New: "x"}, {Anchor: "Gone.", New: "x"}})
	var misfit *Misfit
	if !errors.As(err, &misfit) || misfit.Index != 1 {
		t.Errorf("an anchor that is gone: %v", err)
	}
}
