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
	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni/plugin"
)

// oldSigned is a page with a block an earlier publish wrote, for each person.
func oldSigned(t *testing.T, text string, who ...string) string {
	t.Helper()
	var es []sign.SignedEntry
	for _, w := range who {
		es = append(es, sign.SignedEntry{Email: w, Name: w, Title: "Lead", SignedAt: "2026-01-01T00:00:00Z"})
	}
	out, err := sign.WriteSigned([]byte(text), es)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

const anaMail, benMail = "ana@example.com", "ben@example.com"

// publish is wiki.draft.publish of "sop" by Cam with statuses.
func (g *signRig) publish(t *testing.T, extra map[string]any) publishOutcome {
	t.Helper()
	req := map[string]any{"draft": "sop", "statuses": true}
	for k, v := range extra {
		req[k] = v
	}
	var out publishOutcome
	if err := call(as(cam), g.s.draftPublish, req, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// why is an outcome's unsigned pages as "path:reason" words.
func (o publishOutcome) why() string {
	var out []string
	for _, p := range o.Unsigned {
		out = append(out, p.Path+":"+string(p.Reason))
	}
	return strings.Join(out, " ")
}

// wantPublished fails unless path on trunk is signed by exactly who, for the
// text and images it has there.
func (g *signRig) wantPublished(t *testing.T, path string, who ...string) {
	t.Helper()
	g.repo.mu.Lock()
	tree := copyTree(g.repo.trunk)
	g.repo.mu.Unlock()
	fp, err := sign.Fingerprint(path, []byte(tree[path]), func(p string) (string, bool) { v := verOf(tree, p); return v, v != "" })
	if err != nil {
		t.Fatal(err)
	}
	entries, err := sign.ReadSigned([]byte(tree[path]))
	if err != nil || len(entries) != len(who) {
		t.Fatalf("%s: signatures %+v, %v", path, entries, err)
	}
	for i, e := range entries {
		if e.Email != who[i] || e.Fingerprint != fp {
			t.Errorf("%s: %+v, want %s on %s", path, e, who[i], fp)
		}
	}
}

// TestSaves_SignedIsTheGates proves no save can touch a page's signed: key,
// whichever handler it comes through, and that a save which leaves it alone is
// not stopped by it.
func TestSaves_SignedIsTheGates(t *testing.T) {
	was := oldSigned(t, pageA, anaMail, benMail)
	free := page("Free", "Text.")
	for name, tc := range map[string]struct {
		path, source string
		file         map[string]any // more fields of the file
		deletes      []string
		status       string
	}{
		"text only":         {path: "guides/a.md", source: strings.Replace(was, "Do it.", "Do it now.", 1), status: statusSaved},
		"another key":       {path: "guides/a.md", source: strings.Replace(was, "title: A", "title: AA", 1), status: statusSaved},
		"changed":           {path: "guides/a.md", source: strings.Replace(was, `"Lead"`, `"Boss"`, 1), status: statusInvalid},
		"reformatted":       {path: "guides/a.md", source: strings.Replace(was, `"Lead"`, `Lead`, 1), status: statusInvalid},
		"removed":           {path: "guides/a.md", source: pageA, status: statusInvalid},
		"front matter gone": {path: "guides/a.md", source: "Just text.\n", file: map[string]any{"remove_front_matter": true}, status: statusInvalid},
		"added":             {path: "free.md", source: oldSigned(t, free, anaMail), status: statusInvalid},
		"escaped key":       {path: "free.md", source: "---\ntitle: Free\n\"sign\\u0065d\":\n  - email: ana@example.com\n---\nText.\n", status: statusInvalid},
		"merged key":        {path: "free.md", source: "---\ntitle: Free\nx: &x\n  signed:\n    - email: ana@example.com\n<<: *x\n---\nText.\n", status: statusInvalid},
		"a copy":            {path: "guides/copy.md", source: was, file: map[string]any{"base_version": ""}, status: statusInvalid},
		"a copy without it": {path: "guides/copy.md", source: pageA, file: map[string]any{"base_version": ""}, status: statusSaved},
		"a rename":          {path: "guides/new.md", source: was, file: map[string]any{"base_version": ""}, deletes: []string{"guides/a.md"}, status: statusInvalid},
		"an old base":       {path: "guides/a.md", source: pageA, file: map[string]any{"base_version": ver(pageA)}, status: statusStale},
	} {
		t.Run(name, func(t *testing.T) {
			s, r := wtServer(t, map[string]string{"guides/a.md": was, "free.md": free, "guides/pic.png": "pic", "bad.md": page("Bad", "[x](gone.md)")})
			r.blobs[ver(pageA)] = pageA
			f := map[string]any{"path": tc.path, "source": tc.source}
			for k, v := range tc.file {
				f[k] = v
			}
			req := map[string]any{"message": "Edit", "files": []map[string]any{f}}
			for _, d := range tc.deletes {
				req["deletes"] = []map[string]any{{"path": d}}
			}
			var out saveOutcome
			if err := call(as(cam), s.saveMany, req, &out); err != nil || out.Status != tc.status {
				t.Fatalf("%+v, %v", out, err)
			}
			if tc.status != statusInvalid {
				return
			}
			if len(out.NewErrors) != 1 && !strings.Contains(name, "front matter") || !slices.ContainsFunc(out.NewErrors, func(e pathFinding) bool {
				return e.Path == tc.path && e.Code == codeSignedChanged && e.Anchor.Key == "signed"
			}) || len(r.drafts) != 0 || out.Counts.NewErrors != len(out.NewErrors) {
				t.Errorf("new errors %+v", out.NewErrors)
			}
			// The same through wiki.save (an error) and wiki.validate (a finding).
			f["message"] = "Edit"
			if tc.path != "guides/copy.md" && tc.path != "guides/new.md" {
				wantCode(t, call(as(cam), s.save, f, nil), plugin.CodeNotAllowed, "signed:")
			}
			var v struct {
				Counts validate.Counts `json:"counts"`
			}
			if err := call(as(cam), s.validate, map[string]any{"files": []map[string]any{{"path": tc.path, "source": tc.source}}, "removed": tc.deletes}, &v); err != nil || v.Counts.NewErrors != out.Counts.NewErrors {
				t.Errorf("validate: %+v, %v", v, err)
			}
		})
	}
}

// TestSaves_SignedAsPublished proves a draft whose signed: key an unfinished
// publish wrote can be edited and put back to what is published, and a page
// deleted in a draft can be restored with the block it had.
func TestSaves_SignedAsPublished(t *testing.T) {
	was := oldSigned(t, pageA, anaMail, benMail)
	gates := oldSigned(t, pageA, anaMail)
	s, r := wtServer(t, map[string]string{"guides/a.md": was, "guides/b.md": was, "guides/pic.png": "pic"})
	r.newDraft("sop", "cam@example.com", map[string]*string{"guides/a.md": &gates, "guides/b.md": nil})
	save := func(path, source, base string) string {
		return saveMany(t, s, map[string]any{"draft": "sop", "message": "Edit", "files": []map[string]any{{"path": path, "source": source, "base_version": base}}}).Status
	}
	if got := save("guides/a.md", strings.Replace(gates, "Do it", "Do that", 1), ver(gates)); got != statusSaved {
		t.Errorf("an edit: %s", got)
	}
	if got := save("guides/a.md", was, ver(strings.Replace(gates, "Do it", "Do that", 1))); got != statusSaved {
		t.Errorf("back to the published page: %s", got)
	}
	if got := save("guides/b.md", was, ""); got != statusSaved {
		t.Errorf("a deleted page restored: %s", got)
	}
}

// TestGate_Unsigned proves a draft is refused, with the reason per page, until
// everyone has signed, that a refusal writes nothing, and that a client which
// reads only errors gets one naming the people.
func TestGate_Unsigned(t *testing.T) {
	g := newSignRig(t)
	// Four dashes do not open a block, so who must sign c.md cannot be read.
	broken := "----\ntitle: C\nsignatures: ana@example.com\n---\nText.\n"
	lost := signed("D", "![x](/gone/x.png)", anaMail)
	// What is wrong with c.md and d.md besides is on trunk already, so it is no new error.
	g.repo.land("", map[string]*string{"guides/c.md": str("----\nText.\n"), "guides/d.md": &lost})
	g.repo.newDraft("sop", "cam@example.com", map[string]*string{"guides/a.md": &pageA, "guides/c.md": &broken, "guides/d.md": str(lost + "More.\n")})
	head, trunk := g.repo.heads["sop"], g.repo.heads[""]

	out := g.publish(t, nil)
	if out.Status != statusUnsigned || out.why() != "guides/a.md:missing guides/c.md:undetermined guides/d.md:undetermined" ||
		strings.Join(out.Unsigned[0].Missing, " ") != anaMail+" "+benMail || out.Head != head || out.Trunk != trunk || out.OK {
		t.Fatalf("out = %+v", out)
	}
	if !strings.Contains(out.Unsigned[1].Message, "can't be read") || !strings.Contains(out.Unsigned[2].Message, "gone/x.png") {
		t.Errorf("messages %+v", out.Unsigned)
	}
	wantCode(t, call(as(cam), g.s.draftPublish, map[string]any{"draft": "sop"}, nil), plugin.CodeNotAllowed, "guides/a.md: Waiting for ana@example.com, ben@example.com to sign")
	if g.repo.heads["sop"] != head || g.repo.heads[""] != trunk || g.repo.commitCalls != 0 || len(g.store.all()) != 0 {
		t.Error("a refusal wrote something")
	}

	// With nowhere to keep signatures: refused, except a draft that needs none.
	g.store.missing = true
	g.repo.newDraft("sop", "cam@example.com", map[string]*string{"guides/a.md": &pageA})
	for _, minor := range []bool{false, true} {
		if out := g.publish(t, map[string]any{"minor_correction": minor}); out.why() != "guides/a.md:unavailable" {
			t.Errorf("no table, minor %v: %+v", minor, out)
		}
	}
	g.repo.newDraft("sop", "cam@example.com", map[string]*string{"free.md": str(page("Free", ""))})
	if out := g.publish(t, nil); out.Status != statusPublished || g.repo.commitCalls != 0 {
		t.Errorf("a draft nobody signs: %+v, %d commits", out, g.repo.commitCalls)
	}
}

// TestGate_WritesSignedOnce proves the block is written in one commit for every
// page, that a page which already has it is not written again, and that a page
// the draft only changes an image of gets its new block too.
func TestGate_WritesSignedOnce(t *testing.T) {
	g := newSignRig(t)
	was := oldSigned(t, pageA, anaMail, benMail)
	g.repo.land("", map[string]*string{"guides/a.md": &was, "guides/b.md": &pageB})
	g.repo.newDraft("sop", "cam@example.com", map[string]*string{"guides/pic.png": str("pic two"), "guides/b.md": str(pageB + "More.\n")})
	g.request(t, cam)
	g.sign(t, ana, "guides/a.md", "guides/b.md")
	g.sign(t, ben, "guides/a.md", "guides/b.md")

	g.s.gate = failingGate{g.repo}
	if err := call(as(cam), g.s.draftPublish, map[string]any{"draft": "sop"}, nil); err == nil {
		t.Fatal("published")
	}
	if g.repo.commitCalls != 1 || len(g.repo.lastReq.Ops) != 2 {
		t.Fatalf("%d commits, ops %+v", g.repo.commitCalls, g.repo.lastReq.Ops)
	}
	g.s.gate = g.repo
	if out := g.publish(t, nil); out.Status != statusPublished || g.repo.commitCalls != 1 {
		t.Fatalf("%+v after %d commits", out, g.repo.commitCalls)
	}
	g.wantPublished(t, "guides/a.md", anaMail, benMail)
	g.wantPublished(t, "guides/b.md", anaMail, benMail)
	if got := len(g.recorded(sign.KindPublished)); got != 4 {
		t.Errorf("%d published rows", got)
	}
}

// failingGate cannot reach git.publish.
type failingGate struct{ *wtRepo }

func (failingGate) Publish(_ context.Context, _ backend.PublishRequest) (backend.PublishResult, error) {
	return backend.PublishResult{}, errors.New("no plugin registered for git.publish")
}

// TestGate_ForgedSigned proves a signed: block written into a draft outside
// the wiki never reaches trunk: a page that needs nobody, a translation and a
// new page go out with what trunk has, and a page that needs signatures is
// refused however complete its block looks. A block the gate itself left behind
// before the signers were taken off goes the same way.
func TestGate_ForgedSigned(t *testing.T) {
	g := newSignRig(t)
	g.s.signs.scope = sign.Scope{ContentDir: "content", DefaultLanguage: "en", Languages: []string{"en", "de"}}
	free, de := page("Free", ""), signed("DE", "Text.", anaMail)
	deWas := oldSigned(t, de, benMail)
	g.repo.land("", map[string]*string{"free.md": &free, "content/de/x.md": &deWas})
	g.repo.newDraft("sop", "cam@example.com", map[string]*string{
		"free.md":         str(oldSigned(t, free+"More.\n", anaMail)),
		"new.md":          str(oldSigned(t, page("New", ""), anaMail)),
		"content/de/x.md": str(oldSigned(t, de+"Mehr.\n", anaMail)),
	})
	if out := g.publish(t, nil); out.Status != statusPublished {
		t.Fatalf("%+v", out)
	}
	if got := g.repo.trunk["free.md"]; got != free+"More.\n" {
		t.Errorf("free.md %q", got)
	}
	if got := g.repo.trunk["new.md"]; got != page("New", "") {
		t.Errorf("new.md %q", got)
	}
	if got := g.repo.trunk["content/de/x.md"]; got != oldSigned(t, de+"Mehr.\n", benMail) {
		t.Errorf("the translation %q", got)
	}

	g.repo.newDraft("sop", "cam@example.com", map[string]*string{"guides/a.md": str(oldSigned(t, pageA, anaMail, benMail))})
	if out := g.publish(t, nil); out.why() != "guides/a.md:missing" {
		t.Errorf("a forged approval: %+v", out)
	}
}

// TestWhoMustSign_Today pins the rule as it stands while the owner decides
// about removed signers: the draft's own list is the one that counts, and a
// deletion needs nobody. Changing the decision changes whoMustSign and this
// test.
func TestWhoMustSign_Today(t *testing.T) {
	pg := func(s string) sign.Page { return sign.Page{Bytes: []byte(s), Exists: s != ""} }
	two, one, none := pageB, signed("B", "Do more.", "cam@example.com"), page("B", "Do more.")
	for name, tc := range map[string]struct {
		published, draft string
		want             string
	}{
		"unchanged": {two, two, anaMail + " " + benMail}, "new": {"", two, anaMail + " " + benMail},
		"replaced": {two, one, "cam@example.com"}, "removed": {two, none, ""}, "deleted": {two, "", ""},
	} {
		if got := whoMustSign(pg(tc.published), pg(tc.draft)); strings.Join(got.Signers, " ") != tc.want || (tc.want == "") != (got.Status == sign.None) {
			t.Errorf("%s: %+v", name, got)
		}
	}

	g := newSignRig(t)
	was := oldSigned(t, pageB, anaMail, benMail)
	g.repo.land("", map[string]*string{"guides/a.md": str(oldSigned(t, pageA, anaMail, benMail)), "guides/b.md": &was})
	g.repo.newDraft("sop", "cam@example.com", map[string]*string{"guides/a.md": nil, "guides/b.md": str(strings.Replace(was, "signatures:\n  - ana@example.com\n  - ben@example.com\n", "", 1))})
	if out := g.publish(t, nil); out.Status != statusPublished || len(g.store.all()) != 0 {
		t.Fatalf("%+v", out)
	}
	if _, there := g.repo.trunk["guides/a.md"]; there {
		t.Error("the deletion did not land")
	}
}

// TestGate_ChangesWhilePublishing proves what happens between two of the
// gate's steps counts: a signature withdrawn while the block is written stops
// the publish, and so does a save.
func TestGate_ChangesWhilePublishing(t *testing.T) {
	g := newSignRig(t)
	g.repo.newDraft("sop", "cam@example.com", map[string]*string{"guides/b.md": &pageB})
	g.request(t, cam)
	g.sign(t, ana, "guides/b.md")
	g.sign(t, ben, "guides/b.md")
	trunk := g.repo.heads[""]
	g.repo.beforeCommit = func() bool {
		if err := call(as(ben), g.s.signWithdraw, map[string]any{"draft": "sop", "page": "guides/b.md"}, nil); err != nil {
			t.Error(err)
		}
		return false
	}
	if out := g.publish(t, nil); out.why() != "guides/b.md:missing" || strings.Join(out.Unsigned[0].Missing, " ") != benMail || g.repo.heads[""] != trunk {
		t.Fatalf("withdrawn: %+v", out)
	}
	// The block with Ben's first signature is still in the draft; it must not go
	// out when he signs again, later.
	g.store.now = g.store.now.Add(time.Hour)
	g.sign(t, ben, "guides/b.md")
	edit := func() bool {
		g.repo.land("sop", map[string]*string{"other.md": str(page("Other", ""))})
		return false
	}
	g.repo.afterCommit = edit
	if out := g.publish(t, nil); out.Status != statusMoved || out.Head != g.repo.heads["sop"] || g.repo.heads[""] != trunk {
		t.Fatalf("a save after the gate's commit: %+v", out)
	}
	edit = func() bool {
		g.repo.land("sop", map[string]*string{"last.md": str(page("Last", ""))})
		return false
	}
	g.repo.beforeMetaWrite = edit
	if out := g.publish(t, nil); out.Status != statusMoved || out.Head != g.repo.heads["sop"] || g.repo.heads[""] != trunk {
		t.Fatalf("a save before the publish: %+v", out)
	}
	if out := g.publish(t, nil); out.Status != statusPublished {
		t.Fatalf("%+v", out)
	}
	g.wantPublished(t, "guides/b.md", anaMail, benMail)
}

// TestGate_MinorCorrection proves the state says beforehand what the gate then
// does: refused with the reason per page when one page fails, and otherwise
// each short page keeps trunk's signatures while a signed page uses its own.
func TestGate_MinorCorrection(t *testing.T) {
	g := newSignRig(t)
	wasA, wasB := oldSigned(t, pageA, anaMail, benMail), oldSigned(t, pageB, anaMail, benMail)
	g.repo.land("", map[string]*string{"guides/a.md": &wasA, "guides/b.md": &wasB})
	typo := func(s string) string { return strings.Replace(s, "Do", "Please do", 1) }
	newer := strings.Replace(typo(wasB), "2.0", "3.0", 1)
	g.repo.newDraft("sop", "cam@example.com", map[string]*string{"guides/a.md": str(typo(wasA)), "guides/b.md": &newer})

	st := g.state(t, cam)
	a, b := st.page(t, "guides/a.md").MinorCorrection, st.page(t, "guides/b.md").MinorCorrection
	if st.MinorCorrection.Possible || st.MinorCorrection.Why == "" || a == nil || !a.Possible || b == nil || b.Possible ||
		len(b.Reasons) != 1 || b.Reasons[0].Code != sign.RefusedVersionChanged {
		t.Fatalf("state %+v %+v %+v", st.MinorCorrection, a, b)
	}
	minor := map[string]any{"minor_correction": true}
	head := g.repo.heads["sop"]
	out := g.publish(t, minor)
	if out.why() != "guides/b.md:missing" || len(out.Unsigned[0].Correction) != 1 || out.Unsigned[0].Correction[0] != b.Reasons[0] || g.repo.heads["sop"] != head {
		t.Fatalf("%+v", out)
	}
	if err := call(as(cam), g.s.draftPublish, map[string]any{"draft": "sop", "minor_correction": true}, nil); err == nil || !strings.Contains(err.Error(), "can't be a minor correction: the version changed") {
		t.Errorf("as an error: %v", err)
	}

	// Once b is signed it needs no correction, and a alone is one.
	g.request(t, cam)
	g.sign(t, ana, "guides/b.md")
	g.sign(t, ben, "guides/b.md")
	if st := g.state(t, cam); !st.MinorCorrection.Possible || st.page(t, "guides/b.md").MinorCorrection != nil {
		t.Errorf("state %+v", st)
	}
	if out := g.publish(t, nil); out.why() != "guides/a.md:missing" {
		t.Errorf("not asked for: %+v", out)
	}
	if out := g.publish(t, minor); out.Status != statusPublished {
		t.Fatalf("%+v", out)
	}
	if g.repo.trunk["guides/a.md"] != typo(wasA) {
		t.Errorf("a.md %s", g.repo.trunk["guides/a.md"])
	}
	g.wantPublished(t, "guides/b.md", anaMail, benMail)
	if got := strings.Join(g.recorded(sign.KindCorrected), "|"); got != "guides/a.md cam@example.com" {
		t.Errorf("corrected %s", got)
	}
	if got := strings.Join(g.recorded(sign.KindPublished), "|"); got != "guides/b.md cam@example.com>ana@example.com|guides/b.md cam@example.com>ben@example.com" {
		t.Errorf("published %s", got)
	}
}

// TestGate_MinorCorrectionAfterTrunkMoved proves a page that was signed, and
// lost that to a change on trunk, is refused rather than quietly published
// under trunk's older signatures.
func TestGate_MinorCorrectionAfterTrunkMoved(t *testing.T) {
	g := newSignRig(t)
	was := oldSigned(t, pageA, anaMail, benMail)
	g.repo.land("", map[string]*string{"guides/a.md": &was})
	g.repo.newDraft("sop", "cam@example.com", map[string]*string{"guides/a.md": str(strings.Replace(was, "Do", "Please do", 1))})
	g.request(t, cam)
	g.sign(t, ana, "guides/a.md")
	g.sign(t, ben, "guides/a.md")
	g.repo.land("", map[string]*string{"guides/pic.png": str("pic two")})
	if out := g.publish(t, map[string]any{"minor_correction": true}); out.why() != "guides/a.md:published_changed" {
		t.Fatalf("%+v", out)
	}
}

// TestGate_TrunkPageShowsTheDraftsImage proves a draft that replaces a picture,
// and has no page that needs signatures, is still refused when trunk has since
// gained a signed page showing that picture.
func TestGate_TrunkPageShowsTheDraftsImage(t *testing.T) {
	g := newSignRig(t)
	g.repo.newDraft("sop", "cam@example.com", map[string]*string{"guides/pic.png": str("pic two")})
	g.repo.land("", map[string]*string{"guides/a.md": str(oldSigned(t, pageA, anaMail, benMail))})
	trunk := g.repo.heads[""]
	if out := g.publish(t, nil); out.why() != "guides/a.md:published_changed" || g.repo.heads[""] != trunk {
		t.Fatalf("%+v", out)
	}
}

// TestGate_UnrecordedDraft proves the note of an unfinished record is not lost
// with the draft: discarding it is refused until it can be recorded, and work
// saved on top is published only after it has been.
func TestGate_UnrecordedDraft(t *testing.T) {
	g := newSignRig(t)
	g.repo.newDraft("sop", "cam@example.com", map[string]*string{"guides/b.md": &pageB})
	g.request(t, cam)
	g.sign(t, ana, "guides/b.md")
	g.sign(t, ben, "guides/b.md")
	fail := func(n int) { g.store.failAfter, g.store.failErr = n, errors.New("server 500") }
	fail(1)
	if out := g.publish(t, nil); out.Status != statusPublished || !out.OK || !out.Unrecorded || out.Message == "" {
		t.Fatalf("%+v", out)
	}
	trunk := g.repo.heads[""]
	fail(0)
	if err := call(as(cam), g.s.draftDiscardAny, map[string]any{"draft": "sop"}, nil); err == nil || !strings.Contains(err.Error(), "publish it again") {
		t.Fatalf("discard: %v", err)
	}
	more := page("More", "")
	if out := saveMany(t, g.s, map[string]any{"draft": "sop", "message": "More", "files": []map[string]any{{"path": "more.md", "source": more, "base_version": ""}}}); out.Status != statusSaved {
		t.Fatalf("%+v", out)
	}
	fail(0)
	if err := call(as(cam), g.s.draftPublish, map[string]any{"draft": "sop", "statuses": true}, nil); !errors.Is(err, errUnrecorded) || g.repo.heads[""] != trunk {
		t.Fatalf("publish on top of an unfinished one: %v", err)
	}
	if out := g.publish(t, nil); out.Status != statusPublished || out.Unrecorded || g.repo.trunk["more.md"] != more {
		t.Fatalf("%+v", out)
	}
	if got := g.recorded(sign.KindPublished); len(got) != 2 {
		t.Errorf("published rows %v", got)
	}
	if len(g.repo.drafts) != 0 {
		t.Error("the draft was kept")
	}
}

// TestGate_ForgedPlan proves a publish.json written by someone else, for a
// commit that is on trunk, cannot make the wiki record a signature nobody made.
func TestGate_ForgedPlan(t *testing.T) {
	for name, row := range map[string]signRow{
		"a signature":           {Kind: sign.KindSigned, Email: anaMail, UserID: anaID, Meaning: signMeaning},
		"a withdrawal":          {Kind: sign.KindWithdrawn, Email: anaMail, UserID: anaID},
		"published, not signed": {Kind: sign.KindPublished, Email: "cam@example.com", RefersTo: newUUID()},
	} {
		g := newSignRig(t)
		g.repo.newDraft("sop", "cam@example.com", map[string]*string{"guides/b.md": &pageB})
		g.request(t, cam)
		trunk := g.repo.heads[""]
		row.PagePath, row.Fingerprint, row.Draft = "guides/b.md", g.state(t, ana).page(t, "guides/b.md").Fingerprint, "sop"
		st, err := g.repo.ReadMeta(context.Background(), "sop")
		if err != nil {
			t.Fatal(err)
		}
		req, err := parseSignRequest(st)
		if err != nil {
			t.Fatal(err)
		}
		row.RequestID = req.ID
		raw, _ := json.Marshal(publishRecord{Schema: 1, Head: g.repo.baseHeads["sop"], RequestID: req.ID, Rows: []signRow{row}})
		if _, err := g.repo.WriteMeta(context.Background(), "sop", nil, []backend.MetaOp{{Op: backend.MetaPut, Name: publishFile, Content: raw}}); err != nil {
			t.Fatal(err)
		}
		if err := call(as(cam), g.s.draftPublish, map[string]any{"draft": "sop", "statuses": true}, nil); err == nil || !strings.Contains(err.Error(), publishFile) {
			t.Errorf("%s: %v", name, err)
		}
		if len(g.store.all()) != 0 || g.repo.heads[""] != trunk {
			t.Errorf("%s was recorded: %+v", name, g.store.all())
		}
	}
}

// TestGate_RacePublishers publishes one draft from several requests while
// people sign, withdraw and edit it. Whatever wins, trunk never has a page whose
// block is not whole and true for its text, and a signature is recorded as
// published at most once. Run with -race.
func TestGate_RacePublishers(t *testing.T) {
	landed := 0
	for i := range 30 {
		g := newSignRig(t)
		g.repo.newDraft("sop", "cam@example.com", map[string]*string{"guides/b.md": &pageB})
		g.request(t, cam)
		g.sign(t, ana, "guides/b.md")
		signB := g.signReq(t, "guides/b.md")
		var wg sync.WaitGroup
		start := make(chan struct{})
		run := func(f func()) {
			wg.Add(1)
			go func() { defer wg.Done(); <-start; f() }()
		}
		var mu sync.Mutex
		ok := 0
		for range 3 {
			run(func() {
				for range 4 {
					var out publishOutcome
					if err := call(as(cam), g.s.draftPublish, map[string]any{"draft": "sop", "statuses": true}, &out); err == nil && out.Status == statusPublished {
						mu.Lock()
						ok++
						mu.Unlock()
					}
				}
			})
		}
		run(func() { _ = call(fresh(ben), g.s.signPages, signB, nil) })
		run(func() { g.repo.land("", map[string]*string{"news.md": str(page("News", fmt.Sprint(i)))}) })
		if i%3 == 0 {
			run(func() {
				_ = call(as(cam), g.s.saveMany, map[string]any{"draft": "sop", "message": "Edit", "files": []map[string]any{
					{"path": "guides/b.md", "source": strings.Replace(pageB, "Do more", "Do less", 1)}}}, nil)
			})
		}
		if i%3 == 1 {
			run(func() {
				_ = call(as(ana), g.s.signWithdraw, map[string]any{"draft": "sop", "page": "guides/b.md"}, nil)
			})
		}
		close(start)
		wg.Wait()
		if g.repo.trunk["guides/b.md"] == "" {
			if ok != 0 {
				t.Fatalf("run %d: %d requests say published, and trunk has no page", i, ok)
			}
			continue
		}
		landed++
		g.wantPublished(t, "guides/b.md", anaMail, benMail)
		if got := g.recorded(sign.KindPublished); len(got) != 2 || ok != 1 {
			t.Fatalf("run %d: %d requests say published, rows %v", i, ok, got)
		}
	}
	if landed == 0 {
		t.Fatal("no run published, so the race was never checked")
	}
	t.Logf("%d of 30 runs published", landed)
}

// TestDraftsList_Signatures proves the list says who waits for whom without
// calling it an error, reads the records of all drafts in one query, and reads
// nothing else again for drafts that did not change.
func TestDraftsList_Signatures(t *testing.T) {
	g := newSignRig(t)
	g.repo.newDraft("free", "cam@example.com", map[string]*string{"free.md": str(page("Free", ""))})
	g.repo.newDraft("other", "cam@example.com", map[string]*string{"guides/o.md": str(signed("O", "Text.", anaMail))})
	g.request(t, cam)
	if err := call(as(cam), g.s.signaturesRequest, map[string]any{"draft": "other"}, nil); err != nil {
		t.Fatal(err)
	}
	list := func() map[string]string {
		out := map[string]string{}
		for _, r := range listDrafts(t, g.s, as(cam), nil) {
			raw, _ := json.Marshal(r.Signatures)
			out[r.ID] = fmt.Sprintf("%d %s", errs(r.Errors), raw)
		}
		return out
	}
	want := func(id, w string) {
		t.Helper()
		if got := list()[id]; got != w {
			t.Errorf("%s: %s, want %s", id, got, w)
		}
	}
	want("free", `0 {"needed":false,"waiting":false,"people":0}`)
	want("sop", `0 {"needed":true,"waiting":true,"people":2}`)
	want("other", `0 {"needed":true,"waiting":true,"people":1}`)
	g.sign(t, ana, "guides/a.md", "guides/b.md")
	want("sop", `0 {"needed":true,"waiting":true,"people":1}`)
	g.sign(t, ben, "guides/a.md", "guides/b.md")
	want("sop", `0 {"needed":true,"waiting":false,"people":0}`)

	reads, calls := g.store.reads, g.repo.changesCalls["sop"]
	list()
	if g.store.reads != reads+1 || g.repo.changesCalls["sop"] != calls+1 {
		t.Errorf("an unchanged list took %d record reads and %d Changes calls", g.store.reads-reads, g.repo.changesCalls["sop"]-calls)
	}
	var d draftDetailsOut
	if err := call(as(cam), g.s.draftDetails, map[string]any{"draft": "other"}, &d); err != nil || d.Signatures == nil || d.Signatures.People != 1 || len(d.Diagnostics) == 0 {
		t.Errorf("details %+v, %v", d.draftRow, err)
	}
	var v struct {
		Counts validate.Counts `json:"counts"`
	}
	if err := call(as(cam), g.s.validate, map[string]any{"draft": "other", "scope": "draft"}, &v); err != nil || v.Counts.Errors != 0 || v.Counts.Warnings != 0 {
		t.Errorf("validate calls a missing signature a finding: %+v, %v", v, err)
	}

	g.s.signs.store = brokenStore{g.store}
	if got := list(); got["sop"] != "0 null" || got["free"] != `0 {"needed":false,"waiting":false,"people":0}` {
		t.Errorf("unreadable records: %v", got)
	}
}
