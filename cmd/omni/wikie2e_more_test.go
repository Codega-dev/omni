//go:build e2e

package main

import (
	"bytes"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// --- restarts --------------------------------------------------------------------

// answers waits until the wiki serves p again.
func (w *world) answers(t *testing.T, p *person) {
	t.Helper()
	w.eventually("the wiki answers after a restart", 30*time.Second, func() error { return p.call("wiki.drafts.list", nil, nil) })
}

func (w *world) testRestart(t *testing.T) {
	const path = "guides/watch.md"
	draft := w.newDraft(t, w.eli, "Long haul")
	pg := w.page(t, w.eli, draft, path)
	text := pg.Source + "\nHalf done.\n"
	w.save(t, w.eli, obj{"draft": draft, "message": "Half", "files": []any{obj{"path": path, "source": text, "base_version": pg.Version}}})
	w.emma.must(t, "wiki.review.write", obj{"draft": draft, "path": path, "review": reviewOf([]string{aComment("r1", "Hm", "x")}, []string{anInsert("r2", "well ", w.emma.id)})}, nil)
	w.rita.must(t, "wiki.draft.comment", obj{"draft": draft, "comment": "Soon?"}, nil)
	web := &person{in: w.install, email: w.pat.email, browser: w.pat.browser}
	if err := web.signIn(""); err != nil {
		t.Fatal(err)
	}
	state := func() string {
		return strings.Join([]string{w.refs(), jsonOf(t, w.rita, "wiki.page", obj{"draft": draft, "path": path}), jsonOf(t, w.rita, "wiki.review.read", obj{"draft": draft, "path": path}),
			jsonOf(t, w.rita, "wiki.draft.details", obj{"draft": draft}), jsonOf(t, w.rita, "wiki.tree", obj{"draft": draft})}, "\n")
	}
	before := state()

	w.run(t, "the plugins are killed", func(t *testing.T) {
		for _, p := range []string{"git", "wiki"} {
			w.stop(p, syscall.SIGKILL)
		}
		if got := codeOf(w.rita.call("wiki.page", obj{"path": path}, nil)); got != "503" {
			t.Errorf("with the plugins gone: %q, want 503", got)
		}
		w.start("git")
		w.start("wiki")
		w.answers(t, w.rita)
		if after := state(); after != before {
			t.Errorf("after the plugins were killed:\n%s\nwas\n%s", after, before)
		}
	})
	w.run(t, "omni restarts", func(t *testing.T) {
		defer w.recoverWiki()
		w.stop("omni", syscall.SIGTERM)
		w.startServer() // the plugins are left running, and must find it again
		w.answers(t, w.rita)
		if after := state(); after != before {
			t.Errorf("after omni restarted:\n%s\nwas\n%s", after, before)
		}
		if err := web.call("wiki.can_publish", nil, nil); err != nil {
			t.Errorf("a web session from before the restart: %v", err)
		}
		w.signInWorks()
	})
	w.run(t, "clients subscribe again", func(t *testing.T) {
		defer w.recoverWiki()
		l := w.rita.listen(t, nil)
		w.stop("omni", syscall.SIGTERM)
		for open, limit := true, time.After(5*time.Second); open; {
			var c change
			select {
			case c, open = <-l.got:
				// Nobody is changing anything; a wiki plugin that has only just come back
				// says so, about the published pages and with no paths.
				if open && (c.Draft != "" || len(c.Paths) > 0) {
					t.Errorf("an event as omni stopped: %s", c.Raw)
				}
			case <-limit:
				t.Fatal("the socket stayed open after omni stopped")
			}
		}
		w.startServer()
		w.answers(t, w.rita)
		l = w.rita.listen(t, nil)
		w.save(t, w.eli, obj{"draft": draft, "message": "Done", "files": []any{obj{"path": path, "source": text + "\nDone.\n", "base_version": blobID(text)}}})
		if c := l.next(t, draft); !slices.Equal(c.Paths, []string{path}) {
			t.Errorf("event after resubscribing: %v", c)
		}
		// The wiki must be hearing the git plugin again.
		pushed := mdPage("title: Winter berth\nhidden: true", "Open again.")
		w.pushPast("guides/winter.md", pushed)
		if c := l.next(t, ""); !slices.Equal(c.Paths, []string{"guides/winter.md"}) || w.page(t, w.rita, "", "guides/winter.md").Source != pushed {
			t.Errorf("a commit pushed past omni after the restart: %v", c)
		}
	})
	w.eli.must(t, "wiki.draft.discard", obj{"draft": draft}, nil)
	w.run(t, "two people save meanwhile", w.testSavingThroughRestart)
}

// signInWorks waits until the auth plugin serves sign-in again after a restart of
// omni, which takes it a few seconds.
func (w *world) signInWorks() {
	w.t.Helper()
	w.eventually("somebody signs in after the restart", 60*time.Second, func() error { return w.op.signIn("apikey") })
}

// recoverWiki restarts the wiki plugin if it did not come back by itself, so that
// one failure is not every later one.
func (w *world) recoverWiki() {
	if w.rita.call("wiki.drafts.list", nil, nil) == nil {
		return
	}
	w.stop("wiki", syscall.SIGTERM)
	w.start("wiki")
	for end := time.Now().Add(60 * time.Second); w.rita.call("wiki.drafts.list", nil, nil) != nil && time.Now().Before(end); {
		time.Sleep(100 * time.Millisecond)
	}
}

// writer saves one page again and again as an editor does: from the version it
// has, reading the page again whenever it cannot tell what became of a save.
type writer struct {
	p           *person
	path, draft string

	mu     sync.Mutex
	landed []string // the texts known to be in the draft, in order
	err    error
}

func (wr *writer) count() int { wr.mu.Lock(); defer wr.mu.Unlock(); return len(wr.landed) }

func (wr *writer) run(stop <-chan struct{}) {
	version := ""
	for n := 0; ; n++ {
		text := mdPage("title: "+wr.p.email, fmt.Sprintf("Text %d.", n))
		for saved := false; !saved; {
			select {
			case <-stop:
				return
			default:
			}
			var out e2eSaved
			err := wr.p.call("wiki.save_many", obj{"draft": wr.draft, "message": fmt.Sprintf("Text %d", n), "files": []any{obj{"path": wr.path, "source": text, "base_version": version}}}, &out)
			switch {
			case err == nil && out.Status == "saved":
				version, saved = out.Versions[wr.path], true
			case err == nil && out.Status == "moved":
				// The other one saved in between, twice; nothing was written.
			case err == nil && out.Status != "stale":
				wr.mu.Lock()
				wr.err = fmt.Errorf("save %d: %+v", n, out)
				wr.mu.Unlock()
				return
			default:
				time.Sleep(100 * time.Millisecond)
				var pg e2ePage
				switch err := wr.p.call("wiki.page", obj{"draft": wr.draft, "path": wr.path}, &pg); codeOf(err) {
				case "":
					version, saved = pg.Version, pg.Source == text
				case "502 NOT_FOUND":
					version = ""
				}
			}
		}
		wr.mu.Lock()
		wr.landed = append(wr.landed, text)
		wr.mu.Unlock()
	}
}

func (w *world) testSavingThroughRestart(t *testing.T) {
	draft := w.newDraft(t, w.eli, "Together")
	// Clients that give up on an answer before omni does. A call that waits on a
	// plugin as it dies is answered only after its thirty seconds.
	eli, emma := *w.eli, *w.emma
	eli.patience, emma.patience = 5*time.Second, 5*time.Second
	writers := []*writer{{p: &eli, path: "eli.md", draft: draft}, {p: &emma, path: "emma.md", draft: draft}}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	end := sync.OnceFunc(func() { close(stop); wg.Wait() })
	defer w.recoverWiki()
	defer end()
	for _, wr := range writers {
		wg.Add(1)
		go func() { defer wg.Done(); wr.run(stop) }()
	}
	progress := func(what string) {
		t.Helper()
		from := []int{writers[0].count(), writers[1].count()}
		w.eventually("both save again "+what, 90*time.Second, func() error {
			for i, wr := range writers {
				if wr.count() < from[i]+2 {
					return fmt.Errorf("%s has %d saves, had %d", wr.p.email, wr.count(), from[i])
				}
			}
			return nil
		})
	}
	progress("at first")
	for _, p := range []string{"git", "wiki"} {
		w.stop(p, syscall.SIGKILL)
		w.start(p)
		progress("after " + p + " was killed")
	}
	w.stop("omni", syscall.SIGTERM)
	w.startServer()
	progress("after omni restarted")
	end()
	w.signInWorks()

	branch := "refs/heads/garnish-draft/" + draft
	for _, wr := range writers {
		if wr.err != nil {
			t.Fatal(wr.err)
		}
		// The page's whole history is the texts it was saved with: none lost, none
		// twice, none out of order. One more may have landed as the test stopped.
		var got []string
		for _, sha := range strings.Fields(w.git(w.origin, "log", "--reverse", "--format=%H", branch, "--", wr.path)) {
			got = append(got, w.git(w.origin, "show", sha+":"+wr.path)+"\n")
		}
		if len(got) < len(wr.landed) || len(got) > len(wr.landed)+1 || !slices.Equal(got[:len(wr.landed)], wr.landed) {
			t.Errorf("%s: origin has %d versions, %d were saved\n%q\n%q", wr.path, len(got), len(wr.landed), got, wr.landed)
		}
		if pg := w.page(t, w.rita, draft, wr.path); pg.Source != got[len(got)-1] {
			t.Errorf("%s is %q", wr.path, pg.Source)
		}
	}
	w.git(filepath.Join(w.dir, "clone", "main"), "fsck", "--no-dangling", "--connectivity-only")
	if out := w.publish(t, w.pat, draft); out.Status != "published" {
		t.Errorf("publish: %+v", out)
	}
}

// --- signing -----------------------------------------------------------------------------

type e2eSigns struct {
	Available, Requested, Satisfied bool
	CanSign                         bool `json:"can_sign"`
	CannotSign                      *struct {
		Reason string
		Pages  []string
	} `json:"cannot_sign"`
	Head  string
	Pages []struct {
		Path, Change, Requirement, Fingerprint string
		Missing                                []string
		Signed, Stale                          []struct{ Email, Name, Title, Meaning, Reason string }
		Satisfied                              bool
		CanSign                                bool `json:"can_sign"`
	}
}

type e2eSigned struct {
	Status string
	Pages  []struct{ Path, Fingerprint, Reason string }
}

// freshProof signs p in again. The routes behind it take ten requests at once
// from one address and then ten a minute, so it waits when told to.
func (w *world) freshProof(t *testing.T, p *person) (proof, code string) {
	t.Helper()
	w.eventually("a signing proof", 2*time.Minute, func() (err error) {
		if proof, code, err = p.proof(); err != nil && !strings.HasPrefix(codeOf(err), "429") && !strings.Contains(err.Error(), "answered 429") {
			t.Fatalf("sign in again as %s: %v", p.email, err)
		}
		if err != nil {
			time.Sleep(13 * time.Second) // a flow is two requests
		}
		return err
	})
	return proof, code
}

// testNames is where the name on a signature comes from. Rita's is the one her
// provider gave when signing in made her account; Eli's provider gives none, so
// he cannot sign until an operator names him.
func (w *world) testNames(t *testing.T, state func(*person) e2eSigns, expect func(what string, p *person, proof, code, status string)) {
	nameOf := func(p *person) *string {
		t.Helper()
		var out struct{ UsersByID struct{ Name *string } }
		w.graph(`query($id: ID!) { usersByID(id: $id) { name } }`, obj{"id": p.id}, &out)
		return out.UsersByID.Name
	}
	if n := nameOf(w.rita); n == nil || *n != "Rita Quay" {
		t.Fatalf("Rita's account is called %v", n)
	}
	if n := nameOf(w.eli); n != nil {
		t.Fatalf("Eli's account is called %q", *n)
	}
	// Calling herself something else at the provider changes nothing here.
	w.idp.calls(w.rita.email, "Harbour Authority")
	id := w.rita.id
	if err := w.rita.signIn("apikey"); err != nil || w.rita.id != id {
		t.Fatalf("Rita signs in again: %v", err)
	}
	if n := nameOf(w.rita); n == nil || *n != "Rita Quay" {
		t.Errorf("after another name at the provider: %v", n)
	}
	var trail struct {
		AuditEvents []struct{ Message, Source, ActorID string }
	}
	w.graph(`query($id: String!) { auditEvents(filter: {resourceId: {_eq: $id}, resourceType: {_eq: "users"}, action: {_eq: "update"}}) { message source actorId } }`, obj{"id": id}, &trail)
	if len(trail.AuditEvents) != 1 || !strings.Contains(trail.AuditEvents[0].Message, "sign-in provider "+idpName) || trail.AuditEvents[0].Source != "auth" || trail.AuditEvents[0].ActorID != id {
		t.Errorf("the trail of Rita's name: %+v", trail.AuditEvents)
	}
	// Nobody names an account but an operator, not even its own.
	for _, p := range w.staff() {
		if err := p.query(`mutation($id: ID!) { updateUsers(id: $id, input: {name: "Harbour Master"}) { id } }`, obj{"id": p.id}, nil); err == nil || !strings.Contains(err.Error(), "not authorized") {
			t.Errorf("%s changes their own name: %v", p.email, err)
		}
	}

	if s := state(w.rita); s.CannotSign != nil {
		t.Errorf("Rita: %+v", s.CannotSign)
	}
	if s := state(w.eli); s.CannotSign == nil || s.CannotSign.Reason != "no_name" {
		t.Errorf("Eli's state does not say his account has no name: %+v", s)
	}
	// He is told before he signs in again; and if he does anyway, omni has used the
	// proof up before the plugin can refuse.
	expect("no name, and no proof yet", w.eli, "", "502 NOT_ALLOWED", "")
	proof, _ := w.freshProof(t, w.eli)
	expect("no name", w.eli, proof, "502 NOT_ALLOWED", "")
	expect("the same proof, after that refusal", w.eli, proof, "403 SIGNING_PROOF_USED", "")
	w.step(`mutation { updateUsers(id: <eli>, input: {name: "Eli Mole"}) { id } }`)
	w.graph(`mutation($id: ID!) { updateUsers(id: $id, input: {name: "Eli Mole"}) { id } }`, obj{"id": w.eli.id}, nil)
	if s := state(w.eli); s.CannotSign != nil {
		t.Errorf("with a name: %+v", s.CannotSign)
	}
}

func (w *world) testSigning(t *testing.T) {
	w.signInWorks()
	const path = "policies/fuel.md"
	draft := w.newDraft(t, w.eli, "Fuel by night")
	text := mdPage(strings.Replace(fuelFront, `"1"`, `"2"`, 1), "Fuel by night.")
	w.save(t, w.eli, obj{"draft": draft, "message": "Night", "files": []any{obj{"path": path, "source": text, "base_version": blobID(harbour()[path])}}})
	state := func(p *person) e2eSigns {
		t.Helper()
		var out e2eSigns
		if p.must(t, "wiki.signatures.state", obj{"draft": draft}, &out); len(out.Pages) != 1 || out.Pages[0].Path != path {
			t.Fatalf("state: %+v", out)
		}
		return out
	}
	print := state(w.rita).Pages[0].Fingerprint
	body := func() obj {
		return obj{"draft": draft, "title": "Harbour master", "pages": []any{obj{"path": path, "fingerprint": print}}}
	}
	sign := func(p *person, proof string) (string, e2eSigned) {
		t.Helper()
		var out e2eSigned
		header := map[string]string{"X-Omni-Signing-Proof": proof}
		if proof == "" {
			header = nil
		}
		err := p.post("/plugin/wiki.sign", body(), header, &out)
		return codeOf(err), out
	}
	expect := func(what string, p *person, proof, code, status string) {
		t.Helper()
		if got, out := sign(p, proof); got != code || out.Status != status {
			t.Errorf("%s: %q %+v, want %q %q", what, got, out, code, status)
		}
	}

	if s := state(w.rita); !s.Available || s.Requested || s.Satisfied || s.CanSign || !slices.Equal(s.Pages[0].Missing, []string{w.rita.email}) {
		t.Errorf("before asking: %+v", s)
	}
	if out := w.publish(t, w.pat, draft); out.Status != "unsigned" || len(out.Unsigned) != 1 || out.Unsigned[0].Reason != "missing" || !slices.Equal(out.Unsigned[0].Missing, []string{w.rita.email}) {
		t.Errorf("publish unsigned: %+v", out)
	}
	var asked struct {
		Requested bool
		Missing   []string
		Emails    []struct{ Email, Status string }
	}
	w.eli.must(t, "wiki.signatures.request", obj{"draft": draft}, &asked)
	// There is no comms plugin here, so the email fails, and the request stands.
	if !asked.Requested || !slices.Equal(asked.Missing, []string{w.rita.email}) || len(asked.Emails) != 1 || asked.Emails[0].Status != "failed" {
		t.Errorf("request: %+v", asked)
	}
	if s := state(w.rita); !s.Requested || !s.CanSign || s.Satisfied {
		t.Errorf("asked: %+v", s)
	}
	if s := state(w.pat); s.CanSign {
		t.Error("a publisher may sign for the person the page names")
	}

	// Without a fresh sign-in, or with something that is not one.
	if got := codeOf(w.rita.call("wiki.sign", body(), nil)); got != "502 FRESH_SIGN_IN_REQUIRED" {
		t.Errorf("no proof: %q", got)
	}
	expect("a made-up proof", w.rita, "a.b.c", "403 SIGNING_PROOF_INVALID", "")
	expect("her own API key", w.rita, w.rita.key, "403 SIGNING_PROOF_INVALID", "")

	w.testNames(t, state, expect)

	// Somebody else's proof, which it does not spend.
	proof, _ := w.freshProof(t, w.rita)
	expect("Eli with Rita's proof", w.eli, proof, "403 SIGNING_PROOF_FOREIGN", "")
	if s := state(w.rita); s.Satisfied || len(s.Pages[0].Signed) != 0 {
		t.Errorf("refusals signed something: %+v", s)
	}
	expect("Rita with her proof", w.rita, proof, "", "signed")
	expect("her proof again", w.rita, proof, "403 SIGNING_PROOF_USED", "")
	if s := state(w.pat); !s.Satisfied || len(s.Pages[0].Signed) != 1 || s.Pages[0].Signed[0].Email != w.rita.email || s.Pages[0].Signed[0].Name != "Rita Quay" || s.Pages[0].Signed[0].Title != "Harbour master" {
		t.Errorf("signed: %+v", s)
	}

	// The signature is for that text only.
	text = strings.Replace(text, "by night", "by night, twice", 1)
	w.save(t, w.eli, obj{"draft": draft, "message": "Twice", "files": []any{obj{"path": path, "source": text}}})
	if s := state(w.rita); s.Satisfied || len(s.Pages[0].Stale) != 1 || s.Pages[0].Stale[0].Reason != "page_changed" || s.Pages[0].Fingerprint == print {
		t.Errorf("after a change: %+v", s)
	}
	if out := w.publish(t, w.pat, draft); out.Status != "unsigned" {
		t.Errorf("publish with a stale signature: %+v", out)
	}

	// The provider now answers from the session it has, whatever it is asked. Its
	// auth_time stays true, and tells omni how long ago the password was given.
	age := func(d time.Duration) {
		w.idp.mu.Lock()
		defer w.idp.mu.Unlock()
		w.idp.keepSession = d != 0
		for _, s := range w.idp.sessions {
			if s.email == w.rita.email {
				s.at = time.Now().Add(-d)
			}
		}
	}
	age(6 * time.Minute)
	if proof, code := w.freshProof(t, w.rita); proof != "" || code != "SIGNING_NOT_FRESH" {
		t.Errorf("a sign-in six minutes old: proof %v, %q", proof != "", code)
	}
	age(5*time.Minute - 3*time.Second)
	proof, code := w.freshProof(t, w.rita)
	if proof == "" {
		t.Fatalf("a sign-in just under five minutes old: %q", code)
	}
	print = state(w.rita).Pages[0].Fingerprint
	time.Sleep(4 * time.Second)
	expect("a proof from a sign-in over five minutes old", w.rita, proof, "403 SIGNING_PROOF_EXPIRED", "")
	age(0)

	// Rita's flow, finished by somebody else at the provider.
	wrong := &person{in: w.install, email: w.eli.email, key: w.rita.key, browser: w.eli.browser}
	if proof, code := w.freshProof(t, wrong); proof != "" || code != "SIGNING_IDENTITY_MISMATCH" {
		t.Errorf("signed in as somebody else: proof %v, %q", proof != "", code)
	}
	// An editor may prove who they are, and the page still does not name them.
	proof, _ = w.freshProof(t, w.eli)
	expect("an editor the page does not name", w.eli, proof, "", "not_required")

	proof, _ = w.freshProof(t, w.rita)
	expect("Rita signs the new text", w.rita, proof, "", "signed")
	if out := w.publish(t, w.pat, draft); out.Status != "published" {
		t.Fatalf("publish signed: %+v", out)
	}
	trunk := w.git(w.origin, "show", "main:"+path)
	for _, want := range []string{"signed:", w.rita.email, "Rita Quay", "Harbour master", print, "Fuel by night, twice."} {
		if !strings.Contains(trunk, want) {
			t.Errorf("the published page lacks %q:\n%s", want, trunk)
		}
	}
	var record struct {
		Rows []struct{ Kind, Email string }
	}
	w.rita.must(t, "wiki.signatures.history", obj{"path": path}, &record)
	var kinds []string
	for _, r := range record.Rows {
		kinds = append(kinds, r.Kind+" "+r.Email)
	}
	if want := []string{"published " + w.pat.email, "signed " + w.rita.email, "signed " + w.rita.email}; !slices.Equal(kinds, want) {
		t.Errorf("the record is %q, want %q", kinds, want)
	}
}

// --- images -------------------------------------------------------------------------------

// uploadLink is wiki.image.upload's answer.
type uploadLink struct {
	Upload, URL, Method string
	Headers             []struct{ Name, Value string }
	ExpiresAt           time.Time `json:"expires_at"`
}

// send puts raw where the link says, with no credential, and answers the status.
func (l uploadLink) send(t *testing.T, raw []byte) int {
	t.Helper()
	req, err := http.NewRequest(l.Method, l.URL, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range l.Headers {
		req.Header.Set(h.Name, h.Value)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

// fetchLink reads a link with no credential, as whoever has it can.
func fetchLink(t *testing.T, link string) (int, []byte) {
	t.Helper()
	res, err := http.Get(link)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return res.StatusCode, raw
}

func (w *world) askUpload(t *testing.T, p *person, size int) (l uploadLink) {
	t.Helper()
	p.must(t, "wiki.image.upload", obj{"name": "new.png", "type": "image/png", "size": size}, &l)
	return l
}

// uploaded is the ticket of raw, sent by p as a PNG.
func (w *world) uploaded(t *testing.T, p *person, raw []byte) string {
	t.Helper()
	l := w.askUpload(t, p, len(raw))
	if code := l.send(t, raw); code != http.StatusOK {
		t.Fatalf("PUT answered %d", code)
	}
	return l.Upload
}

// testImages reads and adds pictures as people with a wiki role and nothing else.
func (w *world) testImages(t *testing.T) {
	const slug, ref = "guides/setup", "images/pier.png"
	type answer struct {
		Path, Ref, Draft string
		FileID           string `json:"file_id"`
		Missing, Written bool
		URL              string
		ExpiresAt        *time.Time `json:"expires_at"`
	}
	read := func(p *person, draft, slug, ref string) (out answer) {
		t.Helper()
		p.must(t, "wiki.image.read", obj{"slug": slug, "ref": ref, "draft": draft}, &out)
		return out
	}
	shows := func(what string, a answer, want []byte) {
		t.Helper()
		if code, raw := fetchLink(t, a.URL); code != http.StatusOK || !bytes.Equal(raw, want) {
			t.Errorf("%s: %d, %d bytes", what, code, len(raw))
		}
	}
	short := func(what string, at time.Time) {
		t.Helper()
		if left := time.Until(at); left < 4*time.Minute || left > 5*time.Minute {
			t.Errorf("%s works for another %v", what, left)
		}
	}

	// No grant on Files, for anybody.
	var rules struct {
		RolePermissions []struct{ Resource string }
	}
	w.graph(`query($r: [UUID!]) { rolePermissions(filter: {groupRoleId: {_in: $r}}) { resource } }`, obj{"r": slices.Collect(maps.Values(w.roles))}, &rules)
	if len(rules.RolePermissions) == 0 {
		t.Error("the wiki roles have no rules")
	}
	for _, r := range rules.RolePermissions {
		if r.Resource == "files" || r.Resource == "folders" {
			t.Errorf("a wiki role has a grant on %s", r.Resource)
		}
	}

	pier := read(w.rita, "", slug, ref)
	if pier.Path != "guides/images/pier.png" || pier.FileID == "" || pier.Missing || pier.ExpiresAt == nil {
		t.Fatalf("image.read: %+v", pier)
	}
	shows("the reader's image", pier, pngBytes(3))
	short("the link", *pier.ExpiresAt)
	if strings.Contains(pier.URL, w.rita.key) || strings.Contains(pier.URL, w.rita.email) || strings.Contains(pier.URL, w.rita.id) {
		t.Errorf("the link says who asked: %s", pier.URL)
	}
	if out := read(w.rita, "", slug, "images/none.png"); !out.Missing || out.FileID != "" || out.URL != "" {
		t.Errorf("an image that is not there: %+v", out)
	}
	// The link is changed in no way that makes it another.
	for what, link := range map[string]string{
		"a later expiry":   regexp.MustCompile(`exp=\d+`).ReplaceAllString(pier.URL, "exp=99999999999"),
		"another file":     strings.Replace(pier.URL, pier.FileID, w.rita.id, 1),
		"a PUT":            strings.Replace(pier.URL, "op=get", "op=put", 1),
		"no signature":     regexp.MustCompile(`&?sig=[0-9a-f]+`).ReplaceAllString(pier.URL, ""),
		"a path out of it": strings.Replace(pier.URL, pier.FileID, "%2e%2e/%2e%2e/"+pier.FileID, 1),
	} {
		if link == pier.URL {
			t.Fatalf("%s: the link was not changed: %s", what, link)
		}
		if code, _ := fetchLink(t, link); code == http.StatusOK {
			t.Errorf("a link with %s works", what)
		}
	}

	// References that name no image of a page, and drafts that are folders of the
	// host: the clone is beside other files.
	writeFiles(t, filepath.Join(w.dir, "clone"), map[string]string{"outside/guides/images/pier.png": "secret", "outside/guides/setup.md": "secret"})
	for _, r := range []string{"../../policies/fuel.md", "../../../outside/guides/images/pier.png", "/../../outside/guides/images/pier.png", "file:///etc/passwd", "guides/setup.md"} {
		var out answer
		if err := w.rita.call("wiki.image.read", obj{"slug": slug, "ref": r}, &out); err == nil && !out.Missing {
			t.Errorf("the reference %s answers %+v", r, out)
		}
	}
	for _, d := range []string{"../outside", "../../clone/outside", "..", "../main", "no-such-draft"} {
		refused(t, w.rita, "wiki.image.read", obj{"slug": slug, "ref": ref, "draft": d}, "502 HANDLER_ERROR")
		refused(t, w.rita, "wiki.page", obj{"slug": slug, "draft": d}, "502 HANDLER_ERROR")
	}
	// Somebody who may not read the page may not read its picture.
	refused(t, w.olga, "wiki.image.read", obj{"slug": slug, "ref": ref}, "403")
	refused(t, w.nobody, "wiki.image.read", obj{"slug": slug, "ref": ref}, "401")
	refused(t, w.rita, "wiki.image.upload", obj{"name": "x.png", "type": "image/png", "size": 9}, "403")
	// Nor does the file's id help: that is for clients whose people have a grant.
	for _, p := range append(w.staff(), w.olga) {
		if err := p.query(`query($id: ID!) { filesDownloadURL(id: $id) }`, obj{"id": pier.FileID}, nil); err == nil {
			t.Errorf("%s reads Files", p.email)
		}
		if err := p.query(`mutation($g: UUID!) { requestUploadFiles(input: {groupId: $g, filename: "x.png", mimeType: "image/png", sizeBytes: 1}) { id } }`, obj{"g": w.group}, nil); err == nil {
			t.Errorf("%s writes Files", p.email)
		}
	}

	draft := w.newDraft(t, w.eli, "Pictures")
	before := w.refs()
	save := func(p *person, slug, ref string, image obj) (out answer, code string) {
		t.Helper()
		body := obj{"draft": draft, "slug": slug, "ref": ref}
		maps.Copy(body, image)
		return out, codeOf(p.call("wiki.image.save", body, &out))
	}
	for what, body := range map[string]obj{
		"SVG":       {"name": "x.svg", "type": "image/svg+xml", "size": 9},
		"a page":    {"name": "x.html", "type": "text/html", "size": 9},
		"too large": {"name": "x.png", "type": "image/png", "size": 25<<20 + 1},
	} {
		if got := codeOf(w.eli.call("wiki.image.upload", body, nil)); got != "502 NOT_ALLOWED" {
			t.Errorf("a link for %s: %q", what, got)
		}
	}
	link := w.askUpload(t, w.eli, len(pngBytes(9)))
	short("the upload link", link.ExpiresAt)
	if code := link.send(t, append(pngBytes(9), 0)); code == http.StatusOK {
		t.Error("more bytes than declared were taken")
	}
	if _, code := save(w.eli, slug, ref, obj{"upload": link.Upload}); code != "502 NOT_ALLOWED" {
		t.Errorf("saved before the bytes came: %q", code)
	}
	if code := link.send(t, pngBytes(9)); code != http.StatusOK {
		t.Fatalf("PUT answered %d", code)
	}
	if code, _ := fetchLink(t, link.URL); code == http.StatusOK {
		t.Error("an upload link reads")
	}
	// Emma may upload and save, and still not save what Eli uploaded, whose file
	// id she can read off a link he shows her.
	id := regexp.MustCompile(`[0-9a-f-]{36}\?`).FindString(link.URL)
	id = strings.TrimSuffix(id, "?")
	opFile, err := w.upload(w.op, w.group, "op.png", pngBytes(9))
	if err != nil {
		t.Fatalf("the operator uploads: %v", err)
	}
	for what, tc := range map[string]struct {
		who   *person
		image obj
		want  string
	}{
		"Eli's upload, by Emma":          {w.emma, obj{"upload": link.Upload}, "502 NOT_ALLOWED"},
		"Eli's upload by id, by Emma":    {w.emma, obj{"file_id": id}, "502 HANDLER_ERROR"},
		"Eli's upload by id, by Eli":     {w.eli, obj{"file_id": id}, "502 HANDLER_ERROR"},
		"somebody's file of the group":   {w.eli, obj{"file_id": opFile}, "502 HANDLER_ERROR"},
		"the published image, by id":     {w.eli, obj{"file_id": pier.FileID}, "502 HANDLER_ERROR"},
		"a file id for an upload":        {w.eli, obj{"upload": opFile}, "502 NOT_ALLOWED"},
		"no such file":                   {w.eli, obj{"file_id": w.eli.id}, "502 HANDLER_ERROR"},
		"text called PNG":                {w.eli, obj{"upload": w.uploaded(t, w.eli, []byte("GIF, honestly"))}, "502 HANDLER_ERROR"},
		"SVG called PNG":                 {w.eli, obj{"upload": w.uploaded(t, w.eli, []byte("<svg><script>1</script></svg>"))}, "502 HANDLER_ERROR"},
		"both kinds":                     {w.eli, obj{"upload": link.Upload, "file_id": id}, "502 HANDLER_ERROR"},
		"a reader with Eli's own ticket": {w.rita, obj{"upload": link.Upload}, "403"},
	} {
		if out, code := save(tc.who, slug, ref, tc.image); code != tc.want {
			t.Errorf("%s: %q %+v, want %q", what, code, out, tc.want)
		}
	}
	if w.refs() != before {
		t.Error("a refused image was written")
	}

	// The name is taken by another picture, so this one gets the next.
	out, code := save(w.eli, slug, ref, obj{"upload": link.Upload})
	if code != "" || out != (answer{Path: "guides/images/pier_1.png", Ref: "images/pier_1.png", Draft: draft, Written: true}) {
		t.Fatalf("image.save: %q %+v", code, out)
	}
	branch := "refs/heads/garnish-draft/" + draft
	if got := w.git(w.origin, "rev-parse", branch+":guides/images/pier_1.png"); got != blobID(string(pngBytes(9))) {
		t.Errorf("origin has other bytes: %s", got)
	}
	if by := w.git(w.origin, "log", "-1", "--format=%ae", branch); by != w.eli.email {
		t.Errorf("the image is by %s", by)
	}
	if out, code := save(w.eli, slug, ref, obj{"upload": link.Upload}); code != "" || out.Path != "guides/images/pier_1.png" || out.Written {
		t.Errorf("the same picture again: %q %+v", code, out)
	}
	shows("the draft's image, for a reader", read(w.rita, draft, slug, "images/pier_1.png"), pngBytes(9))
	if !read(w.rita, "", slug, "images/pier_1.png").Missing {
		t.Error("the image is published before its draft")
	}

	// A page that is only in the draft has images there, and nowhere else.
	const newSlug = "piers/two"
	if _, code := save(w.eli, newSlug, "images/two.png", obj{"upload": w.uploaded(t, w.eli, pngBytes(5))}); code != "502 NOT_FOUND" {
		t.Errorf("an image for a page that is not there: %q", code)
	}
	w.save(t, w.eli, obj{"draft": draft, "message": "Pier two", "files": []any{obj{"path": newSlug + ".md", "source": mdPage("title: Pier two", "New."), "base_version": ""}}})
	if out, code := save(w.eli, newSlug, "images/two.png", obj{"upload": w.uploaded(t, w.eli, pngBytes(5))}); code != "" || out.Path != "piers/images/two.png" {
		t.Errorf("an image for a page only in the draft: %q %+v", code, out)
	}
	shows("it, for a reader", read(w.rita, draft, newSlug, "images/two.png"), pngBytes(5))
	if !read(w.rita, "", newSlug, "images/two.png").Missing {
		t.Error("the new page's image is published before its draft")
	}

	// Older clients: somebody with a grant of their own on Files saves a file by
	// its id, and reads one by it. Only a file they can read.
	w.groupRole("files_too", w.emma, "read files", "write files")
	own, err := w.upload(w.emma, w.group, "own.png", pngBytes(7))
	if err != nil {
		t.Fatal(err)
	}
	if out, code := save(w.emma, slug, ref, obj{"file_id": own}); code != "" || out.Path != "guides/images/pier_2.png" {
		t.Errorf("an older client's save: %q %+v", code, out)
	}
	if raw, err := w.download(w.emma, pier.FileID); err != nil || !bytes.Equal(raw, pngBytes(3)) {
		t.Errorf("an older client's read: %d bytes, %v", len(raw), err)
	}
	var other struct{ CreateGroups struct{ ID string } }
	w.graph(`mutation { createGroups(input: {name: "Elsewhere", path: "elsewhere"}) { id } }`, nil, &other)
	elsewhere, err := w.upload(w.op, other.CreateGroups.ID, "theirs.png", pngBytes(9))
	if err != nil {
		t.Fatal(err)
	}
	if out, code := save(w.emma, slug, ref, obj{"file_id": elsewhere}); code != "502 HANDLER_ERROR" {
		t.Errorf("a file of another group: %q %+v", code, out)
	}

	third := w.uploaded(t, w.eli, pngBytes(11))
	w.run(t, "event", func(t *testing.T) {
		l := w.rita.listen(t, nil)
		if out, code := save(w.eli, slug, ref, obj{"upload": third}); code != "" || out.Path != "guides/images/pier_3.png" {
			t.Errorf("image.save: %q %+v", code, out)
		}
		if c := l.next(t, draft); !slices.Equal(c.Paths, []string{"guides/images/pier_3.png"}) {
			t.Errorf("the event of an image: %v", c)
		}
	})
	w.run(t, "sweep", w.testImageSweep)
	for _, name := range []string{"omni", "git", "wiki"} {
		raw, err := os.ReadFile(w.procs[name].log)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "sig=") || strings.Contains(string(raw), link.Upload) {
			t.Errorf("%s.log has a link or a ticket", name)
		}
	}
	w.eli.must(t, "wiki.draft.discard", obj{"draft": draft}, nil)
}

// testImageSweep makes every upload and copy old, one of them never sent, and
// restarts the plugins, which sweep as they start: rows and bytes are gone, and
// a page's image is simply copied again.
func (w *world) testImageSweep(t *testing.T) {
	w.askUpload(t, w.eli, 9) // never sent, never saved
	type row struct {
		ID          string
		ConfirmedAt *string
	}
	rows := func() (all []row) {
		t.Helper()
		var folders struct{ Folders []struct{ ID string } }
		w.graph(`{ folders(filter: {name: {_in: ["uploads", ".git-export"]}}) { id } }`, nil, &folders)
		for _, f := range folders.Folders {
			var out struct{ Files []row }
			w.graph(`query($f: UUID!) { files(filter: {folderId: {_eq: $f}}) { id confirmedAt } }`, obj{"f": f.ID}, &out)
			all = append(all, out.Files...)
		}
		return all
	}
	old := rows()
	if len(old) < 5 || !slices.ContainsFunc(old, func(r row) bool { return r.ConfirmedAt == nil }) {
		t.Fatalf("staged and copied: %+v", old)
	}
	bytesOf := func(id string) bool {
		_, err := os.Stat(filepath.Join(w.dir, "files", "files", w.group, id))
		return err == nil
	}
	if !slices.ContainsFunc(old, func(r row) bool { return bytesOf(r.ID) }) {
		t.Fatal("the uploads' bytes are not where this test looks")
	}
	for _, r := range old {
		w.sql(t, `UPDATE files SET uploaded_at = uploaded_at - interval '8 days' WHERE id = $1::uuid`, r.ID)
	}
	for _, p := range []string{"git", "wiki"} {
		w.stop(p, syscall.SIGTERM)
		w.start(p)
	}
	w.eventually("the sweeps", 60*time.Second, func() error {
		if left := rows(); len(left) != 0 {
			return fmt.Errorf("%d rows left", len(left))
		}
		return nil
	})
	for _, r := range old {
		if bytesOf(r.ID) {
			t.Errorf("the bytes of %s are left", r.ID)
		}
	}
	w.answers(t, w.rita)
	w.eventually("the image again", 30*time.Second, func() error {
		var out struct{ URL string }
		if err := w.rita.call("wiki.image.read", obj{"slug": "guides/setup", "ref": "images/pier.png"}, &out); err != nil {
			return err
		}
		if code, raw := fetchLink(t, out.URL); code != http.StatusOK || !bytes.Equal(raw, pngBytes(3)) {
			return fmt.Errorf("%d, %d bytes", code, len(raw))
		}
		return nil
	})
}

// upload puts bytes in Files storage as p, the way a client with a grant there
// does.
func (w *world) upload(p *person, group, name string, raw []byte) (string, error) {
	var out struct {
		RequestUploadFiles struct {
			ID, PresignedURL, Method string
			Headers                  []struct{ Name, Value string }
		}
	}
	if err := p.query(`mutation($g: UUID!, $o: UUID!, $n: String!, $s: Int!) { requestUploadFiles(input: {groupId: $g, ownerUserId: $o, filename: $n, mimeType: "image/png", sizeBytes: $s}) { id presignedURL method headers { name value } } }`,
		obj{"g": group, "o": p.id, "n": name, "s": len(raw)}, &out); err != nil {
		return "", err
	}
	up := out.RequestUploadFiles
	req, err := http.NewRequest(up.Method, up.PresignedURL, bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	for _, h := range up.Headers {
		req.Header.Set(h.Name, h.Value)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	res.Body.Close()
	if res.StatusCode/100 != 2 {
		return "", fmt.Errorf("PUT answered %d", res.StatusCode)
	}
	return up.ID, p.query(`mutation($id: ID!) { confirmUploadFiles(id: $id) { id } }`, obj{"id": up.ID}, nil)
}

// download reads a file as p, through the address omni gives them.
func (w *world) download(p *person, id string) ([]byte, error) {
	var out struct{ FilesDownloadURL string }
	if err := p.query(`query($id: ID!) { filesDownloadURL(id: $id) }`, obj{"id": id}, &out); err != nil {
		return nil, err
	}
	res, err := http.Get(out.FilesDownloadURL)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	return io.ReadAll(res.Body)
}

// groupRole gives p a further role in the group, made for it, with grants.
func (o *operated) groupRole(name string, p *person, grants ...string) {
	o.t.Helper()
	var role struct{ CreateGroupRoles struct{ ID string } }
	o.graph(`mutation($g: UUID!, $n: String!) { createGroupRoles(input: {groupId: $g, name: $n}) { id } }`, obj{"g": o.group, "n": name}, &role)
	for _, g := range grants {
		action, resource, _ := strings.Cut(g, " ")
		o.graph(`mutation($r: UUID!, $a: String!, $o: String!) { createRolePermissions(input: {groupRoleId: $r, action: $a, resource: $o, effect: "allow"}) { id } }`,
			obj{"r": role.CreateGroupRoles.ID, "a": action, "o": resource}, nil)
	}
	o.graph(`mutation($u: UUID!, $g: UUID!, $r: UUID!) { createMemberships(input: {userId: $u, groupId: $g, groupRoleId: $r}) { id } }`,
		obj{"u": p.id, "g": o.group, "r": role.CreateGroupRoles.ID}, nil)
}

// --- an upgrade ------------------------------------------------------------------------------

// testUpgrade starts from the wiki plugin as it was before wiki.changed, wiki.access
// and reviews (its manifests and fragment, in testdata/wikie2e/before), with
// people already using it, and installs the current one over it.
func testUpgrade(t *testing.T, e *e2eEnv) {
	in := e.newInstall(t, harbour())
	in.buildBefore()
	o := operate(t, in)
	o.newGroup("Harbour")
	o.enableWith("wiki_editor", "wiki_publisher", "wiki_reader") // the drafter and the viewer came later
	rita, eli := o.invite("rita@example.test", "wiki_reader"), o.invite("eli@example.test", "wiki_editor")
	w := &world{operated: o, rita: rita, eli: eli}
	web := &person{in: in, email: rita.email, browser: rita.browser}
	if err := web.signIn(""); err != nil {
		t.Fatal(err)
	}
	draft := w.newDraft(t, eli, "Begun before")
	text := mdPage("title: Old rules", "No smoking at all.")
	w.save(t, eli, obj{"draft": draft, "message": "Before", "files": []any{obj{"path": "old.md", "source": text, "base_version": blobID(harbour()["old.md"])}}})

	cannot := func(when string) {
		t.Helper()
		if _, err := rita.subscribeTo(changedDoc, nil); err == nil {
			t.Errorf("%s: a reader may subscribe", when)
		}
		if err := eli.types("doc.wiki.x/old.md", "x"); err == nil {
			t.Errorf("%s: an editor may co-edit", when)
		}
		refused(t, rita, "wiki.access", nil, "403")
		refused(t, rita, "wiki.review.read", obj{"draft": draft, "path": "old.md"}, "403")
		if pg := w.page(t, rita, draft, "old.md"); pg.Source != text {
			t.Errorf("%s: the draft's page is %q", when, pg.Source)
		}
	}
	cannot("before the upgrade")

	o.step("upgrade: install the new wiki plugin and restart it")
	in.stop("wiki", syscall.SIGTERM)
	in.installPlugin("wiki")
	in.start("wiki")
	in.eventually("the new wiki plugin announces itself", 60*time.Second, func() error {
		if row := o.plugin(o.op, "wiki"); !row.Connected || !strings.Contains(row.ProposedSchema, "wiki.changed") {
			return fmt.Errorf("%q", row.Status)
		}
		return rita.call("wiki.tree", nil, nil)
	})
	cannot("with the new plugin and nothing approved")
	if out := w.save(t, eli, obj{"draft": draft, "message": "Meanwhile", "files": []any{obj{"path": "extra.md", "source": mdPage("title: Extra", "x"), "base_version": ""}}}); out.Status != "saved" {
		t.Errorf("a save meanwhile: %+v", out)
	}

	o.applyFragment(o.op, "wiki")
	if id, _ := o.request(o.op, "wiki"); id != "" {
		o.approveOpen("wiki")
	}
	if s := o.plugin(o.op, "wiki").Status; s != "ready" {
		t.Errorf("the wiki is %q after applying its fragment", s)
	}
	cannot("with the fragment applied and the roles as they were")

	o.enable()
	if got := jsonOf(t, rita, "wiki.access", nil); got != `{"read":true,"edit":false,"publish":false,"improve":false}` {
		t.Errorf("after enabling again: %s", got)
	}
	// Changing a role ends the web sessions of the people who hold it; API keys stay.
	refused(t, web, "wiki.tree", nil, "401")
	if out := w.publish(t, eli, draft); out.Status != "published" {
		t.Errorf("publish the draft begun before: %+v", out)
	}
	o.run(t, "subscribe", func(t *testing.T) {
		draft := w.newDraft(t, eli, "Begun after")
		l := rita.listen(t, nil)
		eli.must(t, "wiki.review.write", obj{"draft": draft, "path": "old.md", "review": reviewOf([]string{aComment("u1", "Now", "x")}, nil)}, nil)
		if c := l.next(t, draft); !slices.Equal(c.Paths, []string{"old.md"}) {
			t.Errorf("the event after the upgrade: %v", c)
		}
		if err := eli.types("doc.wiki.x/old.md", "x"); err != nil {
			t.Errorf("an editor co-edits after the upgrade: %v", err)
		}
	})
}

// approveOpen approves plugin's open request without applying its fragment again.
func (o *operated) approveOpen(plugin string) {
	o.t.Helper()
	id, role := o.request(o.op, plugin)
	o.step(`POST /accessrequests/approve for the new request of %s`, plugin)
	if err := o.op.post("/accessrequests/approve", map[string]any{"id": id, "mode": "extend_role", "role_id": role}, nil, nil); err != nil {
		o.t.Fatal(err)
	}
}
