package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/pdf"
	"example.com/omni/plugin"
)

// The wiki of a repository whose pages are in a folder of their own
// (WIKI_CONTENT_DIR). Every page here is invented.

const portDir = "port-docs"

// portFiles is the repository: pages in port-docs, pictures and the archive
// beside it, and files that are none of the wiki's business.
func portFiles() map[string]string {
	return map[string]string{
		portDir + "/_index.md":                          page("Harbour", "[Home](/home/)"),
		portDir + "/home.md":                            page("Home", "[Tides](/guides/tides/) [Guides](/guides/) ![Map](/images/map.png)"),
		portDir + "/guides/_index.md":                   page("Guides", ""),
		portDir + "/guides/tides.md":                    page("Tides", "[Ferry](ferry.md) ![Quay](images/quay.png)"),
		portDir + "/guides/ferry.md":                    ferryText("north"),
		portDir + "/guides/book.md":                     page("Harbour book", "/home.md\n\n# On the water\n$/guides/tides.md\n/guides/ferry.md"),
		portDir + "/guides/images/quay.png":             "quay",
		"static/images/map.png":                         "map",
		"static/readme.md":                              page("Not a page", ""),
		"pdf/guides/ferry/2025-03-04_v1.9_imported.pdf": "%PDF-1.7 old",
		"README.md":                                     page("Read me", "[Nowhere](/nowhere/)"),
		"notes/stray.md":                                page("Stray", ""),
	}
}

// asked records the paths the git plugin is asked about, and stands in for its
// two calls that need file storage.
type asked struct {
	mu    sync.Mutex
	paths []string
}

func (a *asked) watch(g *gitRig) {
	g.answer = func(handler string, body []byte) any {
		var req struct {
			Worktree string  `json:"worktree"`
			Path     *string `json:"path"`
			FileID   string  `json:"file_id"`
			Prefix   string  `json:"prefix"`
			Ops      []struct {
				Path string `json:"path"`
			} `json:"ops"`
		}
		if json.Unmarshal(body, &req) != nil {
			return map[string]any{}
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		if req.Path != nil {
			a.paths = append(a.paths, *req.Path)
		}
		for _, op := range req.Ops {
			if op.Path != "" {
				a.paths = append(a.paths, op.Path)
			}
		}
		ref := "main"
		if req.Worktree != "" {
			ref = "garnish-draft/" + req.Worktree
		}
		switch {
		case handler == "git.export" && g.show(ref, *req.Path) == "":
			return map[string]any{"missing": true}
		case handler == "git.export":
			return map[string]any{"file_id": "export"}
		case handler == "git.write" && req.FileID != "":
			return map[string]any{"worktree": req.Worktree, "commit": "c"}
		}
		return nil
	}
}

// folderCall is one call of TestContentFolder_EveryHandler.
type folderCall struct {
	handler string
	ctx     context.Context
	req     map[string]any
	// want are texts the answer holds.
	want []string
	// needs, when set, is the reason the handler answers an error here.
	needs string
}

// TestContentFolder_EveryHandler is the rule that a handler sees the wiki's paths
// and no others: with the pages in a folder of the repository, every handler and
// tool is called, no answer names that folder, and everything the git plugin is
// asked for is in it or in one of the repository's own folders. A handler without
// a call here fails the test, so a new one is given its call.
func TestContentFolder_EveryHandler(t *testing.T) {
	g := newGitRigIn(t, portDir, portFiles())
	s := g.s
	pdfs := &fakePDFs{ids: map[string]string{}, data: map[string][]byte{}, stores: map[string]int{}}
	png := png1x1(t)
	s.pdfs, s.schedules, s.graph = pdfs, &fakeSchedules{}, &fakeGrants{}
	files := &fakeFiles{metas: map[string]fileMeta{"up": {groupID: "g1", size: int64(len(png)), confirmed: true}}, data: map[string][]byte{"up": png}}
	s.files = files
	s.drawPDF = func(_ context.Context, doc pdf.Document) ([]byte, error) {
		return []byte("%PDF-1.7 " + doc.Title), nil
	}
	s.keepFeedback = func(context.Context, feedbackRow) error { return nil }
	a := &asked{}
	a.watch(g)

	in := func(id plugin.Identity) context.Context {
		id.GroupIDs, id.BillingGroupID = []string{"g1"}, "g1"
		return plugin.WithIdentity(t.Context(), id)
	}
	editor := in(cam)
	draft := func(more map[string]any) map[string]any {
		out := map[string]any{"draft": "sop"}
		for k, v := range more {
			out[k] = v
		}
		return out
	}
	tides := page("Tides", "[Ferry](ferry.md) ![Quay](images/quay.png) High at noon.")
	ferry := ferryText("south")
	review := json.RawMessage(`{"v":1,"comments":[` + jComment("c1", "How high?") + `]}`)
	base := func(p string) string { return ver(portFiles()[portDir+"/"+p]) }

	calls := []folderCall{
		{"wiki.tree", editor, map[string]any{"include_hidden": true}, []string{`"page":"guides/_index.md"`, `"slug":"guides/tides"`, `"page":"_index.md"`}, ""},
		{"wiki.page", editor, map[string]any{"slug": "guides/tides"}, []string{`"path":"guides/tides.md"`}, ""},
		{"wiki.page", editor, map[string]any{"link": "/guides/", "from": "home.md"}, []string{`"path":"guides/_index.md"`}, ""},
		{"wiki.languages", editor, map[string]any{"path": "guides/tides.md"}, []string{`"path":"guides/tides.md"`, `"languages":[]`}, ""},
		{"wiki.refresh", editor, nil, nil, ""},
		{"wiki.meta_schema", editor, nil, nil, ""},
		{"wiki.page_path", editor, map[string]any{"folder": "guides", "title": "Tides"}, []string{`"path":"guides/tides-2.md"`}, ""},
		{"wiki.validate", editor, map[string]any{"files": []any{map[string]any{"path": "guides/tides.md", "source": tides + "[x](/gone/)"}}}, []string{`"path":"guides/tides.md"`, "broken_link"}, ""},
		{"wiki.inbound", editor, map[string]any{"paths": []string{"guides/tides.md"}}, []string{`"home.md"`}, ""},
		{"wiki.problems", editor, nil, []string{`"files":[`}, ""},
		{"wiki.image.read", editor, map[string]any{"slug": "guides/tides", "ref": "images/quay.png"}, []string{`"path":"guides/images/quay.png"`, `"file_id":"export"`}, ""},
		{"wiki.image.read", editor, map[string]any{"slug": "home", "ref": "/images/map.png"}, []string{`"path":"static/images/map.png"`, `"file_id":"export"`}, ""},
		{"wiki.image.upload", editor, map[string]any{"name": "x.png", "type": "image/png", "size": len(png)}, nil, ""},
		{"wiki.pdf", editor, map[string]any{"path": "guides/tides.md", "group_id": "g1"}, []string{`"left_out":[]`}, ""},
		{"wiki.pdf", editor, map[string]any{"path": "guides/ferry.md", "group_id": "g1", "archived": "2025-03-04_v1.9_imported.pdf"}, []string{`"name":"2025-03-04_v1.9_imported.pdf"`}, ""},
		{"wiki.pdf.outline", editor, map[string]any{"guide": "guides/book.md"}, []string{`"path":"home.md"`, `"path":"#On the water"`, `"path":"guides/ferry.md"`}, ""},
		{"wiki.pdf.outline", editor, map[string]any{"folder": "guides"}, []string{`"path":"guides/tides.md"`}, ""},
		{"wiki.guides", editor, nil, []string{`"guides":[]`}, ""},
		{"wiki.guide", editor, map[string]any{"path": "guides/port.manifest", "source": "guides/tides.md\n"}, []string{`"page":"guides/port.md"`, `"title":"Tides"`, `"file":"guides/tides.md"`}, ""},
		{"wiki.can_publish", editor, nil, nil, ""},
		{"wiki.access", editor, nil, nil, "a caller token"},
		{"wiki.improve", editor, map[string]any{"text": "teh"}, nil, "switched off"},
		{"wiki.autolink", editor, map[string]any{"text": "See the tides.", "path": "home.md"}, []string{`See the [tides](/guides/tides/).`}, ""},
		{"wiki.views.describe", editor, nil, nil, ""},
		{"wiki.save_many", editor, map[string]any{"message": "Work", "draft_name": "sop", "files": []any{
			map[string]any{"path": "guides/tides.md", "source": tides, "base_version": base("guides/tides.md")},
			map[string]any{"path": "guides/ferry.md", "source": ferry, "base_version": base("guides/ferry.md")},
		}}, []string{`"guides/tides.md":"` + ver(tides) + `"`, `"status":"saved"`}, ""},
		{"wiki.save_many", editor, draft(map[string]any{"message": "Again", "files": []any{
			map[string]any{"path": "guides/tides.md", "source": tides + "x", "base_version": base("guides/tides.md")},
		}}), []string{`"status":"stale"`, `"path":"guides/tides.md"`}, ""},
		{"wiki.save", editor, draft(map[string]any{"slug": "home", "source": page("Home", "[Tides](/guides/tides/)")}), []string{`"draft":"sop"`}, ""},
		{"wiki.tree", editor, draft(nil), []string{`"slug":"guides/tides"`}, ""},
		{"wiki.validate", editor, draft(map[string]any{"scope": "draft"}), []string{`"path":"guides/tides.md"`}, ""},
		{"wiki.draft.pages", editor, draft(nil), []string{`"guides/tides"`, `"home"`}, ""},
		{"wiki.drafts.list", editor, nil, []string{`"guides/tides.md"`}, ""},
		{"wiki.draft.details", editor, draft(nil), []string{`"path":"guides/tides.md"`}, ""},
		{"wiki.draft.assign", editor, draft(map[string]any{"assignee": "ana@example.com"}), nil, ""},
		{"wiki.draft.rename", editor, draft(map[string]any{"name": "Spring tides"}), []string{`"name":"Spring tides"`}, ""},
		{"wiki.people", editor, map[string]any{"query": "ana"}, []string{"Ana Example"}, ""},
		{"wiki.draft.comment", editor, draft(map[string]any{"comment": "Ready"}), nil, ""},
		{"wiki.draft.comments", editor, draft(nil), []string{"Ready"}, ""},
		{"wiki.review.write", editor, draft(map[string]any{"path": "guides/tides.md", "review": review}), []string{"How high?"}, ""},
		{"wiki.review.comment", editor, draft(map[string]any{"path": "guides/tides.md", "review": review}), nil, ""},
		{"wiki.review.read", editor, draft(map[string]any{"path": "guides/tides.md"}), []string{"How high?"}, ""},
		{"wiki.image.save", editor, draft(map[string]any{"slug": "guides/tides", "ref": "images/new.png", "upload": s.uploads.seal(uploadTicket{"up", camID, 1 << 40})}), []string{`"path":"guides/images/new.png"`, `"ref":"images/new.png"`}, ""},
		{"wiki.image.save", editor, draft(map[string]any{"slug": "guides/tides", "ref": "/images/new.png", "upload": s.uploads.seal(uploadTicket{"up", camID, 1 << 40})}), []string{`"path":"static/images/new.png"`}, ""},
		{"wiki.data.read", editor, draft(map[string]any{"path": "guides/none.csv"}), []string{`"path":"guides/none.csv"`, `"missing":true`}, ""},
		// A picture that is had is saved as wiki.image.save does, above.
		{"wiki.image.import", editor, draft(map[string]any{"slug": "guides/tides", "ref": "images/far", "url": "file:///etc/hosts"}), nil, "picture could not be fetched"},
		{"wiki.signatures.request", editor, draft(nil), nil, ""},
		{"wiki.signatures.state", in(ana), draft(nil), []string{`"path":"guides/ferry.md"`}, ""},
		{"wiki.sign", in(ana), nil, []string{`"status":"signed"`, `"path":"guides/ferry.md"`}, ""},
		{"wiki.sign.withdraw", in(ana), draft(map[string]any{"page": "guides/ferry.md"}), []string{`"page":"guides/ferry.md"`}, ""},
		{"wiki.sign", in(ana), nil, []string{`"status":"signed"`}, ""},
		{"wiki.sign", in(ben), nil, []string{`"status":"signed"`}, ""},
		{"wiki.draft.publish_check", editor, draft(nil), []string{`"draft":"sop"`}, ""},
		{"wiki.draft.sync", editor, draft(nil), nil, ""},
		{"wiki.draft.schedule", editor, draft(map[string]any{"publish_at": time.Now().Add(time.Hour)}), []string{`"status":"scheduled"`}, ""},
		{"wiki.draft.unschedule", editor, draft(nil), nil, ""},
		{"wiki.draft.publish", editor, draft(map[string]any{"statuses": true}), []string{`"status":"published"`}, ""},
		{"wiki.history", editor, map[string]any{"slug": "guides/ferry"}, []string{`diff --git a/guides/ferry.md b/guides/ferry.md`, `"name":"2025-03-04_v1.9_imported.pdf"`, `"source":"published"`, `"author":"seed"`}, ""},
		{"wiki.history.restore", editor, map[string]any{"slug": "guides/tides", "version": base("guides/tides.md")}, []string{`"status":"saved"`, `"guides/tides.md":"`}, ""},
		{"wiki.signatures.history", editor, map[string]any{"path": "guides/ferry.md"}, []string{anaMail}, ""},
		{"wiki.draft.create", editor, map[string]any{"name": "spare"}, []string{`"id":"spare"`}, ""},
		{"wiki.guide.create", editor, map[string]any{"draft": "spare", "title": "Night watch"}, []string{`"path":"night-watch.manifest"`}, ""},
		{"wiki.save_many", editor, map[string]any{"draft": "spare", "message": "Guides", "files": []any{
			map[string]any{"path": "guides/_index.md", "source": page("All guides", ""), "base_version": base("guides/_index.md")},
		}}, []string{`"status":"saved"`}, ""},
		{"wiki.draft.revert", editor, map[string]any{"draft": "spare", "paths": []string{"guides/_index.md"}}, nil, ""},
		{"wiki.signatures.unrequest", editor, map[string]any{"draft": "spare"}, nil, ""},
		{"wiki.draft.discard", editor, map[string]any{"draft": "spare"}, nil, ""},
		{"wiki.draft.create", editor, map[string]any{"name": "spare"}, nil, ""},
		{"wiki.draft.discard_any", editor, map[string]any{"draft": "spare"}, nil, ""},
		{"wiki.find_pages", editor, map[string]any{"query": "tides"}, []string{"(/guides/tides)", "`guides/tides.md`"}, ""},
		{"wiki.get_page", editor, map[string]any{"slug": "/guides/"}, []string{"(/guides/_index)"}, ""},
		{"wiki.search", editor, map[string]any{"query": "tides"}, nil, "not configured"},
		{"wiki.search.options", editor, nil, []string{`"smart":false`}, ""},
		{"wiki.search.query", editor, map[string]any{"mode": "word", "query": "tides"}, []string{`"path":"guides/tides.md"`}, ""},
		{"wiki.search.query", editor, map[string]any{"mode": "title", "query": "ferry", "exclude": []string{"guides/tides.md"}}, []string{`"path":"guides/ferry.md"`}, ""},
		{"wiki.search.answer", editor, map[string]any{"question": "When is high water?"}, nil, "WIKI_SEARCH_REPO_ID"},
		{"wiki.search.feedback", editor, map[string]any{"query": "tides", "comment": "Nothing."}, nil, ""},
		{"wiki.search.reports", editor, nil, nil, "keeps no feedback"},
		// A list of questions has the paths of wiki.search.answer's sources: sheet_test.go.
		{"wiki.sheet.rows", editor, nil, []string{`"may":false`}, ""},
		{"wiki.sheet.load", editor, map[string]any{"file": map[string]any{"name": "q.csv", "data": "V2hlbj8="}}, nil, "no model to write answers"},
		{"wiki.sheet.add", editor, nil, nil, "no model to write answers"},
		{"wiki.sheet.edit", editor, map[string]any{"row": "1", "question": "When is high water?"}, nil, "no model to write answers"},
		{"wiki.sheet.remove", editor, map[string]any{"all": true}, nil, "no model to write answers"},
		{"wiki.sheet.ask", editor, map[string]any{"row": "1"}, nil, "no model to write answers"},
		{"wiki.sheet.stop", editor, nil, nil, "no model to write answers"},
		{"wiki.sheet.how", editor, nil, nil, "no model to write answers"},
		{"wiki.sheet.file", editor, nil, nil, "no model to write answers"},
		// These need a second language: TestContentFolder_Translations.
		{"wiki.translations", editor, nil, nil, "one language"},
		{"wiki.translate", editor, nil, nil, "cannot translate"},
		{"wiki.translate.status", editor, nil, []string{`"jobs":[]`}, ""},
		{"wiki.translate.cancel", editor, map[string]any{"job": "x"}, nil, "no such translation"},
		{"wiki.translation.confirm", editor, map[string]any{"paths": []string{"guides/tides.md"}}, nil, "one language"},
		{"wiki.translation.guidance", editor, map[string]any{"lang": "de"}, nil, "one language"},
		{"wiki.get_page", editor, map[string]any{"slug": "/guides/tides/", "source": true}, []string{`"path":"guides/tides.md"`}, ""},
		{"wiki.grep", editor, map[string]any{"query": "Harbour book"}, []string{`"path":"guides/book.md"`, `"line":2`}, ""},
		{"wiki.get_history", editor, map[string]any{"path": "/guides/ferry/", "limit": 1}, []string{`diff --git a/guides/ferry.md b/guides/ferry.md`, `"truncated":true`}, ""},
		{"wiki.draft.create", editor, map[string]any{"name": "moor"}, nil, ""},
		{"wiki.save_page", editor, map[string]any{"draft": "moor", "path": "guides/moor.md", "content": page("Mooring", "[Gone](/gone/)"), "message": "Mooring"}, []string{`"path":"guides/moor.md"`, "broken_link"}, ""},
		{"wiki.list_drafts", editor, nil, []string{`"guides/moor.md"`}, ""},
		{"wiki.get_draft", editor, map[string]any{"draft": "moor"}, []string{`"path":"guides/moor.md"`, "broken_link"}, ""},
		{"wiki.plan_addition", in(cam), map[string]any{"text": "The quay is lit at night.", "path": "guides/tides.md"}, []string{`"path":"guides/tides.md"`}, ""},
		{"wiki.extract_additions", editor, map[string]any{"text": "The quay is lit at night."}, nil, ""},
		{"wiki.check_text", editor, map[string]any{"text": "Cheap!"}, nil, "WIKI_RULES_PAGE"},
		{"wiki.check_coverage", editor, map[string]any{"question": "When is high tide?", "answer": "At noon."}, nil, "not configured"},
		{"wiki.apply_addition", editor, map[string]any{"path": "guides/tides.md", "anchor_text": "High at noon.", "insertion": "Low at six."}, []string{`"path":"guides/tides.md"`, `"status":"suggested"`}, ""},
		{"wiki.apply_additions", editor, map[string]any{"additions": []any{map[string]any{"path": "guides/tides.md", "anchor_text": "High at noon.", "insertion": "Low at six."}}}, []string{`"path":"guides/tides.md"`}, ""},
		{"wiki.reindex", editor, nil, nil, "no search index"},
	}
	s.model = scripted(`{"path":"guides/tides.md","anchorText":"High at noon.","insertion":"The quay is lit at night.","claims":[]}`)

	handlers := map[string]plugin.HandleFunc{}
	registerWikiTools(toolCollector(handlers), s)
	for _, h := range s.handlers() {
		handlers[h.name] = h.fn
	}
	left := map[string]bool{}
	for name := range handlers {
		left[name] = true
	}
	for _, sp := range wikiToolSpecs() {
		left[sp.Name] = true
	}
	for i, c := range calls {
		what := fmt.Sprintf("call %d, %s", i, c.handler)
		fn := handlers[c.handler]
		if fn == nil {
			t.Fatalf("%s: no such handler", what)
		}
		delete(left, c.handler)
		req := c.req
		if c.handler == "wiki.sign" { // names the fingerprints as they are now
			id, _ := plugin.IdentityFromContext(c.ctx)
			req, c.ctx = g.signReq(t, "guides/ferry.md"), fresh(id)
		}
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(c.handler, "_addition") || c.handler == "wiki.extract_additions" || c.handler == "wiki.check_coverage" {
			c.ctx = plugin.WithCallerToken(c.ctx, "caller-tok") // they ask a model as the caller
		}
		out, err := fn(c.ctx, raw)
		if c.needs != "" {
			if err == nil || !strings.Contains(err.Error(), c.needs) {
				t.Errorf("%s: %v, want an error about %s", what, err, c.needs)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if strings.Contains(string(out), portDir) {
			t.Errorf("%s names the content folder: %s", what, out)
		}
		for _, w := range c.want {
			if !strings.Contains(string(out), w) {
				t.Errorf("%s answers %s, want %s in it", what, out, w)
			}
		}
		for _, other := range []string{"README", "stray", "Not a page"} {
			if strings.Contains(string(out), other) {
				t.Errorf("%s shows a file outside the wiki: %s", what, out)
			}
		}
	}
	for name := range left {
		t.Errorf("%s has no call here: add one, and see that its paths go through the store", name)
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.paths) == 0 {
		t.Fatal("nothing was asked of the git plugin")
	}
	for _, p := range a.paths {
		if !strings.HasPrefix(p, portDir+"/") && (!backend.IsRepoFolder(p) || strings.HasSuffix(p, ".md")) {
			t.Errorf("the git plugin was asked about %s", p)
		}
	}
	for _, p := range []string{portDir + "/guides/images/new.png", "static/images/new.png"} {
		if !slices.Contains(a.paths, p) {
			t.Errorf("no picture went to %s: %v", p, a.paths)
		}
	}
	// What landed is where the repository keeps it.
	g.wantFile(t, portDir+"/guides/tides.md", tides)
	g.wantSigned(t, portDir+"/guides/ferry.md")
	list := g.run(t, g.origin, "ls-tree", "-r", "--name-only", "main")
	if strings.Count(list, "pdf/guides/ferry/") != 2 || strings.Contains(list, "\nguides/") {
		t.Errorf("main holds\n%s", list)
	}
}

// wantFile fails unless origin's main has exactly text at path.
func (g *gitRig) wantFile(t *testing.T, path, text string) {
	t.Helper()
	if got := g.show("main", path); got != text {
		t.Errorf("%s on main is %q, want %q", path, got, text)
	}
}

// TestContentFolder_OutsideIsNotPublished proves a draft that also changes files
// outside the wiki, which only git can do, is not published through it, and that
// the draft still opens and names them nowhere as pages.
func TestContentFolder_OutsideIsNotPublished(t *testing.T) {
	g := newGitRigIn(t, portDir, portFiles())
	home := page("Home", "Moved.")
	req := map[string]any{"message": "Work", "draft_name": "sop", "files": []any{
		map[string]any{"path": "home.md", "source": home, "base_version": ver(portFiles()[portDir+"/home.md"])}}}
	if err := call(as(cam), g.s.saveMany, req, nil); err != nil {
		t.Fatal(err)
	}
	// A commit in the git plugin's own checkout of the draft, as another plugin's
	// or an operator's.
	var w string
	for line := range strings.Lines(g.run(t, filepath.Join(filepath.Dir(g.origin), "plugin", "main"), "worktree", "list", "--porcelain")) {
		if dir, ok := strings.CutPrefix(strings.TrimSpace(line), "worktree "); ok && filepath.Base(dir) == "sop" {
			w = dir
		}
	}
	if err := os.WriteFile(filepath.Join(w, "notes", "stray.md"), []byte("changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	g.run(t, w, "commit", "-q", "-am", "By hand")
	before := g.main(t)

	var d struct {
		Changes []changeOut `json:"changes"`
	}
	if err := call(as(cam), g.s.draftDetails, map[string]any{"draft": "sop"}, &d); err != nil || len(d.Changes) != 1 || d.Changes[0].Path != "home.md" {
		t.Errorf("the draft changes %+v, %v", d.Changes, err)
	}
	out, err := g.publish(nil)
	if err != nil || out.OK || out.Status != statusInvalid || !strings.Contains(out.Message, "notes/stray.md") {
		t.Errorf("publish: %+v, %v", out, err)
	}
	if g.main(t) != before {
		t.Error("something was published")
	}
}

// TestParseContentDir proves what WIKI_CONTENT_DIR may be, and how the language
// folders fit in it.
func TestParseContentDir(t *testing.T) {
	for in, want := range map[string]string{
		"": "", ".": "", "/": "", " /content/ ": "content", "./content": "content", "harbour docs/pages": "harbour docs/pages",
	} {
		if got, err := parseContentDir(in); err != nil || got != want {
			t.Errorf("%q is %q, %v", in, got, err)
		}
	}
	for _, bad := range []string{"../docs", "a//b", "a/../b", "static", "static/pages", "pdf", "_drafts"} {
		if _, err := parseContentDir(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}

	cfg, why := loadWikiConfigFrom(map[string]string{"WIKI_BACKEND": "git", "WIKI_CONTENT_DIR": "content/", "WIKI_LANGUAGE_FOLDERS": "content/en, content/de"})
	if why != "" || cfg.ContentDir != "content" {
		t.Fatalf("%+v, %s", cfg, why)
	}
	if !cfg.SignScope.Covers("en/tides.md") || cfg.SignScope.Covers("de/tides.md") {
		t.Errorf("scope %+v", cfg.SignScope)
	}
	if l := languagesOf(cfg.SignScope); l.Dir != "" || !slices.Equal(l.Codes, []string{"en", "de"}) {
		t.Errorf("languages %+v", l)
	}
	for name, c := range map[string]struct {
		values map[string]string
		want   string
	}{
		"languages from the wiki's root": {map[string]string{"WIKI_BACKEND": "git", "WIKI_CONTENT_DIR": "content", "WIKI_LANGUAGE_FOLDERS": "en, de"}, "content/en"},
		"languages elsewhere":            {map[string]string{"WIKI_BACKEND": "git", "WIKI_CONTENT_DIR": "content", "WIKI_LANGUAGE_FOLDERS": "other/en"}, "WIKI_LANGUAGE_FOLDERS"},
		"the server backend":             {map[string]string{"WIKI_BACKEND": "server", "WIKI_CONTENT_DIR": "content"}, "WIKI_BACKEND = git"},
		"a folder outside":               {map[string]string{"WIKI_BACKEND": "git", "WIKI_CONTENT_DIR": "../x"}, "WIKI_CONTENT_DIR"},
	} {
		if _, why := loadWikiConfigFrom(c.values); !strings.Contains(why, c.want) {
			t.Errorf("%s: reason %q, want %q in it", name, why, c.want)
		}
	}
}
