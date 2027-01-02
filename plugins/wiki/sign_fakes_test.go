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

	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni/plugin"
)

// fakeSigns is WikiSignatures with the server's behaviour: a bulk insert adds
// one row at a time and stops at the first that fails, leaving the earlier
// ones, and (request, page, email, seq) is unique.
type fakeSigns struct {
	mu   sync.Mutex
	rows []signRow
	// now is the clock rows are stamped with; every row gets the same instant
	// unless a test moves it.
	now time.Time
	// missing makes every call answer that there is no table.
	missing bool
	// failAfter makes the next Insert stop with failErr once it has added this
	// many rows (-1: never).
	failAfter int
	failErr   error
	// loseReply makes the next Insert add everything and still fail.
	loseReply bool
	// reads counts Request calls.
	reads int
	// beforeInsert and afterInsert run once, outside the lock, around the next
	// Insert.
	beforeInsert, afterInsert func()
}

func newFakeSigns() *fakeSigns {
	return &fakeSigns{now: time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC), failAfter: -1}
}

func (f *fakeSigns) Insert(_ context.Context, rows []signRow) ([]signRow, error) {
	f.mu.Lock()
	before := f.beforeInsert
	f.beforeInsert = nil
	f.mu.Unlock()
	if before != nil {
		before()
	}
	out, after, err := f.insert(rows)
	if after != nil {
		after()
	}
	return out, err
}

func (f *fakeSigns) insert(rows []signRow) ([]signRow, func(), error) {
	f.mu.Lock()
	missing, fail, lose, after := f.missing, f.failAfter, f.loseReply, f.afterInsert
	f.failAfter, f.loseReply, f.afterInsert = -1, false, nil
	f.mu.Unlock()
	if missing {
		return nil, nil, errSignaturesUnavailable
	}
	var out []signRow
	for i, r := range rows {
		if i == fail {
			return nil, after, f.failErr
		}
		added, err := f.insertRow(r)
		if err != nil {
			return nil, after, err
		}
		out = append(out, added)
		time.Sleep(100 * time.Microsecond) // others see the batch half written
	}
	if lose {
		return nil, after, errors.New("connection reset")
	}
	return out, after, nil
}

func (f *fakeSigns) insertRow(r signRow) (signRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, have := range f.rows {
		if have.RequestID == r.RequestID && have.PagePath == r.PagePath && have.Email == r.Email && have.Seq == r.Seq {
			return signRow{}, errSignConflict
		}
	}
	r.ID = newUUID()
	at := f.now
	r.CreatedAt = &at
	f.rows = append(f.rows, r)
	return r, nil
}

func (f *fakeSigns) where(keep func(signRow) bool) ([]signRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.missing {
		return nil, errSignaturesUnavailable
	}
	var out []signRow
	for _, r := range f.rows {
		if keep(r) {
			out = append(out, r)
		}
	}
	return out, nil
}

func (f *fakeSigns) Request(_ context.Context, ids ...string) ([]signRow, error) {
	f.mu.Lock()
	f.reads++
	f.mu.Unlock()
	return f.where(func(r signRow) bool { return slices.Contains(ids, r.RequestID) })
}

func (f *fakeSigns) Page(_ context.Context, path string, limit int) ([]signRow, error) {
	rows, err := f.where(func(r signRow) bool { return r.PagePath == path })
	newestFirst(rows)
	return rows[:min(limit, len(rows))], err
}

func (f *fakeSigns) Batches(_ context.Context, ids []string) ([]signRow, error) {
	return f.where(func(r signRow) bool {
		for _, id := range ids {
			if r.BatchID == id {
				return true
			}
		}
		return false
	})
}

func (f *fakeSigns) LastTitle(_ context.Context, userID string) (string, error) {
	rows, err := f.where(func(r signRow) bool { return r.UserID == userID && r.Kind == sign.KindSigned })
	newestFirst(rows)
	if err != nil || len(rows) == 0 {
		return "", err
	}
	return rows[0].Title, nil
}

// all is every row, in the order it was added.
func (f *fakeSigns) all() []signRow {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]signRow(nil), f.rows...)
}

// fakePeople is the Users table, by user id.
type fakePeople map[string]account

func (f fakePeople) Account(_ context.Context, id string) (account, error) {
	a, ok := f[id]
	if !ok {
		return account{}, errNoAccount
	}
	return a, nil
}

func (f fakePeople) People(_ context.Context, ids, emails []string) ([]account, error) {
	var out []account
	for _, a := range f {
		if slices.Contains(ids, a.ID) || slices.Contains(emails, a.Email) {
			out = append(out, a)
		}
	}
	return out, nil
}

func (f fakePeople) Search(_ context.Context, query string, limit, offset int) ([]account, error) {
	var out []account
	for _, a := range f {
		if a.Kind == "human" && strings.Contains(strings.ToLower(a.Name+"\n"+a.Email), strings.ToLower(query)) {
			out = append(out, a)
		}
	}
	slices.SortFunc(out, func(a, b account) int { return strings.Compare(a.Name, b.Name) })
	out = out[min(offset, len(out)):]
	return out[:min(limit, len(out))], nil
}

// fakeMail records emails, and fails for the addresses in broken.
type fakeMail struct {
	mu     sync.Mutex
	sent   []sentMail
	broken map[string]bool
}

type sentMail struct{ to, subject, text string }

func (f *fakeMail) Send(_ context.Context, to, subject, text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.broken[to] {
		return errors.New("comms.send: server 503: not registered")
	}
	f.sent = append(f.sent, sentMail{to, subject, text})
	return nil
}

// to lists who has been emailed, in order of address.
func (f *fakeMail) to() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, m := range f.sent {
		out = append(out, m.to)
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

// The people of the signature tests. Cam is an editor nobody names on a page.
const (
	anaID = "00000000-0000-4000-8000-00000000000a"
	benID = "00000000-0000-4000-8000-00000000000b"
	camID = "00000000-0000-4000-8000-00000000000c"
)

func person(id, email string) plugin.Identity {
	return plugin.Identity{UserID: id, Email: email, Kind: "human"}
}

var (
	ana = person(anaID, "ana@example.com")
	ben = person(benID, "ben@example.com")
	cam = person(camID, "cam@example.com")
)

// as is a call by id on an ordinary sign-in; fresh one that signed in again for
// this call.
func as(id plugin.Identity) context.Context {
	return plugin.WithIdentity(context.Background(), id)
}

func fresh(id plugin.Identity) context.Context {
	id.AuthTime, id.AuthMethod = time.Now().Unix(), "email"
	return as(id)
}

// signRig is a server with signing on, over a fake repository with one draft,
// "sop", that changes guides/a.md and guides/b.md. Both need Ana and Ben; a.md
// shows guides/pic.png.
type signRig struct {
	s      *server
	repo   *wtRepo
	store  *fakeSigns
	mail   *fakeMail
	people fakePeople
}

func signed(title, body string, signers ...string) string {
	return "---\ntitle: " + title + "\nversion: \"2.0\"\nsignatures:\n  - " + strings.Join(signers, "\n  - ") + "\n---\n" + body + "\n"
}

var (
	pageA = signed("A", "Do it.\n\n![pic](pic.png)", "ana@example.com", "Ben@Example.com")
	pageB = signed("B", "Do more.", "ana@example.com", "ben@example.com")
)

func testPeople() fakePeople {
	return fakePeople{
		anaID: {ID: anaID, Email: "Ana@example.com", Name: "Ana  Example", Kind: "human"},
		benID: {ID: benID, Email: "ben@example.com", Name: "Ben Example", Kind: "human"},
		camID: {ID: camID, Email: "cam@example.com", Name: "Cam Example", Kind: "human"},
	}
}

func newSignRig(t *testing.T) *signRig {
	t.Helper()
	s, r := wtServer(t, map[string]string{"home.md": page("Home", ""), "guides/pic.png": "pic one"})
	r.newDraft("sop", "cam@example.com", map[string]*string{"guides/a.md": &pageA, "guides/b.md": &pageB})
	rig := &signRig{s: s, repo: r, store: newFakeSigns(), mail: &fakeMail{broken: map[string]bool{}}, people: testPeople()}
	s.signs.store, s.signs.people, s.signs.mail = rig.store, rig.people, rig.mail
	return rig
}

// call runs a handler and decodes its answer into out (nil ignores it).
func call(ctx context.Context, fn plugin.HandleFunc, req, out any) error {
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	ans, err := fn(ctx, raw)
	if err != nil || out == nil {
		return err
	}
	return json.Unmarshal(ans, out)
}

type requestOut struct {
	Requested   bool        `json:"requested"`
	RequestedBy string      `json:"requested_by"`
	RequestedAt string      `json:"requested_at"`
	Missing     []string    `json:"missing"`
	AnyOf       []signGroup `json:"any_of"`
	Emails      []signEmail `json:"emails"`
}

// status is what happened to one address's email, "" for none.
func (o requestOut) status(email string) string {
	for _, e := range o.Emails {
		if e.Email == email {
			return e.Status
		}
	}
	return ""
}

func (g *signRig) request(t *testing.T, id plugin.Identity) requestOut {
	t.Helper()
	var out requestOut
	if err := call(as(id), g.s.signaturesRequest, map[string]any{"draft": "sop"}, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (g *signRig) state(t *testing.T, id plugin.Identity) signState {
	t.Helper()
	var out signState
	if err := call(as(id), g.s.signaturesState, map[string]any{"draft": "sop"}, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (o signState) page(t *testing.T, path string) signPageOut {
	t.Helper()
	for _, p := range o.Pages {
		if p.Path == path {
			return p
		}
	}
	t.Fatalf("no %s in %+v", path, o.Pages)
	return signPageOut{}
}

// describe is one page's state on a line: who counts, who is missing, and what
// is stale and why.
func (p signPageOut) describe() string {
	var s, stale []string
	for _, e := range p.Signed {
		s = append(s, e.Email)
	}
	for _, e := range p.Stale {
		stale = append(stale, e.Email+":"+string(e.Reason))
	}
	return fmt.Sprintf("signed=%v missing=%v stale=%v", s, p.Missing, stale)
}

// signReq is a wiki.sign request for paths, with the fingerprints the state
// answers now.
func (g *signRig) signReq(t *testing.T, paths ...string) map[string]any {
	t.Helper()
	st := g.state(t, ana)
	var pages []signPageRequest
	for _, p := range paths {
		pages = append(pages, signPageRequest{Path: p, Fingerprint: st.page(t, p).Fingerprint})
	}
	return map[string]any{"draft": "sop", "title": "Lab lead", "pages": pages}
}

// sign signs paths as they are now, and fails the test unless that worked.
func (g *signRig) sign(t *testing.T, id plugin.Identity, paths ...string) signAnswer {
	t.Helper()
	var out signAnswer
	if err := call(fresh(id), g.s.signPages, g.signReq(t, paths...), &out); err != nil {
		t.Fatal(err)
	}
	if out.Status != statusSigned || len(out.Pages) != len(paths) {
		t.Fatalf("sign %v: %+v", paths, out)
	}
	return out
}

// wantCode fails unless err is a refusal with this code whose text holds part.
func wantCode(t *testing.T, err error, code, part string) {
	t.Helper()
	var ce *plugin.CodedError
	if !errors.As(err, &ce) || ce.Code != code || !strings.Contains(ce.Message, part) {
		t.Errorf("err = %v, want %s with %q", err, code, part)
	}
}
