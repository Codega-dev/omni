package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni/plugin"
)

// stored is the draft's request as its details hold it.
func (g *signRig) stored(t *testing.T) signRequest {
	t.Helper()
	st, err := g.repo.ReadMeta(context.Background(), "sop", backend.MetaPick{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := parseSignRequest(st)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// TestRequest_StoresAndEmails proves asking records who and when in the draft's
// details, changes no commit of the draft, and emails everyone still to sign
// except the person asking, naming only their pages.
func TestRequest_StoresAndEmails(t *testing.T) {
	g := newSignRig(t)
	g.repo.land("sop", map[string]*string{"guides/c.md": str(signed("C", "x", "cam@example.com", "ben@example.com"))})
	head := g.repo.heads["sop"]
	out := g.request(t, cam)
	if !out.Requested || out.RequestedBy != "cam@example.com" || out.RequestedAt == "" ||
		strings.Join(out.Missing, " ") != "ana@example.com ben@example.com cam@example.com" ||
		len(out.Emails) != 2 || out.status("ana@example.com") != emailSent || out.status("ben@example.com") != emailSent {
		t.Errorf("out = %+v", out)
	}
	if got := g.mail.to(); got != "ana@example.com ben@example.com" {
		t.Errorf("emailed %s", got)
	}
	for _, m := range g.mail.sent {
		if !strings.Contains(m.subject, "sop") || !strings.Contains(m.text, "cam@example.com") || !strings.Contains(m.text, "guides/a.md") ||
			strings.Contains(m.text, "guides/c.md") != (m.to == "ben@example.com") {
			t.Errorf("email %+v", m)
		}
	}
	r := g.stored(t)
	if !r.open() || r.ID == "" || r.By != "cam@example.com" || r.At != out.RequestedAt || len(r.Sent) != 2 {
		t.Errorf("stored %+v", r)
	}
	if g.repo.heads["sop"] != head {
		t.Error("asking committed to the draft")
	}
	if d, _ := g.repo.DraftDetails(context.Background(), "sop"); d.Creator != "cam@example.com" {
		t.Error("asking damaged the draft's other details")
	}
}

// TestRequest_AgainOnlyToThoseMissing proves asking again keeps the first
// request, skips people who signed and people emailed a moment ago, and emails
// the rest once the interval has passed; taking the request back does not
// shorten it.
func TestRequest_AgainOnlyToThoseMissing(t *testing.T) {
	g := newSignRig(t)
	first := g.request(t, cam)
	if out := g.request(t, ana); out.status("ben@example.com") != emailRecent || out.RequestedBy != "cam@example.com" || out.RequestedAt != first.RequestedAt {
		t.Errorf("asked again at once: %+v", out)
	}
	if err := call(as(cam), g.s.signaturesUnrequest, map[string]any{"draft": "sop"}, nil); err != nil {
		t.Fatal(err)
	}
	if out := g.request(t, cam); out.status("ana@example.com") != emailRecent || len(g.mail.sent) != 2 {
		t.Errorf("taken back and asked again: %+v", out)
	}
	g.sign(t, ana, "guides/a.md", "guides/b.md")
	_, err := g.s.updateSignRequest(context.Background(), "sop", func(r *signRequest) bool {
		for e := range r.Sent {
			r.Sent[e] = time.Now().Add(-signResendAfter - time.Second).Format(time.RFC3339Nano)
		}
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	if out := g.request(t, cam); len(out.Emails) != 1 || out.status("ben@example.com") != emailSent || len(g.mail.sent) != 3 {
		t.Errorf("after the interval: %+v", out)
	}
}

// TestRequest_FailedEmail proves an email that fails is reported for that person
// alone, leaves the draft open for signing, and is tried again at once.
func TestRequest_FailedEmail(t *testing.T) {
	g := newSignRig(t)
	g.mail.broken["ben@example.com"] = true
	out := g.request(t, cam)
	if out.status("ana@example.com") != emailSent || out.status("ben@example.com") != emailFailed || !g.stored(t).open() {
		t.Errorf("out = %+v", out)
	}
	g.sign(t, ben, "guides/a.md")
	g.mail.broken = map[string]bool{}
	if out := g.request(t, cam); out.status("ana@example.com") != emailRecent || out.status("ben@example.com") != emailSent {
		t.Errorf("asked again: %+v", out)
	}
	// With nothing to send through at all the request still stands.
	h := newSignRig(t)
	h.s.signs.mail = nil
	if out := h.request(t, cam); !out.Requested || out.status("ana@example.com") != emailFailed || !h.stored(t).open() {
		t.Errorf("no mailer: %+v", out)
	}
}

// TestRequest_Refusals proves a draft that is not ready is refused with the
// reason, and nothing is stored or sent.
func TestRequest_Refusals(t *testing.T) {
	for name, tc := range map[string]struct {
		land map[string]*string
		want string
	}{
		"new error":         {map[string]*string{"guides/x.md": str(page("X", "[gone](gone.md)"))}, "1 new error"},
		"nobody to sign":    {map[string]*string{"guides/a.md": str(page("A", "")), "guides/b.md": str(page("B", ""))}, "no page in it needs a signature"},
		"unreadable signer": {map[string]*string{"guides/b.md": str("---\ntitle: B\nsignatures: {a: b}\n---\n")}, "new error"},
	} {
		t.Run(name, func(t *testing.T) {
			g := newSignRig(t)
			g.repo.land("sop", tc.land)
			err := call(as(cam), g.s.signaturesRequest, map[string]any{"draft": "sop"}, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			wantCode(t, err, plugin.CodeNotAllowed, "refused")
			if g.stored(t).ID != "" || len(g.mail.sent) != 0 {
				t.Error("a refused request left something behind")
			}
		})
	}

	// Trouble the published pages already have is no new error, and still
	// leaves a page nobody can sign.
	for path, tc := range map[string]struct{ was, now, want string }{
		"signers.md": {"---\ntitle: S\nsignatures: {a: b}\n---\n", "---\ntitle: S\nsignatures: {a: b}\n---\nMore.\n", "who must sign signers.md can't be read"},
		"image.md":   {signed("I", "![x](gone.png)", "ana@example.com"), signed("I", "![x](gone.png) More.", "ana@example.com"), "image.md can't be signed: it shows gone.png"},
	} {
		g := newSignRig(t)
		g.repo.land("", map[string]*string{path: &tc.was})
		g.repo.newDraft("old", "cam@example.com", map[string]*string{path: &tc.now})
		wantCode(t, call(as(cam), g.s.signaturesRequest, map[string]any{"draft": "old"}, nil), plugin.CodeNotAllowed, tc.want)
		if len(g.mail.sent) != 0 {
			t.Errorf("%s: somebody was emailed", path)
		}
	}

	g := newSignRig(t)
	wantCode(t, call(context.Background(), g.s.signaturesRequest, map[string]any{"draft": "sop"}, nil), plugin.CodeNotAllowed, "sign in")
}

// TestRequest_DetailsMove proves a change to the draft's details while a
// request is being stored is kept, and the request is too; details that never
// stop moving are an error and nobody is emailed.
func TestRequest_DetailsMove(t *testing.T) {
	g := newSignRig(t)
	moves := 0
	assign := func() {
		raw, _ := json.Marshal(backend.DraftDetails{Creator: "cam@example.com", Assignee: fmt.Sprintf("p%d@example.com", moves)})
		_, _ = writeDirect(g.repo, "sop", draftFile, raw)
	}
	g.repo.beforeMetaWrite = func() bool { moves++; assign(); return moves < 3 }
	if out := g.request(t, cam); !out.Requested || len(out.Emails) != 2 {
		t.Errorf("out = %+v", out)
	}
	d, _ := g.repo.DraftDetails(context.Background(), "sop")
	if r := g.stored(t); !r.open() || d.Assignee != "p3@example.com" || len(g.mail.sent) != 2 {
		t.Errorf("stored %+v, details %+v, %d emails", r, d, len(g.mail.sent))
	}

	g = newSignRig(t)
	g.repo.beforeMetaWrite = func() bool { moves++; assign(); return true }
	err := call(as(cam), g.s.signaturesRequest, map[string]any{"draft": "sop"}, nil)
	if err == nil || !strings.Contains(err.Error(), "kept changing") || len(g.mail.sent) != 0 {
		t.Errorf("err = %v, %d emails", err, len(g.mail.sent))
	}
}

// writeDirect changes one details file as another writer would, without the
// hooks.
func writeDirect(r *wtRepo, draft, name string, content []byte) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	files := map[string][]byte{}
	for n, b := range r.meta[draft].files {
		files[n] = b
	}
	files[name] = content
	r.metaSeq++
	r.meta[draft] = &fakeMeta{version: fmt.Sprintf("meta-%d", r.metaSeq), files: files}
	return r.meta[draft].version, nil
}

// TestRequest_TwoAtOnce proves two people asking at the same moment send each
// signer one email and leave one request. Run with -race.
func TestRequest_TwoAtOnce(t *testing.T) {
	g := newSignRig(t)
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = call(as(cam), g.s.signaturesRequest, map[string]any{"draft": "sop"}, nil)
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	if got := g.mail.to(); got != "ana@example.com ben@example.com" {
		t.Errorf("emailed %s", got)
	}
}

// TestUnrequest proves taking the request back stops new signatures, keeps the
// ones given, which count again once signatures are asked for again, and does
// nothing on a draft nobody asked about.
func TestUnrequest(t *testing.T) {
	g := newSignRig(t)
	if err := call(as(cam), g.s.signaturesUnrequest, map[string]any{"draft": "sop"}, nil); err != nil || g.stored(t).ID != "" {
		t.Errorf("nothing to take back: %v", err)
	}
	g.request(t, cam)
	g.sign(t, ana, "guides/a.md")
	if err := call(as(ben), g.s.signaturesUnrequest, map[string]any{"draft": "sop"}, nil); err != nil {
		t.Fatal(err)
	}
	st := g.state(t, ben)
	if st.Requested || st.CanSign || st.page(t, "guides/a.md").describe() != anaSigned {
		t.Errorf("state %+v", st)
	}
	var out signAnswer
	if err := call(fresh(ben), g.s.signPages, g.signReq(t, "guides/a.md"), &out); err != nil || out.Status != "not_requested" {
		t.Errorf("signing: %+v, %v", out, err)
	}
	g.request(t, cam)
	if st := g.state(t, ben); !st.CanSign || st.page(t, "guides/a.md").describe() != anaSigned {
		t.Errorf("asked again: %+v", st)
	}
}

// TestGqlSigns proves the records' client against a server: the variables it
// sends, every page of rows read once, and the two answers it acts on.
func TestGqlSigns(t *testing.T) {
	var answer func(doc string, vars map[string]any) string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, answer(req.Query, req.Variables))
	}))
	defer ts.Close()
	client, err := plugin.NewClient(plugin.Credentials{Endpoint: ts.URL + "/query", APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	g := gqlSigns{client}
	ctx := context.Background()

	calls := 0
	answer = func(doc string, vars map[string]any) string {
		calls++
		from, n := int(vars["offset"].(float64)), signPageRows
		if from > 0 {
			from, n = from-1, 3 // a row added meanwhile shifted the pages by one
		}
		var rows []string
		for i := from; i < from+n; i++ {
			rows = append(rows, fmt.Sprintf(`{"id":"r%d","kind":"signed","seq":%d,"batchId":"b","batchSize":1,"userId":null,"refersTo":null,"authTime":null,"createdAt":"2026-12-17T09:00:00.000001Z"}`, i, i))
		}
		return `{"data":{"wikiSignatures":[` + strings.Join(rows, ",") + `]}}`
	}
	rows, err := g.Request(ctx, "q")
	if err != nil || calls != 2 || len(rows) != signPageRows+2 || rows[0].CreatedAt.Nanosecond() != 1000 {
		t.Errorf("%d rows in %d calls, %v", len(rows), calls, err)
	}
	if rows, err := g.Batches(ctx, nil); err != nil || rows != nil || calls != 2 {
		t.Errorf("no batches: %v, %v", rows, err)
	}

	answer = func(doc string, vars map[string]any) string {
		in := vars["input"].([]any)[0].(map[string]any)
		for _, absent := range []string{"id", "refersTo", "createdAt", "userId"} {
			if _, ok := in[absent]; ok {
				t.Errorf("sent %s: %v", absent, in)
			}
		}
		if in["pagePath"] != "a.md" || in["batchSize"] != float64(1) {
			t.Errorf("sent %v", in)
		}
		return `{"data":{"createWikiSignaturesBulk":[{"id":"r1"}]}}`
	}
	row := []signRow{{Kind: sign.KindSigned, PagePath: "a.md", BatchID: "b", BatchSize: 1}}
	if out, err := g.Insert(ctx, row); err != nil || out[0].ID != "r1" {
		t.Errorf("insert: %+v, %v", out, err)
	}

	for msg, want := range map[string]error{
		`unique violation on WikiSignatures(request_id, page_path, email, seq)`: errSignConflict,
		`Unknown type \"WikiSignaturesCreateInput\".`:                           errSignaturesUnavailable,
		`Cannot query field \"createWikiSignaturesBulk\" on type \"Mutation\".`: errSignaturesUnavailable,
		`Cannot query field \"wikiSignatures\" on type \"Query\".`:              errSignaturesUnavailable,
		`permission denied: read on wikisignatures`:                             nil,
	} {
		answer = func(string, map[string]any) string { return `{"errors":[{"message":"` + msg + `"}]}` }
		for _, err := range []error{ignore(g.Insert(ctx, row)), ignore(g.Page(ctx, "a.md", 1)), ignore(g.LastTitle(ctx, "u"))} {
			if err == nil || want != nil && !errors.Is(err, want) || want == nil && (errors.Is(err, errSignConflict) || errors.Is(err, errSignaturesUnavailable)) {
				t.Errorf("%s: %v", msg, err)
			}
		}
	}

	answer = func(string, map[string]any) string {
		return `{"data":{"usersByID":{"id":"u","email":"a@example.com","name":null,"kind":"human"}}}`
	}
	if a, err := g.Account(ctx, "u"); err != nil || a != (account{ID: "u", Email: "a@example.com", Kind: "human"}) {
		t.Errorf("account %+v, %v", a, err)
	}
	answer = func(string, map[string]any) string { return `{"data":{"usersByID":null}}` }
	if _, err := g.Account(ctx, "u"); err == nil {
		t.Error("a missing account was accepted")
	}
}

func ignore[T any](_ T, err error) error { return err }

// TestCommsMailer proves an email goes to comms.send with the plugin's key, to
// one address, and that a refusal is an error.
func TestCommsMailer(t *testing.T) {
	status := http.StatusOK
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			To            []string
			Subject, Text string
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if r.URL.Path != "/plugin/comms.send" || r.Header.Get("Authorization") != "Bearer k" || len(req.To) != 1 || req.To[0] != "a@example.com" || req.Subject != "s" || req.Text != "t" {
			t.Errorf("%s %+v", r.URL.Path, req)
		}
		w.WriteHeader(status)
		fmt.Fprint(w, `{"messageId":"m"}`)
	}))
	defer ts.Close()
	client, err := plugin.NewClient(plugin.Credentials{Endpoint: ts.URL + "/query", APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	m, err := newCommsMailer(client)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Send(context.Background(), "a@example.com", "s", "t"); err != nil {
		t.Error(err)
	}
	status = http.StatusForbidden
	if err := m.Send(context.Background(), "a@example.com", "s", "t"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("err = %v", err)
	}
}
