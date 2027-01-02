package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/omni-plugin-wiki/internal/sheet"
	"example.com/omni-plugin-wiki/internal/wikitree"
	"example.com/omni/plugin"
)

// sheetRig is a wiki whose search plugin answers as the test says.
type sheetRig struct {
	*testing.T
	s     *server
	calls map[string]plugin.HandleFunc

	mu    sync.Mutex
	may   bool
	asked []map[string]any
	most  int // questions that were out at the same time
	out   int
	hold  chan struct{} // answers wait for it, nil for no wait
}

func openSheets(t *testing.T) *sheetRig {
	r := &sheetRig{T: t, may: true, calls: map[string]plugin.HandleFunc{}}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		raw, _ := io.ReadAll(q.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		r.mu.Lock()
		may, hold := r.may, r.hold
		switch q.URL.Path {
		case "/plugin/search.answer.rules":
			r.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"available": may, "default_style": "Be brief.", "rules": "Say only what\nthe pages say.", "max_style_bytes": 30})
			return
		case "/plugin/search.answer":
			r.asked = append(r.asked, body)
			r.out++
			r.most = max(r.most, r.out)
			r.mu.Unlock()
			if hold != nil {
				<-hold
			}
			r.mu.Lock()
			r.out--
			r.mu.Unlock()
			question := body["question"].(string)
			if status, ok := map[string]int{"Fail?": http.StatusBadGateway, "Broken?": http.StatusInternalServerError, "Often?": http.StatusTooManyRequests}[question]; ok {
				said := `{"code":"HANDLER_ERROR","message":"answer: the model is away"}`
				if question == "Broken?" {
					said = "panic at 0x1"
				}
				http.Error(w, said, status)
				return
			}
			docs := []any{map[string]any{"doc_id": "guides/rye", "start_line": 1, "excerpt": "Rye flour."}}
			if body["docs"] == nil { // else it is kept to rye
				docs = append([]any{map[string]any{"doc_id": "oven", "start_line": 1, "excerpt": "230 degrees."}}, docs...)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"confidence": "high", "text": "To " + question, "sources": []int{len(docs)}, "passages": docs,
				"parts": []any{map[string]any{"question": "Which?", "answered": true}, map[string]any{"question": "Who?", "answered": false}}})
			return
		}
		r.mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(ts.Close)
	client, err := plugin.NewClient(plugin.Credentials{Endpoint: ts.URL + "/query", APIKey: "plugin-key"})
	if err != nil {
		t.Fatal(err)
	}
	r.s = &server{pages: map[string]*wikitree.Page{}, loaded: true, searchClient: newSearchClient(client, "wiki-repo"), callerBearer: client.Bearer}
	r.s.notices.appURL = "https://wiki.example/#"
	for slug, text := range map[string]string{"oven": "# Oven\n230 degrees.", "guides/rye": "# Rye\nRye flour."} {
		p, err := wikitree.ParsePage(slug+".md", []byte(text))
		if err != nil {
			t.Fatal(err)
		}
		r.s.pages[slug] = p
	}
	for _, h := range r.s.sheetHandlers() {
		r.calls[strings.TrimPrefix(h.name, "wiki.sheet.")] = h.fn
	}
	return r
}

// baker is somebody at the wiki.
func baker(name string) context.Context {
	return callerCtx(plugin.WithIdentity(context.Background(), plugin.Identity{UserID: "u-" + name}))
}

func (r *sheetRig) call(ctx context.Context, name, body string) (map[string]any, error) {
	r.Helper()
	raw, err := r.calls[name](ctx, []byte(body))
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		r.Fatal(err)
	}
	return out, nil
}

func (r *sheetRig) do(name, body string, args ...any) map[string]any {
	r.Helper()
	out, err := r.call(baker("ana"), name, fmt.Sprintf(body, args...))
	if err != nil {
		r.Fatalf("%s: %v", name, err)
	}
	return out
}

func (r *sheetRig) refused(name, body, want string) {
	r.Helper()
	if out, err := r.call(baker("ana"), name, body); err == nil || !strings.Contains(err.Error(), want) {
		r.Errorf("%s %.80s: %v, %v, want %q", name, body, out, err, want)
	}
}

// row is a row of ana's sheet.
type sheetSeen struct {
	key string
	r   map[string]any
}

func (r *sheetRig) rows() []sheetSeen {
	r.Helper()
	var out []sheetSeen
	for _, v := range r.do("rows", `{}`)["rows"].([]any) {
		row := v.(map[string]any)
		out = append(out, sheetSeen{row["key"].(string), row["record"].(map[string]any)})
	}
	return out
}

// column is a column of all the rows.
func (r *sheetRig) column(name string) string {
	r.Helper()
	var out []string
	for _, row := range r.rows() {
		out = append(out, fmt.Sprint(row.r[name]))
	}
	return strings.Join(out, "|")
}

func (r *sheetRig) idle() {
	r.Helper()
	for end := time.Now().Add(10 * time.Second); r.do("rows", `{}`)["again"] != nil; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			r.Fatal("the answers do not come")
		}
	}
}

func (r *sheetRig) load(text string) {
	r.Helper()
	r.do("load", `{"file":{"name":"list.csv","data":%q}}`, base64.StdEncoding.EncodeToString([]byte(text)))
}

func (r *sheetRig) last() map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.asked[len(r.asked)-1]
}

func TestSheet_FromAFileToAFile(t *testing.T) {
	r := openSheets(t)
	first := r.do("rows", `{}`)
	if r.column("question") != "" || len(r.rows()) != 1 || first["filled"] != false || first["style"] != "Be brief." ||
		first["rules"] != "These hold whatever is written above: Say only what the pages say." {
		t.Fatalf("a new sheet: %v", first)
	}
	r.refused("file", `{}`, "no questions")
	r.load("Questions\nWhich flour?\n\"How hot, and\nhow long?\"\nFail?\n")
	r.idle()
	if got := r.column("question"); got != "Which flour?|How hot, and\nhow long?|Fail?" {
		t.Fatalf("questions %q", got)
	}
	if got := r.column("answer"); got != "To Which flour?|To How hot, and\nhow long?|" {
		t.Errorf("answers %q", got)
	}
	rows := r.rows()
	if rows[2].r["state"] != "No answer: The model is away" || rows[0].r["parts"] != "1 of 2 questions are not answered\nAnswered: Which?\nNot answered: Who?" || rows[0].r["run"] != "Answer again" {
		t.Errorf("rows %v", rows)
	}
	if got := r.last(); got["split"] != true || fmt.Sprint(got["allowed_repos"]) != "[wiki-repo]" {
		t.Errorf("asked %v", got)
	}
	src := rows[0].r["sources"].([]any)
	if got := fmt.Sprint(src[0].(map[string]any)["label"], src[1].(map[string]any)["label"]); got != "RyeOven" && got != "Rye Oven" {
		t.Errorf("the cited source is first: %s", got)
	}

	// A source is left out of the next answer, and stays to be let in again.
	r.do("edit", `{"row":%q,"source":"oven.md","use":false}`, rows[0].key)
	if got := r.rows()[0].r["state"]; got != "The question or its sources changed since this was written." {
		t.Errorf("state %q", got)
	}
	r.do("ask", `{"row":%q}`, rows[0].key)
	r.idle()
	if got := fmt.Sprint(r.last()["docs"]); got != "[guides/rye]" {
		t.Errorf("asked in %s", got)
	}
	src = r.rows()[0].r["sources"].([]any)
	if last := src[len(src)-1].(map[string]any); last["label"] != "Oven" || last["record"].(map[string]any)["note"] != "left out" {
		t.Errorf("sources %v", src)
	}

	r.do("edit", `{"row":%q,"answer":"Rye, freshly milled."}`, rows[0].key)
	r.do("edit", `{"row":%q,"instructions":"In a word"}`, rows[1].key)
	file := r.do("file", `{}`)
	text := file["text"].(string)
	if file["name"] != "answers.csv" || !strings.Contains(text, "\nWhich flour?,,\"Rye, freshly milled.\",Rye||guides/rye.md||https://wiki.example/#/guides/rye/#rye,") {
		t.Errorf("the file %s", text)
	}

	// Read back, nothing is asked again but what has no answer.
	r.do("remove", `{"all":true}`)
	if len(r.rows()) != 1 {
		t.Error("cleared, there is a row to type in")
	}
	n := len(r.asked)
	r.load(text)
	r.idle()
	if got := r.column("answer"); got != "Rye, freshly milled.|To How hot, and\nhow long?|" || len(r.asked) != n+1 {
		t.Errorf("read back %q, %d asked", got, len(r.asked)-n)
	}
}

func TestSheet_ManyAtOnce(t *testing.T) {
	r := openSheets(t)
	r.hold = make(chan struct{})
	r.load(strings.Repeat("When?\n", 9))
	r.eventually("six are out", func() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.out == sheetAtOnce })
	at := r.do("rows", `{}`)
	if at["progress"] != "Answering 1 of 9…" || at["waiting"] != true || strings.Count(r.column("state"), "Waiting") != 3 {
		t.Errorf("under way: %v", at["progress"])
	}
	key := r.rows()[0].key
	r.do("stop", `{}`)
	r.do("remove", `{"row":%q}`, key)
	r.refused("edit", `{"row":"`+key+`","answer":"x"}`, "This question is gone")
	close(r.hold)
	r.idle()
	if got := r.column("answer"); strings.Count(got, "To When?") != 5 {
		t.Errorf("answers %q", got)
	}
	if len(r.rows()) != 8 || r.most != sheetAtOnce {
		t.Errorf("%d rows, %d at once", len(r.rows()), r.most)
	}
}

func (r *sheetRig) eventually(what string, is func() bool) {
	r.Helper()
	for end := time.Now().Add(10 * time.Second); !is(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			r.Fatal(what)
		}
	}
}

func TestSheet_LateAnswer(t *testing.T) {
	r := openSheets(t)
	r.hold = make(chan struct{})
	key := r.rows()[0].key
	r.do("edit", `{"row":%q,"question":"Old?"}`, key)
	r.do("ask", `{"row":%q}`, key)
	r.eventually("asked", func() bool { r.mu.Lock(); defer r.mu.Unlock(); return len(r.asked) == 1 })
	r.do("edit", `{"row":%q,"question":"New?"}`, key)
	r.do("ask", `{"row":%q}`, key)
	r.eventually("asked again", func() bool { r.mu.Lock(); defer r.mu.Unlock(); return len(r.asked) == 2 })
	close(r.hold)
	r.idle()
	time.Sleep(20 * time.Millisecond)
	if got := r.column("answer"); got != "To New?" {
		t.Errorf("answer %q", got)
	}
}

func TestSheet_TypedAndPasted(t *testing.T) {
	r := openSheets(t)
	key := r.rows()[0].key
	r.refused("ask", `{"row":"`+key+`"}`, "Write a question first")
	r.do("add", `{}`)
	r.do("edit", `{"row":%q,"question":"When?\tnow\nWhere?\there\n"}`, key)
	r.do("add", `{"row":%q}`, key)
	r.idle()
	if got := r.column("answer"); got != "To When?||To Where?|" {
		t.Errorf("answers %q", got)
	}
}

func TestSheet_HowToAnswer(t *testing.T) {
	r := openSheets(t)
	r.load("When?\nWhere?\n")
	r.idle()
	r.refused("how", `{"style":"`+strings.Repeat("x", 33)+`"}`, "too long by 3 bytes")
	r.do("how", `{"style":" In rhyme. ","in":[":unlisted"]}`)
	at := r.do("rows", `{"lang":"en"}`)
	if at["progress"] != "2 answers were written with other instructions." || at["others"] != true || at["own"] != true || at["style"] != "In rhyme." || fmt.Sprint(at["in"]) != "[:unlisted]" {
		t.Errorf("other instructions: %v", at)
	}
	r.do("ask", `{"others":true}`)
	r.idle()
	if r.last()["style"] != "In rhyme." || r.do("rows", `{}`)["others"] != false {
		t.Errorf("asked %v", r.last())
	}
	if got := r.do("how", `{"style":"Be brief."}`); got["style"] != "Be brief." || r.do("rows", `{}`)["own"] != false {
		t.Errorf("the usual instructions: %v", got)
	}
}

func TestSheet_WhoMay(t *testing.T) {
	r := openSheets(t)
	r.load("When?\n")
	if got, err := r.call(callerCtx(context.Background()), "rows", `{}`); err != nil || got["may"] != false || !strings.Contains(fmt.Sprint(got["progress"]), "sign in") {
		t.Errorf("nobody has a list: %v, %v", got, err)
	}
	if got, err := r.call(baker("ben"), "rows", `{}`); err != nil || strings.Contains(fmt.Sprint(got), "When?") {
		t.Errorf("another's sheet: %v, %v", got, err)
	}
	can := func(may bool) { r.mu.Lock(); defer r.mu.Unlock(); r.may = may }
	can(false)
	got, err := r.call(baker("cam"), "rows", `{}`)
	if err != nil || got["may"] != false || got["progress"] != noAnswers || len(got["rows"].([]any)) != 0 {
		t.Errorf("without a model: %v, %v", got, err)
	}
	for name := range r.calls {
		if name == "rows" {
			continue
		}
		if out, err := r.call(baker("cam"), name, `{}`); err == nil || !strings.Contains(err.Error(), noAnswers) {
			t.Errorf("%s: %v, %v", name, out, err)
		}
	}
	can(true)
	r.refused("load", `{"file":{"name":"x.csv","data":"?"}}`, "did not arrive whole")
	r.refused("load", `{"file":{"name":"x.xlsx","data":"UEsDBAA="}}`, "x.xlsx could not be read: it is not text in UTF-8")
	r.refused("load", `{"file":{"name":"x.csv","data":""}}`, "There are no questions in x.csv")
	r.refused("load", `{"file":{"name":"x.csv","data":"`+base64.StdEncoding.EncodeToString([]byte(strings.Repeat("When?\n", sheetMost+1)))+`"}}`, "at most 1000 questions")
	r.refused("load", `{"file":{"name":"x.csv","data":"`+strings.Repeat("A", 7<<20)+`"}}`, "larger than 5 MB")
}

// A long list is shown in parts, and the last says that nothing follows, so that a question
// added at the end is seen.
func TestSheetInParts(t *testing.T) {
	r := openSheets(t)
	who := baker("dee")
	file := base64.StdEncoding.EncodeToString([]byte("Question,Answer\nOne?,1\nTwo?,2\nThree?,3\n"))
	if _, err := r.call(who, "load", `{"file":{"name":"x.csv","data":"`+file+`"}}`); err != nil {
		t.Fatal(err)
	}
	for limit, whole := range map[string]bool{"2": false, "3": true, "20": true} {
		got, err := r.call(who, "rows", `{"offset":0,"limit":`+limit+`}`)
		if err != nil || got["whole"] != whole || got["total"] != 3.0 {
			t.Errorf("the first %s: whole %v of %v, %v", limit, got["whole"], got["total"], err)
		}
	}
}

// Asking the same row again and again does not have more questions with the model than one
// person may have: a call that nobody waits for any more counts until it is over.
func TestSheet_AskedAgainAndAgain(t *testing.T) {
	r := openSheets(t)
	r.hold = make(chan struct{})
	key := r.rows()[0].key
	r.do("edit", `{"row":%q,"question":"When?"}`, key)
	sh := r.s.sheets.all["u-ana"]
	for range 40 {
		r.do("ask", `{"row":%q}`, key)
		sh.mu.Lock()
		if sh.out > sheetAtOnce {
			t.Errorf("%d are out", sh.out)
		}
		sh.mu.Unlock()
	}
	close(r.hold)
	r.idle()
	r.eventually("the other calls end", func() bool { sh.mu.Lock(); defer sh.mu.Unlock(); return sh.out == 0 })
	if got := r.column("answer"); got != "To When?" || r.most != sheetAtOnce {
		t.Errorf("answer %q, %d at once", got, r.most)
	}
	if got := r.do("rows", `{}`)["progress"]; got != "" {
		t.Errorf("progress %q", got)
	}
}

func TestSheet_WhyNoAnswer(t *testing.T) {
	r := openSheets(t)
	r.load("Broken?\nOften?\n")
	r.idle()
	if got := r.column("state"); got != "No answer: The search did not answer. Ask again in a moment.|No answer: The server had too much to do for you. Ask again in a moment." {
		t.Errorf("said %q", got)
	}
	if got := notAnswered(fmt.Errorf("wiki: search: %w", context.DeadlineExceeded)); got != "The model took too long." {
		t.Errorf("too slow: %q", got)
	}
}

// The token that a question is asked with is good for an hour. What did not have its turn
// by then says so, and is not sent to be refused.
func TestSheet_TooLate(t *testing.T) {
	r := openSheets(t)
	r.hold = make(chan struct{})
	r.load(strings.Repeat("When?\n", 8))
	sh := r.s.sheets.all["u-ana"]
	sh.mu.Lock()
	for _, l := range sh.lines {
		l.since = l.since.Add(-sheetTurn)
	}
	sh.mu.Unlock()
	close(r.hold)
	r.idle()
	if got := r.column("state"); strings.Count(got, tooLate) != 2 || len(r.asked) != sheetAtOnce {
		t.Errorf("%d asked, said %q", len(r.asked), got)
	}
}

// A key of the same person that may not have answers written does not get the list that
// they opened a moment ago.
func TestSheet_RightsAreAskedEachTime(t *testing.T) {
	r := openSheets(t)
	r.load("When?\n")
	r.idle()
	r.mu.Lock()
	r.may = false
	r.mu.Unlock()
	if got := r.do("rows", `{}`); got["may"] != false || strings.Contains(fmt.Sprint(got), "When?") {
		t.Errorf("the list: %v", got)
	}
	for name := range r.calls {
		if name != "rows" {
			r.refused(name, `{}`, noAnswers)
		}
	}
}

func TestSheet_HowMuch(t *testing.T) {
	r := openSheets(t)
	key := r.rows()[0].key
	big := strings.Repeat("x", sheetBytes/2+1)
	r.do("edit", `{"row":%q,"answer":%q}`, key, big)
	r.refused("edit", `{"row":"`+key+`","instructions":"`+big+`"}`, "at most 4 MB of text")
	r.do("edit", `{"row":%q,"answer":%q}`, key, big[1:]) // what is there may be changed
	r.refused("how", `{"in":["`+big+`"]}`, "at most 4 MB of text")
	r.refused("how", `{"in":[`+strings.Repeat(`"",`, sheetMost)+`""]}`, "more than 1000 guides")
	r.do("remove", `{"all":true}`)
	r.load("Question,Answer\n" + strings.Repeat("When?,Now.\n", sheetMost))
	r.refused("add", `{}`, "at most 1000 questions")
}

// A long list that was saved can be loaded again, and nothing of it is asked again.
func TestSheet_FullAndBack(t *testing.T) {
	r := openSheets(t)
	rows := make([]sheet.Row, sheetMost)
	for i := range rows {
		rows[i] = sheet.Row{Question: strings.Repeat("When is it hot? ", 10), Answer: strings.Repeat("In summer. ", 90), Asked: &sheet.Asked{Style: strings.Repeat("In rhyme. ", 40)}}
		for n := range 6 {
			rows[i].Sources = append(rows[i].Sources, sheet.Source{Title: fmt.Sprint("The page of the oven, part ", n), Path: fmt.Sprintf("kitchen/tools/the-page-of-the-oven-%d.md", n), Cited: n < 2})
		}
	}
	r.load(string(sheet.Write(rows, func(s sheet.Source) string { return "https://wiki.example/#/" + s.Path })))
	saved := r.do("file", `{}`)["text"].(string)
	if len(saved) < 2<<20 {
		t.Errorf("a long list has only %d bytes", len(saved))
	}
	r.do("remove", `{"all":true}`)
	r.load(saved)
	if again := r.do("file", `{}`)["text"]; again != saved || len(r.asked) != 0 {
		t.Errorf("read back it differs, or was asked: %d", len(r.asked))
	}
}

func TestSheets_Room(t *testing.T) {
	var a sheets
	now := time.Now()
	mine := a.of("ana", now)
	key := mine.lines[0].id
	if a.of("ana", now.Add(sheetKept)) != mine {
		t.Error("a list is gone on the day it was used")
	}
	now = now.Add(sheetKept)
	fresh := a.of("ana", now.Add(sheetKept+time.Minute))
	if fresh == mine || fresh.lines[0].id <= key {
		t.Errorf("a day after its last use there is a new list, whose rows are others: %d after %d", fresh.lines[0].id, key)
	}
	a = sheets{}
	for i := range sheetsMost {
		if a.of(fmt.Sprint(i), now.Add(time.Duration(i)*time.Second)) == nil {
			t.Fatalf("no room for list %d", i)
		}
	}
	if a.of("one more", now.Add(sheetIdle-time.Second)) != nil {
		t.Error("a list that is in use made room")
	}
	if a.of("one more", now.Add(sheetIdle)) == nil || len(a.all) != sheetsMost || a.all["0"] != nil || a.all["1"] == nil {
		t.Error("the list that nobody used for the longest time makes room")
	}
}

// A list that is busy keeps nobody from another.
func TestSheets_OneIsBusy(t *testing.T) {
	r := openSheets(t)
	r.rows()
	ana := r.s.sheets.all["u-ana"]
	ana.mu.Lock()
	theirs := make(chan struct{})
	go func() {
		defer close(theirs)
		_, _ = r.call(baker("ana"), "rows", `{}`)
	}()
	time.Sleep(50 * time.Millisecond) // ana's request waits for ana's list
	other := make(chan error, 1)
	go func() {
		_, err := r.call(baker("ben"), "rows", `{}`)
		other <- err
	}()
	select {
	case err := <-other:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(5 * time.Second):
		t.Error("ben waits for ana's list")
	}
	ana.mu.Unlock()
	<-theirs
}

// People use their lists, and one person several windows, at the same time.
func TestSheet_AtTheSameTime(t *testing.T) {
	r := openSheets(t)
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			who := baker(fmt.Sprint(i % 3))
			file := base64.StdEncoding.EncodeToString([]byte("When?\nWhere?\n"))
			for _, c := range [][2]string{{"load", `{"file":{"data":"` + file + `"}}`}, {"add", `{}`}, {"rows", `{"lang":"en"}`}, {"how", `{"style":"In rhyme."}`}, {"file", `{}`}, {"ask", `{"others":true}`}, {"stop", `{}`}, {"rows", `{}`}} {
				if _, err := r.call(who, c[0], c[1]); err != nil {
					t.Errorf("%s: %v", c[0], err)
				}
			}
		})
	}
	wg.Wait()
	for i := range 3 {
		r.eventually("all is answered", func() bool {
			got, err := r.call(baker(fmt.Sprint(i)), "rows", `{}`)
			return err == nil && got["again"] == nil
		})
	}
}
