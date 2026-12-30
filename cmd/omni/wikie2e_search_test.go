//go:build e2e

package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// searchModels stands in for the two models behind the search plugin. As an embedder it
// gives each text the vector of its words, so that texts with words in common are near
// each other. As a language model it takes a question apart at its question marks, and
// answers each part with the first passage that was found for it, or, when the part has
// the word "nobody", says that the passages do not say.
func searchModels(t *testing.T) *httptest.Server {
	word := regexp.MustCompile(`\pL+`)
	quoted := regexp.MustCompile(`(?m)^Question: (".*")$`)
	part := regexp.MustCompile(`(?m)^(\d)\. (.*)\n   \(passages found for it: (\d+)`)
	reply := func(system, user string) any {
		if m := quoted.FindStringSubmatch(user); m != nil {
			question, _ := strconv.Unquote(m[1])
			var parts []string
			for _, p := range strings.SplitAfter(question, "?") {
				if p = strings.TrimSpace(p); p != "" {
					parts = append(parts, p)
				}
			}
			return obj{"parts": parts}
		}
		var parts []obj
		for _, m := range part.FindAllStringSubmatch(user, -1) {
			n, _ := strconv.Atoi(m[1])
			passage, _ := strconv.Atoi(m[3])
			if strings.Contains(m[2], "nobody") {
				parts = append(parts, obj{"n": n, "status": "missing"})
				continue
			}
			_, text, _ := strings.Cut(user, "\n["+m[3]+"] ")
			_, text, _ = strings.Cut(text, "\n")
			text, _, _ = strings.Cut(text, "\n\n")
			parts = append(parts, obj{"n": n, "status": "answered", "text": strings.TrimSpace(text), "sources": []int{passage}})
		}
		return obj{"parts": parts}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/embeddings", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Input []string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		data := []obj{}
		for i, text := range req.Input {
			vec := make([]float32, 768)
			vec[0] = 0.01 // a text without words has a direction too
			for _, w := range word.FindAllString(strings.ToLower(text), -1) {
				h := fnv.New32a()
				_, _ = h.Write([]byte(w))
				vec[1+h.Sum32()%767]++
			}
			data = append(data, obj{"index": i, "embedding": vec})
		}
		_ = json.NewEncoder(w).Encode(obj{"data": data})
	})
	mux.HandleFunc("POST /chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Messages []struct{ Content string } }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 {
			http.Error(w, "two messages, please", http.StatusBadRequest)
			return
		}
		raw, _ := json.Marshal(reply(req.Messages[0].Content, req.Messages[1].Content))
		_ = json.NewEncoder(w).Encode(obj{"choices": []obj{{"message": obj{"role": "assistant", "content": string(raw)}}}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// addSearch installs the search plugin on the running server, with searchModels behind
// it, has the wiki put its pages in it, and lets p use it.
func (w *world) addSearch(p *person) error {
	w.t.Helper()
	build := exec.Command("go", "build", "-o", filepath.Join(w.e2eEnv.dir, "build", "search"), ".")
	build.Dir = filepath.Join(w.repo, "plugins", "search")
	if out, err := build.CombinedOutput(); err != nil {
		return fmt.Errorf("build plugins/search: %w\n%s", err, out)
	}
	db := w.db + "_search"
	w.note("db", db)
	if err := adminExec(w.dsn, `CREATE DATABASE `+pgx.Identifier{db}.Sanitize()); err != nil {
		return err
	}
	at, err := pgx.ParseConfig(w.dsn)
	if err != nil {
		return err
	}
	models := searchModels(w.t).URL
	copyFile(w.t, filepath.Join(w.repo, "configs", "search-plugin.ini"), filepath.Join(w.dir, "configs", "search-plugin.ini"), 0o600)
	copyFile(w.t, filepath.Join(w.repo, "packaging", "plugins.d", "search.json"), filepath.Join(w.dir, "plugins.d", "search.json"), 0o600)
	writeFiles(w.t, filepath.Join(w.dir, "configs"), map[string]string{"search-plugin.local.ini": "OMNI_ENDPOINT = " + w.base + "/query\n" +
		fmt.Sprintf("SEARCH_DATABASE_URL = postgres://%s:%s@%s:%d/%s?sslmode=disable\n", at.User, at.Password, at.Host, at.Port, db) +
		"EMBED_MODEL_DIR =\nEMBED_ENDPOINT = " + models + "\nLLM_ENDPOINT = " + models + "\nLLM_MODEL = scripted\n"})
	w.installPlugin("search")
	// omni reads its plugins.d as it starts.
	w.stop("omni", syscall.SIGTERM)
	w.startServer()
	w.answers(w.t, w.rita)
	w.start("search")
	w.eventually("the search plugin asks for what it needs", 60*time.Second, func() error {
		if id, _ := w.request(w.op, "search"); id == "" {
			return errors.New("not yet")
		}
		return nil
	})
	w.approveRequest(w.op, "search")
	if err := w.op.post("/plugins/enable", obj{"id": w.plugin(w.op, "search").ID, "group_id": w.group}, nil, nil); err != nil {
		return err
	}
	var out struct{ GroupRoles []struct{ ID string } }
	w.graph(`query($g: UUID!) { groupRoles(filter: {groupId: {_eq: $g}, name: {_eq: "search_user"}}) { id } }`, obj{"g": w.group}, &out)
	if len(out.GroupRoles) != 1 {
		return fmt.Errorf("search_user of the group: %+v", out.GroupRoles)
	}
	if err := w.op.post("/access/add-people", obj{"group_id": w.group, "role_id": out.GroupRoles[0].ID, "entries": []string{p.email}}, nil, nil); err != nil {
		return err
	}
	conf := filepath.Join(w.dir, "configs", "wiki-plugin.local.ini")
	raw, err := os.ReadFile(conf)
	if err != nil {
		return err
	}
	if err := os.WriteFile(conf, []byte(strings.Replace(string(raw), "WIKI_SEARCH_REPO_ID = -", "WIKI_SEARCH_REPO_ID = wiki", 1)), 0o600); err != nil {
		return err
	}
	w.stop("wiki", syscall.SIGTERM)
	if _, err := w.launch("wiki"); err != nil {
		return err
	}
	w.answers(w.t, w.rita)
	// The pages go to the index, and then their vectors.
	for end := time.Now().Add(2 * time.Minute); ; time.Sleep(500 * time.Millisecond) {
		var got e2eFound
		err = p.call("wiki.search.query", obj{"mode": "smart", "query": "light"}, &got)
		if err == nil && len(got.Hits) > 0 {
			return nil
		}
		if time.Now().After(end) {
			return fmt.Errorf("nothing is found by meaning: %w", errors.Join(err, fmt.Errorf("%+v", got)))
		}
	}
}

type e2eFound struct {
	Hits []struct {
		Path, Title string
		Sections    []struct{ Title, Excerpt string }
	}
}

type e2eAnswer struct {
	Confidence, Text string
	Parts            []struct {
		Question string
		Answered bool
	}
	Sources []struct {
		Path  string
		Cited bool
	}
}

// testSearch goes from a person's question through the wiki's handlers, the search
// plugin and its index to an answer, and to what is kept of it.
func (w *world) testSearch(t *testing.T) {
	var may struct{ Smart, Answers bool }
	if err := w.eli.call("wiki.search.options", obj{}, &may); err != nil || may.Smart || may.Answers {
		t.Errorf("without a search plugin: %+v, %v", may, err)
	}
	var got e2eFound
	if err := w.rita.call("wiki.search.query", obj{"mode": "word", "query": "light"}, &got); err != nil || len(got.Hits) != 1 || got.Hits[0].Path != "guides/watch.md" {
		t.Errorf("by word: %+v, %v", got, err)
	}
	if err := w.addSearch(w.eli); err != nil {
		t.Fatal(err)
	}
	if err := w.eli.call("wiki.search.options", obj{}, &may); err != nil || !may.Smart || !may.Answers {
		t.Errorf("somebody with search_user may %+v, %v", may, err)
	}
	if err := w.rita.call("wiki.search.options", obj{}, &may); err != nil || may.Smart || may.Answers {
		t.Errorf("somebody without it may %+v, %v", may, err)
	}
	refused(t, w.rita, "wiki.search.query", obj{"mode": "smart", "query": "light"}, "502 HANDLER_ERROR") // the wiki passes the search plugin's refusal on

	if err := w.eli.call("wiki.search.query", obj{"mode": "smart", "query": "Who should keep the light?"}, &got); err != nil || len(got.Hits) == 0 || got.Hits[0].Path != "guides/watch.md" {
		t.Errorf("by meaning: %+v, %v", got, err)
	}
	var a e2eAnswer
	if err := w.eli.call("wiki.search.answer", obj{"question": "Who should keep the light? What does nobody know?", "split": true}, &a); err != nil {
		t.Fatal(err)
	}
	if a.Confidence != "partial" || !strings.Contains(strings.ToLower(a.Text), "light") || len(a.Parts) != 2 || !a.Parts[0].Answered || a.Parts[1].Answered {
		t.Errorf("answer: %+v", a)
	}
	if len(a.Sources) == 0 || a.Sources[0].Path != "guides/watch.md" || !a.Sources[0].Cited {
		t.Errorf("sources: %+v", a.Sources)
	}
	a = e2eAnswer{}
	if err := w.eli.call("wiki.search.answer", obj{"question": "Who should keep the light?", "exclude": []string{"guides/watch.md"}}, &a); err != nil {
		t.Fatal(err)
	}
	for _, s := range a.Sources {
		if s.Path == "guides/watch.md" {
			t.Error("a page that was left out is a source")
		}
	}

	w.testSearchMap(t)
	w.testSearchPages(t)
	w.testSheet(t)

	if err := w.rita.call("wiki.search.feedback", obj{"query": "light", "comment": "Which lamp?"}, nil); err != nil {
		t.Fatal(err)
	}
	var kept struct {
		WikiSearchFeedback []struct{ Kind, Query, Comment, Email string }
	}
	w.graph(`{ wikiSearchFeedback { kind query comment email } }`, nil, &kept)
	if len(kept.WikiSearchFeedback) != 1 || kept.WikiSearchFeedback[0].Comment != "Which lamp?" || kept.WikiSearchFeedback[0].Email != w.rita.email {
		t.Errorf("kept %+v", kept)
	}
	if got := rowsOf(t, w.op, "wiki.search.reports", obj{}); got.Total != 1 || got.Rows[0].Label != "light" || got.Rows[0].Record["more"] != "Which lamp?" {
		t.Errorf("the reports, for the operator: %+v", got)
	}
	if err := w.pat.call("wiki.search.reports", obj{}, nil); err == nil {
		t.Error("a publisher reads who asked what, with no right on the table")
	}
}

// testSearchMap has the search plugin place the wiki's passages by meaning, and reads
// them back. An operator builds the map; search_user is not granted it.
func (w *world) testSearchMap(t *testing.T) {
	scope := obj{"repos": []string{"wiki"}}
	if err := w.eli.call("search.map.build", scope, nil); err == nil {
		t.Error("somebody with search_user builds a map")
	}
	if got := rowsOf(t, w.op, "search.map.status", obj{"repos": []string{"wiki"}, "rows": true}); !got.None {
		t.Errorf("before there is a map: %+v", got)
	}
	if err := w.op.call("search.map.build", scope, nil); err != nil {
		t.Fatal(err)
	}
	var st struct {
		Built, Building bool
		Chunks, Corpus  int
		Error           string
	}
	w.eventually("the map is built", time.Minute, func() error {
		if err := w.op.call("search.map.status", scope, &st); err != nil {
			return err
		}
		if !st.Built || st.Building {
			return fmt.Errorf("%+v", st)
		}
		return nil
	})
	var got struct {
		Total  int
		Points []struct {
			Path    string
			X, Y, Z float64
		}
	}
	if err := w.op.call("search.map.points", scope, &got); err != nil {
		t.Fatal(err)
	}
	places := map[[3]float64]bool{}
	for _, p := range got.Points {
		places[[3]float64{p.X, p.Y, p.Z}] = true
	}
	if st.Chunks == 0 || st.Chunks != st.Corpus || got.Total != st.Chunks || len(got.Points) != got.Total || len(places) < 2 {
		t.Errorf("%+v, %d points of %d in %d places", st, len(got.Points), got.Total, len(places))
	}
	var at struct{ Radius float64 }
	if err := w.op.call("search.map.place", obj{"repos": []string{"wiki"}, "text": "Who should keep the light?"}, &at); err != nil || at.Radius < 0 {
		t.Errorf("a text on the map: %+v, %v", at, err)
	}
	if got := rowsOf(t, w.op, "search.map.points", obj{"repos": []string{"wiki"}, "rows": true}); len(got.Rows) == 0 {
		t.Errorf("the points as rows: %+v", got)
	}
}

// testSearchPages proves the cards for whoever looks after the index: they are not there
// for somebody who only searches.
func (w *world) testSearchPages(t *testing.T) {
	for _, body := range []obj{{"repos": true}, {"rows": true, "repo_id": "wiki"}} {
		if err := w.eli.call("search.overlap", body, nil); err == nil {
			t.Errorf("somebody with search_user is answered %v", body)
		}
	}
	if err := w.eli.call("search.embed.status", obj{"rows": true}, nil); err == nil {
		t.Error("somebody with search_user sees how the index stands")
	}
	if got := rowsOf(t, w.op, "search.overlap", obj{"repos": true}); got.Total != 1 || got.Rows[0].Key != "wiki" {
		t.Errorf("what can be compared: %+v", got)
	}
	if got := rowsOf(t, w.op, "search.overlap", obj{"rows": true, "repo_id": "wiki"}); got.Says == "" {
		t.Errorf("what is said twice: %+v", got)
	}
	if got := rowsOf(t, w.op, "search.embed.status", obj{"rows": true}); !got.Read || got.Says == "" {
		t.Errorf("how the index stands: %+v", got)
	}
}

// testSheet has a file of questions answered from the pages and takes the file with the
// answers. A list is its person's own, and needs the right to have answers written.
func (w *world) testSheet(t *testing.T) {
	type sheetRows struct {
		May, List    bool
		Progress     string
		Total, Again int
		Rows         []struct {
			Record struct{ Question, Answer, State, Parts string }
		}
	}
	rows := func(p *person, handler string) (got sheetRows) {
		p.must(t, handler, obj{"rows": true, "limit": 20}, &got)
		return got
	}
	file := func(text string) obj {
		return obj{"file": obj{"name": "questions.csv", "data": base64.StdEncoding.EncodeToString([]byte(text))}}
	}
	if got := rows(w.rita, "wiki.sheet.rows"); got.May || got.Progress == "" || len(got.Rows) != 0 || rows(w.rita, "wiki.search.options").List {
		t.Errorf("somebody without search_user is offered a list: %+v", got)
	}
	refused(t, w.rita, "wiki.sheet.load", file("Who?\n"), "502 NOT_ALLOWED")
	if !rows(w.eli, "wiki.search.options").List {
		t.Error("somebody with search_user is not offered a list")
	}
	w.eli.must(t, "wiki.sheet.load", file("No.;Question\n1;Who should keep the light?\n2;What does nobody know?\n"), nil)
	var got sheetRows
	w.eventually("the questions are answered", time.Minute, func() error {
		if got = rows(w.eli, "wiki.sheet.rows"); got.Again != 0 {
			return errors.New(got.Progress)
		}
		return nil
	})
	if got.Total != 2 || !strings.Contains(strings.ToLower(got.Rows[0].Record.Answer), "light") || got.Rows[1].Record.State != "The pages do not say." {
		t.Errorf("answered: %+v", got)
	}
	if got := rows(w.op, "wiki.sheet.rows"); !got.May || got.Total != 1 || got.Rows[0].Record.Question != "" {
		t.Errorf("the operator has a list of their own: %+v", got)
	}
	var saved struct{ Name, Text string }
	w.eli.must(t, "wiki.sheet.file", obj{}, &saved)
	if saved.Name != "answers.csv" || !strings.Contains(saved.Text, "||guides/watch.md") || !strings.Contains(saved.Text, "What does nobody know?") {
		t.Errorf("the file: %+v", saved)
	}
	w.eli.must(t, "wiki.sheet.remove", obj{"all": true}, nil)
	w.eli.must(t, "wiki.sheet.load", file(saved.Text), nil)
	if again := rows(w.eli, "wiki.sheet.rows"); again.Total != 2 || again.Rows[0].Record.Answer != got.Rows[0].Record.Answer {
		t.Errorf("read back: %+v", again)
	}
}
