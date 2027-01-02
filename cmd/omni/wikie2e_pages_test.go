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
	Selected           bool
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
// keys, and the rest is for the operator.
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

	for _, h := range []string{"omni.logs.sources", "omni.logs.read", "omni.plugins.list", "omni.plugins.restart", "omni.plugins.settings", "omni.plugins.set"} {
		refused(t, w.pat, h, obj{"plugin": "wiki", "of": "wiki"}, "403")
	}
	if got := rowsOf(t, w.op, "omni.logs.read", obj{"of": "wiki", "lines": "50"}); len(got.Rows) == 0 && !strings.Contains(jsonOf(t, w.op, "omni.logs.read", obj{"of": "wiki", "lines": "50"}), "wiki") {
		t.Errorf("the wiki's log: %+v", got)
	}
	var names []string
	for _, r := range rowsOf(t, w.op, "omni.plugins.list", obj{"limit": 50}).Rows {
		if r.Record["can_set"] != (r.Key != "auth") {
			t.Errorf("the settings of %s are offered: %v", r.Key, r.Record["can_set"])
		}
		names = append(names, strings.ToLower(r.Label+" "+r.Key))
	}
	if all := strings.Join(names, ","); !strings.Contains(all, "git") || !strings.Contains(all, "wiki") {
		t.Errorf("the plugins: %v", names)
	}
}

// testGitPage proves the page of repositories is the operator's.
func (w *world) testGitPage(t *testing.T) {
	if got := rowsOf(t, w.op, "git.status", obj{"rows": true}); got.Total != 1 || !got.Listed || got.Rows[0].Record["state"] != "Up to date" {
		t.Errorf("the repositories: %+v", got)
	}
	refused(t, w.pat, "git.status", obj{"rows": true}, "403")
}

// testWikiPages proves that a page of the wiki offers nobody what its handlers refuse them.
func (w *world) testWikiPages(t *testing.T) {
	const path = "guides/setup.md"
	draft := w.newDraft(t, w.eli, "For the pages")
	defer w.eli.must(t, "wiki.draft.discard", obj{"draft": draft}, nil)
	if got := rowsOf(t, w.eli, "wiki.draft.details", obj{"draft": draft, "rows": "open"}); got.Note != "" {
		t.Errorf("a draft that changes nothing says %q", got.Note)
	}
	pg := w.page(t, w.eli, draft, path)
	w.save(t, w.eli, obj{"draft": draft, "message": "One more line", "files": []any{obj{"path": path, "source": pg.Source + "\nOne more line.\n", "base_version": pg.Version}}})

	for _, p := range []*person{w.rita, w.eli} {
		edits := p == w.eli
		restores := false
		for _, r := range rowsOf(t, p, "wiki.history", obj{"path": path, "draft": draft, "rows": true}).Rows {
			restores = restores || r.Record["can_restore"] == true
		}
		if restores != edits {
			t.Errorf("%s is offered to restore a version: %v", p.email, restores)
		}
		// Kathmandu is 5 hours and 45 minutes ahead all year, so no version has one time in both.
		here, there := rowsOf(t, p, "wiki.history", obj{"path": path, "rows": true, "zone": ""}), rowsOf(t, p, "wiki.history", obj{"path": path, "rows": true, "zone": "Asia/Kathmandu"})
		if len(here.Rows) == 0 || len(here.Rows) != len(there.Rows) || here.Rows[0].Label == there.Rows[0].Label {
			t.Errorf("the clock of %s: %+v and %+v", p.email, here.Rows, there.Rows)
		}
		if got := rowsOf(t, p, "wiki.guides", obj{"draft": draft, "rows": true}); got.May != edits {
			t.Errorf("%s is offered to make a guide: %v", p.email, got.May)
		}
		cards := rowsOf(t, p, "wiki.drafts.list", obj{"rows": true, "wanted": draft})
		if len(cards.Rows) == 0 || cards.Rows[0].Key != draft || cards.Rows[0].Record["can_edit"] != edits || cards.Rows[0].Record["can_publish"] != edits {
			t.Errorf("the drafts for %s: %+v", p.email, cards)
		}
		if got := rowsOf(t, p, "wiki.draft.details", obj{"draft": draft, "rows": "changes", "front": path}); len(got.Rows) != 1 || !got.Rows[0].Selected || got.Rows[0].Record["undo"] != edits {
			t.Errorf("what the draft changes, for %s: %+v", p.email, got)
		}
		here, there = rowsOf(t, p, "wiki.draft.details", obj{"draft": draft, "rows": "open"}), rowsOf(t, p, "wiki.draft.details", obj{"draft": draft, "rows": "open", "zone": "Asia/Kathmandu"})
		if !strings.HasPrefix(here.Note, "Last changed ") || !strings.HasPrefix(there.Note, "Last changed ") || here.Note == there.Note {
			t.Errorf("when the draft changed, for %s: %q and %q", p.email, here.Note, there.Note)
		}
		if got := rowsOf(t, p, "wiki.repos", obj{"rows": true}); got.Total != 0 || got.Listed {
			t.Errorf("%s is offered to send the wiki to the index: %+v", p.email, got)
		}
		refused(t, p, "wiki.search.reports", obj{}, "403")
		if got := rowsOf(t, p, "wiki.pdf.outline", obj{"folder": "guides", "rows": true}); len(got.Rows) == 0 {
			t.Errorf("what %s can print: %+v", p.email, got)
		}
		if got := rowsOf(t, p, "wiki.search.query", obj{"rows": "hits", "mode": "title", "query": "watch"}); len(got.Rows) == 0 {
			t.Errorf("what %s finds: %+v", p.email, got)
		}
	}
	if got := rowsOf(t, w.eli, "wiki.draft.publish_check", obj{"draft": draft, "rows": true}); !got.Ready || got.Stop != "" {
		t.Errorf("before a publish: %+v", got)
	}
	if got := rowsOf(t, w.eli, "wiki.people", obj{"rows": true, "query": "emma"}); !got.Listed || got.Rows[0].Detail != w.emma.email {
		t.Errorf("who can have the draft: %+v", got)
	}
	refused(t, w.rita, "wiki.people", obj{"rows": true}, "403")
	rowsOf(t, w.eli, "wiki.problems", obj{"draft": draft, "rows": true})
	rowsOf(t, w.eli, "wiki.translations", obj{"rows": "files"})
	if got := rowsOf(t, w.eli, "wiki.guide.create", obj{"draft": draft, "title": "On watch"}); got.Path == "" || got.Draft != draft {
		t.Errorf("a guide is made: %+v", got)
	}
	for _, p := range []*person{w.pat, w.op} { // they have wiki.reindex
		if got := rowsOf(t, p, "wiki.repos", obj{"rows": true}); got.Total != 1 || !got.Listed {
			t.Errorf("the wikis to send to the index, for %s: %+v", p.email, got)
		}
	}
}
