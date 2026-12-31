package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"example.com/omni/plugin"
)

// asUser is a caller with the given email.
func asUser(email string) context.Context {
	return plugin.WithIdentity(context.Background(), plugin.Identity{UserID: "u-" + email, Email: email})
}

// listDrafts calls wiki.drafts.list as ctx's caller.
func listDrafts(t *testing.T, s *server, ctx context.Context, req map[string]any) []draftRow {
	t.Helper()
	if req == nil {
		req = map[string]any{}
	}
	body, _ := json.Marshal(req)
	raw, err := s.draftsList(ctx, body)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Drafts []draftRow `json:"drafts"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out.Drafts
}

// errs is a row's error count, -1 when it is null (unchecked).
func errs(n *int) int {
	if n == nil {
		return -1
	}
	return *n
}

func ids(rows []draftRow) string {
	var out []string
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return strings.Join(out, ",")
}

// twoDrafts is a wiki with Ana's draft (a new page) and Ben's (a new page and
// an edit).
func twoDrafts(t *testing.T) (*server, *wtRepo) {
	s, r := wtServer(t, map[string]string{"home.md": page("Home", "Hi."), "guides/setup.md": page("Setup", "")})
	r.newDraft("ana-intro", "ana@example.com", map[string]*string{"intro.md": str(page("Intro", "[home](home.md)"))})
	r.newDraft("ben-notes", "ben@example.com", map[string]*string{
		"notes.md": str(page("Notes", "")), "guides/setup.md": str(page("Setup", "Steps.")),
	})
	r.updated["ana-intro"], r.updated["ben-notes"] = "2026-12-17T10:00:00Z", "2026-12-17T11:00:00Z"
	return s, r
}

// TestDraftsList_TwoUsersAndMine proves the listing with two drafts by two
// invented users: each row carries creator, assignee, times, pages and
// pushed, and mine keeps the caller's own and assigned drafts.
func TestDraftsList_TwoUsersAndMine(t *testing.T) {
	s, _ := twoDrafts(t)
	ana, ben := asUser("ana@example.com"), asUser("ben@example.com")

	all := listDrafts(t, s, ana, nil)
	if ids(all) != "ana-intro,ben-notes" {
		t.Fatalf("drafts = %s", ids(all))
	}
	a, b := all[0], all[1]
	if a.Creator != "ana@example.com" || a.Created != "2026-12-17T09:00:00Z" || a.Updated != "2026-12-17T10:00:00Z" ||
		a.Name != "ana-intro" || a.Assignee != "" || !a.Pushed || a.Head == "" || a.Error != "" ||
		strings.Join(a.Pages, ",") != "intro.md" {
		t.Errorf("ana's row = %+v", a)
	}
	if b.Creator != "ben@example.com" || strings.Join(b.Pages, ",") != "guides/setup.md,notes.md" {
		t.Errorf("ben's row = %+v", b)
	}

	if got := ids(listDrafts(t, s, ana, map[string]any{"mine": true})); got != "ana-intro" {
		t.Errorf("ana's mine = %q", got)
	}
	if got := ids(listDrafts(t, s, ben, map[string]any{"mine": true})); got != "ben-notes" {
		t.Errorf("ben's mine = %q", got)
	}
	// An assignment makes a draft mine for the assignee too, case-insensitively.
	callHandler(t, s.draftAssign, map[string]any{"draft": "ben-notes", "assignee": "Ana@Example.com"})
	if got := ids(listDrafts(t, s, ana, map[string]any{"mine": true})); got != "ana-intro,ben-notes" {
		t.Errorf("ana's mine after the assignment = %q", got)
	}
	if rows := listDrafts(t, s, ana, nil); rows[1].Assignee != "Ana@Example.com" {
		t.Errorf("assignee = %q", rows[1].Assignee)
	}
	// A third user and an anonymous caller own nothing.
	if got := listDrafts(t, s, asUser("cara@example.com"), map[string]any{"mine": true}); len(got) != 0 {
		t.Errorf("cara's mine = %+v", got)
	}
	if got := listDrafts(t, s, context.Background(), map[string]any{"mine": true}); len(got) != 0 {
		t.Errorf("anonymous mine = %+v", got)
	}
	if got := listDrafts(t, s, context.Background(), nil); len(got) != 2 {
		t.Errorf("anonymous list = %+v", got)
	}
}

// TestDraftsList_ErrorCountIsTheGatesAndCachedByHead proves a row's errors is
// the count the publish gate refuses on and wiki.validate scope draft
// reports, that an unchanged (head, trunk) is not validated again, and that a
// save to the draft or a trunk move is.
func TestDraftsList_ErrorCountIsTheGatesAndCachedByHead(t *testing.T) {
	s, r := wtServer(t, map[string]string{"home.md": page("Home", "[old](gone.md)")})
	r.newDraft("ana-intro", "ana@example.com", map[string]*string{
		"intro.md": str(page("Intro", "[a](nowhere.md) and [b](also-missing.md)")),
	})
	r.newDraft("ben-clean", "ben@example.com", map[string]*string{"clean.md": str(page("Clean", ""))})
	ctx := asUser("ana@example.com")

	rows := listDrafts(t, s, ctx, nil)
	if errs(rows[0].Errors) != 2 || errs(rows[1].Errors) != 0 {
		t.Fatalf("errors = %d, %d; want 2, 0 (home.md's own broken link is not the draft's)", errs(rows[0].Errors), errs(rows[1].Errors))
	}
	var v struct {
		Counts struct {
			NewErrors int `json:"new_errors"`
		} `json:"counts"`
	}
	if err := json.Unmarshal(callHandler(t, s.validate, map[string]any{"draft": "ana-intro", "scope": "draft"}), &v); err != nil {
		t.Fatal(err)
	}
	if v.Counts.NewErrors != errs(rows[0].Errors) {
		t.Errorf("validate scope draft counts %d new errors, the list says %d", v.Counts.NewErrors, rows[0].Errors)
	}
	if out := publish(t, s, "ana-intro"); out.Status != statusInvalid || len(out.NewErrors) != errs(rows[0].Errors) {
		t.Errorf("the gate disagrees with the list: %+v", out)
	}

	// Each row reads Changes once, and a check goes on from that.
	calls := func() int { return r.changesCalls["ben-clean"] }
	base := calls()
	listDrafts(t, s, ctx, nil)
	if got := calls() - base; got != 1 {
		t.Errorf("an unchanged draft took %d Changes calls, want 1 (cached)", got)
	}
	r.land("ben-clean", map[string]*string{"more.md": str(page("More", "[x](missing.md)"))})
	base = calls()
	if rows := listDrafts(t, s, ctx, nil); errs(rows[1].Errors) != 1 || calls()-base != 1 {
		t.Errorf("after a save: errors = %d, calls = %d; want 1 error, a fresh check", errs(rows[1].Errors), calls()-base)
	}
	r.land("", map[string]*string{"news.md": str(page("News", ""))})
	base = calls()
	r.headCalls = 0
	listDrafts(t, s, ctx, nil)
	if got := calls() - base; got != 1 || s.checks["ben-clean"].trunk != r.heads[""] {
		t.Errorf("after trunk moved: %d Changes calls, checked against %q; want 1 and the new trunk", got, s.checks["ben-clean"].trunk)
	}
	if r.headCalls != 1 {
		t.Errorf("after trunk moved: %d questions for a head, want 1, for the new trunk", r.headCalls)
	}
	// Discarded drafts leave the cache.
	callHandler(t, s.draftDiscardAny, map[string]any{"draft": "ben-clean"})
	listDrafts(t, s, ctx, nil)
	s.checkMu.Lock()
	_, kept := s.checks["ben-clean"]
	s.checkMu.Unlock()
	if kept {
		t.Error("the cache kept a discarded draft")
	}
}

// TestDraftsList_FailedRowStillLists proves one draft that cannot be read
// never fails the list: its row carries the reason, the others are complete.
func TestDraftsList_FailedRowStillLists(t *testing.T) {
	s, r := twoDrafts(t)
	r.changesErr["ben-notes"] = errors.New("boom: pack is corrupt")
	rows := listDrafts(t, s, asUser("ana@example.com"), nil)
	if ids(rows) != "ana-intro,ben-notes" {
		t.Fatalf("drafts = %s", ids(rows))
	}
	if rows[0].Error != "" || rows[0].Errors == nil || strings.Join(rows[0].Pages, ",") != "intro.md" {
		t.Errorf("the healthy row = %+v", rows[0])
	}
	bad := rows[1]
	if !strings.Contains(bad.Error, "boom") || bad.Errors != nil || bad.Creator != "ben@example.com" || bad.Name != "ben-notes" || bad.Pages == nil {
		t.Errorf("the failed row = %+v", bad)
	}

	// The wire says null, never 0, for a draft that was not checked.
	raw, err := s.draftsList(asUser("ana@example.com"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Drafts []map[string]any `json:"drafts"`
	}
	_ = json.Unmarshal(raw, &wire)
	if v, ok := wire.Drafts[1]["errors"]; !ok || v != nil {
		t.Errorf("failed row errors on the wire = %v (present %v), want null", v, ok)
	}
	if v := wire.Drafts[0]["errors"]; v != float64(0) {
		t.Errorf("healthy row errors on the wire = %v", v)
	}

	// The same draft in details still answers, with its comments.
	r.changesErr["ben-notes"] = nil
	callHandler(t, s.draftComment, map[string]any{"draft": "ben-notes", "comment": "hello"})
	r.changesErr["ben-notes"] = errors.New("boom again")
	var d draftDetailsOut
	if err := json.Unmarshal(callHandler(t, s.draftDetails, map[string]any{"draft": "ben-notes"}), &d); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(d.Error, "boom again") || d.Errors != nil || len(d.Comments) != 1 || d.Changes == nil || d.Diagnostics == nil {
		t.Errorf("details of a failed draft = %+v", d)
	}
}

// TestDraftDetails proves the details answer: the row, the thread, the
// changes with their status and the diagnostics of the draft check.
func TestDraftDetails(t *testing.T) {
	s, _ := wtServer(t, map[string]string{"home.md": page("Home", ""), "old.md": page("Old", "")})
	_, r := s, s.src.(*wtView).r
	r.newDraft("ana-intro", "ana@example.com", map[string]*string{
		"intro.md": str(page("Intro", "[x](missing.md)")), "home.md": str(page("Home", "Edited.")), "old.md": nil,
	})
	callHandler(t, s.draftComment, map[string]any{"draft": "ana-intro", "comment": "please check the link"})
	callHandler(t, s.draftAssign, map[string]any{"draft": "ana-intro", "assignee": "ben@example.com"})

	var d draftDetailsOut
	if err := json.Unmarshal(callHandler(t, s.draftDetails, map[string]any{"draft": "ana-intro"}), &d); err != nil {
		t.Fatal(err)
	}
	status := map[string]string{}
	for _, c := range d.Changes {
		status[c.Path] = c.Status
	}
	if d.ID != "ana-intro" || d.Creator != "ana@example.com" || d.Assignee != "ben@example.com" || errs(d.Errors) != 1 ||
		status["intro.md"] != "A" || status["home.md"] != "M" || status["old.md"] != "D" || len(d.Pages) != 3 {
		t.Errorf("details = %+v", d)
	}
	if len(d.Comments) != 1 || d.Comments[0].Text != "please check the link" || !strings.Contains(d.CommentsText, "please check the link") {
		t.Errorf("comments = %+v / %q", d.Comments, d.CommentsText)
	}
	found := false
	for _, f := range d.Diagnostics {
		found = found || f.Path == "intro.md" && len(f.Findings) > 0
	}
	if !found {
		t.Errorf("no diagnostic for intro.md: %+v", d.Diagnostics)
	}
	if err := callHandlerErr(t, s.draftDetails, map[string]any{"draft": "nobody"}); err == nil {
		t.Error("details of an unknown draft succeeded")
	}
	if err := callHandlerErr(t, s.draftDetails, map[string]any{}); err == nil {
		t.Error("details without a draft succeeded")
	}
}

// TestDraftAssign_RetriesOnceOnStaleDetails proves assign is a compare-and-
// swap on the details version: a concurrent change makes the first put
// stale, it reads again and lands, keeping the concurrent change; details
// that move twice are an error and nothing is assigned.
func TestDraftAssign_RetriesOnceOnStaleDetails(t *testing.T) {
	s, r := twoDrafts(t)
	bump := func(text string) {
		r.mu.Lock()
		defer r.mu.Unlock()
		m := r.meta["ana-intro"]
		files := map[string][]byte{}
		for n, b := range m.files {
			files[n] = b
		}
		files[commentsFile] = append(files[commentsFile], []byte(fmt.Sprintf("{\"at\":\"2026-12-17T10:00:00Z\",\"author\":\"ben@example.com\",\"text\":%q}\n", text))...)
		r.metaSeq++
		r.meta["ana-intro"] = &fakeMeta{version: fmt.Sprintf("meta-%d", r.metaSeq), files: files}
	}
	once := 0
	r.beforeMetaWrite = func() bool {
		once++
		bump(fmt.Sprintf("raced %d", once))
		return false
	}
	callHandler(t, s.draftAssign, map[string]any{"draft": "ana-intro", "assignee": "  cara@example.com "})
	d, _ := s.detailsOf(context.Background(), "ana-intro")
	if d.Assignee != "cara@example.com" || d.Creator != "ana@example.com" || d.Name != "ana-intro" {
		t.Errorf("details = %+v (the assignment must keep the other fields)", d)
	}
	st, _ := s.readMeta(context.Background(), "ana-intro")
	if !strings.Contains(string(st.Files[commentsFile]), "raced 1") {
		t.Error("the concurrent change was overwritten")
	}

	// Moved on both tries: an error, and the assignee is as it was.
	twice := 0
	r.beforeMetaWrite = func() bool {
		twice++
		bump(fmt.Sprintf("again %d", twice))
		return twice < 2
	}
	err := callHandlerErr(t, s.draftAssign, map[string]any{"draft": "ana-intro", "assignee": "dan@example.com"})
	if err == nil || !strings.Contains(err.Error(), "changed twice") {
		t.Fatalf("err = %v", err)
	}
	if d, _ := s.detailsOf(context.Background(), "ana-intro"); d.Assignee != "cara@example.com" {
		t.Errorf("a failed assignment changed the assignee to %q", d.Assignee)
	}

	// Unassigning, and the refusals.
	callHandler(t, s.draftAssign, map[string]any{"draft": "ana-intro", "assignee": ""})
	if d, _ := s.detailsOf(context.Background(), "ana-intro"); d.Assignee != "" {
		t.Errorf("assignee after unassign = %q", d.Assignee)
	}
	for name, req := range map[string]map[string]any{
		"no draft":   {"assignee": "a@example.com"},
		"unknown":    {"draft": "nobody", "assignee": "a@example.com"},
		"line break": {"draft": "ana-intro", "assignee": "a@example.com\nb@example.com"},
		"too long":   {"draft": "ana-intro", "assignee": strings.Repeat("a", 300)},
	} {
		if err := callHandlerErr(t, s.draftAssign, req); err == nil {
			t.Errorf("%s: assign succeeded", name)
		}
	}
}

// TestDraftCreate_CreatorCanDiscardIt proves a draft made with
// wiki.draft.create records its maker as creator, so they can discard it
// without discard_any and nobody else can. (The git plugin's side, that an
// empty git.commit records the forwarded author, is pinned in plugins/git.)
func TestDraftCreate_CreatorCanDiscardIt(t *testing.T) {
	s, r := wtServer(t, map[string]string{"home.md": page("Home", "")})
	ana, ben := asUser("ana@example.com"), asUser("ben@example.com")

	var made struct {
		ID string `json:"id"`
	}
	raw, err := s.draftCreate(ana, []byte(`{"name":"Refund rewrite"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(raw, &made)
	if r.lastReq.Message != "Refund rewrite" || !r.lastReq.AllowEmpty || r.lastReq.DraftName != "Refund rewrite" || len(r.lastReq.Ops) != 0 {
		t.Errorf("create sent %+v, want an empty commit named for the draft", r.lastReq)
	}
	d, err := s.detailsOf(ana, made.ID)
	if err != nil || d.Creator != "ana@example.com" || d.Name != "Refund rewrite" {
		t.Fatalf("details = %+v, %v", d, err)
	}
	if rows := listDrafts(t, s, ana, map[string]any{"mine": true}); ids(rows) != made.ID || rows[0].Name != "Refund rewrite" {
		t.Errorf("mine = %+v", rows)
	}

	_, err = s.draftDiscard(ben, []byte(`{"draft":"`+made.ID+`"}`))
	var ce *plugin.CodedError
	if !errors.As(err, &ce) || ce.Code != plugin.CodeNotAllowed || r.drafts[made.ID] == nil {
		t.Fatalf("ben's discard: err = %v", err)
	}
	if _, err := s.draftDiscard(ana, []byte(`{"draft":"`+made.ID+`"}`)); err != nil {
		t.Fatalf("the creator's discard: %v", err)
	}
	if r.drafts[made.ID] != nil || r.meta[made.ID] != nil {
		t.Error("the discard left the draft or its details")
	}

	// A caller with no email is recorded, and recognised, by user id.
	byID := plugin.WithIdentity(context.Background(), plugin.Identity{UserID: "svc-agent"})
	raw, err = s.draftCreate(byID, []byte(`{"name":"Agent draft"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(raw, &made)
	if _, err := s.draftDiscard(byID, []byte(`{"draft":"`+made.ID+`"}`)); err != nil {
		t.Errorf("a user-id creator could not discard: %v", err)
	}
}

// TestDraftsList_NeedsGit proves the handlers fail closed without the git
// backend.
func TestDraftsList_NeedsGit(t *testing.T) {
	s := &server{src: newFakeSource(nil)}
	for name, fn := range map[string]func(context.Context, []byte) ([]byte, error){
		"list": s.draftsList, "details": s.draftDetails, "assign": s.draftAssign,
		"comments": s.draftComments, "comment": s.draftComment,
	} {
		_, err := fn(context.Background(), []byte(`{"draft":"x","comment":"c","assignee":"a@example.com"}`))
		if err == nil || !strings.Contains(err.Error(), "git backend") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}
