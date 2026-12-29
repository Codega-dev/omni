package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/review"
	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni/plugin"
	"github.com/ricochet2200/glimmer/editors"
)

// revOut is a review handler's answer, decoded.
type revOut struct {
	Version string            `json:"version"`
	Review  editors.Review    `json:"review"`
	People  map[string]string `json:"people"`
}

func (o revOut) ids() string {
	var out []string
	for _, t := range o.Review.Comments {
		out = append(out, t.ID)
		for _, r := range t.Replies {
			out = append(out, r.ID)
		}
	}
	for _, s := range o.Review.Suggestions {
		out = append(out, s.ID)
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

// saveOut is wiki.save_many's answer with its reviews.
type saveOut struct {
	manyOut
	Reviews     map[string]revOut `json:"reviews"`
	ReviewError string            `json:"review_error"`
}

// The JSON of one comment and one suggestion, as a client sends them.
func jComment(id, text string) string {
	return fmt.Sprintf(`{"id":%q,"anchor":{"block":"doc"},"author":"forged","at":1,"text":%q,"open":true,"replies":[],"updated":1}`, id, text)
}

func jInsert(id, text, by string) string {
	return fmt.Sprintf(`{"id":%q,"kind":"ins","anchor":{"block":"b","before":"one"},"text":%q,"by":%q,"at":1,"updated":1}`, id, text, by)
}

func comments(list ...string) json.RawMessage {
	return json.RawMessage(`{"v":1,"comments":[` + strings.Join(list, ",") + `]}`)
}

func suggests(list ...string) json.RawMessage {
	return json.RawMessage(`{"v":1,"suggestions":[` + strings.Join(list, ",") + `]}`)
}

func removes(ids ...string) json.RawMessage {
	m := map[string]int64{}
	for _, id := range ids {
		m[id] = 1
	}
	raw, _ := json.Marshal(m)
	return json.RawMessage(`{"v":1,"removed":` + string(raw) + `}`)
}

// revRig is a wiki with one draft, "d", that changes a.md, and a clock.
type revRig struct {
	s    *server
	repo *wtRepo
	mu   sync.Mutex
	unix int64
}

const revNow = 1766650000

func newRevRig(t *testing.T) *revRig {
	t.Helper()
	s, r := wtServer(t, map[string]string{"a.md": page("A", "zero"), "b.md": page("B", "bee"), "home.md": page("Home", "")})
	r.newDraft("d", "ana@example.com", map[string]*string{"a.md": str(page("A", "one"))})
	g := &revRig{s: s, repo: r, unix: revNow}
	s.signs.people = testPeople()
	s.now = g.clock
	return g
}

func (g *revRig) clock() time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	return time.Unix(g.unix, 0)
}

func (g *revRig) tick(sec int64) { g.mu.Lock(); g.unix += sec; g.mu.Unlock() }

func (g *revRig) read(t *testing.T, path string) revOut {
	t.Helper()
	var out revOut
	if err := call(as(cam), g.s.reviewRead, map[string]any{"draft": "d", "path": path}, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// write calls wiki.review.write, or .comment, on path of draft d.
func (g *revRig) write(who plugin.Identity, fn plugin.HandleFunc, path string, rev json.RawMessage, more map[string]any) (revOut, error) {
	req := map[string]any{"draft": "d", "path": path, "review": rev}
	for k, v := range more {
		req[k] = v
	}
	var out revOut
	err := call(as(who), fn, req, &out)
	return out, err
}

func (g *revRig) mustWrite(t *testing.T, who plugin.Identity, path string, rev json.RawMessage) revOut {
	t.Helper()
	out, err := g.write(who, g.s.reviewWrite, path, rev, nil)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (g *revRig) save(t *testing.T, who plugin.Identity, req map[string]any) saveOut {
	t.Helper()
	req["draft"], req["message"] = "d", "Save"
	var out saveOut
	if err := call(as(who), g.s.saveMany, req, &out); err != nil {
		t.Fatal(err)
	}
	if out.Status != statusSaved {
		t.Fatalf("save: %+v", out)
	}
	return out
}

// files are the names of the draft's details files under a prefix.
func (g *revRig) files(prefix string) string {
	g.repo.mu.Lock()
	defer g.repo.mu.Unlock()
	var out []string
	for n := range g.repo.meta["d"].files {
		if strings.HasPrefix(n, prefix) {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

func (g *revRig) put(name, content string) {
	_, _ = g.repo.WriteMeta(context.Background(), "d", nil, []backend.MetaOp{{Op: backend.MetaPut, Name: name, Content: []byte(content)}})
}

func file(path, source string, more map[string]any) map[string]any {
	f := map[string]any{"path": path, "source": source}
	for k, v := range more {
		f[k] = v
	}
	return f
}

func TestReviewRead(t *testing.T) {
	g := newRevRig(t)
	raw := callHandler(t, g.s.reviewRead, map[string]any{"draft": "d", "path": "a.md"})
	if string(raw) != `{"version":"","review":{"v":1,"comments":[],"suggestions":[],"removed":{}}}` {
		t.Errorf("no review: %s", raw)
	}
	wrote := g.mustWrite(t, cam, "a.md", comments(jComment("c1", "Hm")))
	if got := g.read(t, "a.md"); got.Version != wrote.Version || got.ids() != "c1" || got.Version == "" {
		t.Errorf("read %+v, wrote %+v", got, wrote)
	}
	// Only this page's file is read, and the version is this page's alone.
	g.repo.metaReads = nil
	callHandler(t, g.s.draftComment, map[string]any{"draft": "d", "comment": "unrelated"})
	g.mustWrite(t, cam, "b.md", comments(jComment("c2", "Hm")))
	g.repo.metaReads = nil
	if got := g.read(t, "a.md"); got.Version != wrote.Version {
		t.Error("another page's review changed this one's version")
	}
	if len(g.repo.metaReads) != 1 || !slices.Equal(g.repo.metaReads[0].Names, []string{"review/a.md.json"}) {
		t.Errorf("read %+v", g.repo.metaReads)
	}

	for _, fn := range []plugin.HandleFunc{g.s.reviewRead, g.s.reviewComment, g.s.reviewWrite} {
		ask := func(draft, path string) error {
			return call(as(cam), fn, map[string]any{"draft": draft, "path": path, "review": comments(jComment("c9", "x"))}, nil)
		}
		wantCode(t, ask("d", "nope.md"), plugin.CodeNotFound, "nope.md")
		if err := ask("", "a.md"); err == nil || !strings.Contains(err.Error(), "draft is required") {
			t.Errorf("no draft: %v", err)
		}
		if err := ask("gone", "a.md"); err == nil {
			t.Error("an unknown draft was accepted")
		}
		for _, p := range []string{"", "a.txt", "../a.md", "/a.md"} {
			if err := ask("d", p); err == nil {
				t.Errorf("path %q was accepted", p)
			}
		}
	}
}

// TestReview_CommentThenSuggestion: a reader comments, and is refused a
// suggestion with nothing written; an editor's is saved. Authors and times are
// the server's, and neither the page nor the draft's head changes.
func TestReview_CommentThenSuggestion(t *testing.T) {
	g := newRevRig(t)
	head, version := g.repo.heads["d"], ver(g.repo.drafts["d"]["a.md"])
	h := listen(t, g.s)

	out, err := g.write(ben, g.s.reviewComment, "a.md", comments(jComment("c1", "How cold?")), nil)
	if err != nil {
		t.Fatal(err)
	}
	if c := out.Review.Comments[0]; c.Author != benID || c.At != revNow || c.Updated != revNow {
		t.Errorf("forged author or time kept: %+v", c)
	}
	if ev := h.take(); len(ev) != 1 || ev[0].Draft != "d" || !slices.Equal(ev[0].Paths, []string{"a.md"}) {
		t.Errorf("events = %+v", ev)
	}

	// A comment and a suggestion together: both are refused, and named.
	both := json.RawMessage(`{"v":1,"comments":[` + jComment("c2", "And") + `],"suggestions":[` + jInsert("s1", "two", benID) + `]}`)
	_, err = g.write(ben, g.s.reviewComment, "a.md", both, nil)
	wantCode(t, err, plugin.CodeNotAllowed, `"s1"`)
	if got := g.read(t, "a.md"); got.ids() != "c1" || got.Version != out.Version {
		t.Errorf("a refused request wrote: %s", got.ids())
	}
	h.none("a refused review")

	g.tick(10)
	out = g.mustWrite(t, cam, "a.md", suggests(jInsert("s1", "two", anaID), jInsert("s2", "three", "eve"), jInsert("s3", "four", "00000000-0000-4000-8000-0000000000ff")))
	for i, by := range []string{anaID, camID, camID} {
		if s := out.Review.Suggestions[i]; s.By != by || s.At != revNow+10 {
			t.Errorf("suggestion %+v, want by %s", s, by)
		}
	}
	// The reader sends all of it back with their next comment, suggestions too.
	full, _ := json.Marshal(out.Review)
	var with editors.Review
	_ = json.Unmarshal(full, &with)
	with.Comments = append(with.Comments, editors.ReviewThread{ID: "c2", Text: "And"})
	full, _ = json.Marshal(with)
	h.take()
	if out, err = g.write(ben, g.s.reviewComment, "a.md", full, nil); err != nil || out.ids() != "c1 c2 s1 s2 s3" {
		t.Fatalf("suggestions as stored: %v %s", err, out.ids())
	}
	h.take()

	// Doing it again changes and announces nothing.
	again, err := g.write(ben, g.s.reviewComment, "a.md", full, nil)
	if err != nil || again.Version != out.Version {
		t.Errorf("again: %v", err)
	}
	h.none("a review that changed nothing")

	if g.repo.heads["d"] != head || ver(g.repo.drafts["d"]["a.md"]) != version || g.repo.commitCalls != 0 {
		t.Error("a review changed the draft's pages")
	}
	if g.files("review") != "review/a.md.json" {
		t.Errorf("files: %s", g.files("review"))
	}

	_, err = g.write(plugin.Identity{Email: "x@example.com"}, g.s.reviewComment, "a.md", comments(jComment("c3", "x")), nil)
	wantCode(t, err, plugin.CodeNotAllowed, "sign in")
}

func TestReview_Refuses(t *testing.T) {
	g := newRevRig(t)
	for _, c := range map[string]struct {
		rev        string
		code, text string
	}{
		"newer version": {`{"v":2}`, plugin.CodeUnsupported, "newer version"},
		"too big":       {`{"v":1,"comments":[` + jComment("c", strings.Repeat("x", review.MaxComment+1)) + `]}`, plugin.CodeNotAllowed, "too big"},
	} {
		_, err := g.write(cam, g.s.reviewWrite, "a.md", json.RawMessage(c.rev), nil)
		wantCode(t, err, c.code, c.text)
		err = call(as(cam), g.s.saveMany, map[string]any{"draft": "d", "message": "m", "files": []any{file("a.md", page("A", "x"), map[string]any{"review": json.RawMessage(c.rev)})}}, nil)
		wantCode(t, err, c.code, c.text)
	}
	for _, rev := range []string{`null`, `[]`, `{"v":1,"comments":[{"id":""}]}`} {
		if _, err := g.write(cam, g.s.reviewWrite, "a.md", json.RawMessage(rev), nil); err == nil {
			t.Errorf("%s was accepted", rev)
		}
	}
	// A review that a newer wiki wrote, or that is damaged, is never written over.
	for _, stored := range []string{`{"v":2,"new":1}`, `not json`} {
		g.put("review/a.md.json", stored)
		if err := callHandlerErr(t, g.s.reviewRead, map[string]any{"draft": "d", "path": "a.md"}); err == nil {
			t.Errorf("%s was read", stored)
		}
		if _, err := g.write(cam, g.s.reviewWrite, "a.md", comments(jComment("c", "x")), nil); err == nil {
			t.Errorf("%s was written over", stored)
		}
		if got := string(g.repo.meta["d"].files["review/a.md.json"]); got != stored {
			t.Errorf("%s became %s", stored, got)
		}
	}
	if g.repo.commitCalls != 0 {
		t.Error("a refused review committed pages")
	}
}

// TestReview_RetriesWhenDetailsMove: anything else written to the draft's
// details makes the write stale; it is done again on what is there now, and
// gives up in the end.
func TestReview_RetriesWhenDetailsMove(t *testing.T) {
	g := newRevRig(t)
	g.mustWrite(t, cam, "a.md", comments(jComment("c0", "zero")))
	n := 0
	other := &server{src: g.repo.at(""), gitAt: g.s.gitAt}
	other.signs.people = testPeople()
	g.repo.beforeMetaWrite = func() bool {
		if n++; n%2 == 0 {
			return true // the competing write itself
		}
		if n == 1 {
			if err := call(as(ana), other.reviewWrite, map[string]any{"draft": "d", "path": "a.md", "review": comments(jComment("c1", "first"))}, nil); err != nil {
				t.Error(err)
			}
			return true
		}
		g.repo.mu.Lock()
		g.repo.metaSeq++
		g.repo.meta["d"].version = fmt.Sprintf("meta-%d", g.repo.metaSeq)
		g.repo.mu.Unlock()
		return n < 9
	}
	out := g.mustWrite(t, cam, "a.md", json.RawMessage(`{"v":1,"comments":[`+jComment("c2", "second")+`],"removed":{"c0":1}}`))
	if out.ids() != "c1 c2" || g.read(t, "a.md").ids() != "c1 c2" {
		t.Errorf("after the race: %s", out.ids())
	}

	g.repo.beforeMetaWrite = func() bool {
		g.repo.mu.Lock()
		defer g.repo.mu.Unlock()
		g.repo.metaSeq++
		g.repo.meta["d"].version = fmt.Sprintf("meta-%d", g.repo.metaSeq)
		return true
	}
	if _, err := g.write(cam, g.s.reviewWrite, "a.md", comments(jComment("c3", "x")), nil); err == nil || !strings.Contains(err.Error(), "kept changing") {
		t.Errorf("err = %v", err)
	}
}

// TestReview_Concurrent: people on two wiki processes, all at once.
func TestReview_Concurrent(t *testing.T) {
	g := newRevRig(t)
	two := &server{src: g.repo.at(""), gitAt: g.s.gitAt}
	two.signs.people = testPeople()
	var wg sync.WaitGroup
	const each = 4
	for i := range each {
		for who, p := range []struct {
			s  *server
			id plugin.Identity
		}{{g.s, ana}, {two, ben}} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				rev := json.RawMessage(fmt.Sprintf(`{"v":1,"comments":[%s],"suggestions":[%s]}`,
					jComment(fmt.Sprintf("c%d-%d", who, i), "x"), jInsert(fmt.Sprintf("s%d-%d", who, i), "y", p.id.UserID)))
				if err := call(as(p.id), p.s.reviewWrite, map[string]any{"draft": "d", "path": "a.md", "review": rev}, nil); err != nil {
					t.Error(err)
				}
			}()
		}
	}
	wg.Wait()
	got := g.read(t, "a.md").Review
	if len(got.Comments) != 2*each || len(got.Suggestions) != 2*each {
		t.Fatalf("kept %d comments and %d suggestions", len(got.Comments), len(got.Suggestions))
	}
	for _, c := range got.Comments {
		if want := map[byte]string{'0': anaID, '1': benID}[c.ID[1]]; c.Author != want {
			t.Errorf("%s is by %s", c.ID, c.Author)
		}
	}
}

// TestReview_Version: a copy read before someone else's change does not undo it
// when the client says which one it had read.
func TestReview_Version(t *testing.T) {
	g := newRevRig(t)
	first := g.mustWrite(t, ana, "a.md", comments(jComment("c1", "Hm")))
	g.mustWrite(t, ana, "a.md", json.RawMessage(strings.Replace(string(comments(jComment("c1", "Hm"))), `"open":true`, `"open":false`, 1)))
	stale := json.RawMessage(`{"v":1,"comments":[` + jComment("c1", "Hm") + `,` + jComment("c2", "Mine") + `]}`)
	out, err := g.write(ben, g.s.reviewComment, "a.md", stale, map[string]any{"review_version": first.Version})
	if err != nil || out.Review.Comments[0].Open || out.ids() != "c1 c2" {
		t.Errorf("with the version: %v %+v", err, out.Review.Comments)
	}
	_, err = g.write(ben, g.s.reviewComment, "a.md", stale, nil)
	wantCode(t, err, plugin.CodeNotAllowed, `reopen the comment "c1"`)
	for _, v := range []string{"nope", ver(page("A", "one"))} {
		if _, err := g.write(ben, g.s.reviewComment, "a.md", stale, map[string]any{"review_version": v}); err == nil || !strings.Contains(err.Error(), v) {
			t.Errorf("review_version %s: %v", v, err)
		}
	}
}

// TestSaveMany_Review: a page and its review in one save. A pending suggestion
// is no part of the page.
func TestSaveMany_Review(t *testing.T) {
	g := newRevRig(t)
	g.mustWrite(t, ana, "a.md", comments(jComment("c1", "Hm")))
	h := listen(t, g.s)
	h.onEvent = func(ev changeEvent) {
		if ev.Draft == "d" && !strings.Contains(g.read(t, "a.md").ids(), "s1") {
			t.Error("announced before the review could be read")
		}
	}
	same := page("A", "one")
	out := g.save(t, cam, map[string]any{"files": []any{file("a.md", same, map[string]any{"base_version": ver(same), "review": suggests(jInsert("s1", "two", camID))})}})
	if out.Versions["a.md"] != ver(same) {
		t.Errorf("a pending suggestion changed the page's version")
	}
	if r := out.Reviews["a.md"]; r.ids() != "c1 s1" || r.Version != g.read(t, "a.md").Version || out.ReviewError != "" {
		t.Errorf("reviews = %+v, %s", out.Reviews, out.ReviewError)
	}
	if ev := h.take(); len(ev) != 1 || !slices.Equal(ev[0].Paths, []string{"a.md"}) {
		t.Errorf("events = %+v", ev)
	}
	h.onEvent = nil

	// Accepting it: the text changes and the id is removed.
	next := page("A", "one two")
	out = g.save(t, cam, map[string]any{"files": []any{file("a.md", next, map[string]any{"base_version": ver(same), "review": removes("s1")})}})
	if r := out.Reviews["a.md"]; r.ids() != "c1" || r.Review.Removed["s1"] != revNow {
		t.Errorf("after accepting: %+v", r)
	}

	// Refused with everything else, before anything is written.
	head, details := g.repo.heads["d"], g.repo.meta["d"].version
	err := call(as(cam), g.s.saveMany, map[string]any{"draft": "d", "message": "m", "files": []any{
		file("b.md", page("B", "new"), nil),
		file("a.md", page("A", "newer"), map[string]any{"review": comments(jComment("c1", "Not mine"))}),
	}}, nil)
	wantCode(t, err, plugin.CodeNotAllowed, `"c1"`)
	if bad := g.saveStatus(t, map[string]any{"files": []any{file("a.md", page("A", "[x](nope.md)"), map[string]any{"review": comments(jComment("c5", "x"))})}}); bad.Status != statusInvalid {
		t.Errorf("a broken link: %+v", bad)
	}
	if bad := g.saveStatus(t, map[string]any{"files": []any{file("a.md", next+"x", map[string]any{"base_version": ver(same), "review": comments(jComment("c5", "x"))})}}); bad.Status != statusStale {
		t.Errorf("a stale page: %+v", bad)
	}
	if g.repo.heads["d"] != head || g.repo.meta["d"].version != details {
		t.Error("a refused save wrote something")
	}

	// A new draft gets the page and the review.
	var made saveOut
	if err := call(as(cam), g.s.saveMany, map[string]any{"message": "New", "files": []any{file("a.md", page("A", "other"), map[string]any{"review": suggests(jInsert("s9", "x", camID))})}}, &made); err != nil || made.Reviews["a.md"].ids() != "s9" {
		t.Errorf("new draft: %v %+v", err, made)
	}
}

func (g *revRig) saveStatus(t *testing.T, req map[string]any) saveOut {
	t.Helper()
	req["draft"], req["message"] = "d", "Save"
	var out saveOut
	if err := call(as(cam), g.s.saveMany, req, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestSaveMany_WithoutReview: a save that asks nothing of reviews neither
// answers them nor touches the draft's details.
func TestSaveMany_WithoutReview(t *testing.T) {
	g := newRevRig(t)
	g.mustWrite(t, ana, "a.md", comments(jComment("c1", "Hm")))
	version := g.repo.meta["d"].version
	g.repo.metaReads = nil
	out := g.save(t, cam, map[string]any{"files": []any{file("a.md", page("A", "two"), nil)}})
	if out.Reviews != nil || out.ReviewError != "" || len(g.repo.metaReads) != 0 {
		t.Errorf("an edit: %+v, %d reads", out, len(g.repo.metaReads))
	}
	// Making a page looks for a leftover, and does not need to find out.
	g.repo.metaReadErr = errors.New("down")
	if out = g.save(t, cam, map[string]any{"files": []any{file("new.md", page("N", ""), map[string]any{"base_version": ""})}}); out.ReviewError != "" {
		t.Errorf("a create: %+v", out)
	}
	g.repo.metaReadErr = nil
	if g.repo.meta["d"].version != version || g.read(t, "a.md").ids() != "c1" {
		t.Error("the details changed")
	}
}

// TestSaveMany_ReviewWriteFails: the pages are saved and the review is not. The
// answer says so, publishing is still refused, and wiki.review.write with the
// same review finishes it, however often it is sent.
func TestSaveMany_ReviewWriteFails(t *testing.T) {
	g := newRevRig(t)
	g.mustWrite(t, cam, "a.md", suggests(jInsert("s1", "two", camID)))
	g.repo.metaWriteErr = errors.New("push refused")
	accepted := page("A", "one two")
	out := g.save(t, cam, map[string]any{"files": []any{file("a.md", accepted, map[string]any{"review": removes("s1")})}})
	if !strings.Contains(out.ReviewError, "push refused") || out.Reviews != nil || g.repo.drafts["d"]["a.md"] != accepted {
		t.Fatalf("save: %+v", out)
	}
	g.repo.metaWriteErr = nil
	if g.read(t, "a.md").ids() != "s1" {
		t.Error("the suggestion is gone though its removal was not saved")
	}
	if p := publish(t, g.s, "d"); p.Status != statusUnresolved {
		t.Errorf("publish: %+v", p)
	}
	for range 2 {
		if r := g.mustWrite(t, cam, "a.md", removes("s1")); r.ids() != "" || r.Review.Removed["s1"] == 0 {
			t.Errorf("retry: %+v", r)
		}
	}
	if p := publish(t, g.s, "d"); p.Status != statusPublished {
		t.Errorf("publish: %+v", p)
	}
}

// TestSaveMany_ReviewMoves: a page's review moves with it, merged with what the save
// sends, keeping authors; a failed write is finished with moved_from.
func TestSaveMany_ReviewMoves(t *testing.T) {
	g := newRevRig(t)
	g.mustWrite(t, ana, "a.md", comments(jComment("c1", "Hm")))
	src := page("A", "one")
	move := func(from, to string, more map[string]any) map[string]any {
		f := map[string]any{"base_version": "", "moved_from": from}
		for k, v := range more {
			f[k] = v
		}
		return map[string]any{"files": []any{file(to, src, f)}, "deletes": []any{map[string]any{"path": from}}}
	}
	out := g.save(t, cam, move("a.md", "x/a.md", nil))
	if out.Reviews["x/a.md"].ids() != "c1" || g.files("review") != "review/x/a.md.json" {
		t.Fatalf("moved: %+v, files %s", out.Reviews, g.files("review"))
	}
	// Moved again with changes of the client's own, sent with all it had.
	all := json.RawMessage(`{"v":1,"comments":[` + jComment("c1", "Hm") + `],"suggestions":[` + jInsert("s1", "x", camID) + `]}`)
	g.repo.metaWriteErr = errors.New("down")
	if out = g.save(t, cam, move("x/a.md", "y.md", map[string]any{"review": all})); out.ReviewError == "" {
		t.Fatalf("%+v", out)
	}
	g.repo.metaWriteErr = nil
	_, err := g.write(cam, g.s.reviewWrite, "y.md", all, map[string]any{"moved_from": "b.md"})
	wantCode(t, err, plugin.CodeNotAllowed, "still has it")
	_, err = g.write(cam, g.s.reviewComment, "y.md", all, map[string]any{"moved_from": "x/a.md"})
	wantCode(t, err, plugin.CodeNotAllowed, "editor")
	r, err := g.write(cam, g.s.reviewWrite, "y.md", all, map[string]any{"moved_from": "x/a.md"})
	if err != nil || r.ids() != "c1 s1" || r.Review.Comments[0].Author != anaID || r.Review.Comments[0].At != revNow {
		t.Errorf("retry: %v %+v", err, r)
	}
	if g.files("review") != "review/y.md.json" {
		t.Errorf("files %s", g.files("review"))
	}
	for name, req := range map[string]map[string]any{
		"not deleted": {"files": []any{file("z.md", src, map[string]any{"base_version": "", "moved_from": "y.md"})}},
		"two from one": {"files": []any{file("z.md", src, map[string]any{"base_version": "", "moved_from": "y.md"}),
			file("w.md", src, map[string]any{"base_version": "", "moved_from": "y.md"})}, "deletes": []any{map[string]any{"path": "y.md"}}},
	} {
		req["draft"], req["message"] = "d", "m"
		if err := call(as(cam), g.s.saveMany, req, nil); err == nil || !strings.Contains(err.Error(), "moved") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestSaveMany_DeletedAndBack: deleting a page takes its review away. A new page
// there starts clean, and undoing the deletion brings the review back with its
// authors and times.
func TestSaveMany_DeletedAndBack(t *testing.T) {
	src := page("A", "one")
	del := map[string]any{"deletes": []any{map[string]any{"path": "a.md"}}}
	setup := func(t *testing.T) (*revRig, json.RawMessage) {
		g := newRevRig(t)
		g.mustWrite(t, ana, "a.md", comments(jComment("c1", "Hm")))
		out := g.mustWrite(t, ben, "a.md", suggests(jInsert("s1", "two", benID)))
		g.tick(100)
		raw, _ := json.Marshal(out.Review)
		return g, raw
	}
	back := func(rev json.RawMessage) map[string]any {
		f := map[string]any{"base_version": ""}
		if rev != nil {
			f["review"] = rev
		}
		return map[string]any{"files": []any{file("a.md", src, f)}}
	}
	restored := func(t *testing.T, g *revRig) {
		t.Helper()
		r := g.read(t, "a.md")
		if r.ids() != "c1 s1" || r.Review.Comments[0].Author != anaID || r.Review.Comments[0].At != revNow || r.Review.Suggestions[0].Updated != revNow {
			t.Errorf("after the undo: %+v", r)
		}
	}

	t.Run("undo", func(t *testing.T) {
		g, had := setup(t)
		if out := g.save(t, cam, del); out.Reviews != nil || out.ReviewError != "" || g.files(reviewDir) != "" {
			t.Fatalf("delete: %+v, files %s", out, g.files(reviewDir))
		}
		if row := g.s.reviewOf(context.Background(), backend.DraftRow{ID: "d", MetaVersion: "x"}); *row != (rowReview{}) {
			t.Errorf("the deleted page still counts: %+v", row)
		}
		g.save(t, cam, back(had))
		restored(t, g)
	})
	t.Run("undo whose review write fails", func(t *testing.T) {
		g, had := setup(t)
		g.save(t, cam, del)
		g.repo.metaWriteErr = errors.New("down")
		if out := g.save(t, cam, back(had)); out.ReviewError == "" {
			t.Fatal("no review_error")
		}
		g.repo.metaWriteErr = nil
		g.mustWrite(t, cam, "a.md", had)
		restored(t, g)
	})
	t.Run("a new page", func(t *testing.T) {
		g, had := setup(t)
		g.save(t, cam, del)
		g.save(t, cam, back(nil))
		if r := g.read(t, "a.md"); r.ids() != "" || r.Version != "" {
			t.Errorf("a new page has the old one's review: %+v", r)
		}
		// A reader who still has the old page open does not bring it back.
		if r, err := g.write(ben, g.s.reviewComment, "a.md", had, nil); err != nil || r.ids() != "" {
			t.Errorf("%v %s", err, r.ids())
		}
		out := g.save(t, cam, map[string]any{"files": []any{file("a.md", src, map[string]any{"review": comments(jComment("c2", "New"))})}})
		if out.Reviews["a.md"].ids() != "c2" {
			t.Errorf("%+v", out)
		}
	})
	// The deletion was saved and its details were not: the review is left behind,
	// blocks a publish, can be read and settled, and is not a later page's.
	leave := func(t *testing.T) (*revRig, json.RawMessage) {
		g, had := setup(t)
		g.repo.metaWriteErr = errors.New("down")
		if out := g.save(t, cam, del); out.ReviewError == "" {
			t.Fatal("no review_error")
		}
		g.repo.metaWriteErr = nil
		return g, had
	}
	t.Run("left behind and settled", func(t *testing.T) {
		g, _ := leave(t)
		if p := publish(t, g.s, "d"); p.Status != statusUnresolved {
			t.Errorf("publish: %+v", p)
		}
		if g.read(t, "a.md").ids() != "c1 s1" {
			t.Error("it cannot be read")
		}
		_, err := g.write(ben, g.s.reviewComment, "a.md", removes("c1"), nil)
		wantCode(t, err, plugin.CodeNotFound, "a.md")
		g.mustWrite(t, cam, "a.md", removes("c1", "s1"))
		if p := publish(t, g.s, "d"); p.Status != statusPublished {
			t.Errorf("publish: %+v", p)
		}
	})
	t.Run("left behind, then a new page", func(t *testing.T) {
		g, _ := leave(t)
		g.save(t, cam, back(nil))
		if r := g.read(t, "a.md"); r.ids() != "" {
			t.Errorf("the new page has %s", r.ids())
		}
	})
	t.Run("left behind, then the undo", func(t *testing.T) {
		g, had := leave(t)
		g.save(t, cam, back(had))
		restored(t, g)
	})
	t.Run("left behind, then a new page with a comment at once", func(t *testing.T) {
		g, _ := leave(t)
		g.repo.afterCommit = func() bool {
			if _, err := g.write(ben, g.s.reviewComment, "a.md", comments(jComment("c7", "Quick")), nil); err != nil {
				t.Error(err)
			}
			return false
		}
		out := g.save(t, cam, back(suggests(jInsert("s7", "x", camID))))
		if got := out.Reviews["a.md"].ids(); got != "c7 s7" {
			t.Errorf("the new page has %s", got)
		}
	})
}

// TestReview_StaleRemovalDoesNotResurrect: a tab that still has an accepted
// suggestion saves everything it holds.
func TestReview_StaleRemovalDoesNotResurrect(t *testing.T) {
	g := newRevRig(t)
	had := g.mustWrite(t, cam, "a.md", json.RawMessage(`{"v":1,"comments":[`+jComment("c1", "Hm")+`],"suggestions":[`+jInsert("s1", "two", camID)+`]}`))
	old, _ := json.Marshal(had.Review)
	g.mustWrite(t, cam, "a.md", removes("s1", "c1"))
	g.tick(500)
	out := g.save(t, ben, map[string]any{"files": []any{file("a.md", page("A", "edited"), map[string]any{"review": json.RawMessage(old), "review_version": had.Version})}})
	if r := out.Reviews["a.md"]; r.ids() != "" || r.Review.Removed["s1"] != revNow {
		t.Errorf("it came back: %+v", r)
	}
}

func TestDraftsList_Review(t *testing.T) {
	g := newRevRig(t)
	g.repo.newDraft("other", "ben@example.com", map[string]*string{"b.md": str(page("B", "x"))})
	g.mustWrite(t, ana, "a.md", json.RawMessage(`{"v":1,"comments":[`+jComment("c1", "Hm")+`,`+strings.Replace(jComment("c2", "Done"), `"open":true`, `"open":false`, 1)+`],"suggestions":[`+jInsert("s1", "x", anaID)+`]}`))
	g.mustWrite(t, ana, "b.md", suggests(jInsert("s2", "x", anaID)))
	row := func(id string) *rowReview {
		t.Helper()
		for _, r := range listDrafts(t, g.s, as(cam), nil) {
			if r.ID == id {
				return r.Review
			}
		}
		t.Fatalf("no row %s", id)
		return nil
	}
	if r := row("d"); r == nil || *r != (rowReview{CommentsOpen: 1, Suggestions: 2}) {
		t.Errorf("d: %+v", r)
	}
	if r := row("other"); r == nil || *r != (rowReview{}) {
		t.Errorf("other: %+v", r)
	}
	reads := func() (n int) {
		for _, p := range g.repo.metaReads {
			if p.Prefix != "" {
				n++
			}
		}
		return n
	}
	g.repo.metaReads = nil
	row("d")
	if reads() != 0 {
		t.Errorf("an unchanged draft's reviews were read %d times", reads())
	}
	g.mustWrite(t, ana, "b.md", removes("s2"))
	if r := row("d"); r.Suggestions != 1 || reads() != 1 {
		t.Errorf("after a change: %+v, %d reads", r, reads())
	}
	var det draftDetailsOut
	if err := call(as(cam), g.s.draftDetails, map[string]any{"draft": "d"}, &det); err != nil || det.Review == nil || *det.Review != (rowReview{CommentsOpen: 1, Suggestions: 1}) ||
		len(det.ReviewPages) != 1 || det.ReviewPages[0].rowReview != *det.Review || det.ReviewPages[0].Path == "" {
		t.Errorf("details: %v %+v", err, det.Review)
	}
	// One that cannot be read is counted as that; reading nothing is null.
	g.put("review/b.md.json", "{")
	if r := row("d"); r == nil || *r != (rowReview{CommentsOpen: 1, Suggestions: 1, Unreadable: 1}) {
		t.Errorf("unreadable: %+v", r)
	}
	g.put("x", "moved on")
	g.repo.metaReadErr = errors.New("down")
	rows := listDrafts(t, g.s, as(cam), nil)
	if len(rows) != 2 || rows[0].Review != nil || rows[1].Review == nil {
		t.Errorf("rows: %+v", rows)
	}
}

// TestGate_Suggestions: a pending suggestion on any page of the draft's details
// stops a publish; an open comment does not.
func TestGate_Suggestions(t *testing.T) {
	g := newRevRig(t)
	g.mustWrite(t, ana, "a.md", json.RawMessage(`{"v":1,"comments":[`+jComment("c1", "Hm")+`],"suggestions":[`+jInsert("s1", "x", anaID)+`,`+jInsert("s2", "y", anaID)+`]}`))
	g.mustWrite(t, ana, "b.md", suggests(jInsert("s3", "x", anaID))) // a page the draft does not change
	head, trunk := g.repo.heads["d"], g.repo.heads[""]
	var out publishOutcome
	if err := call(as(cam), g.s.draftPublish, map[string]any{"draft": "d", "statuses": true}, &out); err != nil {
		t.Fatal(err)
	}
	want := []pendingPage{{Path: "a.md", Count: 2}, {Path: "b.md", Count: 1}}
	if out.Status != statusUnresolved || out.OK || !slices.Equal(out.Suggestions, want) || out.Message != "3 suggestions are still pending: a.md (2), b.md (1)" {
		t.Errorf("out = %+v", out)
	}
	err := call(as(cam), g.s.draftPublish, map[string]any{"draft": "d"}, nil)
	wantCode(t, err, plugin.CodeNotAllowed, "3 suggestions are still pending: a.md (2), b.md (1)")
	if g.repo.heads["d"] != head || g.repo.heads[""] != trunk {
		t.Error("a refused publish wrote something")
	}

	g.mustWrite(t, ana, "a.md", removes("s1", "s2"))
	g.put("review/b.md.json", "{")
	if p := publish(t, g.s, "d"); p.Status != statusUnresolved {
		t.Errorf("a review that cannot be read: %+v", p)
	}
	g.put("review/b.md.json", `{"v":1}`)

	// One saved after the gate's first look is still seen before the publish.
	plain, hooked := g.s.val, false
	g.s.val = validate.NewEngine(headHook{wtVal{g.repo}, func() {
		if !hooked {
			hooked = true
			g.mustWrite(t, ana, "a.md", suggests(jInsert("s4", "x", anaID)))
		}
	}}, validate.WithSchema(validateSchema()))
	if p := publish(t, g.s, "d"); p.Status != statusUnresolved || !hooked {
		t.Errorf("a suggestion during the publish: %+v, %v", p, hooked)
	}
	g.s.val = plain
	g.mustWrite(t, ana, "a.md", removes("s4"))

	// One sent while the draft is being published waits, and is then refused.
	late := make(chan error, 1)
	g.repo.beforePublish = func() bool {
		go func() {
			_, err := g.write(ana, g.s.reviewWrite, "a.md", suggests(jInsert("s5", "x", anaID)), nil)
			late <- err
		}()
		time.Sleep(30 * time.Millisecond)
		return false
	}
	if p := publish(t, g.s, "d"); p.Status != statusPublished {
		t.Errorf("publish: %+v", p)
	}
	if err := <-late; err == nil {
		t.Error("a suggestion was saved to a draft that was published and deleted")
	}
	for p := range g.repo.trunk {
		if strings.Contains(p, "review") || strings.HasSuffix(p, ".json") {
			t.Errorf("%s reached trunk", p)
		}
	}
}

// settleSeen is a store that closes seen when a publish has taken its first look
// at the suggestions, which the read of its record follows.
type settleSeen struct {
	*wtView
	once *sync.Once
	seen chan struct{}
}

func (st settleSeen) ReadMeta(ctx context.Context, draft string, pick backend.MetaPick) (backend.MetaState, error) {
	if slices.Contains(pick.Names, publishFile) {
		st.once.Do(func() { close(st.seen) })
	}
	return st.wtView.ReadMeta(ctx, draft, pick)
}

// reviewTurnTaken reports whether anyone holds a turn for review writes.
func (s *server) reviewTurnTaken() bool {
	for i := range s.reviewMu {
		if !s.reviewMu[i].TryLock() {
			return true
		}
		s.reviewMu[i].Unlock()
	}
	return false
}

// TestGate_WaitsForTheReviewsOfASave: a save has committed its pages and is
// writing the suggestion it brought when the draft is published. The publish has
// already looked once and seen none. Its last look waits for the write, so it is
// refused and the draft, with the suggestion, stays.
func TestGate_WaitsForTheReviewsOfASave(t *testing.T) {
	g := newRevRig(t)
	store := settleSeen{wtView: g.repo.at(""), once: &sync.Once{}, seen: make(chan struct{})}
	g.s.src = store
	var out publishOutcome
	var pubErr error
	done := make(chan struct{})
	pub := func() {
		defer close(done)
		pubErr = call(as(ana), g.s.draftPublish, map[string]any{"draft": "d", "statuses": true}, &out)
	}
	g.repo.beforeMetaWrite = func() bool {
		if !g.s.reviewTurnTaken() {
			t.Error("a save writes its reviews without holding the draft's turn")
			pub() // nothing is in its way: let it do its worst before the write
			return false
		}
		go pub()
		<-store.seen // it has looked once, and can only wait for this write now
		return false
	}
	saved := g.save(t, cam, map[string]any{"files": []any{file("a.md", page("A", "two"), map[string]any{"review": suggests(jInsert("s1", "x", camID))})}})
	<-done
	if saved.ReviewError != "" || saved.Reviews["a.md"].ids() != "s1" {
		t.Errorf("save: %+v", saved)
	}
	if pubErr != nil || out.Status != statusUnresolved || len(g.repo.published) != 0 || g.repo.drafts["d"] == nil {
		t.Errorf("the publish passed a save's unwritten suggestion: %+v, %v", out, pubErr)
	}
}

// headHook runs hook whenever the validation asks for a commit.
type headHook struct {
	wtVal
	hook func()
}

func (h headHook) Head(ctx context.Context, wt string) (string, error) {
	h.hook()
	return h.wtVal.Head(ctx, wt)
}

// TestReview_Signatures: a pending suggestion changes neither what has to be
// signed nor a signature given; accepting it changes both.
func TestReview_Signatures(t *testing.T) {
	g := newSignRig(t)
	g.request(t, cam)
	g.sign(t, ana, "guides/a.md")
	before := g.state(t, ana).page(t, "guides/a.md")

	write := func(rev json.RawMessage) {
		t.Helper()
		if err := call(as(cam), g.s.reviewWrite, map[string]any{"draft": "sop", "path": "guides/a.md", "review": rev}, nil); err != nil {
			t.Fatal(err)
		}
	}
	write(json.RawMessage(`{"v":1,"comments":[` + jComment("c1", "Hm") + `],"suggestions":[` + jInsert("s1", "x", camID) + `]}`))
	same := pageA
	var out saveOut
	if err := call(as(cam), g.s.saveMany, map[string]any{"draft": "sop", "message": "m", "files": []any{file("guides/a.md", same, map[string]any{"review": suggests(jInsert("s2", "y", camID))})}}, &out); err != nil || out.ReviewError != "" {
		t.Fatalf("%v %+v", err, out)
	}
	st := g.state(t, ana)
	after := st.page(t, "guides/a.md")
	if after.Fingerprint != before.Fingerprint || after.describe() != before.describe() || len(st.Pages) != 2 {
		t.Errorf("a suggestion changed the signatures: %s, was %s", after.describe(), before.describe())
	}
	if err := call(as(cam), g.s.saveMany, map[string]any{"draft": "sop", "message": "m", "files": []any{
		file("guides/a.md", strings.Replace(same, "Do it.", "Do it x.", 1), map[string]any{"review": removes("s1", "s2")})}}, nil); err != nil {
		t.Fatal(err)
	}
	if p := g.state(t, ana).page(t, "guides/a.md"); p.Fingerprint == before.Fingerprint || !strings.Contains(p.describe(), "ana@example.com:page_changed") {
		t.Errorf("an accepted suggestion left the signature: %s", p.describe())
	}
}

// TestGate_UnrecordedPublishKeepsSuggestions: a draft that is published and kept
// to finish its record keeps its reviews. Publishing it again deletes it, so a
// suggestion made meanwhile stops that.
func TestGate_UnrecordedPublishKeepsSuggestions(t *testing.T) {
	g := newSignRig(t)
	rev := func(r json.RawMessage) {
		t.Helper()
		if err := call(as(cam), g.s.reviewWrite, map[string]any{"draft": "sop", "path": "guides/a.md", "review": r}, nil); err != nil {
			t.Fatal(err)
		}
	}
	rev(comments(jComment("c1", "Hm")))
	g.request(t, cam)
	for _, who := range []plugin.Identity{ana, ben} {
		g.sign(t, who, "guides/a.md", "guides/b.md")
	}
	g.store.failAfter, g.store.failErr = 0, errors.New("down")
	var out publishOutcome
	pub := func() publishOutcome {
		t.Helper()
		out = publishOutcome{}
		if err := call(as(cam), g.s.draftPublish, map[string]any{"draft": "sop", "statuses": true}, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if pub(); out.Status != statusPublished || !out.Unrecorded {
		t.Fatalf("publish: %+v", out)
	}
	if g.repo.meta["sop"] == nil || g.repo.meta["sop"].files["review/guides/a.md.json"] == nil {
		t.Fatal("the kept draft lost its reviews")
	}
	rev(suggests(jInsert("s1", "x", camID)))
	if pub(); out.Status != statusUnresolved || g.repo.drafts["sop"] == nil {
		t.Fatalf("publish again: %+v", out)
	}
	rev(removes("s1"))
	if pub(); out.Status != statusPublished || out.Unrecorded || g.repo.drafts["sop"] != nil {
		t.Errorf("finish: %+v", out)
	}
	if rows := g.recorded(sign.KindPublished); len(rows) != 4 {
		t.Errorf("recorded %v", rows)
	}
}
