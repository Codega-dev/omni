//go:build e2e

package main

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// What an answer has to bring along, since a wiki role holds no grant outside the
// wiki: the names of the people in it, a PDF's bytes, and the screens.

// testScreens proves the plugins serve their own screens as installed, which is
// their program and nothing beside it.
func (w *world) testScreens(t *testing.T) {
	for _, name := range []string{"auth", "git", "wiki"} {
		beside, err := filepath.Glob(filepath.Join(w.dir, "bin", name, "*"))
		if err != nil || len(beside) != 1 {
			t.Errorf("beside the program: %v, %v", beside, err)
		}
	}
	screens := func(as *person, handler string, want ...string) {
		t.Helper()
		var out struct {
			Views []struct{ Kind, Source string }
		}
		as.must(t, handler, nil, &out)
		var kinds []string
		for _, v := range out.Views {
			if kinds = append(kinds, v.Kind); !strings.Contains(v.Source, ") Build() {") {
				t.Errorf("the screen %s is %q", v.Kind, v.Source)
			}
		}
		if slices.Sort(kinds); !slices.Equal(kinds, want) {
			t.Errorf("%s: screens %v, want %v", handler, kinds, want)
		}
	}
	screens(w.rita, "wiki.views.describe", "answer_sheet", "assign_draft", "draft_changes", "draft_list", "draft_publish", "drafts", "guides", "history", "languages", "page_history",
		"print_choice", "problems", "rename_draft", "search", "search_reports", "signatures", "sync_questions", "wiki_index")
	screens(w.op, "git.views.describe", "git", "repositories")
	screens(w.rita, "omni.views.describe", "access_tokens", "plugin_list", "server_log")
	refused(t, w.olga, "wiki.views.describe", nil, "403")
}

// testPeople proves the wiki names the people in an answer, those only, to
// somebody who may not look anybody up. Only Rita's account has a name.
func (w *world) testPeople(t *testing.T) {
	const path = "guides/setup.md"
	var users struct{ Users []struct{ ID string } }
	if err := w.emma.query(`query($ids: [UUID!]) { users(filter: {id: {_in: $ids}}) { id } }`, obj{"ids": []string{w.rita.id, w.eli.id}}, &users); err == nil && len(users.Users) > 0 {
		t.Fatalf("an editor reads accounts, so this proves nothing: %+v", users)
	}
	people := func(what string, raw json.RawMessage, want map[string]string) {
		t.Helper()
		var out struct{ People map[string]string }
		if err := json.Unmarshal(raw, &out); err != nil || !maps.Equal(out.People, want) {
			t.Errorf("%s names %v, want %v (%v)", what, out.People, want, err)
		}
		if strings.Contains(string(raw), "example.test") {
			t.Errorf("%s tells an address: %s", what, raw)
		}
	}
	rita := map[string]string{w.rita.id: "Rita Quay"}
	both := map[string]string{w.rita.id: "Rita Quay", w.eli.id: ""}

	draft := w.newDraft(t, w.eli, "Names")
	var raw json.RawMessage
	at := func(more obj) obj { more["draft"], more["path"] = draft, path; return more }
	w.emma.must(t, "wiki.review.read", at(obj{}), &raw)
	people("no review", raw, nil)
	w.rita.must(t, "wiki.review.comment", at(obj{"review": reviewOf([]string{aComment("p1", "Hm", "x")}, nil)}), &raw)
	people("wiki.review.comment", raw, rita)
	w.eli.must(t, "wiki.review.write", at(obj{"review": reviewOf(nil, []string{anInsert("p2", "old ", w.eli.id)})}), &raw)
	people("wiki.review.write", raw, both)
	w.emma.must(t, "wiki.review.read", at(obj{}), &raw)
	people("wiki.review.read", raw, both)
	var saved struct {
		Reviews map[string]json.RawMessage
	}
	src := harbour()[path]
	w.eli.must(t, "wiki.save_many", obj{"draft": draft, "message": "Settle", "files": []any{obj{"path": path, "source": src, "base_version": blobID(src),
		"review": reviewOf(nil, nil, "p2")}}}, &saved)
	people("wiki.save_many", saved.Reviews[path], rita)

	w.eli.must(t, "wiki.draft.assign", obj{"draft": draft, "assignee": strings.ToUpper(w.rita.email[:1]) + w.rita.email[1:]}, nil)
	w.rita.must(t, "wiki.draft.comment", obj{"draft": draft, "comment": "Ready?"}, nil)
	type row struct {
		ID, Creator, Assignee string
		CreatorName           string `json:"creator_name"`
		AssigneeName          string `json:"assignee_name"`
		CommentsText          string `json:"comments_text"`
	}
	check := func(what string, r row) {
		t.Helper()
		// Eli's account has no name: the address is all there is, as before.
		if r.Creator != w.eli.email || r.CreatorName != w.eli.email || r.AssigneeName != "Rita Quay" {
			t.Errorf("%s: %+v", what, r)
		}
	}
	var list struct{ Drafts []row }
	w.emma.must(t, "wiki.drafts.list", nil, &list)
	i := slices.IndexFunc(list.Drafts, func(r row) bool { return r.ID == draft })
	if i < 0 {
		t.Fatalf("drafts: %+v", list)
	}
	check("the list", list.Drafts[i])
	var d row
	w.emma.must(t, "wiki.draft.details", obj{"draft": draft}, &d)
	if check("the details", d); !strings.HasPrefix(d.CommentsText, "Rita Quay (") {
		t.Errorf("the comments: %q", d.CommentsText)
	}
	w.eli.must(t, "wiki.draft.discard", obj{"draft": draft}, nil)
}

// testPDF proves people get a page as a PDF by the wiki's grant alone.
func (w *world) testPDF(t *testing.T) {
	type answer struct {
		FileID    string `json:"file_id"`
		Name, URL string
		Pages     int
		ExpiresAt time.Time `json:"expires_at"`
	}
	const path = "guides/setup.md"
	print := func(p *person, req obj) answer {
		t.Helper()
		var a answer
		p.must(t, "wiki.pdf", req, &a)
		code, raw := fetchLink(t, a.URL)
		if code != http.StatusOK || !bytes.HasPrefix(raw, []byte("%PDF-")) || a.Pages < 1 {
			t.Errorf("%s gets %d, %d bytes, of %+v", p.email, code, len(raw), a)
		}
		if left := time.Until(a.ExpiresAt); left < 4*time.Minute || left > 5*time.Minute {
			t.Errorf("the link works for another %v", left)
		}
		if err := p.query(`query($id: ID!) { filesDownloadURL(id: $id) }`, obj{"id": a.FileID}, nil); err == nil {
			t.Errorf("%s reads Files, so this proves nothing", p.email)
		}
		return a
	}
	for _, p := range w.staff() {
		var out struct{ Groups []struct{ ID string } }
		if err := p.query(`{ groups(limit: 1) { id } }`, nil, &out); err == nil && len(out.Groups) > 0 {
			t.Errorf("%s reads groups, so a client could name one", p.email)
		}
	}
	first := print(w.rita, obj{"path": path})
	if first.Name != "Setup.pdf" {
		t.Errorf("it is called %q", first.Name)
	}
	if again := print(w.eli, obj{"path": path}); again.FileID != first.FileID {
		t.Error("the same page was drawn and kept twice")
	}
	print(w.pat, obj{"folder": "guides"})
	draft := w.newDraft(t, w.eli, "To print")
	if of := print(w.rita, obj{"path": path, "draft": draft}); of.FileID == first.FileID {
		t.Error("the draft's page is the published one's PDF")
	}
	w.eli.must(t, "wiki.draft.discard", obj{"draft": draft}, nil)

	refused(t, w.rita, "wiki.pdf", obj{"path": "guides/none.md"}, "502 NOT_FOUND")
	refused(t, w.rita, "wiki.pdf", obj{"path": path, "group_id": w.olga.id}, "502 NOT_FOUND")
	refused(t, w.olga, "wiki.pdf", obj{"path": path}, "403")
	refused(t, w.nobody, "wiki.pdf", obj{"path": path}, "401")
}
