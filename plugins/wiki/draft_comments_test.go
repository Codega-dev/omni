package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni/plugin"
)

// legacyFile is the legacy comments file of a draft: a JSON array in the
// draft's own tree, as the handlers wrote it before details existed.
func legacyFile(draft string, texts ...string) (path, content string) {
	var cs []legacyComment
	for i, text := range texts {
		cs = append(cs, legacyComment{Datetime: fmt.Sprintf("2026-12-0%dT10:00:00Z", i+1), Author: "ana@example.com", Comment: text})
	}
	raw, _ := json.MarshalIndent(cs, "", "  ")
	return draftCommentsPath(draft), string(raw)
}

// thread is a draft's comment texts, oldest first.
func thread(t *testing.T, s *server, draft string) []string {
	t.Helper()
	var out struct {
		Comments []commentOut `json:"comments"`
	}
	if err := json.Unmarshal(callHandler(t, s.draftComments, map[string]any{"draft": draft}), &out); err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, c := range out.Comments {
		texts = append(texts, c.Text)
	}
	return texts
}

// draftWithLegacy is a draft with a page and a legacy comments file.
func draftWithLegacy(t *testing.T, texts ...string) (*server, *wtRepo, string) {
	t.Helper()
	s, r := wtServer(t, map[string]string{"home.md": page("Home", "Hi.")})
	p, c := legacyFile("ana-intro", texts...)
	r.newDraft("ana-intro", "ana@example.com", map[string]*string{"intro.md": str(page("Intro", "")), p: str(c)})
	return s, r, p
}

// TestComments_ConcurrentBothSurvive proves two people commenting at once
// both land, whatever the interleaving: every comment is in the thread once.
func TestComments_ConcurrentBothSurvive(t *testing.T) {
	s, r := wtServer(t, map[string]string{"home.md": page("Home", "")})
	r.newDraft("ana-intro", "ana@example.com", map[string]*string{"intro.md": str(page("Intro", ""))})

	const people, each = 8, 6
	var wg sync.WaitGroup
	for p := range people {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := asUser(fmt.Sprintf("user%d@example.com", p))
			for i := range each {
				body := fmt.Sprintf(`{"draft":"ana-intro","comment":"user %d says %d"}`, p, i)
				if _, err := s.draftComment(ctx, []byte(body)); err != nil {
					t.Errorf("comment: %v", err)
				}
			}
		}()
	}
	wg.Wait()

	got := thread(t, s, "ana-intro")
	if len(got) != people*each {
		t.Fatalf("thread has %d comments, want %d", len(got), people*each)
	}
	seen := map[string]int{}
	for _, c := range got {
		seen[c]++
	}
	for p := range people {
		for i := range each {
			if n := seen[fmt.Sprintf("user %d says %d", p, i)]; n != 1 {
				t.Errorf("comment user %d says %d is in the thread %d times", p, i, n)
			}
		}
	}
	// Each person's own comments stay in the order they were made.
	st, _ := s.gate.ReadMeta(context.Background(), "ana-intro")
	last := map[string]int{}
	for _, c := range parseComments(st.Files[commentsFile]) {
		var p, i int
		fmt.Sscanf(c.Text, "user %d says %d", &p, &i)
		if prev, ok := last[c.Author]; ok && i < prev {
			t.Errorf("%s's comments are out of order", c.Author)
		}
		last[c.Author] = i
	}
}

// TestComments_LegacyFileMergedThenMovedOut proves a legacy comments file is
// shown (once) in the thread before anything moves it, that the first save
// to the draft merges it into the details branch and removes it in the same
// commit, and that nothing is lost or doubled on the way.
func TestComments_LegacyFileMergedThenMovedOut(t *testing.T) {
	s, r, legacy := draftWithLegacy(t, "old one", "old two")
	callHandler(t, s.draftComment, map[string]any{"draft": "ana-intro", "comment": "new one"})

	want := "old one,old two,new one"
	if got := strings.Join(thread(t, s, "ana-intro"), ","); got != want {
		t.Fatalf("thread before = %q, want %q", got, want)
	}
	if _, ok := r.drafts["ana-intro"][legacy]; !ok {
		t.Fatal("reading the thread moved the file")
	}

	calls := r.commitCalls
	out := saveMany(t, s, map[string]any{"draft": "ana-intro", "message": "Edit intro", "files": []map[string]any{
		{"path": "intro.md", "source": page("Intro", "Edited.")},
	}})
	if out.Status != statusSaved || r.commitCalls != calls+1 {
		t.Fatalf("save = %+v, commits %d -> %d; want one commit", out, calls, r.commitCalls)
	}
	if _, ok := r.drafts["ana-intro"][legacy]; ok {
		t.Error("the save left the legacy file in the draft")
	}
	if r.drafts["ana-intro"]["intro.md"] != page("Intro", "Edited.") {
		t.Error("the page was not saved")
	}
	if got := strings.Join(thread(t, s, "ana-intro"), ","); got != want {
		t.Errorf("thread after = %q, want %q", got, want)
	}
	st, _ := s.gate.ReadMeta(context.Background(), "ana-intro")
	if n := len(parseComments(st.Files[commentsFile])); n != 3 {
		t.Errorf("the details branch holds %d comments, want 3", n)
	}

	// A second save has nothing left to move and adds no commit of its own.
	saveMany(t, s, map[string]any{"draft": "ana-intro", "message": "Again", "files": []map[string]any{
		{"path": "intro.md", "source": page("Intro", "Twice.")},
	}})
	if got := strings.Join(thread(t, s, "ana-intro"), ","); got != want {
		t.Errorf("thread after a second save = %q", got)
	}
}

// TestComments_RepeatedLegacyLinesCountOnce proves a comment repeated within
// one second is two comments, merged as two, and merging again adds none.
func TestComments_RepeatedLegacyLinesCountOnce(t *testing.T) {
	s, r, _ := draftWithLegacy(t)
	same := legacyComment{Datetime: "2026-12-01T10:00:00Z", Author: "ana@example.com", Comment: "+1"}
	raw, _ := json.Marshal([]legacyComment{same, same})
	r.land("ana-intro", map[string]*string{draftCommentsPath("ana-intro"): str(string(raw))})
	ctx := context.Background()
	for range 3 {
		if _, err := s.mergeLegacyComments(ctx, "ana-intro"); err != nil {
			t.Fatal(err)
		}
	}
	if got := thread(t, s, "ana-intro"); len(got) != 2 {
		t.Errorf("thread = %v, want the two +1", got)
	}
}

// TestComments_LegacyChangedWhileMoving proves a writer that appends to the
// legacy file between the merge and the remove (an older server during a
// rolling deploy) loses nothing: the remove sees the file changed, the save
// starts over, and the late comment is merged before the file goes.
func TestComments_LegacyChangedWhileMoving(t *testing.T) {
	s, r, legacy := draftWithLegacy(t, "early")
	r.beforeCommit = func() bool {
		_, c := legacyFile("ana-intro", "early", "late")
		r.land("ana-intro", map[string]*string{legacy: str(c)})
		return false
	}
	out := saveMany(t, s, map[string]any{"draft": "ana-intro", "message": "Edit", "files": []map[string]any{
		{"path": "intro.md", "source": page("Intro", "Edited.")},
	}})
	if out.Status != statusSaved {
		t.Fatalf("save = %+v", out)
	}
	if _, ok := r.drafts["ana-intro"][legacy]; ok {
		t.Error("the legacy file is still in the draft")
	}
	if got := strings.Join(thread(t, s, "ana-intro"), ","); got != "early,late" {
		t.Errorf("thread = %q, want early,late", got)
	}
}

// TestComments_MigrationRacesCommentsAndSaves proves the migration under
// contention, with -race: saves that each try to move the same legacy file,
// people commenting at the same moment, and readers. Every legacy comment
// and every new one ends up in the thread exactly once, and the file is gone.
func TestComments_MigrationRacesCommentsAndSaves(t *testing.T) {
	s, r, legacy := draftWithLegacy(t, "legacy a", "legacy b", "legacy c")

	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body := fmt.Sprintf(`{"draft":"ana-intro","message":"Page %d","files":[{"path":"p%d.md","source":%q,"base_version":""}]}`,
				i, i, page(fmt.Sprintf("P%d", i), ""))
			raw, err := s.saveMany(asUser("ana@example.com"), []byte(body))
			if err != nil {
				t.Errorf("save %d: %v", i, err)
				return
			}
			var out manyOut
			_ = json.Unmarshal(raw, &out)
			if out.Status != statusSaved && out.Status != statusMoved {
				t.Errorf("save %d = %+v", i, out)
			}
		}()
	}
	const commenters = 10
	for i := range commenters {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body := fmt.Sprintf(`{"draft":"ana-intro","comment":"live %d"}`, i)
			if _, err := s.draftComment(asUser(fmt.Sprintf("u%d@example.com", i)), []byte(body)); err != nil {
				t.Errorf("comment %d: %v", i, err)
			}
		}()
	}
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.draftComments(context.Background(), []byte(`{"draft":"ana-intro"}`)); err != nil {
				t.Errorf("read: %v", err)
			}
		}()
	}
	wg.Wait()

	// One more save settles whatever the contention left: the file goes.
	out := saveMany(t, s, map[string]any{"draft": "ana-intro", "message": "Settle", "files": []map[string]any{
		{"path": "settle.md", "source": page("Settle", ""), "base_version": ""},
	}})
	if out.Status != statusSaved {
		t.Fatalf("settling save = %+v", out)
	}
	if _, ok := r.drafts["ana-intro"][legacy]; ok {
		t.Error("the legacy file is still in the draft")
	}
	got := thread(t, s, "ana-intro")
	sort.Strings(got)
	var want []string
	for _, c := range []string{"legacy a", "legacy b", "legacy c"} {
		want = append(want, c)
	}
	for i := range commenters {
		want = append(want, fmt.Sprintf("live %d", i))
	}
	sort.Strings(want)
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("thread = %v\nwant     %v", got, want)
	}
}

// TestComments_LegacyNeverReachesTrunk proves the publish gate moves the
// legacy file out first: a draft with a page and the file lands the page and
// not the file, and its details go with the draft.
func TestComments_LegacyNeverReachesTrunk(t *testing.T) {
	s, r, _ := draftWithLegacy(t, "old one")
	if out := publish(t, s, "ana-intro"); out.Status != statusPublished {
		t.Fatalf("publish = %+v", out)
	}
	for p := range r.trunk {
		if strings.HasPrefix(p, "_drafts/") || strings.HasSuffix(p, "comments.json") || strings.HasSuffix(p, ".jsonl") {
			t.Errorf("trunk holds %s", p)
		}
	}
	if _, ok := r.trunk["intro.md"]; !ok {
		t.Error("the draft's page did not publish")
	}
	if r.meta["ana-intro"] != nil {
		t.Error("the draft's details survived its publish")
	}
}

// TestComments_DraftWithOnlyALegacyFilePublishes proves a draft whose only
// change is the legacy comments file is not stuck: publish moves the file out
// and lands.
func TestComments_DraftWithOnlyALegacyFilePublishes(t *testing.T) {
	s, r := wtServer(t, map[string]string{"home.md": page("Home", "")})
	p, c := legacyFile("ana-chat", "only a comment")
	r.newDraft("ana-chat", "ana@example.com", map[string]*string{p: str(c)})
	before := r.heads[""]

	if out := publish(t, s, "ana-chat"); out.Status != statusPublished {
		t.Fatalf("publish = %+v", out)
	}
	if r.heads[""] == before || len(r.trunk) != 1 {
		t.Errorf("trunk = %v", r.trunk)
	}
	if r.drafts["ana-chat"] != nil {
		t.Error("the draft was kept")
	}
	// Old clients get the same success.
	p, c = legacyFile("ana-chat2", "again")
	r.newDraft("ana-chat2", "ana@example.com", map[string]*string{p: str(c)})
	if _, err := s.draftPublish(context.Background(), []byte(`{"draft":"ana-chat2"}`)); err != nil {
		t.Errorf("old client publish: %v", err)
	}
}

// TestComments_OtherDraftsPathRefused proves publish still refuses a draft
// that holds some other path under _drafts/, so none reaches trunk.
func TestComments_OtherDraftsPathRefused(t *testing.T) {
	s, r := wtServer(t, map[string]string{"home.md": page("Home", "")})
	r.newDraft("ana-odd", "ana@example.com", map[string]*string{
		"intro.md": str(page("Intro", "")), "_drafts/elsewhere/comments.json": str("[]"), "_drafts/notes.txt": str("x"),
	})
	trunk := r.heads[""]
	for _, statuses := range []bool{false, true} {
		_, err := s.draftPublish(context.Background(), []byte(fmt.Sprintf(`{"draft":"ana-odd","statuses":%v}`, statuses)))
		var ce *plugin.CodedError
		if !errors.As(err, &ce) || ce.Code != plugin.CodeNotAllowed || !strings.Contains(ce.Message, "_drafts/") {
			t.Errorf("statuses %v: err = %v", statuses, err)
		}
	}
	if r.heads[""] != trunk || r.drafts["ana-odd"] == nil {
		t.Error("a refused publish changed trunk or dropped the draft")
	}
}

// TestComments_MalformedLegacyFileIsAnError proves a legacy file that is not
// JSON is reported, not silently dropped with its comments.
func TestComments_MalformedLegacyFileIsAnError(t *testing.T) {
	s, r := wtServer(t, map[string]string{"home.md": page("Home", "")})
	r.newDraft("ana-bad", "ana@example.com", map[string]*string{draftCommentsPath("ana-bad"): str("{not json")})
	if err := callHandlerErr(t, s.draftComments, map[string]any{"draft": "ana-bad"}); err == nil {
		t.Error("reading a malformed legacy file succeeded")
	}
	err := callHandlerErr(t, s.draftPublish, map[string]any{"draft": "ana-bad"})
	if err == nil || !strings.Contains(err.Error(), "not JSON") {
		t.Errorf("publish err = %v", err)
	}
	if r.drafts["ana-bad"][draftCommentsPath("ana-bad")] != "{not json" {
		t.Error("the malformed file was touched")
	}
}

// putComments sets a draft's comments.jsonl to raw bytes, as they might be
// after a hand edit or an older writer.
func putComments(t *testing.T, r *wtRepo, draft, raw string) {
	t.Helper()
	if _, err := r.WriteMeta(context.Background(), draft, nil, []backend.MetaOp{{Op: backend.MetaPut, Name: commentsFile, Content: []byte(raw)}}); err != nil {
		t.Fatal(err)
	}
}

func commentsBytes(t *testing.T, s *server, draft string) string {
	t.Helper()
	st, err := s.gate.ReadMeta(context.Background(), draft)
	if err != nil {
		t.Fatal(err)
	}
	return string(st.Files[commentsFile])
}

// TestComments_MergeKeepsEveryExistingByte proves the merge appends only the
// missing comments: a line that is not a comment survives byte for byte, a
// file with no final newline does not get the first merged comment glued to
// its last line, and a draft with no details file yet gets one.
func TestComments_MergeKeepsEveryExistingByte(t *testing.T) {
	ctx := context.Background()

	// A malformed line, and a valid one already merged.
	s, r, _ := draftWithLegacy(t, "old one", "old two")
	have := "{broken line, not json\n" + `{"at":"2026-12-01T10:00:00Z","author":"ana@example.com","text":"old one"}` + "\n"
	putComments(t, r, "ana-intro", have)
	if _, err := s.mergeLegacyComments(ctx, "ana-intro"); err != nil {
		t.Fatal(err)
	}
	got := commentsBytes(t, s, "ana-intro")
	if !strings.HasPrefix(got, have) {
		t.Errorf("the existing bytes changed:\n%q\nwant prefix %q", got, have)
	}
	if got != have+`{"at":"2026-12-02T10:00:00Z","author":"ana@example.com","text":"old two"}`+"\n" {
		t.Errorf("comments.jsonl = %q", got)
	}
	if want := "old one,old two"; strings.Join(thread(t, s, "ana-intro"), ",") != want {
		t.Errorf("thread = %v", thread(t, s, "ana-intro"))
	}

	// No final newline.
	s, r, _ = draftWithLegacy(t, "old one")
	noNL := `{"at":"2026-11-30T10:00:00Z","author":"ben@example.com","text":"earlier"}`
	putComments(t, r, "ana-intro", noNL)
	if _, err := s.mergeLegacyComments(ctx, "ana-intro"); err != nil {
		t.Fatal(err)
	}
	got = commentsBytes(t, s, "ana-intro")
	if !strings.HasPrefix(got, noNL+"\n{") || len(parseComments([]byte(got))) != 2 {
		t.Errorf("comments.jsonl = %q, want two lines", got)
	}

	// No details file at all: the merge creates it (base is the version read).
	s, r, _ = draftWithLegacy(t, "only")
	r.mu.Lock()
	delete(r.meta, "ana-intro")
	r.mu.Unlock()
	if _, err := s.mergeLegacyComments(ctx, "ana-intro"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(thread(t, s, "ana-intro"), ",") != "only" || strings.Count(commentsBytes(t, s, "ana-intro"), "\n") != 1 {
		t.Errorf("comments.jsonl = %q", commentsBytes(t, s, "ana-intro"))
	}
}

// TestComments_AppendBetweenReadAndWriteRetries proves a comment appended
// after the merge read the details but before it wrote them makes the write
// stale; the merge reads again and keeps both the new comment and the legacy
// ones.
func TestComments_AppendBetweenReadAndWriteRetries(t *testing.T) {
	s, r, _ := draftWithLegacy(t, "old one")
	fired := 0
	r.beforeMetaWrite = func() bool {
		fired++
		r.mu.Lock()
		m := r.meta["ana-intro"]
		files := map[string][]byte{}
		for n, b := range m.files {
			files[n] = b
		}
		files[commentsFile] = append(files[commentsFile], []byte(`{"at":"2026-12-17T10:00:00Z","author":"ben@example.com","text":"squeezed in"}`+"\n")...)
		r.metaSeq++
		r.meta["ana-intro"] = &fakeMeta{version: fmt.Sprintf("meta-%d", r.metaSeq), files: files}
		r.mu.Unlock()
		return false
	}
	if _, err := s.mergeLegacyComments(context.Background(), "ana-intro"); err != nil {
		t.Fatal(err)
	}
	if fired != 1 {
		t.Fatalf("hook fired %d times", fired)
	}
	got := commentsBytes(t, s, "ana-intro")
	if strings.Count(got, "squeezed in") != 1 || strings.Count(got, "old one") != 1 {
		t.Errorf("comments.jsonl = %q, want both comments once", got)
	}
}
