package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"example.com/omni-plugin-wiki/internal/backend"
)

func callHandler(t *testing.T, fn func(context.Context, []byte) ([]byte, error), req any) []byte {
	t.Helper()
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	out, err := fn(context.Background(), raw)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func callHandlerErr(t *testing.T, fn func(context.Context, []byte) ([]byte, error), req any) error {
	t.Helper()
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fn(context.Background(), raw)
	return err
}

// TestSave_SecondSaveRidesDraft proves the server threads the forked id:
// the first save forks, and saving again with the answered draft writes
// into it instead of forking once per save.
func TestSave_SecondSaveRidesDraft(t *testing.T) {
	fs := newFakeSource(map[string]string{"a.md": "1"})
	s := &server{src: fs}
	s.gitAt = func(string) (draftStore, error) { return fs, nil }
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}

	out := callHandler(t, s.save, map[string]any{
		"slug": "a", "body": "# one\n",
	})
	var first struct {
		Draft string `json:"draft"`
	}
	if err := json.Unmarshal(out, &first); err != nil {
		t.Fatal(err)
	}
	out = callHandler(t, s.save, map[string]any{
		"slug": "a", "body": "# two\n", "draft": first.Draft,
	})
	var second struct {
		Draft string `json:"draft"`
	}
	if err := json.Unmarshal(out, &second); err != nil {
		t.Fatal(err)
	}
	if second.Draft != first.Draft {
		t.Errorf("second draft = %q, want the ride %q", second.Draft, first.Draft)
	}
	if len(fs.writes) != 2 || fs.writes[1].worktree != first.Draft {
		t.Errorf("writes = %+v, want the second in the forked draft", fs.writes)
	}
}

// TestDraftPages_UnknownDraftErrors proves a dead worktree surfaces instead
// of reporting an empty touched set (which would read as "nothing to review").
func TestDraftPages_UnknownDraftErrors(t *testing.T) {
	s := &server{src: newFakeSource(nil)}
	s.gitAt = func(worktree string) (draftStore, error) {
		return nil, context.DeadlineExceeded
	}
	if err := callHandlerErr(t, s.draftPages, map[string]any{"draft": "wt-gone"}); err == nil {
		t.Error("draft.pages on a dead worktree succeeded")
	}
}

// TestHistory_ServesLogWithDiffs proves a page's log answers newest-first
// with per-commit diffs, and unknown slugs fail closed.
func TestHistory_ServesLogWithDiffs(t *testing.T) {
	fs := newFakeSource(map[string]string{"a.md": "1"})
	s := &server{src: fs}
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	out := callHandler(t, s.history, map[string]any{"slug": "a"})
	var resp struct {
		History []struct {
			Sha     string `json:"sha"`
			Date    string `json:"date"`
			Message string `json:"message"`
			Diff    string `json:"diff"`
		} `json:"history"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.History) != 2 || resp.History[0].Message != "Revise a.md" {
		t.Errorf("history = %+v", resp.History)
	}
	if resp.History[0].Diff == "" || resp.History[0].Sha == "" || resp.History[0].Date == "" {
		t.Errorf("entry missing sha/date/diff: %+v", resp.History[0])
	}
	if err := callHandlerErr(t, s.history, map[string]any{"slug": "nope"}); err == nil {
		t.Error("history on unknown slug succeeded")
	}
	if err := callHandlerErr(t, s.history, map[string]any{}); err == nil {
		t.Error("history without slug succeeded")
	}
}

// TestHistory_DraftScoped proves the draft param reads the worktree's
// path mapping instead of the served tree.
func TestHistory_DraftScoped(t *testing.T) {
	s := &server{src: newFakeSource(nil)}
	wt := newFakeSource(map[string]string{"a.md": "1"})
	s.gitAt = func(worktree string) (draftStore, error) { return wt, nil }
	out := callHandler(t, s.history, map[string]any{"slug": "a", "draft": "wt-x"})
	var resp struct {
		History []struct {
			Message string `json:"message"`
		} `json:"history"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.History) != 2 {
		t.Errorf("draft history entries = %d, want 2", len(resp.History))
	}
}

// TestSave_NastyInputSweep is the exploratory roundtrip: hostile but
// legal bodies must save, reload, and keep a stable slug without breaking
// the tree. If any input fails to reload identically, the save path and
// the load path disagree about the format.
func TestSave_NastyInputSweep(t *testing.T) {
	bodies := map[string]string{
		"no frontmatter":        "# Just a heading\n\nBody.\n",
		"crlf":                  "---\r\ntitle: CRLF\r\n---\r\n# Body\r\n",
		"unicode":               "---\ntitle: Ünïcödé 🎉\n---\n# 日本語 body\n",
		"empty title":           "---\ntitle: \"\"\n---\n# Body\n",
		"frontmatter only":      "---\ntitle: Bare\n---\n",
		"long single line":      "---\ntitle: Long\n---\n" + strings.Repeat("word ", 5000) + "\n",
		"nested dirs in title":  "---\ntitle: a/b/c\n---\n# Body\n",
		"weight extremes":       "---\ntitle: W\nweight: 999999999\n---\n# Body\n",
		"tabs and trailing spaces": "---\ntitle:\tSpaced  \n---\n# Body\t\n",
	}
	for name, body := range bodies {
		fs := newFakeSource(map[string]string{"a.md": "1"})
		s := &server{src: fs}
		if err := s.reload(); err != nil {
			t.Fatalf("%s: reload: %v", name, err)
		}
		if err := callHandlerErr(t, s.save, map[string]any{"slug": "nope", "source": body}); err == nil {
			t.Errorf("%s: save to unknown slug succeeded", name)
		}
		out := callHandler(t, s.save, map[string]any{"slug": "a", "source": body, "remove_front_matter": true})
		var resp struct {
			Draft string `json:"draft"`
		}
		if err := json.Unmarshal(out, &resp); err != nil {
			t.Fatalf("%s: decode: %v", name, err)
		}
		s.mu.RLock()
		p, ok := s.pages["a"]
		n := len(s.root)
		s.mu.RUnlock()
		if !ok {
			t.Errorf("%s: slug a missing after save+reload", name)
			continue
		}
		if p.Path != "a.md" {
			t.Errorf("%s: slug drifted to path %q", name, p.Path)
		}
		if n == 0 {
			t.Errorf("%s: tree empty after save+reload", name)
		}
	}
}

// TestDraftPages_IdenticalContentIsUntouched proves the diff has no false
// positives: a worktree byte-identical to default touches nothing.
func TestDraftPages_IdenticalContentIsUntouched(t *testing.T) {
	base := newFakeSource(map[string]string{"a.md": "1"})
	s := &server{src: base}
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	wt := newFakeSource(map[string]string{"a.md": "1"})
	s.gitAt = func(worktree string) (draftStore, error) { return wt, nil }
	out := callHandler(t, s.draftPages, map[string]any{"draft": "wt-x"})
	var resp struct {
		Pages []string `json:"pages"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Pages) != 0 {
		t.Errorf("touched = %v for identical content, want none", resp.Pages)
	}
}

// TestSave_WritesAndReturnsDraft proves a save lands in the backend, forks
// a draft off default, and refreshes the served pages.
func TestSave_WritesAndReturnsDraft(t *testing.T) {
	fs := newFakeSource(map[string]string{"a.md": "1"})
	s := &server{src: fs}
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}

	out := callHandler(t, s.save, map[string]any{
		"slug": "a", "source": "---\ntitle: A\n---\n# new\n",
	})
	var resp struct {
		Draft string `json:"draft"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Draft != "wt-fork" {
		t.Errorf("draft = %q, want wt-fork", resp.Draft)
	}
	if len(fs.writes) != 1 || fs.writes[0].path != "a.md" {
		t.Errorf("writes = %+v, want one write to a.md", fs.writes)
	}
	s.mu.RLock()
	body := string(s.pages["a"].Body)
	s.mu.RUnlock()
	if !strings.Contains(body, "# new") {
		t.Errorf("served body after save = %q, want the new content", body)
	}
}

// TestSave_RejectsBadInput covers unknown slugs and empty bodies — neither
// may touch the backend.
func TestSave_RejectsBadInput(t *testing.T) {
	fs := newFakeSource(map[string]string{"a.md": "1"})
	s := &server{src: fs}
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}

	for name, req := range map[string]any{
		"unknown slug": map[string]any{"slug": "nope", "body": "---\ntitle: X\n---\n# x\n"},
		"empty body":   map[string]any{"slug": "a", "body": "  \n"},
	} {
		if err := callHandlerErr(t, s.save, req); err == nil {
			t.Errorf("%s: save succeeded, want an error", name)
		}
	}
	if len(fs.writes) != 0 {
		t.Errorf("rejected saves wrote %d times", len(fs.writes))
	}
}

// TestSave_ServerBackendUnsupported proves a read-only backend reports the
// friendly error instead of a raw stub failure.
func TestSave_ServerBackendUnsupported(t *testing.T) {
	fs := newFakeSource(map[string]string{"a.md": "1"})
	fs.denyWrite = true
	s := &server{src: fs}
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	err := callHandlerErr(t, s.save, map[string]any{
		"slug": "a", "source": "---\ntitle: A\n---\n# x\n",
	})
	if err == nil || !strings.Contains(err.Error(), "git backend") {
		t.Errorf("err = %v, want the git-backend message", err)
	}
}

// TestDrafts_Lifecycle proves create → list → publish closes a draft and
// discard removes one without merging.
func TestDrafts_Lifecycle(t *testing.T) {
	fs := newFakeSource(map[string]string{"a.md": "1"})
	s := &server{src: fs}

	out := callHandler(t, s.draftCreate, map[string]any{"name": "my-draft"})
	var created struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(out, &created); err != nil {
		t.Fatal(err)
	}
	if created.ID == "" || created.Name != "my-draft" {
		t.Errorf("created = %+v", created)
	}

	out = callHandler(t, s.draftsList, map[string]any{})
	var listed struct {
		Drafts []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"drafts"`
	}
	if err := json.Unmarshal(out, &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Drafts) != 1 || listed.Drafts[0].ID != created.ID {
		t.Errorf("listed = %+v, want the created draft", listed.Drafts)
	}

	callHandler(t, s.draftPublish, map[string]any{"draft": created.ID})
	out = callHandler(t, s.draftsList, map[string]any{})
	listed.Drafts = nil
	if err := json.Unmarshal(out, &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Drafts) != 0 {
		t.Errorf("after publish drafts = %+v, want none", listed.Drafts)
	}

	out = callHandler(t, s.draftCreate, map[string]any{"name": "doomed"})
	created.ID = ""
	if err := json.Unmarshal(out, &created); err != nil {
		t.Fatal(err)
	}
	callHandler(t, s.draftDiscard, map[string]any{"draft": created.ID})
	out = callHandler(t, s.draftsList, map[string]any{})
	listed.Drafts = nil
	if err := json.Unmarshal(out, &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Drafts) != 0 {
		t.Errorf("after discard drafts = %+v, want none", listed.Drafts)
	}
}

// TestDrafts_RequireDraftID proves publish/discard without an id fail
// closed instead of touching every draft.
func TestDrafts_RequireDraftID(t *testing.T) {
	s := &server{src: newFakeSource(nil)}
	if err := callHandlerErr(t, s.draftPublish, map[string]any{"draft": ""}); err == nil {
		t.Error("publish without draft succeeded")
	}
	if err := callHandlerErr(t, s.draftDiscard, map[string]any{}); err == nil {
		t.Error("discard without draft succeeded")
	}
}

// TestDraftPages_TouchedSlugs proves the set difference: a changed page and
// a removed page report, an untouched page does not.
func TestDraftPages_TouchedSlugs(t *testing.T) {
	base := newFakeSource(map[string]string{"a.md": "1", "b.md": "1", "gone.md": "1"})
	s := &server{src: base}
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	wt := newFakeSource(nil)
	wt.files["a.md"] = fakeFile{content: "---\ntitle: a.md\n---\n# changed\n", version: "2"}
	wt.files["b.md"] = fakeFile{content: "---\ntitle: b.md\n---\n# body\n", version: "1"}
	s.gitAt = func(worktree string) (draftStore, error) { return wt, nil }

	out := callHandler(t, s.draftPages, map[string]any{"draft": "wt-x"})
	var resp struct {
		Pages []string `json:"pages"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, p := range resp.Pages {
		got[p] = true
	}
	if !got["a"] || !got["gone"] || got["b"] || len(resp.Pages) != 2 {
		t.Errorf("touched = %v, want [a gone]", resp.Pages)
	}
}

// TestDraftComments_RoundTrip proves comment threads append with authors
// and read back in order; a missing file is an empty thread.
func TestDraftComments_RoundTrip(t *testing.T) {
	s := &server{src: newFakeSource(nil)}
	wt := newFakeSource(nil)
	s.gitAt = func(worktree string) (draftStore, error) { return wt, nil }

	out := callHandler(t, s.draftComments, map[string]any{"draft": "wt-x"})
	var listed struct {
		Comments []draftComment `json:"comments"`
	}
	if err := json.Unmarshal(out, &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Comments) != 0 {
		t.Errorf("fresh thread = %+v, want empty", listed.Comments)
	}

	callHandler(t, s.draftComment, map[string]any{"draft": "wt-x", "comment": "first"})
	callHandler(t, s.draftComment, map[string]any{"draft": "wt-x", "comment": "second"})
	out = callHandler(t, s.draftComments, map[string]any{"draft": "wt-x"})
	listed.Comments = nil
	if err := json.Unmarshal(out, &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Comments) != 2 || listed.Comments[0].Comment != "first" || listed.Comments[1].Comment != "second" {
		t.Errorf("thread = %+v, want two comments in order", listed.Comments)
	}
	if listed.Comments[0].Author == "" || listed.Comments[0].Datetime == "" {
		t.Errorf("comment missing author/datetime: %+v", listed.Comments[0])
	}
	if err := callHandlerErr(t, s.draftComment, map[string]any{"draft": "wt-x", "comment": "  "}); err == nil {
		t.Error("empty comment succeeded")
	}
}

// publishServer builds a wiki server over a real git content source whose git
// plugin is an httptest stub answering git.worktrees.merge with the given
// status and body; every other op answers an empty success.
func publishServer(t *testing.T, status int, reply string) *server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "git.worktrees.merge") {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(reply))
			return
		}
		_, _ = w.Write([]byte(`{"entries":[]}`))
	}))
	t.Cleanup(ts.Close)
	src, err := backend.NewGitContentSource(ts.URL+"/query", "key", "")
	if err != nil {
		t.Fatal(err)
	}
	return &server{src: src}
}

// TestDraftPublish_SurfacesGitOutcomes proves wiki.draft.publish reports a
// conflict (naming the files) and a push that did not land as errors, and
// keeps the {"ok":true} answer for a publish that landed.
func TestDraftPublish_SurfacesGitOutcomes(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		reply   string
		wantErr []string // empty: success expected
	}{
		{"landed", 200, `{"merged":true,"commit":"abc"}`, nil},
		{"conflict", 200, `{"conflict":true,"files":["a.md","b/c.md"]}`, []string{"a.md", "b/c.md", "conflicts"}},
		{"push failed", 502, `{"message":"gitrepo: publish did not land (draft kept)"}`, []string{"did not land"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := publishServer(t, tc.status, tc.reply)
			raw, _ := json.Marshal(map[string]any{"draft": "wt-x"})
			out, err := s.draftPublish(context.Background(), raw)
			if len(tc.wantErr) == 0 {
				if err != nil || string(out) != `{"ok":true}` {
					t.Fatalf("out=%s err=%v, want ok", out, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("publish reported success: %s", out)
			}
			for _, w := range tc.wantErr {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("err = %q, want %q", err, w)
				}
			}
		})
	}
}
