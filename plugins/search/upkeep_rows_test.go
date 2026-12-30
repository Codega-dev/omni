package main

import (
	"strings"
	"testing"

	"example.com/omni-plugin-search/internal/embedqueue"
	"example.com/omni/plugin"
)

func TestEmbedRows(t *testing.T) {
	for _, c := range []struct {
		st    embedqueue.Status
		want  string
		again any
	}{
		{embedqueue.Status{}, "Every passage is in the index.", nil},
		{embedqueue.Status{Pending: 1}, "1 passage waits to be found by meaning; they are found by their words already.", 5},
		{embedqueue.Status{Failed: 2}, "Every passage is in the index. 2 passages could not be indexed by meaning.", nil},
	} {
		if got := embedRows(c.st); got["says"] != c.want || got["again"] != c.again {
			t.Errorf("%+v: %v, again %v", c.st, got["says"], got["again"])
		}
	}
}

func TestOverlapRows(t *testing.T) {
	groups := []overlapGroup{
		{Similarity: 0.97, FiguresDiffer: true, Passages: []passage{{DocID: "a", Path: "guides/a", Title: "Opening hours", Excerpt: "Open to 17."}, {DocID: "b", Path: "guides/b", Excerpt: "Open to 18."}, {DocID: "b", Anchor: "x", Path: "guides/b", Excerpt: "To 18."}}},
		{Similarity: 0.93, Passages: []passage{{DocID: "c", Path: "c"}, {DocID: "d", Path: "d"}}},
	}
	got := overlapRows(groups, 3, 40, 1, plugin.Window{})
	if got["says"] != "3 groups in 40 passages. The largest 2 are shown. 1 passage is not indexed yet and left out." || got["listed"] != true {
		t.Errorf("%v", got["says"])
	}
	rows := got["rows"].([]plugin.Row)
	if len(rows) != 2 || rows[0].Label != "Opening hours" || rows[0].Detail != "3 passages · 97 % alike · guides/a, guides/b" ||
		rows[0].Record["state"] != "Figures differ" || !strings.Contains(rows[0].Record["texts"].(string), "guides/b\nOpen to 18.") {
		t.Errorf("%+v", rows)
	}
	if rows[1].Label != "c" || rows[1].Record["state"] != "" || rows[1].Record["after"] != true {
		t.Errorf("%+v", rows[1])
	}
	if none := overlapRows(nil, 0, 4, 0, plugin.Window{}); none["says"] != "Nothing is said twice in 4 passages." || none["listed"] != false {
		t.Errorf("%v", none)
	}
}
