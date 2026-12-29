package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni/plugin"
)

// heard records wiki.changed events. onEvent runs while the event is being
// published, so what it reads is what a subscriber could read at the earliest.
type heard struct {
	t       *testing.T
	events  []changeEvent
	onEvent func(changeEvent)
}

func listen(t *testing.T, s *server) *heard {
	t.Helper()
	h := &heard{t: t}
	s.publish = func(_ context.Context, eventType string, payload any) error {
		ev, ok := payload.(changeEvent)
		if eventType != "wiki.changed" || !ok {
			t.Errorf("published %s %T", eventType, payload)
		}
		h.events = append(h.events, ev)
		if h.onEvent != nil {
			h.onEvent(ev)
		}
		return nil
	}
	return h
}

// take returns the events since the last take.
func (h *heard) take() []changeEvent {
	out := h.events
	h.events = nil
	return out
}

func (h *heard) none(what string) {
	h.t.Helper()
	if got := h.take(); len(got) != 0 {
		h.t.Errorf("%s announced %+v", what, got)
	}
}

// pageBody is wiki.page's body, "" when it answers an error.
func pageBody(s *server, draft, path string) string {
	raw, _ := json.Marshal(map[string]string{"draft": draft, "path": path})
	out, err := s.page(context.Background(), raw)
	if err != nil {
		return ""
	}
	var resp pageResponse
	_ = json.Unmarshal(out, &resp)
	return resp.Body
}

func treeOf(t *testing.T, s *server, draft string) string {
	t.Helper()
	return string(callHandler(t, s.tree, map[string]any{"draft": draft}))
}

func TestChanged_TrunkReload(t *testing.T) {
	s, r := wtServer(t, map[string]string{"a.md": page("A", "one")})
	h := listen(t, s)

	callHandler(t, s.refresh, map[string]any{})
	h.none("a refresh that found nothing new")

	r.land("", map[string]*string{"a.md": str(page("A", "two")), "b.md": str(page("Bee", ""))})
	h.onEvent = func(changeEvent) {
		if !strings.Contains(pageBody(s, "", "a.md"), "two") || !strings.Contains(treeOf(t, s, ""), "Bee") {
			t.Error("announced before wiki.page and wiki.tree answered the new state")
		}
	}
	callHandler(t, s.refresh, map[string]any{})
	got := h.take()
	if len(got) != 1 || got[0].Draft != "" || got[0].Head != r.heads[""] || !slices.Equal(got[0].Paths, []string{"a.md", "b.md"}) {
		t.Fatalf("events = %+v", got)
	}
	h.onEvent = nil

	// A commit that changes no page (an image) is still news, with no paths.
	r.land("", nil)
	callHandler(t, s.refresh, map[string]any{})
	if got := h.take(); len(got) != 1 || got[0].Paths != nil {
		t.Errorf("head-only change: %+v", got)
	}

	// Many paths are not listed.
	many := map[string]*string{}
	for i := range maxEventPaths + 1 {
		many[fmt.Sprintf("m%d.md", i)] = str(page("M", ""))
	}
	r.land("", many)
	callHandler(t, s.refresh, map[string]any{})
	if got := h.take(); len(got) != 1 || got[0].Paths != nil {
		t.Errorf("many paths: %+v", got)
	}

	s.src = failingList{s.src}
	if err := callHandlerErr(t, s.refresh, map[string]any{}); err == nil {
		t.Fatal("refresh of an unlistable store succeeded")
	}
	h.none("a failed reload")
}

// failingList is a store that cannot be listed.
type failingList struct{ backend.Store }

func (failingList) List(context.Context) ([]backend.FileMeta, error) { return nil, errors.New("down") }

func TestChanged_FirstLoad(t *testing.T) {
	r := newWtRepo(map[string]string{"a.md": page("A", "")})
	s := &server{src: r.at("")}
	h := listen(t, s)
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	if got := h.take(); len(got) != 1 || got[0].Head != "trunk-0" || got[0].Paths != nil {
		t.Fatalf("events = %+v", got)
	}
}

func TestChanged_Drafts(t *testing.T) {
	s, r := wtServer(t, map[string]string{"a.md": page("A", "one")})
	h := listen(t, s)

	h.onEvent = func(ev changeEvent) {
		if !strings.Contains(pageBody(s, ev.Draft, "a.md"), "two") {
			t.Error("a save was announced before wiki.page answered it")
		}
	}
	saved := saveEnforced(t, s, map[string]any{"message": "Edit", "files": []map[string]any{
		{"path": "a.md", "body": "two\n", "base_version": ver(page("A", "one"))},
	}})
	got := h.take()
	if len(got) != 1 || got[0].Draft != saved.Draft || got[0].Head != saved.Commit || !slices.Equal(got[0].Paths, []string{"a.md"}) {
		t.Fatalf("save events = %+v (%+v)", got, saved)
	}
	h.onEvent = nil
	draft := saved.Draft

	for name, req := range map[string]map[string]any{
		"an invalid save": {"message": "x", "draft": draft, "files": []map[string]any{{"path": "a.md", "body": "[x](nope.md)\n"}}},
		"a stale save":    {"message": "x", "draft": draft, "files": []map[string]any{{"path": "a.md", "body": "three\n", "base_version": ver(page("A", "one"))}}},
	} {
		if out := saveEnforced(t, s, req); out.Status == statusSaved {
			t.Fatalf("%s saved", name)
		}
		h.none(name)
	}

	one := func(what, id string, ready func() bool, call func()) {
		t.Helper()
		h.onEvent = func(changeEvent) {
			if ready != nil && !ready() {
				t.Errorf("%s was announced before it could be read", what)
			}
		}
		call()
		h.onEvent = nil
		if got := h.take(); len(got) != 1 || got[0].Draft != id || got[0].Paths != nil {
			t.Errorf("%s events = %+v", what, got)
		}
	}
	read := func(handler func(context.Context, []byte) ([]byte, error), want string) func() bool {
		return func() bool {
			return strings.Contains(string(callHandler(t, handler, map[string]any{"draft": draft})), want)
		}
	}
	one("comment", draft, read(s.draftComments, "looks good"), func() {
		callHandler(t, s.draftComment, map[string]any{"draft": draft, "comment": "looks good"})
	})
	one("assign", draft, read(s.draftDetails, "bo@example.com"), func() {
		callHandler(t, s.draftAssign, map[string]any{"draft": draft, "assignee": "bo@example.com"})
	})
	var created struct{ ID string }
	h.onEvent = func(ev changeEvent) { treeOf(t, s, ev.Draft) }
	if err := json.Unmarshal(callHandler(t, s.draftCreate, map[string]any{"name": "New"}), &created); err != nil {
		t.Fatal(err)
	}
	if got := h.take(); len(got) != 1 || got[0].Draft != created.ID {
		t.Errorf("create events = %+v", got)
	}
	one("discard", created.ID, func() bool { return r.drafts[created.ID] == nil }, func() {
		callHandler(t, s.draftDiscardAny, map[string]any{"draft": created.ID})
	})

	r.discardErr = errors.New("no")
	if err := callHandlerErr(t, s.draftDiscardAny, map[string]any{"draft": draft}); err == nil {
		t.Fatal("discard succeeded")
	}
	if err := callHandlerErr(t, s.draftComment, map[string]any{"draft": "gone", "comment": "x"}); err == nil {
		t.Fatal("comment on no draft succeeded")
	}
	h.none("a failed discard or comment")
}

func TestChanged_Publish(t *testing.T) {
	s, r := wtServer(t, map[string]string{"a.md": page("A", "one")})
	r.newDraft("d", "ana@example.com", map[string]*string{"a.md": str(page("A", "two"))})
	h := listen(t, s)

	r.publishErr = errors.New("push refused")
	if err := callHandlerErr(t, s.draftPublish, map[string]any{"draft": "d"}); err == nil {
		t.Fatal("publish succeeded")
	}
	h.none("a failed publish")
	r.publishErr = nil

	h.onEvent = func(ev changeEvent) {
		if !strings.Contains(pageBody(s, "", "a.md"), "two") {
			t.Errorf("%+v was announced before the published page could be read", ev)
		}
	}
	callHandler(t, s.draftPublish, map[string]any{"draft": "d"})
	got := h.take()
	if len(got) != 2 || got[0].Draft != "" || !slices.Equal(got[0].Paths, []string{"a.md"}) || got[1].Draft != "d" {
		t.Fatalf("publish events = %+v", got)
	}
}

// A publish that fails to be announced, or a server without a publisher, still
// does its work.
func TestChanged_PublishErrorIsNotFatal(t *testing.T) {
	s, r := wtServer(t, map[string]string{"a.md": page("A", "")})
	s.publish = func(context.Context, string, any) error { return errors.New("channel not declared") }
	r.land("", map[string]*string{"b.md": str(page("B", ""))})
	callHandler(t, s.refresh, map[string]any{})
}

// Every wiki role hears wiki.changed; those who may save a page, and no reader,
// may edit it together on doc.wiki.*; the same holds for the scoped channels of a
// repository of a group. The plugin may publish wiki.changed, and the
// fragment declares both, to be granted.
func TestRoles_Channels(t *testing.T) {
	tmpls, err := plugin.LoadRoles("roles.txt")
	if err != nil {
		t.Fatal(err)
	}
	const changed = "subscribe channel:wiki.changed, subscribe channel:wiki.repo.*"
	const together = "subscribe channel:doc.wiki.*, write channel:doc.wiki.*, subscribe channel:doc.wiki_repo.*, write channel:doc.wiki_repo.*"
	want := map[string]string{"wiki_reader": changed, "wiki_editor": changed + ", " + together, "wiki_publisher": changed + ", " + together,
		"wiki_viewer": changed, "wiki_drafter": changed + ", " + together}
	for _, tm := range tmpls {
		var got []string
		for _, g := range tm.Grants {
			if strings.HasPrefix(g.Resource, "channel:") {
				got = append(got, g.Action+" "+g.Resource)
			}
		}
		if strings.Join(got, ", ") != want[tm.Name] {
			t.Errorf("%s holds %q, want %q", tm.Name, got, want[tm.Name])
		}
	}
	if raw, err := os.ReadFile("permissions.txt"); err != nil || !strings.Contains(string(raw), "\nwrite channel:wiki.changed\nwrite channel:wiki.repo.*\n") {
		t.Errorf("permissions.txt does not let the plugin publish wiki.changed (%v)", err)
	}
	declared := regexp.MustCompile(`(?m)^channel (\S+) ".*" \{\n  access (\w+)\n\}$`).FindAllStringSubmatch(vocabulary, -1)
	var access []string
	for _, d := range declared {
		access = append(access, d[1]+" "+d[2])
	}
	if strings.Join(access, ", ") != "wiki.changed granted, doc.wiki.* granted, wiki.repo.* scoped, doc.wiki_repo.* scoped" {
		t.Errorf("wiki.dsl declares %q", declared)
	}
}
