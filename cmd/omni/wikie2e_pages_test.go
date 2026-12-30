//go:build e2e

package main

import (
	"slices"
	"strings"
	"testing"
)

// The handlers behind the pages that the server and the plugins serve, asked as those
// pages ask, by people who may see different things in them.

type shownRow struct {
	Key, Label, Detail string
	Record             map[string]any
}

// shownRows is a list's answer with what the pages below read of it.
type shownRows struct {
	Rows                        []shownRow
	Total                       int
	Listed, None, Read, May     bool
	Everybody, Ready            bool
	Stop, Says, Note, ID, Draft string
	Path                        string
}

// rowsOf asks for a page's list as p, who may.
func rowsOf(t *testing.T, p *person, handler string, body obj) (out shownRows) {
	t.Helper()
	p.must(t, handler, body, &out)
	return out
}

// testServerPages proves the pages of the server itself: everybody handles their own
// keys, and those of all are for the operator.
func (w *world) testServerPages(t *testing.T) {
	refused(t, w.nobody, "omni.views.describe", nil, "401")
	made := rowsOf(t, w.rita, "omni.keys.make", obj{"name": "reports", "access": "wiki/wiki_reader", "days": "30"})
	if got := rowsOf(t, w.rita, "omni.keys.list", obj{"rows": true}); !slices.ContainsFunc(got.Rows, func(r shownRow) bool { return r.Label == "reports" }) || got.Everybody {
		t.Errorf("a reader's keys: %+v", got)
	}
	refused(t, w.emma, "omni.keys.everybody", obj{"rows": true}, "403")
	if got := rowsOf(t, w.op, "omni.keys.everybody", obj{"rows": true, "limit": 50}); !strings.Contains(jsonOf(t, w.op, "omni.keys.everybody", obj{"rows": true, "limit": 50}), w.rita.email) || got.Total == 0 {
		t.Errorf("everybody's keys: %+v", got)
	}
	w.rita.must(t, "omni.keys.revoke", obj{"id": made.ID}, nil)

}
