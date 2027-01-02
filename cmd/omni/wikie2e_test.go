//go:build e2e

package main

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestWikiE2E runs the wiki the way a deployment does: omni and its auth, git
// and wiki plugins as separate processes over Postgres, people who sign in with
// a browser and hold nothing but one wiki role each, and a client that speaks
// HTTP and the subscription WebSocket. Nothing is faked on omni's side.
//
//	go test -tags e2e -count=1 -v -run TestWikiE2E ./cmd/omni/
//
// OMNI_E2E_DATABASE_URL names a Postgres server it may create databases on; it
// skips when there is none. See wikie2e_rig_test.go for what it cleans up.
func TestWikiE2E(t *testing.T) {
	e := newE2EEnv(t)
	t.Run("wiki", func(t *testing.T) { t.Parallel(); testWiki(t, e) })
	t.Run("upgrade", func(t *testing.T) { t.Parallel(); testUpgrade(t, e) })
}

// world is an install people use, with somebody of every kind.
type world struct {
	*operated
	rita      *person // reader, and the signer of policies/fuel.md
	eli, emma *person // editors
	pat       *person // publisher
	olga      *person // has an account and no role anywhere
	nobody    *person // has no credential
}

func (w *world) staff() []*person { return []*person{w.rita, w.eli, w.emma, w.pat} }

func mdPage(front, body string) string { return "---\n" + front + "\n---\n" + body + "\n" }

func pngBytes(w int) []byte {
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewGray(image.Rect(0, 0, w, 2)))
	return b.Bytes()
}

const (
	setupText = "Moor at pier one.\n\n![Pier](images/pier.png)\n\nThen see [the watch](watch.md)."
	fuelFront = "title: Fuel\nversion: \"1\"\nsignatures:\n  - rita@example.test"
)

// harbour is the published wiki every install starts with.
func harbour() map[string]string {
	return map[string]string{
		"_index.md":              mdPage("title: Harbour", "Start with [Setup](guides/setup.md)."),
		"guides/_index.md":       mdPage("title: Guides\nweight: 1", "How to."),
		"guides/setup.md":        mdPage("title: Setup", setupText),
		"guides/watch.md":        mdPage("title: Night watch", "Keep the light."),
		"guides/winter.md":       mdPage("title: Winter berth\nhidden: true", "Closed."),
		"guides/images/pier.png": string(pngBytes(3)),
		"old.md":                 mdPage("title: Old rules", "No smoking."),
		"policies/_index.md":     mdPage("title: Policies\nweight: 2", "Rules."),
		"policies/fuel.md":       mdPage(fuelFront, "Fuel by day."),
	}
}

// blobID is git's id of text, which is the version the wiki gives a page.
func blobID(text string) string {
	h := sha1.Sum(append([]byte(fmt.Sprintf("blob %d\x00", len(text))), text...))
	return hex.EncodeToString(h[:])
}

// --- answers ----------------------------------------------------------------------

type e2eReview struct {
	Version string
	Review  struct {
		Comments []struct {
			ID, Author, Text string
			At               int64
			Open             bool
		}
		Suggestions []struct {
			ID, By, Text string
			At           int64
		}
		Removed map[string]int64
	}
}

func (r e2eReview) ids() string {
	var out []string
	for _, c := range r.Review.Comments {
		out = append(out, c.ID)
	}
	for _, s := range r.Review.Suggestions {
		out = append(out, s.ID)
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

type e2eSaved struct {
	Status, Draft, Commit, Head string
	Created, Pushed             bool
	Versions                    map[string]string
	Stale                       []struct {
		Path           string
		BaseVersion    string `json:"base_version"`
		CurrentVersion string `json:"current_version"`
	}
	NewErrors []struct{ Path, Code string } `json:"new_errors"`
	Reviews   map[string]struct {
		Version string
		Review  json.RawMessage
	}
	ReviewError string `json:"review_error"`
}

type e2ePublished struct {
	Status, Commit, Message string
	OK                      bool
	Suggestions             []struct {
		Path  string
		Count int
	}
	Unsigned []struct {
		Path, Reason string
		Missing      []string
	}
}

type e2ePage struct{ Title, Path, Body, Source, Version, Head string }

type obj = map[string]any

func (w *world) page(t *testing.T, as *person, draft, path string) e2ePage {
	t.Helper()
	var out e2ePage
	as.must(t, "wiki.page", obj{"path": path, "draft": draft}, &out)
	return out
}

func (w *world) review(t *testing.T, as *person, draft, path string) e2eReview {
	t.Helper()
	var out e2eReview
	as.must(t, "wiki.review.read", obj{"path": path, "draft": draft}, &out)
	return out
}

func (w *world) save(t *testing.T, as *person, body obj) e2eSaved {
	t.Helper()
	var out e2eSaved
	as.must(t, "wiki.save_many", body, &out)
	return out
}

func (w *world) newDraft(t *testing.T, as *person, name string) string {
	t.Helper()
	var out struct{ ID string }
	as.must(t, "wiki.draft.create", obj{"name": name}, &out)
	return out.ID
}

func (w *world) publish(t *testing.T, as *person, draft string) e2ePublished {
	t.Helper()
	var out e2ePublished
	as.must(t, "wiki.draft.publish", obj{"draft": draft, "statuses": true}, &out)
	return out
}

// refs is every branch of the bare origin with its commit: all a write of
// anything can change there.
func (w *world) refs() string {
	return w.git(w.origin, "for-each-ref", "--format=%(refname) %(objectname)")
}

func jsonOf(t *testing.T, as *person, handler string, body any) string {
	t.Helper()
	var out json.RawMessage
	as.must(t, handler, body, &out)
	return string(out)
}

// refused checks that a call is refused with want ("status code").
func refused(t *testing.T, as *person, handler string, body any, want string) {
	t.Helper()
	if got := codeOf(as.call(handler, body, nil)); got != want {
		t.Errorf("%s as %s: %q, want %q", handler, as.email, got, want)
	}
}

// --- the wiki ------------------------------------------------------------------------

func newWorld(t *testing.T, o *operated) *world {
	t.Helper()
	w := &world{operated: o, nobody: &person{in: o.install, email: "nobody"}}
	// The provider knows what Rita is called, untidily, and of nobody else.
	o.idp.calls("rita@example.test", " Rita\u202e\n Quay ")
	w.rita = o.invite("rita@example.test", "wiki_reader")
	w.eli = o.invite("eli@example.test", "wiki_editor")
	w.emma = o.invite("emma@example.test", "wiki_editor")
	w.pat = o.invite("pat@example.test", "wiki_publisher")
	o.omni("signup-rule", "add", "--email", "olga@example.test", "--effect", "allow")
	w.olga = o.newPerson("olga@example.test")
	if err := w.olga.signIn("apikey"); err != nil {
		t.Fatalf("olga signs in: %v", err)
	}
	return w
}

func testWiki(t *testing.T, e *e2eEnv) {
	o := operate(t, e.newInstall(t, harbour()))
	o.newGroup("Harbour")
	o.enable()
	w := newWorld(t, o)
	for _, p := range []string{"auth", "git", "wiki"} {
		if row := o.plugin(o.op, p); row.Status != "ready" {
			t.Errorf("%s is %q", p, row.Status)
		}
	}
	o.run(t, "access", w.testAccess)
	o.run(t, "read", w.testRead)
	o.run(t, "screens", w.testScreens)
	o.run(t, "the server's pages", w.testServerPages)
	o.run(t, "the page of repositories", w.testGitPage)
	o.run(t, "the wiki's pages", w.testWikiPages)
	o.run(t, "people", w.testPeople)
	o.run(t, "pdf", w.testPDF)
	o.run(t, "draft", w.testDraft)
	o.run(t, "events", w.testEvents)
	o.run(t, "co-editing", w.testCoEditing)
	o.run(t, "review", w.testReview)
	o.run(t, "move and undo", w.testMoveAndUndo)
	o.run(t, "refusals", w.testRefusals)
	o.run(t, "images", w.testImages)
	o.run(t, "restart", w.testRestart)
	o.run(t, "signing", w.testSigning)
	o.run(t, "search", w.testSearch)
	o.run(t, "languages and guides", w.testLanguages) // the wiki is another one after it
	o.run(t, "translating", w.testTranslating)        // the last: it has a chat plugin after it
}

func (w *world) testAccess(t *testing.T) {
	for p, want := range map[*person]string{
		w.rita: `{"read":true,"edit":false,"publish":false,"improve":false}`,
		// Every editor also publishes, by the block in roles.txt that says so.
		w.eli:  `{"read":true,"edit":true,"publish":true,"improve":false}`,
		w.emma: `{"read":true,"edit":true,"publish":true,"improve":false}`,
		w.pat:  `{"read":true,"edit":true,"publish":true,"improve":false}`,
	} {
		if got := jsonOf(t, p, "wiki.access", nil); got != want {
			t.Errorf("%s: %s, want %s", p.email, got, want)
		}
	}
	refused(t, w.olga, "wiki.access", nil, "403")
	refused(t, w.nobody, "wiki.access", nil, "401")
	refused(t, &person{in: w.install, email: "a made-up key", key: "omni_" + strings.Repeat("0", 64)}, "wiki.access", nil, "401")
}

func (w *world) testRead(t *testing.T) {
	const (
		root   = `"root":{"slug":"_index","title":"Harbour","page":"_index.md"}`
		winter = `{"slug":"guides/winter","title":"Winter berth","hidden":true}`
	)
	tree := func(hidden string) string {
		return `{"nodes":[` +
			`{"slug":"guides/_index","title":"Guides","weight":1,"collapsed":true,"children":[{"slug":"guides/watch","title":"Night watch"},{"slug":"guides/setup","title":"Setup"}` + hidden + `],"folder":"guides","page":"guides/_index.md"},` +
			`{"slug":"policies/_index","title":"Policies","weight":2,"collapsed":true,"children":[{"slug":"policies/fuel","title":"Fuel"}],"folder":"policies","page":"policies/_index.md"},` +
			`{"slug":"old","title":"Old rules"}],` + root + `}`
	}
	for name, tc := range map[string]struct {
		body obj
		want string
	}{"published": {nil, tree("")}, "with hidden": {obj{"include_hidden": true}, tree("," + winter)}} {
		if got := jsonOf(t, w.rita, "wiki.tree", tc.body); got != tc.want {
			t.Errorf("tree, %s:\n got %s\nwant %s", name, got, tc.want)
		}
	}
	main := w.git(w.origin, "rev-parse", "main")
	for path, title := range map[string]string{"_index.md": "Harbour", "guides/_index.md": "Guides", "guides/setup.md": "Setup", "guides/winter.md": "Winter berth"} {
		src := harbour()[path]
		got := w.page(t, w.rita, "", path)
		if got.Title != title || got.Source != src || got.Version != blobID(src) || got.Head != main {
			t.Errorf("%s: %+v", path, got)
		}
	}
	refused(t, w.rita, "wiki.page", obj{"path": "guides/none.md"}, "502 NOT_FOUND")
	refused(t, w.rita, "wiki.history", obj{"path": "guides/none.md"}, "502 NOT_FOUND")
	refused(t, w.olga, "wiki.page", obj{"path": "_index.md"}, "403")
	refused(t, w.nobody, "wiki.tree", nil, "401")
}

func (w *world) testDraft(t *testing.T) {
	src := harbour()
	draft := w.newDraft(t, w.eli, "New season")
	branch := "refs/heads/garnish-draft/" + draft
	setup, watch, tides := mdPage("title: Setup", setupText+"\n\nAnd [the tides](tides.md)."), mdPage("title: Night watch", "Keep the light on."), mdPage("title: Tides", "Twice a day.")
	saved := w.save(t, w.eli, obj{"draft": draft, "message": "Tides", "files": []any{
		obj{"path": "guides/setup.md", "source": setup, "base_version": blobID(src["guides/setup.md"])},
		obj{"path": "guides/watch.md", "source": watch, "base_version": blobID(src["guides/watch.md"])},
		obj{"path": "guides/tides.md", "source": tides, "base_version": ""},
	}})
	want := map[string]string{"guides/setup.md": blobID(setup), "guides/watch.md": blobID(watch), "guides/tides.md": blobID(tides)}
	if saved.Status != "saved" || saved.Draft != draft || !saved.Pushed || !maps.Equal(saved.Versions, want) {
		t.Fatalf("save: %+v", saved)
	}
	if head := w.git(w.origin, "rev-parse", branch); head != saved.Commit {
		t.Errorf("origin has the draft at %s, saved %s", head, saved.Commit)
	}
	if by := w.git(w.origin, "log", "-1", "--format=%ae", branch); by != w.eli.email {
		t.Errorf("the save is by %s", by)
	}
	if files := w.git(w.origin, "show", "--format=", "--name-only", saved.Commit); files != "guides/setup.md\nguides/tides.md\nguides/watch.md" {
		t.Errorf("one commit has %s", files)
	}
	for path, version := range want {
		if got := w.page(t, w.emma, draft, path); got.Version != version || got.Head != saved.Commit {
			t.Errorf("%s: %+v", path, got)
		}
	}
	if got := w.page(t, w.rita, "", "guides/watch.md"); got.Source != src["guides/watch.md"] {
		t.Errorf("the published page changed: %q", got.Source)
	}

	before := w.refs()
	// Emma read the published page, and Eli has saved since: nothing of her save
	// is written, the page that is not stale included.
	stale := w.save(t, w.emma, obj{"draft": draft, "message": "Mine", "files": []any{
		obj{"path": "guides/watch.md", "source": mdPage("title: Night watch", "Mine."), "base_version": blobID(src["guides/watch.md"])},
		obj{"path": "guides/fresh.md", "source": mdPage("title: Fresh", "Mine."), "base_version": ""},
	}})
	if stale.Status != "stale" || len(stale.Stale) != 1 || stale.Stale[0].Path != "guides/watch.md" ||
		stale.Stale[0].BaseVersion != blobID(src["guides/watch.md"]) || stale.Stale[0].CurrentVersion != blobID(watch) {
		t.Errorf("stale save: %+v", stale)
	}
	invalid := w.save(t, w.emma, obj{"draft": draft, "message": "Broken", "files": []any{
		obj{"path": "guides/watch.md", "source": mdPage("title: Night watch", "[Gone](gone.md)"), "base_version": blobID(watch)},
		obj{"path": "guides/untitled.md", "source": "No front matter.\n", "base_version": ""},
	}})
	var codes []string
	for _, f := range invalid.NewErrors {
		codes = append(codes, f.Path+" "+f.Code)
	}
	if slices.Sort(codes); invalid.Status != "invalid" || invalid.Head != saved.Commit || strings.Join(codes, ", ") != "guides/untitled.md frontmatter_required, guides/watch.md broken_link" {
		t.Errorf("invalid save: %+v", invalid)
	}
	moved := w.save(t, w.emma, obj{"draft": draft, "message": "Late", "expect_head": w.git(w.origin, "rev-parse", "main"),
		"files": []any{obj{"path": "guides/tides.md", "source": tides + "\n", "base_version": blobID(tides)}}})
	if moved.Status != "moved" || moved.Head != saved.Commit {
		t.Errorf("a save on an older draft: %+v", moved)
	}
	if after := w.refs(); after != before {
		t.Errorf("a refused save wrote something:\n%s\nwas\n%s", after, before)
	}
	w.eli.must(t, "wiki.draft.discard", obj{"draft": draft}, nil)
	if strings.Contains(w.refs(), draft) {
		t.Errorf("the discarded draft is still on origin: %s", w.refs())
	}
}

// --- the change event -------------------------------------------------------------------

// sighting is a change, and what its subscriber read the moment it arrived.
type sighting struct {
	change
	pages, reviews map[string]string // path to version, or to the refusal
	drafts         []string
}

// watch subscribes as p and reads what each event names as soon as it is there.
func (w *world) watch(t *testing.T, p *person) (l *listener, seen func() []sighting) {
	t.Helper()
	var mu sync.Mutex
	var all []sighting
	l = p.listen(t, func(c change) {
		s := sighting{change: c, pages: map[string]string{}, reviews: map[string]string{}}
		for _, path := range c.Paths {
			var pg e2ePage
			err := p.call("wiki.page", obj{"path": path, "draft": c.Draft}, &pg)
			s.pages[path] = pg.Version + codeOf(err)
			if c.Draft != "" {
				var r e2eReview
				err := p.call("wiki.review.read", obj{"path": path, "draft": c.Draft}, &r)
				s.reviews[path] = r.Version + codeOf(err)
			}
		}
		var list struct{ Drafts []struct{ ID string } }
		if err := p.call("wiki.drafts.list", nil, &list); err != nil {
			s.drafts = []string{err.Error()}
		}
		for _, d := range list.Drafts {
			s.drafts = append(s.drafts, d.ID)
		}
		mu.Lock()
		all = append(all, s)
		mu.Unlock()
	})
	return l, func() []sighting {
		l.quiet()
		mu.Lock()
		defer mu.Unlock()
		out := all
		all = nil
		return out
	}
}

func (w *world) testEvents(t *testing.T) {
	_, seen := w.watch(t, w.rita)
	src := harbour()
	const secret = "Zanzibar" // in every text sent below, and in no event
	one := func(what string, got []sighting, draft string, paths ...string) sighting {
		t.Helper()
		if len(got) != 1 || got[0].Draft != draft || !slices.Equal(got[0].Paths, paths) {
			t.Fatalf("%s: events %v, want one: %q %v", what, got, draft, paths)
		}
		return got[0]
	}
	var raws []string
	note := func(list ...sighting) {
		for _, s := range list {
			raws = append(raws, s.Raw)
		}
	}

	draft := w.newDraft(t, w.eli, "Events")
	s := one("create", seen(), draft)
	if note(s); !slices.Contains(s.drafts, draft) {
		t.Errorf("the event of a new draft came before it could be listed: %v", s.drafts)
	}

	watch, extra := mdPage("title: Night watch", secret+" light."), mdPage("title: Extra", secret)
	w.save(t, w.eli, obj{"draft": draft, "message": secret, "files": []any{
		obj{"path": "guides/watch.md", "source": watch, "base_version": blobID(src["guides/watch.md"])}, obj{"path": "extra.md", "source": extra, "base_version": ""}}})
	s = one("save", seen(), draft, "extra.md", "guides/watch.md")
	if note(s); s.pages["guides/watch.md"] != blobID(watch) || s.pages["extra.md"] != blobID(extra) {
		t.Errorf("the event of a save came before it could be read: %v", s.pages)
	}

	var r e2eReview
	w.rita.must(t, "wiki.review.comment", obj{"draft": draft, "path": "extra.md", "review": reviewOf([]string{aComment("ev1", secret, "x")}, nil)}, &r)
	s = one("comment on a page", seen(), draft, "extra.md")
	if note(s); s.reviews["extra.md"] != r.Version {
		t.Errorf("the event of a comment came before it: read %v, want %s", s.reviews, r.Version)
	}
	w.rita.must(t, "wiki.draft.comment", obj{"draft": draft, "comment": secret}, nil)
	note(one("comment on the draft", seen(), draft))
	w.eli.must(t, "wiki.draft.assign", obj{"draft": draft, "assignee": w.emma.email}, nil)
	note(one("assign", seen(), draft))

	// Things that change nothing say nothing.
	w.eli.must(t, "wiki.refresh", nil, nil)
	w.rita.must(t, "wiki.review.comment", obj{"draft": draft, "path": "extra.md", "review": reviewOf([]string{aComment("ev1", secret, "x")}, nil), "review_version": r.Version}, nil)
	w.save(t, w.eli, obj{"draft": draft, "message": "Stale", "files": []any{obj{"path": "extra.md", "source": extra + "\n", "base_version": ""}}})
	if got := seen(); len(got) != 0 {
		t.Errorf("events when nothing changed: %v", got)
	}

	if out := w.publish(t, w.pat, draft); out.Status != "published" {
		t.Fatalf("publish: %+v", out)
	}
	got := seen()
	if note(got...); len(got) != 2 || got[0].String() != `"" extra.md guides/watch.md` || got[1].String() != fmt.Sprintf("%q ", draft) {
		t.Fatalf("publish: events %v", got)
	}
	if got[0].pages["extra.md"] != blobID(extra) || got[0].pages["guides/watch.md"] != blobID(watch) {
		t.Errorf("the event of a publish came before the pages: %v", got[0].pages)
	}
	if slices.Contains(got[1].drafts, draft) {
		t.Errorf("the draft was still listed when its publish was announced")
	}

	second := w.newDraft(t, w.eli, "Discarded")
	note(seen()...)
	w.eli.must(t, "wiki.draft.discard", obj{"draft": second}, nil)
	s = one("discard", seen(), second)
	if note(s); slices.Contains(s.drafts, second) {
		t.Error("the draft was still listed when its discard was announced")
	}

	winter := mdPage("title: Winter berth\nhidden: true", secret+" ice.")
	w.pushPast("guides/winter.md", winter)
	w.eventually("the event of a commit pushed past omni", 20*time.Second, func() error {
		if got = append(got[:0], seen()...); len(got) == 0 {
			return errors.New("none")
		}
		return nil
	})
	s = one("pushed past omni", got, "", "guides/winter.md")
	if note(s); s.pages["guides/winter.md"] != blobID(winter) {
		t.Errorf("the event of a pushed commit came before the page: %v", s.pages)
	}

	for _, raw := range raws {
		var f struct {
			Payload struct {
				Data struct {
					Events struct{ Payload map[string]any }
				}
			}
		}
		if err := json.Unmarshal([]byte(raw), &f); err != nil {
			t.Fatal(err)
		}
		for k := range f.Payload.Data.Events.Payload {
			if k != "draft" && k != "head" && k != "paths" {
				t.Errorf("an event has %q: %s", k, raw)
			}
		}
		if strings.Contains(raw, secret) {
			t.Errorf("an event has page text: %s", raw)
		}
	}

	for who, p := range map[string]*person{"no role": w.olga, "no credential": w.nobody} {
		if _, err := p.subscribeTo(changedDoc, nil); err == nil {
			t.Errorf("somebody with %s may subscribe", who)
		}
	}
	for _, doc := range []string{`subscription { events { eventType payload } }`, `subscription { events(types: ["git.changed"]) { eventType payload } }`,
		`subscription { events(types: ["wiki.changed", "users"]) { eventType payload } }`} {
		if _, err := w.rita.subscribeTo(doc, nil); err == nil {
			t.Errorf("a reader may open %s", doc)
		}
	}
	// Nobody but the plugin says what has changed.
	for _, p := range append(w.staff(), w.olga) {
		if err := p.query(`mutation { publish(type: "wiki.changed", payload: {draft: ""}) }`, nil, nil); err == nil {
			t.Errorf("%s may publish wiki.changed", p.email)
		}
	}
	if got := seen(); len(got) != 0 {
		t.Errorf("forged events arrived: %v", got)
	}
}

// --- reviews ------------------------------------------------------------------------------

func aComment(id, text, author string) string {
	return fmt.Sprintf(`{"id":%q,"anchor":{"block":"doc"},"author":%q,"at":1,"text":%q,"open":true,"replies":[],"updated":1}`, id, author, text)
}

func anInsert(id, text, by string) string {
	return fmt.Sprintf(`{"id":%q,"kind":"ins","anchor":{"block":"doc","before":"Moor at "},"text":%q,"by":%q,"at":1,"updated":1}`, id, text, by)
}

func reviewOf(comments, suggestions []string, removed ...string) json.RawMessage {
	gone := map[string]int64{}
	for _, id := range removed {
		gone[id] = 1
	}
	raw, _ := json.Marshal(gone)
	return json.RawMessage(fmt.Sprintf(`{"v":1,"comments":[%s],"suggestions":[%s],"removed":%s}`, strings.Join(comments, ","), strings.Join(suggestions, ","), raw))
}

func (w *world) testReview(t *testing.T) {
	const path, marker = "guides/setup.md", "Quokka"
	draft := w.newDraft(t, w.eli, "Reviewed")
	was := w.page(t, w.rita, draft, path)
	started := time.Now().Unix()

	w.rita.must(t, "wiki.review.comment", obj{"draft": draft, "path": path, "review": reviewOf([]string{aComment("rita", marker, w.pat.id)}, nil)}, nil)
	refused(t, w.rita, "wiki.review.comment", obj{"draft": draft, "path": path, "review": reviewOf(nil, []string{anInsert("no", marker, w.rita.id)})}, "502 NOT_ALLOWED")
	refused(t, w.rita, "wiki.review.write", obj{"draft": draft, "path": path, "review": reviewOf(nil, []string{anInsert("no", marker, w.rita.id)})}, "403")

	// Both editors at the same moment, several times over, with a reader.
	want := []string{"rita"}
	author := map[string]string{"rita": w.rita.id}
	for round := range 4 {
		start := make(chan struct{})
		var wg sync.WaitGroup
		for name, p := range map[string]*person{"eli": w.eli, "emma": w.emma, "ritatoo": w.rita} {
			c, s := fmt.Sprintf("c-%s-%d", name, round), fmt.Sprintf("s-%s-%d", name, round)
			handler, suggestions := "wiki.review.write", []string{anInsert(s, name+" ", "somebody else")}
			if want, author[c] = append(want, c), p.id; p == w.rita {
				handler, suggestions = "wiki.review.comment", nil
			} else {
				want, author[s] = append(want, s), p.id
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if err := p.call(handler, obj{"draft": draft, "path": path, "review": reviewOf([]string{aComment(c, marker, w.pat.id)}, suggestions)}, nil); err != nil {
					t.Errorf("%s, round %d: %v", name, round, err)
				}
			}()
		}
		close(start)
		wg.Wait()
	}
	got := w.review(t, w.rita, draft, path)
	if slices.Sort(want); got.ids() != strings.Join(want, " ") {
		t.Fatalf("kept %s\nwant %s", got.ids(), strings.Join(want, " "))
	}
	now := time.Now().Unix()
	check := func(id, by string, at int64) {
		if by != author[id] || at < started || at > now+1 {
			t.Errorf("%s is by %s at %d, want %s between %d and %d", id, by, at, author[id], started, now)
		}
	}
	for _, c := range got.Review.Comments {
		check(c.ID, c.Author, c.At)
	}
	for _, s := range got.Review.Suggestions {
		check(s.ID, s.By, s.At)
	}
	if is := w.page(t, w.rita, draft, path); is.Version != was.Version || is.Head != was.Head {
		t.Errorf("pending suggestions changed the page: %+v, was %+v", is, was)
	}

	before := w.refs()
	out := w.publish(t, w.pat, draft)
	if out.Status != "unresolved" || out.OK || len(out.Suggestions) != 1 || out.Suggestions[0].Path != path || out.Suggestions[0].Count != 8 {
		t.Errorf("publish with pending suggestions: %+v", out)
	}
	refused(t, w.pat, "wiki.draft.publish", obj{"draft": draft}, "502 NOT_ALLOWED")
	if w.refs() != before {
		t.Error("a refused publish wrote something")
	}

	// Emma accepts Eli's first suggestion, which puts its text in the page, and
	// declines the rest.
	accepted := strings.Replace(was.Source, "Moor at pier one.", "Moor at eli pier one.", 1)
	saved := w.save(t, w.emma, obj{"draft": draft, "message": "Accept", "files": []any{obj{"path": path, "source": accepted, "base_version": was.Version,
		"review": reviewOf(nil, nil, "s-eli-0"), "review_version": got.Version}}})
	if saved.Status != "saved" || saved.ReviewError != "" || saved.Versions[path] != blobID(accepted) || saved.Reviews[path].Version == got.Version {
		t.Fatalf("accept: %+v", saved)
	}
	if out := w.publish(t, w.pat, draft); out.Status != "unresolved" || out.Suggestions[0].Count != 7 {
		t.Errorf("publish with one accepted: %+v", out)
	}
	var rest []string
	for id := range author {
		if strings.HasPrefix(id, "s-") && id != "s-eli-0" {
			rest = append(rest, id)
		}
	}
	w.emma.must(t, "wiki.review.write", obj{"draft": draft, "path": path, "review": reviewOf(nil, nil, rest...)}, nil)
	// An old copy brings nothing back.
	w.eli.must(t, "wiki.review.write", obj{"draft": draft, "path": path, "review": reviewOf(nil, []string{anInsert("s-emma-0", "back ", w.emma.id)})}, nil)
	if got := w.review(t, w.eli, draft, path); len(got.Review.Suggestions) != 0 || len(got.Review.Comments) != 13 {
		t.Errorf("after settling: %s", got.ids())
	}

	if out := w.publish(t, w.pat, draft); out.Status != "published" || !out.OK {
		t.Fatalf("publish: %+v", out)
	}
	if got := w.git(w.origin, "show", "main:"+path); got != strings.TrimSpace(accepted) {
		t.Errorf("trunk has %q", got)
	}
	if got := w.page(t, w.rita, "", path); got.Source != accepted {
		t.Errorf("the published page is %q", got.Source)
	}
	w.wantNoReviewOnTrunk(t, marker)
	if refs := w.refs(); strings.Contains(refs, draft) {
		t.Errorf("the draft or its details are left on origin:\n%s", refs)
	}
}

// wantNoReviewOnTrunk looks for reviews in the published tree and in everything
// reachable from it.
func (w *world) wantNoReviewOnTrunk(t *testing.T, marker string) {
	t.Helper()
	for _, line := range strings.Split(w.git(w.origin, "rev-list", "--objects", "main"), "\n") {
		_, name, _ := strings.Cut(line, " ")
		if strings.HasPrefix(name, "review") || strings.HasSuffix(name, ".json") || strings.HasSuffix(name, ".jsonl") || strings.HasPrefix(name, "_drafts") {
			t.Errorf("trunk's history has %s", name)
		}
	}
	if out, err := w.tryGit(w.origin, append([]string{"grep", "-l", marker}, strings.Fields(w.git(w.origin, "rev-list", "main"))...)...); err == nil {
		t.Errorf("trunk's history has the text of a comment: %s", out)
	}
}

func (w *world) testMoveAndUndo(t *testing.T) {
	src := harbour()["old.md"]
	draft := w.newDraft(t, w.eli, "Tidy up")
	w.rita.must(t, "wiki.review.comment", obj{"draft": draft, "path": "old.md", "review": reviewOf([]string{aComment("keep", "Still true?", "x")}, nil)}, nil)
	w.emma.must(t, "wiki.review.write", obj{"draft": draft, "path": "old.md", "review": reviewOf([]string{aComment("mine", "Yes.", "x")}, []string{anInsert("s1", "really ", w.emma.id)})}, nil)
	before := w.review(t, w.eli, draft, "old.md")
	held, _ := json.Marshal(before.Review)
	raw := jsonOf(t, w.eli, "wiki.review.read", obj{"draft": draft, "path": "old.md"})
	var full struct{ Review json.RawMessage }
	_ = json.Unmarshal([]byte(raw), &full)

	if out := w.save(t, w.eli, obj{"draft": draft, "message": "Delete", "deletes": []any{obj{"path": "old.md", "base_version": blobID(src)}}}); out.Status != "saved" || out.ReviewError != "" {
		t.Fatalf("delete: %+v", out)
	}
	refused(t, w.eli, "wiki.page", obj{"draft": draft, "path": "old.md"}, "502 NOT_FOUND")
	refused(t, w.eli, "wiki.review.read", obj{"draft": draft, "path": "old.md"}, "502 NOT_FOUND")
	time.Sleep(1100 * time.Millisecond) // so that a time made anew would show

	if out := w.save(t, w.eli, obj{"draft": draft, "message": "Undo", "files": []any{obj{"path": "old.md", "source": src, "base_version": "", "review": full.Review}}}); out.Status != "saved" || out.ReviewError != "" {
		t.Fatalf("undo: %+v", out)
	}
	after, _ := json.Marshal(w.review(t, w.rita, draft, "old.md").Review)
	if string(after) != string(held) {
		t.Errorf("after undoing the deletion:\n%s\nwas\n%s", after, held)
	}

	if out := w.save(t, w.eli, obj{"draft": draft, "message": "Move", "files": []any{obj{"path": "policies/smoking.md", "source": src, "base_version": "", "moved_from": "old.md"}},
		"deletes": []any{obj{"path": "old.md", "base_version": blobID(src)}}}); out.Status != "saved" || out.ReviewError != "" {
		t.Fatalf("move: %+v", out)
	}
	after, _ = json.Marshal(w.review(t, w.rita, draft, "policies/smoking.md").Review)
	if string(after) != string(held) {
		t.Errorf("after moving:\n%s\nwas\n%s", after, held)
	}
	refused(t, w.eli, "wiki.review.read", obj{"draft": draft, "path": "old.md"}, "502 NOT_FOUND")
	w.eli.must(t, "wiki.draft.discard", obj{"draft": draft}, nil)
}

// --- refusals ---------------------------------------------------------------------------------

func (w *world) testRefusals(t *testing.T) {
	const path = "guides/watch.md"
	draft := w.newDraft(t, w.eli, "Not yours")
	pg := w.page(t, w.eli, draft, path)
	file := obj{"path": path, "source": pg.Source + "\nMore.\n", "base_version": pg.Version}
	before := w.refs()

	// What a reader does not have, each asked for with a request that would work.
	reader := map[string]obj{
		"wiki.save":                 {"draft": draft, "message": "x", "path": path, "source": file["source"], "base_version": pg.Version},
		"wiki.save_many":            {"draft": draft, "message": "x", "files": []any{file}},
		"wiki.page_path":            {"title": "New"},
		"wiki.problems":             {},
		"wiki.refresh":              {},
		"wiki.draft.create":         {"name": "Mine"},
		"wiki.history.restore":      {"draft": draft, "path": path, "version": pg.Version},
		"wiki.draft.assign":         {"draft": draft, "assignee": w.rita.email},
		"wiki.draft.rename":         {"draft": draft, "name": "Ours"},
		"wiki.people":               {"query": "a"},
		"wiki.draft.discard":        {"draft": draft},
		"wiki.draft.discard_any":    {"draft": draft},
		"wiki.draft.publish":        {"draft": draft, "statuses": true},
		"wiki.can_publish":          {},
		"wiki.config.describe":      {},
		"wiki.config.set":           {"values": obj{"WIKI_BACKEND": "server"}},
		"wiki.review.write":         {"draft": draft, "path": path, "review": reviewOf([]string{aComment("x", "x", "x")}, nil)},
		"wiki.signatures.request":   {"draft": draft},
		"wiki.signatures.unrequest": {"draft": draft},
		"wiki.image.upload":         {"name": "x.png", "type": "image/png", "size": 9},
		"wiki.image.save":           {"draft": draft, "slug": "guides/watch", "ref": "images/x.png", "file_id": w.rita.id},
		"wiki.image.import":         {"draft": draft, "slug": "guides/watch", "ref": "images/x", "url": "https://example.com/x.png"},
	}
	// The rest of an editor's: the refusal comes before the request is read.
	for _, h := range []string{
		"wiki.apply_addition", "wiki.apply_additions", "wiki.assist.cancel", "wiki.assist.edit",
		"wiki.assist.info", "wiki.assist.outline", "wiki.assist.questions", "wiki.assist.save",
		"wiki.assist.status", "wiki.assist.targets", "wiki.assist.transcribe", "wiki.assist.upload",
		"wiki.assist.video", "wiki.assist.write", "wiki.autolink", "wiki.check_coverage",
		"wiki.draft.publish_check", "wiki.draft.revert", "wiki.draft.schedule", "wiki.draft.sync",
		"wiki.draft.unschedule", "wiki.extract_additions", "wiki.guide.create", "wiki.improve", "wiki.logs.read", "wiki.plan_addition",
		"wiki.reindex", "wiki.save_page", "wiki.search.reports", "wiki.translate.cancel", "wiki.translate.status", "wiki.translate",
		"wiki.translation.confirm", "wiki.translation.guidance", "wiki.translations",
	} {
		reader[h] = obj{"draft": draft, "path": path}
	}
	may := []string{"wiki.access", "wiki.data.read", "wiki.draft.comment", "wiki.draft.comments", "wiki.draft.details", "wiki.draft.pages", "wiki.drafts.list", "wiki.find_pages", "wiki.get_draft", "wiki.get_history", "wiki.get_page", "wiki.grep",
		"wiki.guide", "wiki.guides", "wiki.history", "wiki.image.read", "wiki.inbound", "wiki.languages", "wiki.list_drafts", "wiki.meta_schema", "wiki.page", "wiki.pdf", "wiki.pdf.outline", "wiki.repos", "wiki.review.comment", "wiki.review.read", "wiki.search",
		"wiki.search.answer", "wiki.search.feedback", "wiki.search.options", "wiki.search.query",
		"wiki.sheet.add", "wiki.sheet.ask", "wiki.sheet.edit", "wiki.sheet.file", "wiki.sheet.how", "wiki.sheet.load", "wiki.sheet.remove", "wiki.sheet.rows", "wiki.sheet.stop",
		"wiki.sign", "wiki.sign.withdraw", "wiki.signatures.history", "wiki.signatures.state", "wiki.tree", "wiki.validate", "wiki.views.describe"}
	for _, h := range w.plugin(w.op, "wiki").Handlers {
		body, no := reader[h]
		if no == slices.Contains(may, h) {
			t.Errorf("%s: say here whether a reader may call it", h)
			continue
		}
		if no {
			refused(t, w.rita, h, body, "403")
		}
		refused(t, w.olga, h, body, "403")
		refused(t, w.nobody, h, body, "401")
	}

	// The configuration is the whole plugin's: no wiki role has it.
	refused(t, w.pat, "wiki.config.describe", obj{}, "403")
	refused(t, w.pat, "wiki.config.set", reader["wiki.config.set"], "403")

	// The git plugin answers the wiki, and never a person.
	handlers := w.plugin(w.op, "git").Handlers
	if len(handlers) < 20 || !slices.Contains(handlers, "git.publish") {
		t.Fatalf("the git plugin's handlers: %v", handlers)
	}
	for _, h := range handlers {
		for _, p := range append(w.staff(), w.olga) {
			refused(t, p, h, obj{"worktree": draft, "path": path, "expect_head": pg.Head, "message": "x", "content_b64": "eA=="}, "403")
		}
	}
	for _, h := range []string{"auth.resolve", "auth.oidc.complete"} {
		refused(t, w.pat, h, obj{}, "404")
	}

	// An editor discards what they made, and only that without the publisher's
	// handler; which every editor holds for now.
	refused(t, w.emma, "wiki.draft.discard", obj{"draft": draft}, "502 NOT_ALLOWED")
	// The record of signatures is out of reach but through the plugin.
	for _, p := range append(w.staff(), w.olga) {
		if err := p.query(`{ wikiSignatures { id } }`, nil, nil); err == nil || !strings.Contains(err.Error(), "not authorized") {
			t.Errorf("%s reads WikiSignatures: %v", p.email, err)
		}
		err := p.query(`mutation($id: UUID!) { createWikiSignatures(input: {kind: signed, draft: "x", pagePath: "x", email: "x", seq: 1, name: "x", fingerprint: "x", batchId: $id}) { id } }`, obj{"id": p.id}, nil)
		if err == nil || !strings.Contains(err.Error(), "not authorized") {
			t.Errorf("%s writes WikiSignatures: %v", p.email, err)
		}
	}
	if after := w.refs(); after != before {
		t.Errorf("a refused call wrote something:\n%s\nwas\n%s", after, before)
	}
	w.emma.must(t, "wiki.draft.discard_any", obj{"draft": draft}, nil)
}
