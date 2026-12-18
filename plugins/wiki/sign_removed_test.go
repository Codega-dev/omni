package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni/plugin"
)

// A draft that takes the signers off a published page, replaces them or deletes
// the page needs one of them (sign.WhoMustSign). These tests follow that rule
// through the handlers and the publish gate.

const camMail = "cam@example.com"

// removedRig is signRig with guides/a.md (which shows guides/pic.png) and
// guides/b.md published, both signed by Ana and Ben, and the draft "sop"
// changing files.
func removedRig(t *testing.T, files map[string]*string) *signRig {
	t.Helper()
	g := newSignRig(t)
	g.repo.land("", map[string]*string{"guides/a.md": &publishedA, "guides/b.md": &publishedB})
	g.repo.newDraft("sop", camMail, files)
	return g
}

var publishedA, publishedB = withBlock(pageA, anaMail, benMail), withBlock(pageB, anaMail, benMail)

// withBlock is oldSigned for a package variable.
func withBlock(text string, who ...string) string {
	var es []sign.SignedEntry
	for _, w := range who {
		es = append(es, sign.SignedEntry{Email: w, Name: w, Title: "Lead", SignedAt: "2026-01-01T00:00:00Z"})
	}
	out, err := sign.WriteSigned([]byte(text), es)
	if err != nil {
		panic(err)
	}
	return string(out)
}

// signersTo is publishedB with its list of signers replaced by list, a whole
// front matter entry or "".
func signersTo(list string) *string {
	return str(strings.Replace(publishedB, "signatures:\n  - ana@example.com\n  - ben@example.com\n", list, 1))
}

// waiting is an outcome's unsigned pages as "path:missing/any of" words.
func (o publishOutcome) waiting() string {
	var out []string
	for _, p := range o.Unsigned {
		out = append(out, p.Path+":"+strings.Join(p.Missing, ",")+"/"+strings.Join(p.AnyOf, ","))
	}
	return strings.Join(out, " ")
}

// wantWaiting fails unless a publish is refused, with trunk as it was, waiting
// for exactly want.
func (g *signRig) wantWaiting(t *testing.T, want string) publishOutcome {
	t.Helper()
	trunk := g.repo.heads[""]
	out := g.publish(t, nil)
	if out.Status != statusUnsigned || out.waiting() != want || g.repo.heads[""] != trunk {
		t.Fatalf("%s %s, want unsigned %s\n%+v", out.Status, out.waiting(), want, out)
	}
	return out
}

func (g *signRig) mustPublish(t *testing.T) {
	t.Helper()
	if out := g.publish(t, nil); out.Status != statusPublished || out.Unrecorded {
		t.Fatalf("%+v", out)
	}
}

// TestRemoved_Cases is the rule at the gate: what a draft does to a published
// page's signers, whom the publish waits for, and who is on the page after they
// have signed.
func TestRemoved_Cases(t *testing.T) {
	for name, tc := range map[string]struct {
		list    string
		waiting string
		sign    []plugin.Identity
		block   []string
	}{
		"same people, other spelling": {"approvers: [' BEN@example.com', Ana@Example.com, ana@example.com]\n", "ana@example.com,ben@example.com/", []plugin.Identity{ana, ben}, []string{anaMail, benMail}},
		"one added":                   {"signatures: [ana@example.com, ben@example.com, cam@example.com]\n", "ana@example.com,ben@example.com,cam@example.com/", []plugin.Identity{ana, ben, cam}, []string{anaMail, benMail, camMail}},
		"one removed":                 {"signatures: [ben@example.com]\n", "ben@example.com/", []plugin.Identity{ben}, []string{benMail}},
		"one replaced":                {"signatures: [ben@example.com, cam@example.com]\n", "ben@example.com,cam@example.com/", []plugin.Identity{ben, cam}, []string{benMail, camMail}},
		"all replaced":                {"signatures: [cam@example.com]\n", "cam@example.com/ana@example.com,ben@example.com", []plugin.Identity{cam, ben}, []string{benMail, camMail}},
		"list gone":                   {"", "/ana@example.com,ben@example.com", []plugin.Identity{ana}, []string{anaMail}},
		"list emptied":                {"signatures: []\n", "/ana@example.com,ben@example.com", []plugin.Identity{ben}, []string{benMail}},
		"both of the group":           {"", "/ana@example.com,ben@example.com", []plugin.Identity{ana, ben}, []string{anaMail, benMail}},
	} {
		t.Run(name, func(t *testing.T) {
			g := removedRig(t, map[string]*string{"guides/b.md": signersTo(tc.list)})
			g.wantWaiting(t, "guides/b.md:"+tc.waiting)
			g.request(t, cam)
			for i, who := range tc.sign {
				// Everyone is needed, but for the second of a group.
				if i > 0 && name == "both of the group" {
					break
				}
				if i > 0 {
					g.wantWaiting(t, g.publish(t, nil).waiting())
				}
				g.sign(t, who, "guides/b.md")
			}
			if name == "both of the group" {
				// The state no longer waits for Ben, and he may sign all the same.
				if st := g.state(t, ben); st.CanSign || !st.Satisfied {
					t.Errorf("state %+v", st)
				}
				g.sign(t, ben, "guides/b.md")
			}
			g.mustPublish(t)
			g.wantPublished(t, "guides/b.md", tc.block...)
			var want []string
			for _, who := range tc.block {
				want = append(want, "guides/b.md cam@example.com>"+who)
			}
			if got := g.recorded(sign.KindPublished); !slices.Equal(got, want) {
				t.Errorf("published rows %v, want %v", got, want)
			}
		})
	}
}

// TestRemoved_Deletion follows a deletion and a move: one signer of the old path
// is enough, the record stays in its history, and the page goes.
func TestRemoved_Deletion(t *testing.T) {
	moved := pageB
	g := removedRig(t, map[string]*string{"guides/a.md": nil, "guides/b.md": nil, "guides/moved.md": &moved})
	out := g.wantWaiting(t, "guides/a.md:/ana@example.com,ben@example.com guides/b.md:/ana@example.com,ben@example.com guides/moved.md:ana@example.com,ben@example.com/")
	if u := out.Unsigned[0]; u.Reason != unsignedMissing || !strings.Contains(u.Message, "one of ana@example.com, ben@example.com to sign") || !strings.Contains(u.Message, "deletes or moves") {
		t.Errorf("%+v", u)
	}
	wantCode(t, call(as(cam), g.s.draftPublish, map[string]any{"draft": "sop"}, nil), plugin.CodeNotAllowed, "deletes or moves the page")

	g.request(t, cam)
	st := g.state(t, ana)
	a := st.page(t, "guides/a.md")
	if a.Change != "D" || a.Requirement != "required" || len(a.Signers) != 0 || strings.Join(a.AnyOf, " ") != anaMail+" "+benMail ||
		len(a.MissingAnyOf) != 2 || len(a.Missing) != 0 || !a.CanSign || !sign.IsDeletion(a.Fingerprint) || a.MinorCorrection == nil ||
		a.MinorCorrection.Possible || a.MinorCorrection.Reasons[0].Code != sign.RefusedDeleted {
		t.Fatalf("state %+v", a)
	}
	if g.state(t, cam).page(t, "guides/a.md").CanSign {
		t.Error("Cam, who is no signer, can sign the deletion")
	}
	var no signAnswer
	if err := call(fresh(cam), g.s.signPages, g.signReq(t, "guides/a.md"), &no); err != nil || no.Status != string(refuseNotRequired) {
		t.Errorf("Cam signs: %+v, %v", no, err)
	}
	g.sign(t, ana, "guides/a.md", "guides/moved.md")
	g.wantWaiting(t, "guides/b.md:/ana@example.com,ben@example.com guides/moved.md:ben@example.com/")
	g.sign(t, ben, "guides/b.md", "guides/moved.md")
	g.mustPublish(t)
	for _, p := range []string{"guides/a.md", "guides/b.md"} {
		if _, there := g.repo.trunk[p]; there {
			t.Errorf("%s is still published", p)
		}
	}
	g.wantPublished(t, "guides/moved.md", anaMail, benMail)

	var hist struct{ Rows []signHistoryRow }
	if err := call(as(ana), g.s.signaturesHistory, map[string]any{"path": "guides/a.md"}, &hist); err != nil || len(hist.Rows) != 2 {
		t.Fatalf("history %+v, %v", hist, err)
	}
	for _, r := range hist.Rows {
		if !r.Deletion || !r.Recorded || r.Fingerprint != a.Fingerprint || r.PageVersion != "2.0" ||
			r.Kind == sign.KindPublished && (r.TrunkCommit != g.repo.heads[""] || r.Email != camMail) || r.Kind == sign.KindSigned && r.Email != anaMail {
			t.Errorf("row %+v", r)
		}
	}
	var at struct{ Rows []signHistoryRow }
	if err := call(as(ana), g.s.signaturesHistory, map[string]any{"path": "guides/moved.md"}, &at); err != nil || len(at.Rows) != 4 ||
		slices.ContainsFunc(at.Rows, func(r signHistoryRow) bool { return r.Deletion }) {
		t.Errorf("history of the new path %+v, %v", at, err)
	}
}

// TestRemoved_Scope proves translations need nobody, whatever is done to them,
// and that moving a page out of the signed language is a deletion.
func TestRemoved_Scope(t *testing.T) {
	g := newSignRig(t)
	g.s.signs.scope = sign.Scope{ContentDir: "content", DefaultLanguage: "en", Languages: []string{"en", "de"}}
	g.repo.land("", map[string]*string{"content/en/b.md": &publishedB, "content/de/b.md": &publishedB, "content/de/c.md": &publishedB})
	g.repo.newDraft("sop", camMail, map[string]*string{"content/de/b.md": nil, "content/de/c.md": signersTo("")})
	g.mustPublish(t)

	g.repo.newDraft("sop", camMail, map[string]*string{"content/en/b.md": nil, "content/de/b.md": &pageB})
	g.wantWaiting(t, "content/en/b.md:/ana@example.com,ben@example.com")
	g.request(t, cam)
	g.sign(t, ben, "content/en/b.md")
	g.mustPublish(t)
}

// TestRemoved_UnreadablePublished proves a published list nobody can read stops
// a draft that drops it or the page, and lets one through that repairs it, on
// the signatures of the signers it names.
func TestRemoved_UnreadablePublished(t *testing.T) {
	broken := "---\ntitle: B\nsignatures: {a: b}\n---\nDo more.\n"
	for name, draft := range map[string]*string{"deleted": nil, "dropped": str(page("B", "Do more."))} {
		g := newSignRig(t)
		g.repo.land("", map[string]*string{"guides/b.md": &broken})
		g.repo.newDraft("sop", camMail, map[string]*string{"guides/b.md": draft})
		if out := g.publish(t, nil); out.why() != "guides/b.md:undetermined" || !strings.Contains(out.Unsigned[0].Message, "with a list that can be read") {
			t.Errorf("%s: %+v", name, out)
		}
		if b := g.state(t, ana).page(t, "guides/b.md"); b.Requirement != "unknown" || b.CanSign {
			t.Errorf("%s: %+v", name, b)
		}
		wantCode(t, call(as(cam), g.s.signaturesRequest, map[string]any{"draft": "sop"}, nil), plugin.CodeNotAllowed, "can't be read")
	}

	g := newSignRig(t)
	g.repo.land("", map[string]*string{"guides/b.md": &broken})
	g.repo.newDraft("sop", camMail, map[string]*string{"guides/b.md": &pageB})
	g.wantWaiting(t, "guides/b.md:ana@example.com,ben@example.com/")
	g.request(t, cam)
	g.sign(t, ana, "guides/b.md")
	g.sign(t, ben, "guides/b.md")
	g.mustPublish(t)
	// And then one of those is needed to drop it.
	g.repo.newDraft("sop", camMail, map[string]*string{"guides/b.md": nil})
	g.wantWaiting(t, "guides/b.md:/ana@example.com,ben@example.com")
}

// TestRemoved_TwoDrafts looks for a way round in two steps: a first draft that
// nobody loses a signer to, which leaves a page the second can do as it likes
// with.
func TestRemoved_TwoDrafts(t *testing.T) {
	// A list that only turns unreadable with the signed: key below it.
	trap := "---\ntitle: B\nsignatures: [ana@example.com, ben@example.com]\n--- 0\n---\nDo more.\n"
	for name, first := range map[string]*string{
		"made unreadable":       signersTo("signatures: {a: b}\n"),
		"unreadable once there": &trap,
		"hidden in signed":      str(strings.Replace(publishedB, "\nsigned:\n", "\nsigned:\n? approvers\n: [cam@example.com]\n", 1)),
	} {
		g := removedRig(t, map[string]*string{"guides/b.md": first})
		if out := g.publish(t, map[string]any{"minor_correction": true}); out.Status != statusUnsigned && out.Status != statusInvalid {
			t.Errorf("%s: %+v", name, out)
		}
		_ = call(as(cam), g.s.signaturesRequest, map[string]any{"draft": "sop"}, nil)
		for _, who := range []plugin.Identity{ana, ben, cam} {
			for _, p := range g.state(t, who).Pages {
				if p.CanSign {
					g.sign(t, who, p.Path)
				}
			}
		}
		if out := g.publish(t, nil); out.Status == statusPublished && !strings.Contains(g.repo.trunk["guides/b.md"], "  - ben@example.com\n") {
			t.Errorf("%s reached trunk: %s", name, g.repo.trunk["guides/b.md"])
		}
		if got := sign.ParseRequirement([]byte(g.repo.trunk["guides/b.md"])); strings.Join(got.Signers, " ") != anaMail+" "+benMail {
			t.Errorf("%s: trunk names %+v", name, got)
		}
	}

	// Adding a friend needs the signers there are, and only then can the friend
	// let the others go.
	g := removedRig(t, map[string]*string{"guides/b.md": signersTo("signatures: [cam@example.com, ana@example.com]\n")})
	g.request(t, cam)
	g.sign(t, cam, "guides/b.md")
	g.wantWaiting(t, "guides/b.md:ana@example.com/")
}

// TestRemoved_DeletedAndMadeAgain proves a page deleted and written again at the
// same path in one draft is a change to the published page, and that a
// signature on the one state never counts in the other.
func TestRemoved_DeletedAndMadeAgain(t *testing.T) {
	g := removedRig(t, map[string]*string{"guides/b.md": nil})
	g.request(t, cam)
	g.sign(t, ana, "guides/b.md")
	if !g.state(t, ana).Satisfied {
		t.Fatal("the deletion is not approved")
	}
	g.repo.land("sop", map[string]*string{"guides/b.md": str(page("B", "Do nothing."))})
	g.wantWaiting(t, "guides/b.md:/ana@example.com,ben@example.com")
	g.sign(t, ana, "guides/b.md")
	g.repo.land("sop", map[string]*string{"guides/b.md": nil})
	if out := g.wantWaiting(t, "guides/b.md:/ana@example.com,ben@example.com"); out.Unsigned[0].Reason != unsignedMissing {
		t.Errorf("%+v", out)
	}
	// Back to what is published: nothing to sign.
	g.repo.land("sop", map[string]*string{"guides/b.md": &publishedB, "other.md": str(page("Other", ""))})
	g.mustPublish(t)
}

// TestRemoved_AfterTheRequest proves a draft opened for signing before it took
// the signers away is judged as it is now: what was signed no longer counts,
// and the published signers can sign without being asked again.
func TestRemoved_AfterTheRequest(t *testing.T) {
	g := removedRig(t, map[string]*string{"guides/b.md": str(publishedB + "More.\n")})
	g.request(t, cam)
	g.sign(t, ana, "guides/b.md")
	g.sign(t, ben, "guides/b.md")
	g.repo.land("sop", map[string]*string{"guides/b.md": str(*signersTo("signatures: [cam@example.com]\n") + "More.\n")})
	g.wantWaiting(t, "guides/b.md:cam@example.com/ana@example.com,ben@example.com")
	g.sign(t, cam, "guides/b.md")
	g.wantWaiting(t, "guides/b.md:/ana@example.com,ben@example.com")
	if b := g.state(t, ben).page(t, "guides/b.md"); !b.CanSign || b.Stale[0].Reason != sign.ReasonPageChanged {
		t.Errorf("Ben sees %+v", b)
	}
	// Asking again goes to the group alone, and says one is enough.
	_, err := g.s.updateSignRequest(context.Background(), "sop", func(r *signRequest) bool { r.Sent = nil; return true })
	if err != nil {
		t.Fatal(err)
	}
	g.mail.sent = nil
	if out := g.request(t, cam); len(out.Missing) != 0 || len(out.AnyOf) != 1 || len(out.AnyOf[0].Any) != 2 || g.mail.to() != anaMail+" "+benMail {
		t.Errorf("asked %+v, emailed %s", out, g.mail.to())
	}
	g.sign(t, ben, "guides/b.md")
	g.mustPublish(t)
	g.wantPublished(t, "guides/b.md", benMail, camMail)
}

// TestRemoved_TrunkChanges proves the published list is trunk's as it is now,
// however old the draft: signers trunk gained are the ones who can approve, and
// a change to the published page, its image included, ends the approval of its
// deletion with a reason of its own.
func TestRemoved_TrunkChanges(t *testing.T) {
	g := removedRig(t, map[string]*string{"guides/a.md": nil})
	g.request(t, cam)
	g.sign(t, ana, "guides/a.md")
	g.repo.land("", map[string]*string{"guides/pic.png": str("pic two")})
	out := g.wantWaiting(t, "guides/a.md:/ana@example.com,ben@example.com")
	if u := out.Unsigned[0]; u.Reason != unsignedPublishedChanged || !strings.Contains(u.Message, "after its deletion was signed") {
		t.Errorf("%+v", u)
	}
	g.sign(t, ana, "guides/a.md")
	g.mustPublish(t)

	// The draft is as it was, and the page it deletes has another signer now.
	g = removedRig(t, map[string]*string{"guides/b.md": nil})
	g.request(t, cam)
	g.sign(t, ana, "guides/b.md")
	g.repo.land("", map[string]*string{"guides/b.md": signersTo("signatures: [cam@example.com]\n")})
	g.wantWaiting(t, "guides/b.md:/cam@example.com")

	// The same draft copy, first plain against trunk and then not: what was
	// remembered about it must not outlive the published copy it was read with.
	free := page("F", "Text.")
	g = newSignRig(t)
	g.repo.land("", map[string]*string{"f.md": &free})
	g.repo.newDraft("sop", camMail, map[string]*string{"f.md": str(free + "More.\n")})
	if st := g.state(t, cam); !st.Satisfied || len(st.Pages) != 0 {
		t.Fatalf("a page nobody signs: %+v", st)
	}
	g.repo.land("", map[string]*string{"f.md": str(signed("F", "Text.", anaMail))})
	g.wantWaiting(t, "f.md:/ana@example.com")
}

// TestRemoved_PublishedWhileSigning proves a change on trunk between the look at
// a deletion and the record of its signature is told in the answer: the row is
// true of what was signed, and does not count.
func TestRemoved_PublishedWhileSigning(t *testing.T) {
	g := removedRig(t, map[string]*string{"guides/b.md": nil})
	g.request(t, cam)
	g.store.beforeInsert = func() { g.repo.land("", map[string]*string{"guides/b.md": str(publishedB + "New.\n")}) }
	if out := g.sign(t, ana, "guides/b.md"); out.Pages[0].Counts || out.Moved {
		t.Errorf("%+v", out)
	}
	if g.state(t, ana).Satisfied {
		t.Error("the deletion of the older page counts")
	}
}

// TestRemoved_Email proves what people are told: whose own signature is needed,
// who is one of a group, what is done to the page, and that nobody else is
// written to.
func TestRemoved_Email(t *testing.T) {
	g := removedRig(t, map[string]*string{
		"guides/a.md": nil, "guides/b.md": signersTo("signatures: [dee@example.com]\n"), "guides/n.md": str(signed("N", "New.", benMail)),
	})
	out := g.request(t, cam)
	if strings.Join(out.Missing, " ") != "ben@example.com dee@example.com" || len(out.AnyOf) != 2 || out.AnyOf[0].Path != "guides/a.md" || len(out.Emails) != 3 {
		t.Errorf("%+v", out)
	}
	texts := map[string]string{}
	for _, m := range g.mail.sent {
		texts[m.to] = m.text
	}
	const own, group = "Pages that need your signature:\n", "where one signature from the current signers is enough:\n"
	const a = "- guides/a.md: the draft deletes or moves the page. Any one of: ana@example.com, ben@example.com\n"
	const b = "- guides/b.md: the draft replaces all of its signers. Any one of: ana@example.com, ben@example.com\n"
	if x := texts[anaMail]; strings.Contains(x, own) || !strings.Contains(x, group+a+b) {
		t.Errorf("Ana: %s", x)
	}
	if x := texts[benMail]; !strings.Contains(x, own+"- guides/n.md\n") || !strings.Contains(x, group+a+b) {
		t.Errorf("Ben: %s", x)
	}
	if x := texts["dee@example.com"]; !strings.Contains(x, own+"- guides/b.md\n") || strings.Contains(x, group) {
		t.Errorf("Dee: %s", x)
	}
}

// TestRemoved_MinorCorrection proves a correction cannot lose a signer or a
// page, with everything else about it in order.
func TestRemoved_MinorCorrection(t *testing.T) {
	for name, tc := range map[string]struct {
		draft *string
		code  sign.RefusalCode
	}{
		"deleted": {nil, sign.RefusedDeleted}, "one removed": {signersTo("signatures: [ben@example.com]\n"), sign.RefusedSignersChanged},
		"all removed": {signersTo(""), sign.RefusedSignersChanged}, "replaced": {signersTo("signatures: [cam@example.com]\n"), sign.RefusedSignersChanged},
		"a block of its own": {str(strings.Replace(pageB, "title: B\n", "title: BB\n\"sign\\u0065d\":\n  - email: cam@example.com\n", 1)), sign.RefusedSignedUnreadable},
	} {
		g := removedRig(t, map[string]*string{"guides/b.md": tc.draft})
		trunk := g.repo.heads[""]
		out := g.publish(t, map[string]any{"minor_correction": true})
		if out.Status != statusUnsigned || len(out.Unsigned) != 1 || len(out.Unsigned[0].Correction) != 1 || out.Unsigned[0].Correction[0].Code != tc.code || g.repo.heads[""] != trunk {
			t.Errorf("%s: %+v", name, out)
		}
	}
}

// TestRemoved_NoFrontMatter proves a page that loses its whole front matter,
// and so has nowhere to say who approved that, is refused before anybody is
// asked to sign it.
func TestRemoved_NoFrontMatter(t *testing.T) {
	g := removedRig(t, map[string]*string{"guides/b.md": str("Do more.\n")})
	if b := g.state(t, ana).page(t, "guides/b.md"); b.CanSign || !strings.Contains(b.Problem, "no front matter") || len(b.AnyOf) != 2 || b.Satisfied {
		t.Errorf("%+v", b)
	}
	if out := g.publish(t, nil); out.Status == statusPublished {
		t.Errorf("%+v", out)
	}
}

// TestRemoved_NoTable proves that with nowhere to record an approval a signer
// cannot be lost either.
func TestRemoved_NoTable(t *testing.T) {
	g := removedRig(t, map[string]*string{"guides/a.md": nil, "guides/b.md": signersTo("")})
	g.store.missing = true
	if out := g.publish(t, nil); out.why() != "guides/a.md:unavailable guides/b.md:unavailable" {
		t.Errorf("%+v", out)
	}
}

// TestRemoved_DraftsList proves the list says a draft waits though no particular
// person has to sign, and stops when one of the group has.
func TestRemoved_DraftsList(t *testing.T) {
	g := removedRig(t, map[string]*string{"guides/a.md": nil, "guides/b.md": signersTo("signatures: [cam@example.com]\n")})
	g.request(t, cam)
	row := func() rowSigns {
		t.Helper()
		rows := listDrafts(t, g.s, as(cam), nil)
		if len(rows) != 1 || rows[0].Signatures == nil {
			t.Fatalf("%+v", rows)
		}
		return *rows[0].Signatures
	}
	for _, step := range []struct {
		who   plugin.Identity
		paths []string
		want  rowSigns
	}{
		{cam, nil, rowSigns{Needed: true, Waiting: true, People: 1, AnyOf: 2}},
		{cam, []string{"guides/b.md"}, rowSigns{Needed: true, Waiting: true, AnyOf: 2}},
		{ana, []string{"guides/a.md"}, rowSigns{Needed: true, Waiting: true, AnyOf: 1}},
		{ben, []string{"guides/b.md"}, rowSigns{Needed: true}},
	} {
		if step.paths != nil {
			g.sign(t, step.who, step.paths...)
		}
		if got := row(); got != step.want {
			t.Errorf("after %v: %+v, want %+v", step.paths, got, step.want)
		}
	}
}

// TestRemoved_WithdrawAndFinish proves an approval of a deletion can be taken
// back by the person who gave it and by nobody else, also while the publish is
// under way, and that a publish that landed and was not recorded is finished by
// the next one.
func TestRemoved_WithdrawAndFinish(t *testing.T) {
	g := removedRig(t, map[string]*string{"guides/b.md": nil, "guides/a.md": signersTo("")})
	g.request(t, cam)
	g.sign(t, ana, "guides/a.md", "guides/b.md")
	withdraw := func(id plugin.Identity) error {
		return call(as(id), g.s.signWithdraw, map[string]any{"draft": "sop", "page": "guides/b.md"}, nil)
	}
	wantCode(t, withdraw(ben), plugin.CodeNotAllowed, "no signature")
	wantCode(t, withdraw(cam), plugin.CodeNotAllowed, "no signature")
	g.repo.beforeCommit = func() bool { // while the gate writes a.md's signed: key
		if err := withdraw(ana); err != nil {
			t.Error(err)
		}
		return false
	}
	g.wantWaiting(t, "guides/b.md:/ana@example.com,ben@example.com")

	g.sign(t, ben, "guides/b.md")
	g.store.failAfter, g.store.failErr = 1, errors.New("server 500")
	if out := g.publish(t, nil); out.Status != statusPublished || !out.Unrecorded {
		t.Fatalf("%+v", out)
	}
	if _, there := g.repo.trunk["guides/b.md"]; there {
		t.Fatal("the deletion did not land")
	}
	g.mustPublish(t)
	if got := strings.Join(g.recorded(sign.KindPublished), "|"); got != "guides/a.md cam@example.com>ana@example.com|guides/b.md cam@example.com>ben@example.com" || len(g.repo.drafts) != 0 {
		t.Errorf("published rows %s", got)
	}
}

// TestRemoved_Race publishes a deletion and the loss of a page's signers while
// the two who can approve sign, withdraw and sign again, an editor puts a page
// back, and trunk changes the page that goes. Whatever wins, what trunk lost is
// covered by a signature for exactly the page it lost, made before that, and
// recorded once. Run with -race.
func TestRemoved_Race(t *testing.T) {
	landed := 0
	for i := range 40 {
		g := removedRig(t, map[string]*string{"guides/a.md": nil, "guides/b.md": signersTo("")})
		g.request(t, cam)
		var wg sync.WaitGroup
		start := make(chan struct{})
		run := func(f func()) {
			wg.Add(1)
			go func() { defer wg.Done(); <-start; f() }()
		}
		var mu sync.Mutex
		ok := 0
		for range 2 {
			run(func() {
				for range 8 {
					var out publishOutcome
					if err := call(as(cam), g.s.draftPublish, map[string]any{"draft": "sop", "statuses": true}, &out); err == nil && out.Status == statusPublished {
						mu.Lock()
						ok++
						mu.Unlock()
					}
					time.Sleep(time.Millisecond)
				}
			})
		}
		for _, id := range []plugin.Identity{ana, ben} {
			run(func() {
				for n := range 4 {
					var st signState
					if call(as(id), g.s.signaturesState, map[string]any{"draft": "sop"}, &st) != nil {
						return
					}
					for _, p := range st.Pages {
						_ = call(fresh(id), g.s.signPages, map[string]any{"draft": "sop", "title": "Lead", "pages": []signPageRequest{{p.Path, p.Fingerprint}}}, nil)
					}
					if n%2 == 0 {
						_ = call(as(id), g.s.signWithdraw, map[string]any{"draft": "sop", "page": "guides/a.md"}, nil)
					}
				}
			})
		}
		if i%2 == 0 {
			run(func() { g.repo.land("", map[string]*string{"guides/pic.png": str(fmt.Sprint("pic ", i))}) })
		}
		if i%4 == 1 {
			run(func() {
				_ = call(as(cam), g.s.saveMany, map[string]any{"draft": "sop", "message": "Back", "files": []map[string]any{
					{"path": "guides/a.md", "source": pageA, "base_version": ""}}}, nil)
			})
		}
		close(start)
		wg.Wait()

		g.repo.mu.Lock()
		trunk, pic := copyTree(g.repo.trunk), map[string]bool{"pic one": true, fmt.Sprint("pic ", i): true}
		g.repo.mu.Unlock()
		if (ok == 0) != strings.Contains(trunk["guides/b.md"], "signatures:") || ok > 1 {
			t.Fatalf("run %d: %d requests say published, b.md is\n%s", i, ok, trunk["guides/b.md"])
		}
		if ok == 0 {
			continue
		}
		landed++
		var approved []string
		for _, r := range wholeBatches(g.store.all()) {
			if r.Kind == sign.KindPublished {
				approved = append(approved, r.PagePath+" "+r.Fingerprint)
			}
		}
		if _, there := trunk["guides/a.md"]; !there {
			good := false
			for p := range pic {
				fp := sign.DeletionFingerprint("guides/a.md", []byte(publishedA), func(f string) (string, bool) {
					return ver(p), f == "guides/pic.png"
				})
				good = good || slices.Contains(approved, "guides/a.md "+fp)
			}
			if !good {
				t.Fatalf("run %d: a.md is gone with nobody's approval: %v", i, approved)
			}
		}
		es, err := sign.ReadSigned([]byte(trunk["guides/b.md"]))
		if err != nil || len(es) == 0 || len(es) > 2 || !slices.Contains(approved, "guides/b.md "+es[0].Fingerprint) || es[0].Email != anaMail && es[0].Email != benMail {
			t.Fatalf("run %d: b.md carries %+v, %v; recorded %v", i, es, err, approved)
		}
	}
	if landed == 0 {
		t.Fatal("no run published, so the race was never checked")
	}
	t.Logf("%d of 40 runs published", landed)
}
