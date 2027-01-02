package main

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni/plugin"
)

const (
	nobodySigned = "signed=[] missing=[ana@example.com ben@example.com] stale=[]"
	anaSigned    = "signed=[ana@example.com] missing=[ben@example.com] stale=[]"
	bothSigned   = "signed=[ana@example.com ben@example.com] missing=[] stale=[]"
)

// TestSign_Records proves the whole path: two people sign a batch each, the
// state follows, and a row holds the account's name and address, the request's
// title, the fingerprint, the page's version, the commit and the sign-in,
// whatever else the request claims.
func TestSign_Records(t *testing.T) {
	g := newSignRig(t)
	g.request(t, cam)
	if st := g.state(t, ana); !st.Available || !st.Requested || !st.CanSign || st.Satisfied ||
		st.page(t, "guides/a.md").describe() != nobodySigned {
		t.Fatalf("before signing: %+v", st)
	}
	req := g.signReq(t, "guides/a.md", "guides/b.md")
	req["email"], req["name"], req["user_id"] = "ben@example.com", "Somebody Else", benID
	var out signAnswer
	if err := call(fresh(ana), g.s.signPages, req, &out); err != nil || out.Status != statusSigned || out.Moved || len(out.Pages) != 2 {
		t.Fatalf("sign = %+v, %v", out, err)
	}
	rows := g.store.all()
	if len(rows) != 2 {
		t.Fatalf("rows = %+v", rows)
	}
	r := rows[0]
	if r.Kind != sign.KindSigned || r.UserID != anaID || r.Email != "ana@example.com" || r.Name != "Ana Example" || r.Title != "Lab lead" ||
		r.Meaning != "approved" || r.PagePath != "guides/a.md" || r.Draft != "sop" || r.PageVersion != "2.0" || r.Seq != 1 ||
		r.DraftCommit != g.repo.heads["sop"] || r.AuthMethod != "email" || r.AuthTime == nil || r.BatchSize != 2 ||
		r.BatchID != rows[1].BatchID || r.RequestID == "" || !strings.HasPrefix(r.Fingerprint, "v1:") {
		t.Errorf("row = %+v", r)
	}
	st := g.state(t, ana)
	if p := st.page(t, "guides/a.md"); p.describe() != anaSigned || p.CanSign || p.Signed[0].Title != "Lab lead" || p.Signed[0].At != "2026-12-17T09:00:00Z" {
		t.Errorf("ana sees %+v", p)
	}
	if st.CanSign || st.LastTitle != "Lab lead" || st.Satisfied {
		t.Errorf("ana sees %+v", st)
	}
	if st := g.state(t, ben); !st.CanSign || st.LastTitle != "" {
		t.Errorf("ben sees %+v", st)
	}
	g.sign(t, ben, "guides/a.md", "guides/b.md")
	if st := g.state(t, cam); !st.Satisfied || st.page(t, "guides/b.md").describe() != bothSigned || st.CanSign {
		t.Errorf("after both: %+v", st)
	}
}

// TestSign_WhoCannot proves nothing but the named person, signed in again for
// this very call, can record a signature. The handler asks for the sign-in
// before it reads the request.
func TestSign_WhoCannot(t *testing.T) {
	g := newSignRig(t)
	g.request(t, cam)
	req := g.signReq(t, "guides/a.md")

	robot, other := fresh(plugin.Identity{UserID: anaID, Email: ana.Email, Kind: "plugin"}), fresh(plugin.Identity{UserID: anaID, Email: ana.Email, Kind: "service"})
	old := ana
	old.AuthTime, old.AuthMethod = time.Now().Add(-time.Hour).Unix(), "oidc"
	for name, ctx := range map[string]context.Context{
		"nobody": context.Background(), "an ordinary sign-in (and every delegated call)": as(ana),
		"a plugin": robot, "a service": other, "an old sign-in": as(old),
	} {
		t.Run(name, func(t *testing.T) {
			wantCode(t, call(ctx, g.s.signPages, req, nil), plugin.CodeFreshSignInRequired, "")
			if _, err := g.s.signPages(ctx, []byte("not json")); err == nil || strings.Contains(err.Error(), "invalid character") {
				t.Errorf("the request was read before the sign-in was checked: %v", err)
			}
		})
	}

	// Cam may save, ask and publish, and still cannot sign: no page names them.
	var out signAnswer
	if err := call(fresh(cam), g.s.signPages, req, &out); err != nil || out.Status != "not_required" {
		t.Errorf("an unnamed person: %+v, %v", out, err)
	}

	// An account with no name, one whose address is not the caller's, and one
	// that is not a person's.
	g.people[anaID] = account{ID: anaID, Email: "ana@example.com", Name: "  ", Kind: "human"}
	wantCode(t, call(fresh(ana), g.s.signPages, req, nil), plugin.CodeNotAllowed, "no name")
	g.people[anaID] = account{ID: anaID, Email: "else@example.com", Name: "Ana", Kind: "human"}
	wantCode(t, call(fresh(ana), g.s.signPages, req, nil), plugin.CodeNotAllowed, "only a person")
	g.people[anaID] = account{ID: anaID, Email: "ana@example.com", Name: "Ana", Kind: "service"}
	wantCode(t, call(fresh(ana), g.s.signPages, req, nil), plugin.CodeNotAllowed, "only a person")
	if rows := g.store.all(); len(rows) != 0 {
		t.Errorf("recorded %+v", rows)
	}
}

// TestSign_BadRequests proves the request's own limits.
func TestSign_BadRequests(t *testing.T) {
	g := newSignRig(t)
	g.request(t, cam)
	ok := g.signReq(t, "guides/a.md")
	pages := ok["pages"].([]signPageRequest)
	for name, req := range map[string]map[string]any{
		"no title":       {"draft": "sop", "title": " ", "pages": pages},
		"two-line title": {"draft": "sop", "title": "Lab\nlead", "pages": pages},
		"long title":     {"draft": "sop", "title": strings.Repeat("é", maxSignTitle+1), "pages": pages},
		"no pages":       {"draft": "sop", "title": "Lead"},
		"same page":      {"draft": "sop", "title": "Lead", "pages": append(pages[:1:1], pages[0])},
		"no draft":       {"title": "Lead", "pages": pages},
		"unknown draft":  {"draft": "gone", "title": "Lead", "pages": pages},
		"bad path":       {"draft": "sop", "title": "Lead", "pages": []signPageRequest{{Path: "../a.md"}}},
	} {
		if err := call(fresh(ana), g.s.signPages, req, nil); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if rows := g.store.all(); len(rows) != 0 {
		t.Errorf("recorded %+v", rows)
	}
}

// TestSign_OneBadPageStopsTheBatch proves a batch is refused whole when any
// page fails, naming each failing page, why, and what it is now.
func TestSign_OneBadPageStopsTheBatch(t *testing.T) {
	g := newSignRig(t)

	var out signAnswer
	if err := call(fresh(ana), g.s.signPages, g.signReq(t, "guides/a.md"), &out); err != nil || out.Status != "not_requested" || out.Pages[0].Message == "" {
		t.Errorf("before anyone asked: %+v, %v", out, err)
	}

	onlyBen := signed("C", "Ben's.", "ben@example.com")
	broken := "---\ntitle: D\nsignatures: [ana@example.com\n---\nBad.\n"
	g.repo.land("sop", map[string]*string{"guides/c.md": &onlyBen})
	g.request(t, cam)
	g.repo.land("sop", map[string]*string{"guides/d.md": &broken, "guides/e.md": str(page("E", "Free."))})
	st := g.state(t, ana)
	if d := st.page(t, "guides/d.md"); d.Requirement != "unknown" || d.Why == "" || d.Satisfied || d.CanSign {
		t.Errorf("a page whose signers cannot be read: %+v", d)
	}
	req := g.signReq(t, "guides/a.md", "guides/b.md", "guides/c.md", "guides/d.md")
	req["pages"] = append(req["pages"].([]signPageRequest),
		signPageRequest{Path: "guides/e.md"}, signPageRequest{Path: "home.md"}, signPageRequest{Path: "none.md"})

	// B changes after it was displayed.
	newB := signed("B", "Do even more.", "ana@example.com", "ben@example.com")
	g.repo.land("sop", map[string]*string{"guides/b.md": &newB})
	if err := call(fresh(ana), g.s.signPages, req, &out); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range out.Pages {
		got = append(got, p.Path+"="+string(p.Reason))
	}
	want := "guides/b.md=changed guides/c.md=not_required guides/d.md=undetermined guides/e.md=not_required home.md=not_required none.md=not_required"
	if strings.Join(got, " ") != want || out.Status != "changed" {
		t.Errorf("status %s, pages %v\nwant %s", out.Status, got, want)
	}
	if now := g.state(t, ana).page(t, "guides/b.md").Fingerprint; out.Pages[0].Fingerprint != now || now == st.page(t, "guides/b.md").Fingerprint {
		t.Errorf("changed answers %s, the page is %s", out.Pages[0].Fingerprint, now)
	}
	if rows := g.store.all(); len(rows) != 0 {
		t.Errorf("a refused batch recorded %+v", rows)
	}
}

// TestSign_ChangesClear proves an edit, and a new image under an unchanged
// page, clear a page's signatures and no other page's, and that the person can
// sign the page again.
func TestSign_ChangesClear(t *testing.T) {
	g := newSignRig(t)
	g.request(t, cam)
	g.sign(t, ana, "guides/a.md", "guides/b.md")
	const cleared = "signed=[] missing=[ana@example.com ben@example.com] stale=[ana@example.com:page_changed]"

	edit := strings.Replace(pageB, "more", "less", 1)
	g.repo.land("sop", map[string]*string{"guides/b.md": &edit})
	st := g.state(t, ana)
	if a, b := st.page(t, "guides/a.md").describe(), st.page(t, "guides/b.md").describe(); a != anaSigned || b != cleared {
		t.Errorf("after an edit: a %s, b %s", a, b)
	}
	g.repo.land("sop", map[string]*string{"guides/pic.png": str("pic two")})
	st = g.state(t, ana)
	if a := st.page(t, "guides/a.md"); a.describe() != cleared || !a.CanSign {
		t.Errorf("after a new image: %+v", a)
	}
	g.sign(t, ana, "guides/a.md", "guides/b.md")
	if a := g.state(t, ana).page(t, "guides/a.md").describe(); a != anaSigned {
		t.Errorf("signed again: %s", a)
	}

	// Dropping a signer drops their signature.
	noAna := signed("B", "Do less.", "ben@example.com")
	g.repo.land("sop", map[string]*string{"guides/b.md": &noAna})
	if b := g.state(t, ana).page(t, "guides/b.md").describe(); b != "signed=[] missing=[ben@example.com] stale=[ana@example.com:no_longer_required]" {
		t.Errorf("a dropped signer: %s", b)
	}
}

// TestSign_ImageUnderPublishedPage proves a draft that only replaces, or
// removes, an image asks the signers of the published page that shows it: the
// page's content changes though its file does not.
func TestSign_ImageUnderPublishedPage(t *testing.T) {
	shared := signed("P", "![logo](/images/logo.png)", "ana@example.com")
	s, r := wtServer(t, map[string]string{"p.md": shared, "static/images/logo.png": "one", "images/logo.png": "own", "q.md": page("Q", "![logo](/images/logo.png)")})
	s.signs.store = newFakeSigns()
	r.newDraft("pics", "cam@example.com", map[string]*string{"images/logo.png": str("new")})
	r.newDraft("drop", "cam@example.com", map[string]*string{"images/logo.png": nil})
	r.newDraft("other", "cam@example.com", map[string]*string{"static/images/logo.png": str("not shown")})
	for draft, want := range map[string]int{"pics": 1, "drop": 1, "other": 0} {
		d, err := s.loadSigns(context.Background(), draft)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, p := range d.pages {
			if p.Requirement.Status == sign.Required {
				n++
				if p.Path != "p.md" || p.Change != changedImage || p.Fingerprint == "" {
					t.Errorf("%s: page %+v", draft, p)
				}
			}
		}
		if n != want || d.satisfied() != (want == 0) {
			t.Errorf("%s: %d pages need signatures, want %d", draft, n, want)
		}
	}
}

// TestSign_WithdrawAndAgain proves a withdrawal adds a row, leaves the
// signature's, needs no fresh sign-in, happens once however often it is asked,
// and that signing again counts, though every row has the same time.
func TestSign_WithdrawAndAgain(t *testing.T) {
	g := newSignRig(t)
	g.request(t, cam)
	g.sign(t, ana, "guides/a.md", "guides/b.md")
	withdraw := func(id plugin.Identity, more map[string]any) (map[string]any, error) {
		req := map[string]any{"draft": "sop", "page": "guides/a.md"}
		for k, v := range more {
			req[k] = v
		}
		var out map[string]any
		return out, call(as(id), g.s.signWithdraw, req, &out)
	}

	// Nobody else can: not another signer, not the draft's editor.
	for _, id := range []plugin.Identity{ben, cam, {UserID: anaID, Email: ana.Email, Kind: "plugin"}, {}} {
		_, err := withdraw(id, nil)
		wantCode(t, err, plugin.CodeNotAllowed, "")
	}
	if _, err := withdraw(ana, map[string]any{"reason": "a\nb"}); err == nil {
		t.Error("a two-line reason was accepted")
	}
	if _, err := withdraw(ana, map[string]any{"reason": "Wrong page"}); err != nil {
		t.Fatal(err)
	}
	rows := g.store.all()
	if w := rows[len(rows)-1]; len(rows) != 3 || w.Kind != sign.KindWithdrawn || w.RefersTo != rows[0].ID || w.Reason != "Wrong page" || w.Seq != 2 || w.UserID != anaID {
		t.Fatalf("rows = %+v", rows)
	}
	if a := g.state(t, ana).page(t, "guides/a.md"); a.describe() != "signed=[] missing=[ana@example.com ben@example.com] stale=[ana@example.com:withdrawn]" || !a.CanSign {
		t.Errorf("withdrawn: %+v", a)
	}
	out, err := withdraw(ana, nil)
	if again := g.store.all(); err != nil || len(again) != 3 {
		t.Errorf("withdrawing twice: %v, %v, %d rows", out, err, len(again))
	}
	g.sign(t, ana, "guides/a.md")
	if a := g.state(t, ana).page(t, "guides/a.md").describe(); a != anaSigned || len(g.store.all()) != 4 {
		t.Errorf("signed again: %s", a)
	}

	// A signature the page outgrew, on a draft no longer open, with the person
	// since renamed, can still be taken back.
	edit := strings.Replace(pageA, "Do it", "Do that", 1)
	g.repo.land("sop", map[string]*string{"guides/a.md": &edit})
	if err := call(as(cam), g.s.signaturesUnrequest, map[string]any{"draft": "sop"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := withdraw(person(anaID, "ana.new@example.com"), nil); err != nil {
		t.Error(err)
	}
	if rows := g.store.all(); rows[4].Email != "ana@example.com" || rows[4].RefersTo != rows[3].ID {
		t.Errorf("row = %+v", rows[4])
	}
}

// TestSign_DoubleSubmit proves the same request sent again, one after the other
// or both at once, records one signature and answers the same one.
func TestSign_DoubleSubmit(t *testing.T) {
	g := newSignRig(t)
	g.request(t, cam)
	req := g.signReq(t, "guides/a.md", "guides/b.md")
	const n = 8
	outs, errs := make([]signAnswer, n), make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = call(fresh(ana), g.s.signPages, req, &outs[i])
		}()
	}
	wg.Wait()
	firsts := 0
	for i, out := range outs {
		if errs[i] != nil || out.Status != statusSigned || out.Pages[0].ID != outs[0].Pages[0].ID || !out.Pages[1].Counts {
			t.Fatalf("answer %d = %+v, %v", i, out, errs[i])
		}
		if !out.Pages[0].Already {
			firsts++
		}
	}
	if rows := g.store.all(); len(rows) != 2 || firsts != 1 {
		t.Errorf("%d rows, %d first answers", len(rows), firsts)
	}

	// Signing one page more records only that one's row.
	g.repo.land("sop", map[string]*string{"guides/c.md": str(signed("C", "x", "ana@example.com"))})
	out := g.sign(t, ana, "guides/a.md", "guides/c.md")
	if rows := g.store.all(); len(rows) != 3 || rows[2].BatchSize != 1 || !out.Pages[0].Already || out.Pages[1].Already {
		t.Errorf("answer %+v, rows %+v", out, rows)
	}
}

// TestSign_DoubleSubmitAcrossProcesses proves the table's unique constraint
// holds the line when the in-process lock cannot: two servers over one table,
// the second recording between the first's read and its insert.
func TestSign_DoubleSubmitAcrossProcesses(t *testing.T) {
	g := newSignRig(t)
	g.request(t, cam)
	req := g.signReq(t, "guides/a.md", "guides/b.md")
	second := &server{src: g.s.src, gitAt: g.s.gitAt, val: g.s.val}
	second.signs.store, second.signs.people = g.store, g.people
	var other signAnswer
	g.store.beforeInsert = func() {
		if err := call(fresh(ana), second.signPages, req, &other); err != nil {
			t.Error(err)
		}
	}
	var out signAnswer
	if err := call(fresh(ana), g.s.signPages, req, &out); err != nil || out.Status != statusSigned || !out.Pages[0].Already || out.Pages[0].ID != other.Pages[0].ID {
		t.Errorf("out = %+v, %v; other %+v", out, err, other)
	}
	if rows := g.store.all(); len(rows) != 2 {
		t.Errorf("rows = %+v", rows)
	}

	// When the other request signed only part of it, this one records nothing
	// and says so, rather than leaving half a batch that counts.
	g.repo.land("sop", map[string]*string{"guides/a.md": str(pageA + "More.\n"), "guides/b.md": str(pageB + "More.\n")})
	req, one := g.signReq(t, "guides/b.md", "guides/a.md"), g.signReq(t, "guides/a.md")
	g.store.beforeInsert = func() {
		if err := call(fresh(ana), second.signPages, one, nil); err != nil {
			t.Error(err)
		}
	}
	if err := call(fresh(ana), g.s.signPages, req, &out); err == nil || !strings.Contains(err.Error(), "guides/b.md is not signed") {
		t.Errorf("err = %v", err)
	}
	st := g.state(t, ana)
	if a, b := st.page(t, "guides/a.md"), st.page(t, "guides/b.md"); len(a.Signed) != 1 || len(b.Signed) != 0 || !b.CanSign {
		t.Errorf("a %s, b %s", a.describe(), b.describe())
	}
	g.sign(t, ana, "guides/a.md", "guides/b.md")
}

// TestSign_TwoPeopleAtOnce proves two people signing the same pages at the same
// moment both count.
func TestSign_TwoPeopleAtOnce(t *testing.T) {
	g := newSignRig(t)
	g.request(t, cam)
	req := g.signReq(t, "guides/a.md", "guides/b.md")
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, id := range []plugin.Identity{ana, ben} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var out signAnswer
			if errs[i] = call(fresh(id), g.s.signPages, req, &out); errs[i] == nil && out.Status != statusSigned {
				errs[i] = fmt.Errorf("%+v", out)
			}
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	st := g.state(t, cam)
	if !st.Satisfied || st.page(t, "guides/a.md").describe() != bothSigned || len(g.store.all()) != 4 {
		t.Errorf("state %+v", st)
	}
}

// TestSign_FailedInsert proves recording is all or nothing: a failure part way
// leaves a row that no state counts and the history marks, trying again works,
// and a reply lost after the rows landed is still an answer.
func TestSign_FailedInsert(t *testing.T) {
	g := newSignRig(t)
	g.request(t, cam)
	req := g.signReq(t, "guides/a.md", "guides/b.md")
	for _, after := range []int{0, 1} {
		g.store.failAfter, g.store.failErr = after, errors.New("connection reset")
		if err := call(fresh(ana), g.s.signPages, req, nil); err == nil || !strings.Contains(err.Error(), "nothing was signed") {
			t.Errorf("failure after %d rows: %v", after, err)
		}
		st := g.state(t, ana)
		if a, b := st.page(t, "guides/a.md"), st.page(t, "guides/b.md"); a.describe() != nobodySigned || b.describe() != nobodySigned || !a.CanSign {
			t.Errorf("after %d rows: a %s, b %s", after, a.describe(), b.describe())
		}
	}
	if n := len(g.store.all()); n != 1 {
		t.Fatalf("%d rows left behind, want 1", n)
	}
	var hist struct{ Rows []signHistoryRow }
	if err := call(as(ana), g.s.signaturesHistory, map[string]any{"path": "guides/a.md"}, &hist); err != nil || len(hist.Rows) != 1 || hist.Rows[0].Recorded {
		t.Errorf("history %+v, %v", hist, err)
	}
	wantCode(t, call(as(ana), g.s.signWithdraw, map[string]any{"draft": "sop", "page": "guides/a.md"}, nil), plugin.CodeNotAllowed, "no signature")

	g.store.loseReply = true
	if out := g.sign(t, ana, "guides/a.md", "guides/b.md"); out.Pages[0].ID == "" || out.Pages[0].Already {
		t.Errorf("a lost reply: %+v", out)
	}
	if a := g.state(t, ana).page(t, "guides/a.md").describe(); a != anaSigned {
		t.Errorf("after trying again: %s", a)
	}
	if err := call(as(ana), g.s.signaturesHistory, map[string]any{"path": "guides/a.md"}, &hist); err != nil || len(hist.Rows) != 2 ||
		!hist.Rows[0].Recorded || hist.Rows[0].Name != "Ana Example" || hist.Rows[0].AuthMethod != "email" || hist.Rows[0].AuthTime == "" || hist.Rows[1].Recorded {
		t.Errorf("history %+v, %v", hist, err)
	}
}

// TestSign_DraftMovesWhileRecording proves a save that lands between the read
// and the insert, or between the insert and the answer, leaves true rows: they
// hold what was signed and the commit it was read at, the changed page has no
// counting signature, the other does, and the answer says so.
func TestSign_DraftMovesWhileRecording(t *testing.T) {
	for _, when := range []string{"before", "after"} {
		t.Run(when, func(t *testing.T) {
			g := newSignRig(t)
			g.request(t, cam)
			head, seen := g.repo.heads["sop"], g.state(t, ana).page(t, "guides/a.md").Fingerprint
			move := func() { g.repo.land("sop", map[string]*string{"guides/a.md": str(pageA + "Sneaked in.\n")}) }
			if when == "before" {
				g.store.beforeInsert = move
			} else {
				g.store.afterInsert = move
			}
			out := g.sign(t, ana, "guides/a.md", "guides/b.md")
			if !out.Moved || out.Head != head || out.Pages[0].Counts || !out.Pages[1].Counts {
				t.Errorf("answer %+v", out)
			}
			if r := g.store.all()[0]; r.DraftCommit != head || r.Fingerprint != seen {
				t.Errorf("row %+v", r)
			}
			st := g.state(t, ana)
			if a, b := st.page(t, "guides/a.md"), st.page(t, "guides/b.md"); len(a.Signed) != 0 || a.Stale[0].Reason != sign.ReasonPageChanged || b.describe() != anaSigned {
				t.Errorf("a %s, b %s", a.describe(), b.describe())
			}
		})
	}
}

// TestSign_RaceWithSaves signs while saves land, whatever interleaving wins,
// and then checks every row against the repository: the fingerprint is that of
// the page at the commit the row names, and the state counts exactly the rows
// that match the page as it ended. Run with -race.
func TestSign_RaceWithSaves(t *testing.T) {
	g := newSignRig(t)
	g.request(t, cam)
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if i%2 == 0 {
				g.repo.land("sop", map[string]*string{"guides/a.md": str(fmt.Sprintf("%sEdit %d.\n", pageA, i%4)), "guides/pic.png": str(fmt.Sprint("pic ", i))})
			}
		}()
	}
	for _, id := range []plugin.Identity{ana, ben} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 6 {
				var st signState
				if call(as(id), g.s.signaturesState, map[string]any{"draft": "sop"}, &st) != nil {
					continue
				}
				var pages []signPageRequest
				for _, p := range st.Pages {
					pages = append(pages, signPageRequest{p.Path, p.Fingerprint})
				}
				_ = call(fresh(id), g.s.signPages, map[string]any{"draft": "sop", "title": "Lead", "pages": pages}, nil)
			}
		}()
	}
	wg.Wait()
	at := func(commit, path string) string {
		tree := g.repo.trees[commit]
		fp, err := sign.Fingerprint(path, []byte(tree[path]), func(p string) (string, bool) { c, ok := tree[p]; return backend.BlobVersion([]byte(c)), ok })
		if err != nil {
			t.Fatal(err)
		}
		return fp
	}
	now := map[string]bool{}
	for _, r := range g.store.all() {
		if r.Fingerprint != at(r.DraftCommit, r.PagePath) {
			t.Errorf("row %+v does not match its commit", r)
		}
		if r.Fingerprint == at(g.repo.heads["sop"], r.PagePath) {
			now[r.PagePath+r.Email] = true
		}
	}
	counted := 0
	for _, p := range g.state(t, cam).Pages {
		for _, e := range p.Signed {
			counted++
			if !now[p.Path+e.Email] {
				t.Errorf("%s counts for %s without a matching row", e.Email, p.Path)
			}
		}
	}
	// A person signs a page once per fingerprint, so a page edited away and
	// back may have a matching row that is not their latest.
	if counted > len(now) {
		t.Errorf("%d signatures count, %d match", counted, len(now))
	}
}

// TestSign_DraftNameUsedAgain proves a new draft with an old one's name and
// content starts with no signatures.
func TestSign_DraftNameUsedAgain(t *testing.T) {
	g := newSignRig(t)
	g.request(t, cam)
	g.sign(t, ana, "guides/a.md")
	if _, err := g.s.draftDiscardAny(as(cam), []byte(`{"draft":"sop"}`)); err != nil {
		t.Fatal(err)
	}
	g.repo.newDraft("sop", "cam@example.com", map[string]*string{"guides/a.md": &pageA, "guides/b.md": &pageB})
	g.request(t, cam)
	if a := g.state(t, ana).page(t, "guides/a.md"); a.describe() != nobodySigned || !a.CanSign {
		t.Errorf("the new draft has %+v", a)
	}
}

// TestSign_Scope proves translations are not signed: a page of another language
// folder needs nobody, whatever its front matter says.
func TestSign_Scope(t *testing.T) {
	g := newSignRig(t)
	sc, err := parseLanguageFolders("guides, translated", "")
	if err != nil {
		t.Fatal(err)
	}
	g.s.signs.scope = sc
	g.repo.land("sop", map[string]*string{"translated/b.md": &pageB})
	g.request(t, cam)
	for _, p := range g.state(t, ana).Pages {
		if strings.HasPrefix(p.Path, "translated/") {
			t.Errorf("a translation needs signatures: %+v", p)
		}
	}
	var out signAnswer
	if err := call(fresh(ana), g.s.signPages, map[string]any{"draft": "sop", "title": "Lead", "pages": []signPageRequest{{Path: "translated/b.md"}}}, &out); err != nil || out.Status != "not_required" {
		t.Errorf("signing a translation: %+v, %v", out, err)
	}
}

// TestParseLanguageFolders proves what WIKI_LANGUAGE_FOLDERS means.
func TestParseLanguageFolders(t *testing.T) {
	sc, err := parseLanguageFolders(" content/en_US, /content/de/ ,", "")
	if err != nil || sc.ContentDir != "content" || sc.DefaultLanguage != "en_US" || len(sc.Languages) != 2 ||
		!sc.Covers("content/en_US/a.md") || sc.Covers("content/de/a.md") {
		t.Errorf("scope %+v, %v", sc, err)
	}
	if sc, err := parseLanguageFolders("", ""); err != nil || !sc.Covers("de/a.md") {
		t.Errorf("no folders: %+v, %v", sc, err)
	}
	for _, bad := range []string{"content/en, other/de", "../en", "a//b"} {
		if _, err := parseLanguageFolders(bad, ""); err == nil {
			t.Errorf("%q was accepted", bad)
		}
		if _, why := loadWikiConfigFrom(map[string]string{"WIKI_LANGUAGE_FOLDERS": bad}); !strings.Contains(why, "WIKI_LANGUAGE_FOLDERS") {
			t.Errorf("%q: reason %q", bad, why)
		}
	}
}

// TestSign_NoTable proves what a server whose operator has not applied the
// table does: the state says signatures are unavailable and still what each
// page needs, signing, withdrawing and asking are refused and leave nothing,
// and drafts list, open, save and publish as they did.
func TestSign_NoTable(t *testing.T) {
	g := newSignRig(t)
	g.store.missing = true
	st := g.state(t, ana)
	if st.Available || !strings.Contains(st.Message, "unavailable") || st.CanSign || st.Satisfied ||
		st.page(t, "guides/a.md").describe() != nobodySigned || st.page(t, "guides/a.md").Fingerprint == "" {
		t.Errorf("state %+v", st)
	}
	wantCode(t, call(fresh(ana), g.s.signPages, g.signReq(t, "guides/a.md"), nil), plugin.CodeNotAllowed, "unavailable")
	wantCode(t, call(as(ana), g.s.signWithdraw, map[string]any{"draft": "sop", "page": "guides/a.md"}, nil), plugin.CodeNotAllowed, "unavailable")
	meta := g.repo.meta["sop"].version
	wantCode(t, call(as(cam), g.s.signaturesRequest, map[string]any{"draft": "sop"}, nil), plugin.CodeNotAllowed, "unavailable")
	if g.repo.meta["sop"].version != meta || len(g.mail.sent) != 0 {
		t.Error("a refused request left something behind")
	}
	var hist struct {
		Available bool             `json:"available"`
		Message   string           `json:"message"`
		Rows      []signHistoryRow `json:"rows"`
	}
	if err := call(as(ana), g.s.signaturesHistory, map[string]any{"path": "guides/a.md"}, &hist); err != nil || hist.Available || hist.Message == "" || hist.Rows == nil {
		t.Errorf("history %+v, %v", hist, err)
	}

	if rows := listDrafts(t, g.s, as(cam), nil); len(rows) != 1 || errs(rows[0].Errors) != 0 || rows[0].Error != "" {
		t.Errorf("list %+v", rows)
	}
	callHandler(t, g.s.draftDetails, map[string]any{"draft": "sop"})
	callHandler(t, g.s.draftComment, map[string]any{"draft": "sop", "comment": "hi"})
	callHandler(t, g.s.draftAssign, map[string]any{"draft": "sop", "assignee": "ben@example.com"})
	free := page("Free", "Nobody signs this.")
	if out := saveMany(t, g.s, map[string]any{"draft": "sop", "message": "More", "files": []map[string]any{{"path": "free.md", "source": free, "base_version": ""}}}); out.Status != "saved" {
		t.Errorf("save %+v", out)
	}
	g.repo.newDraft("free", "cam@example.com", map[string]*string{"free.md": &free})
	if d, err := g.s.loadSigns(context.Background(), "free"); err != nil || !d.unavailable || !d.satisfied() {
		t.Errorf("a draft nobody signs: %+v, %v", d, err)
	}
	if out := publish(t, g.s, "free"); out.Status != statusPublished {
		t.Errorf("publish %+v", out)
	}
}

// TestSign_ServerBackend proves every signature handler names the missing git
// backend instead of crashing without one.
func TestSign_ServerBackend(t *testing.T) {
	s := &server{}
	for _, fn := range []plugin.HandleFunc{s.signaturesState, s.signaturesRequest, s.signaturesUnrequest, s.signPages, s.signWithdraw, s.signaturesHistory} {
		err := call(fresh(ana), fn, map[string]any{"draft": "d", "page": "a.md", "path": "a.md", "title": "x", "pages": []signPageRequest{{Path: "a.md"}}}, nil)
		if !errors.Is(err, errDraftsNeedGit) {
			t.Errorf("err = %v", err)
		}
	}
}

// TestSign_RecordsUnreadable proves a failure to read the records is an error,
// never "nobody signed" or "signatures are unavailable".
func TestSign_RecordsUnreadable(t *testing.T) {
	g := newSignRig(t)
	g.request(t, cam)
	g.s.signs.store = brokenStore{g.store}
	if err := call(as(ana), g.s.signaturesState, map[string]any{"draft": "sop"}, nil); err == nil {
		t.Error("the state was answered without the records")
	}
	g.s.signs.store = g.store
	g.repo.mu.Lock()
	g.repo.meta["sop"].files[signRequestFile] = []byte("{")
	g.repo.mu.Unlock()
	if err := call(as(ana), g.s.signaturesState, map[string]any{"draft": "sop"}, nil); err == nil || !strings.Contains(err.Error(), "cannot be read") {
		t.Errorf("a damaged request: %v", err)
	}
}

type brokenStore struct{ *fakeSigns }

func (brokenStore) Request(context.Context, ...string) ([]signRow, error) {
	return nil, errors.New("server 500")
}

// TestSignaturesAreInsertOnly scans the plugin's code for a way to change or
// delete a row of WikiSignatures: no mutation but the bulk create may be sent
// anywhere, no text may name the table's update or delete, and signStore has no
// method but the insert and the reads. The one other mutation allowed is the
// staging sweep's delete of a Files row in files.go (an uploaded image, never
// a signature), matched by its exact text so any new mutation still fails here.
func TestSignaturesAreInsertOnly(t *testing.T) {
	const stagingDelete = "`mutation($id: ID!) { deleteFiles(id: $id, purge: true) }`"
	// The owner approved three more Files mutations in files.go (2026-12-23):
	// they store archived PDFs and touch no signature. Whole literals only. Since
	// 2026-12-25 the same three also stage image uploads (wiki.image.upload), which
	// is why the second takes a time limit; purge above deletes an upload's bytes.
	filesStores := map[string]bool{
		"`mutation($input: FoldersCreateInput!) { createFolders(input: $input) { id } }`":                                                                                  true,
		"`mutation($input: RequestUploadFilesInput!, $ttl: Int) { requestUploadFiles(input: $input, expiresIn: $ttl) { id presignedURL method headers { name value } } }`": true,
		"`mutation($id: ID!) { confirmUploadFiles(id: $id) { id } }`":                                                                                                      true,
	}
	// The scheduled publishes are a table of their own, with rows that go.
	schedules := map[string]bool{
		"`" + scheduleCreateDoc + "`": true, "`" + scheduleUpdateDoc + "`": true, "`" + scheduleDeleteDoc + "`": true,
	}
	// What a reader says about a search, in a table of its own (search_feedback.go).
	const searchFeedback = "`mutation($input: WikiSearchFeedbackCreateInput!) { createWikiSearchFeedback(input: $input) { id } }`"
	// What the wiki remembers of its translations is a table of its own (WikiTranslations).
	const translationInsert = "`mutation($input: WikiTranslationsCreateInput!) { createWikiTranslations(input: $input) { id } }`"
	changes := regexp.MustCompile(`(?i)(update|delete|upsert|truncate|drop)[\s"'+` + "`" + `]*(from\s*)?wiki_?signatures`)
	mutation := regexp.MustCompile(`\bmutation\b\s*[({\w]`)
	mutations := 0
	err := filepath.WalkDir(".", func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, raw, 0) // without comments
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if changes.MatchString(lit.Value) {
					t.Errorf("%s: %s", path, lit.Value)
				}
				if mutation.MatchString(lit.Value) {
					if path == "files.go" && (lit.Value == stagingDelete || filesStores[lit.Value]) {
						return true
					}
					if path == "schedule_store.go" && schedules[lit.Value] {
						return true
					}
					if path == "search_feedback.go" && lit.Value == searchFeedback {
						return true
					}
					if path == "translation_store.go" && lit.Value == translationInsert {
						return true
					}
					mutations++
					if !strings.Contains(lit.Value, "{ createWikiSignaturesBulk(") || strings.Count(lit.Value, "(input:") != 1 {
						t.Errorf("%s sends another mutation: %s", path, lit.Value)
					}
				}
			}
			if ts, ok := n.(*ast.TypeSpec); ok && ts.Name.Name == "signStore" {
				for _, m := range ts.Type.(*ast.InterfaceType).Methods.List {
					if name := m.Names[0].Name; !strings.Contains(" Insert Request Page Batches LastTitle ", " "+name+" ") {
						t.Errorf("signStore has a new method %s; is it a read?", name)
					}
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if mutations != 1 {
		t.Errorf("found %d mutations, want the one insert", mutations)
	}
}

// TestRoles_Signing proves a reader can sign, since being named on the page is
// what decides, and cannot ask for signatures or take the request back.
func TestRoles_Signing(t *testing.T) {
	roles, _ := wikiRoles(t)
	for _, role := range []string{"wiki_reader", "wiki_editor", "wiki_publisher"} {
		for _, h := range []string{"wiki.signatures.state", "wiki.signatures.history", "wiki.sign", "wiki.sign.withdraw"} {
			if !roles[role][h] {
				t.Errorf("%s lacks %s", role, h)
			}
		}
		for _, h := range []string{"wiki.signatures.request", "wiki.signatures.unrequest"} {
			if roles[role][h] != (role != "wiki_reader") {
				t.Errorf("%s holds %s: %v", role, h, roles[role][h])
			}
		}
	}
}

// TestSign_NoName: a person whose account has no name is told so by the state,
// and by wiki.sign before they sign in again for it, and signs nothing either way.
func TestSign_NoName(t *testing.T) {
	g := newSignRig(t)
	if st := g.state(t, ana); st.CannotSign != nil {
		t.Errorf("Ana has a name: %+v", st.CannotSign)
	}
	req := g.signReq(t, "guides/a.md")
	blank := g.people[anaID]
	blank.Name = " \t"
	g.people[anaID] = blank

	st := g.state(t, ana)
	if st.CannotSign == nil || st.CannotSign.Reason != "no_name" || st.CannotSign.Message == "" || len(st.CannotSign.Pages) != 0 {
		t.Errorf("before asking: %+v", st.CannotSign)
	}
	g.request(t, cam)
	st = g.state(t, ana)
	if st.CannotSign == nil || !slices.Equal(st.CannotSign.Pages, []string{"guides/a.md", "guides/b.md"}) || st.CanSign || st.page(t, "guides/a.md").CanSign {
		t.Errorf("asked: %+v, can sign %v", st.CannotSign, st.CanSign)
	}
	if st := g.state(t, ben); st.CannotSign != nil || !st.CanSign {
		t.Errorf("Ben: %+v, can sign %v", st.CannotSign, st.CanSign)
	}

	// Without a proof, so that none is made and used up for nothing; and with one.
	wantCode(t, call(as(ana), g.s.signPages, req, nil), plugin.CodeNotAllowed, "no name")
	wantCode(t, call(fresh(ana), g.s.signPages, req, nil), plugin.CodeNotAllowed, "no name")
	// It only ever replaces a refusal: a name is no way round the fresh sign-in,
	// and nobody but a person is told about one.
	wantCode(t, call(as(ben), g.s.signPages, req, nil), plugin.CodeFreshSignInRequired, "")
	bot := ana
	bot.Kind = "service"
	wantCode(t, call(as(bot), g.s.signPages, req, nil), plugin.CodeFreshSignInRequired, "")
	if rows := g.store.all(); len(rows) != 0 {
		t.Errorf("recorded %+v", rows)
	}

	// Not knowing is no reason to warn, or to fail the state.
	delete(g.people, anaID)
	if st := g.state(t, ana); st.CannotSign != nil {
		t.Errorf("an account that cannot be read: %+v", st.CannotSign)
	}
	wantCode(t, call(as(ana), g.s.signPages, req, nil), plugin.CodeFreshSignInRequired, "")
}
