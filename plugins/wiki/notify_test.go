package main

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"example.com/omni/plugin"
)

// The people of the mail tests, beside ana, ben and cam. Dee only reads, Eve's
// account is disabled, and Sam is mentioned by name.
const (
	deeID = "00000000-0000-4000-8000-00000000000d"
	eveID = "00000000-0000-4000-8000-00000000000e"
	samID = "00000000-0000-4000-8000-00000000000f"
)

// noticeServer answers what notify.go asks omni: who is like a pattern, and who
// may use a handler.
type noticeServer struct {
	people fakePeople
	// may lists the handlers each user may invoke; a disabled account is in
	// neither people's query answer nor may.
	may      map[string][]string
	// group is the one the people of may hold their roles in, "" for everywhere.
	group string
	disabled map[string]bool
	// old answers as a server without canPerform's user argument does.
	old bool
}

func (n noticeServer) Execute(_ context.Context, query string, vars map[string]any) (json.RawMessage, error) {
	if query == noticeMayQuery || query == noticeMayInGroupQuery {
		if group, _ := vars["group"].(string); n.group != "" && group != n.group {
			return json.RawMessage(`{"may":false}`), nil
		}
		if n.old {
			return nil, errors.New(`Unknown argument "user" on field "canPerform"`)
		}
		handler := strings.TrimPrefix(vars["resource"].(string), "handler:")
		return json.Marshal(map[string]any{"may": slices.Contains(n.may[vars["user"].(string)], handler)})
	}
	var like strings.Builder
	like.WriteString("(?i)^")
	pattern := []rune(vars["like"].(string))
	for i := 0; i < len(pattern); i++ {
		switch r := pattern[i]; r {
		case '\\':
			i++
			like.WriteString(regexp.QuoteMeta(string(pattern[i])))
		case '%':
			like.WriteString(".*")
		case '_':
			like.WriteString(".")
		default:
			like.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	re := regexp.MustCompile(like.String() + "$")
	users := []map[string]any{}
	for id, a := range n.people {
		value := a.Email
		if query == noticeByName {
			value = a.Name
		}
		if !n.disabled[id] && re.MatchString(value) {
			users = append(users, map[string]any{"id": a.ID, "email": a.Email, "name": a.Name})
		}
	}
	return json.Marshal(map[string]any{"users": users})
}

// mailRig is a signRig that mails about drafts. Its draft "sop" was made by
// Cam.
type mailRig struct {
	*signRig
	srv      noticeServer
	handlers map[string]plugin.HandleFunc
}

func newMailRig(t *testing.T) *mailRig {
	t.Helper()
	g := newSignRig(t)
	g.people[deeID] = account{ID: deeID, Email: "dee@example.com", Name: "Dee Reader", Kind: "human"}
	g.people[eveID] = account{ID: eveID, Email: "eve@example.com", Name: "Eve Gone", Kind: "human"}
	g.people[samID] = account{ID: samID, Email: "sam@example.com", Name: "Sam Example", Kind: "human"}
	srv := noticeServer{people: g.people, may: map[string][]string{}, disabled: map[string]bool{eveID: true}}
	for _, id := range []string{anaID, benID, camID, samID} {
		srv.may[id] = []string{mayEditHandler, mayReadHandler}
	}
	srv.may[deeID] = []string{mayReadHandler}
	g.s.graph = srv
	g.s.notices.configure(Config{Notify: true, MailName: "Docs", AppURL: "https://docs.example.com/#/wiki/"})
	rig := &mailRig{signRig: g, srv: srv, handlers: map[string]plugin.HandleFunc{}}
	for _, h := range g.s.handlers() {
		rig.handlers[h.name] = h.fn
	}
	return rig
}

// do calls a handler as who and waits for the mail it sends.
func (g *mailRig) do(t *testing.T, who plugin.Identity, handler string, req map[string]any) {
	t.Helper()
	if err := call(as(who), g.handlers[handler], req, nil); err != nil {
		t.Fatalf("%s: %v", handler, err)
	}
	g.s.notices.sending.Wait()
}

// mails takes what has been sent.
func (g *mailRig) mails() []sentMail {
	g.mail.mu.Lock()
	defer g.mail.mu.Unlock()
	out := g.mail.sent
	g.mail.sent = nil
	slices.SortFunc(out, func(a, b sentMail) int { return strings.Compare(a.to, b.to) })
	return out
}

func recipients(mails []sentMail) string {
	var to []string
	for _, m := range mails {
		to = append(to, strings.ToLower(m.to))
	}
	return strings.Join(to, " ")
}

func TestNoticeAssigned(t *testing.T) {
	g := newMailRig(t)
	for _, c := range []struct {
		name, assignee string
		who            plugin.Identity
		want           string
	}{
		{"an editor", "ben@example.com", cam, "ben@example.com"},
		{"the same one again", "BEN@example.com", cam, ""},
		{"somebody else", "ana@example.com", cam, "ana@example.com"},
		{"themselves", "cam@example.com", cam, ""},
		{"nobody", "", cam, ""},
		{"a reader", "dee@example.com", cam, ""},
		{"a disabled account", "eve@example.com", cam, ""},
		{"an address without an account", "ghost@example.com", cam, ""},
		{"a pattern is not an address", "%@example.com", cam, ""},
	} {
		g.do(t, c.who, "wiki.draft.assign", map[string]any{"draft": "sop", "assignee": c.assignee})
		if got := recipients(g.mails()); got != c.want {
			t.Errorf("%s: mailed %q, want %q", c.name, got, c.want)
		}
	}

	g.do(t, cam, "wiki.draft.assign", map[string]any{"draft": "sop", "assignee": "ben@example.com"})
	m := g.mails()
	if len(m) != 1 {
		t.Fatalf("mails = %+v", m)
	}
	want := sentMail{"ben@example.com", `[Docs] Draft "sop" was assigned to you`,
		"Cam Example assigned draft \"sop\" to you.\n\nOpen it here:\nhttps://docs.example.com/#/wiki/?view=drafts&draft=sop\n\n— Docs\n"}
	if m[0] != want {
		t.Errorf("mail = %q, want %q", m[0], want)
	}
}

func TestNoticeComment(t *testing.T) {
	g := newMailRig(t)
	for _, c := range []struct {
		name, comment string
		who           plugin.Identity
		want          string
	}{
		{"the creator hears", "Looks wrong.", ana, "cam@example.com"},
		{"not of their own", "Looks wrong.", cam, ""},
		{"picked from the list", "[@Ben Example](user:" + benID + ") look", cam, "ben@example.com"},
		{"by address", "cc @ben@example.com", cam, "ben@example.com"},
		{"by name, any case, once", "@SAM and @sam please", cam, "sam@example.com"},
		{"a full stop ends the name", "ask @sam.", cam, "sam@example.com"},
		{"readers, the disabled and strangers are not mailed", "@dee @eve @ghost@example.com @nobody", cam, ""},
		{"nor whoever writes", "@ana please review", ana, "cam@example.com"},
		{"an address is not also a name", "mail x@sam here", cam, ""},
	} {
		g.do(t, c.who, "wiki.draft.comment", map[string]any{"draft": "sop", "comment": c.comment})
		if got := recipients(g.mails()); got != c.want {
			t.Errorf("%s: mailed %q, want %q", c.name, got, c.want)
		}
	}

	g.do(t, ana, "wiki.draft.comment", map[string]any{"draft": "sop",
		"comment": "[@Cam Example](user:" + camID + ") " + strings.Repeat("é", 600)})
	m := g.mails()
	if len(m) != 1 {
		t.Fatalf("mails = %+v", m)
	}
	if m[0].subject != `[Docs] New comment on draft "sop" from Ana  Example` && m[0].subject != `[Docs] New comment on draft "sop" from Ana Example` {
		t.Errorf("subject = %q", m[0].subject)
	}
	said := "commented on draft \"sop\":\n\n@Cam Example " + strings.Repeat("é", noticePreview-len("@Cam Example ")) + "…\n\nOpen it here:\nhttps://docs.example.com/#/wiki/?view=drafts&draft=sop\n"
	if !strings.Contains(m[0].text, said) {
		t.Errorf("text = %q", m[0].text)
	}
}

func TestNoticeComment_PageOwners(t *testing.T) {
	g := newMailRig(t)
	owned := func(owner string) *string {
		s := "---\ntitle: T\nowner: " + owner + "\n---\nBody.\n"
		return &s
	}
	g.repo.newDraft("own", "cam@example.com", map[string]*string{
		"guides/c.md": owned("ben@example.com"),
		"guides/d.md": owned("Sam Example"),
		"guides/e.md": owned("Nobody Known"),
		"guides/f.md": owned("Dee Reader"),
		"guides/g.md": owned("[Ana@Example.com, Eve Gone]"),
	})
	g.do(t, cam, "wiki.draft.comment", map[string]any{"draft": "own", "comment": "Please check."})
	if got, want := recipients(g.mails()), "ana@example.com ben@example.com sam@example.com"; got != want {
		t.Errorf("mailed %q, want %q", got, want)
	}
}

func TestNoticeThreads(t *testing.T) {
	g := newMailRig(t)
	thread := func(id, text string) string {
		return `{"id":"` + id + `","anchor":{"block":"doc"},"author":"","at":1,"text":"` + text + `","open":true,"replies":[],"updated":1}`
	}
	reply := func(id, text string) string {
		return `{"id":"` + id + `","anchor":{"block":"doc"},"author":"","at":1,"text":"first","open":true,"replies":[{"id":"r1","author":"","at":2,"text":"` + text + `"}],"updated":2}`
	}
	write := func(who plugin.Identity, handler, threads string) string {
		g.do(t, who, handler, map[string]any{"draft": "sop", "path": "guides/a.md",
			"review": json.RawMessage(`{"v":1,"comments":[` + threads + `]}`)})
		return recipients(g.mails())
	}
	if got := write(ana, "wiki.review.comment", thread("c1", "first")); got != "cam@example.com" {
		t.Errorf("a new thread mailed %q", got)
	}
	if got := write(ana, "wiki.review.comment", thread("c1", "first")); got != "" {
		t.Errorf("the same thread again mailed %q", got)
	}
	if got := write(ben, "wiki.review.comment", reply("c1", "answer @sam")); got != "" {
		t.Errorf("a reply mailed %q", got)
	}
	if got := write(ben, "wiki.review.write", thread("c2", "see @sam")); got != "cam@example.com sam@example.com" {
		t.Errorf("a second thread mailed %q", got)
	}

	// Comments saved along with the page.
	g.do(t, ana, "wiki.save_many", map[string]any{"draft": "sop", "message": "m", "files": []any{
		file("guides/a.md", pageA, map[string]any{"base_version": ver(pageA), "review": json.RawMessage(`{"v":1,"comments":[` + thread("c3", "with the page") + `]}`)}),
	}})
	m := g.mails()
	if recipients(m) != "cam@example.com" || !strings.Contains(m[0].text, "with the page") {
		t.Errorf("a thread saved with the page mailed %+v", m)
	}
}

func TestNoticePublished(t *testing.T) {
	g := newMailRig(t)
	sent := g.s.publishNotice(context.Background(), "sop")
	if got := g.mails(); len(got) != 0 {
		t.Fatalf("mailed before the publish: %+v", got)
	}
	sent()
	g.s.notices.sending.Wait()
	m := g.mails()
	if got, want := recipients(m), "ana@example.com ben@example.com cam@example.com"; got != want {
		t.Fatalf("mailed %q, want %q", got, want)
	}
	if m[0].subject != `[Docs] Draft "sop" published` || m[0].text !=
		"Draft \"sop\" was published on schedule.\n\nRead it here:\nhttps://docs.example.com/#/wiki/\n\n— Docs\n" {
		t.Errorf("mail = %q", m[0])
	}
}

func TestNotices_OffAndUnanswerable(t *testing.T) {
	assign := func(change func(*mailRig)) string {
		g := newMailRig(t)
		change(g)
		g.do(t, cam, "wiki.draft.assign", map[string]any{"draft": "sop", "assignee": "ben@example.com"})
		return recipients(g.mails())
	}
	if got := assign(func(g *mailRig) { g.s.notices.on = false }); got != "" {
		t.Errorf("switched off, mailed %q", got)
	}
	// A server that cannot say whether somebody may: nobody is mailed, and the
	// assignment still happens.
	if got := assign(func(g *mailRig) { s := g.srv; s.old = true; g.s.graph = s }); got != "" {
		t.Errorf("unanswerable, mailed %q", got)
	}
	// A mail that fails fails nothing.
	if got := assign(func(g *mailRig) { g.mail.broken["ben@example.com"] = true }); got != "" {
		t.Errorf("broken mail recorded %q", got)
	}
}

func TestNoticeSettings(t *testing.T) {
	for _, c := range []struct {
		notify, url string
		on, ok      bool
	}{
		{"", "", false, true},
		{"on", "https://example.com/#/wiki", true, true},
		{"OFF", "", false, true},
		{"maybe", "", false, false},
		{"on", "example.com", false, false},
		{"on", "javascript:alert(1)", false, false},
	} {
		cfg, reason := loadWikiConfigFrom(map[string]string{"WIKI_NOTIFY": c.notify, "WIKI_APP_URL": c.url})
		if (reason == "") != c.ok || cfg.Notify != c.on {
			t.Errorf("%q %q: notify %v, reason %q", c.notify, c.url, cfg.Notify, reason)
		}
	}
	var n notices
	if n.draftLink("d") != "" || n.linkLine("d") != "" || n.wikiName() != "wiki" {
		t.Error("the zero value has a link or no name")
	}
	n.configure(Config{AppURL: "https://example.com/#"})
	if got, want := n.draftLink("a b"), "https://example.com/#/?view=drafts&draft=a+b"; got != want {
		t.Errorf("link = %q, want %q", got, want)
	}
}

// The link in the mail that asks for a signature.
func TestNoticeSignatureLink(t *testing.T) {
	g := newMailRig(t)
	g.request(t, cam)
	for _, m := range g.mails() {
		if !strings.HasSuffix(m.text, "\nhttps://docs.example.com/#/wiki/?view=drafts&draft=sop\n") {
			t.Errorf("no link in %q", m.text)
		}
	}
}

func TestNoticeNewlyMissingSigners(t *testing.T) {
	g := newMailRig(t)
	body := pageA
	save := func(who plugin.Identity, next string) string {
		g.do(t, who, "wiki.save_many", map[string]any{"draft": "sop", "message": "m", "files": []any{
			file("guides/a.md", next, map[string]any{"base_version": ver(body)}),
		}})
		body = next
		return recipients(g.mails())
	}
	edit := func(n string) string { return strings.Replace(pageA, "Do it.", "Do it "+n+".", 1) }

	// Silent until somebody asks for signatures.
	if got := save(cam, edit("one")); got != "" {
		t.Errorf("before asking, mailed %q", got)
	}
	g.request(t, cam)
	if got := recipients(g.mails()); got != "ana@example.com ben@example.com" {
		t.Fatalf("asking mailed %q", got)
	}
	if got := save(cam, edit("two")); got != "" {
		t.Errorf("nothing new, mailed %q", got)
	}
	g.store.now = time.Now() // the row is stamped between the two mails
	g.sign(t, ana, "guides/a.md")
	if got := save(cam, edit("three")); got != "ana@example.com" {
		t.Errorf("a signature made stale mailed %q", got)
	}
	if got := save(cam, edit("four")); got != "" {
		t.Errorf("the same gap again mailed %q", got)
	}
	// A newly named signer; whoever edits is not mailed about their own.
	named := strings.Replace(edit("five"), "  - Ben@Example.com\n", "  - Ben@Example.com\n  - sam@example.com\n  - cam@example.com\n", 1)
	if got := save(cam, named); got != "sam@example.com" {
		t.Errorf("new signers mailed %q", got)
	}
}

// Mail about a draft of a further repository goes to the people of its group only, and
// links to that repository.
func TestNoticeInARepository(t *testing.T) {
	g := newMailRig(t)
	g.s.notices.configure(Config{Notify: true, Title: "Runbooks", Name: "runbooks", AppURL: "https://docs.example.com/#/wiki/"})
	if got, want := g.s.notices.draftLink("d1"), "https://docs.example.com/#/wiki/runbooks/?view=drafts&draft=d1"; got != want {
		t.Errorf("the link is %q, want %q", got, want)
	}
	if got := g.s.notices.wikiName(); got != "Runbooks" {
		t.Errorf("the mail calls the wiki %q", got)
	}
	for _, c := range []struct {
		group string
		want  bool
	}{{"g1", true}, {"g2", false}} {
		g.srv.group, g.s.group = "g1", c.group
		g.s.graph = g.srv
		if got := g.s.mayUse(t.Context(), anaID, mayEditHandler); got != c.want {
			t.Errorf("in group %s: %v, want %v", c.group, got, c.want)
		}
	}
}
