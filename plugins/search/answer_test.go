package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"example.com/omni-plugin-search/internal/dbtest"
	"example.com/omni-plugin-search/internal/llm"
	"example.com/omni/plugin"
)

// scriptedModel is an OpenAI-compatible endpoint that gives the next of replies to each
// question, and keeps what it was asked.
func scriptedModel(t *testing.T, replies ...string) (*llm.Client, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var req struct {
			Messages []struct{ Content string }
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		asked = append(asked, req.Messages[1].Content)
		if len(replies) == 0 {
			http.Error(w, `{"error":{"message":"the script is over"}}`, http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": replies[0]}}}})
		replies = replies[1:]
	}))
	t.Cleanup(srv.Close)
	return llm.New(llm.Config{Endpoint: srv.URL, Model: "scripted"}), &asked
}

// embedAll gives every chunk the vector the test's embedder gives every question, as the
// embedding queue would, so that all of them are found by meaning.
func embedAll(t *testing.T, s *server) {
	t.Helper()
	vec := dbtest.Literal(dbtest.ClusteredVectors(7, 4, 1)[0])
	if _, err := s.db.Pool().Exec(t.Context(), `UPDATE search_chunks SET embedding = $1::halfvec, embed_input = NULL`, vec); err != nil {
		t.Fatal(err)
	}
}

type answerReply struct {
	Confidence string
	Text       string
	Sources    []int
	Parts      []struct {
		Question string
		Answered bool
	}
	Passages []answerPassage
}

func TestAnswer(t *testing.T) {
	model, asked := scriptedModel(t,
		`{"parts":["What is a zebracake?","Who eats it?"]}`,
		`{"parts":[{"n":1,"status":"answered","text":"A pastry.","sources":[1]},{"n":2,"status":"not_found"}],"answer":"A pastry."}`)
	s := toolTestServer(t, model)
	seedToolCorpus(t, s)
	embedAll(t, s)
	raw, err := s.answerQuestion(toolTestIdent(), []byte(`{"question":"What is a zebracake, and who eats it?","split":true,"style":"Rhyme."}`))
	if err != nil {
		t.Fatal(err)
	}
	var got answerReply
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Confidence != "partial" || got.Text != "A pastry." || !reflect.DeepEqual(got.Sources, []int{1}) || len(got.Parts) != 2 || got.Parts[1].Answered {
		t.Errorf("answer: %s", raw)
	}
	if len(got.Passages) == 0 || got.Passages[0].Parts == nil {
		t.Fatalf("passages: %+v", got.Passages)
	}
	for _, p := range got.Passages {
		if p.RepoID == "tools-vip" {
			t.Errorf("cites %s, which the caller may not see", p.DocID)
		}
	}
	if len(*asked) != 2 || !strings.Contains((*asked)[1], "Rhyme.") || strings.Contains((*asked)[1], "SecretWidget") {
		t.Errorf("the model was asked %q", *asked)
	}
}

// Without a passage there is nothing to ask a model, and what is left out is not found.
func TestAnswerScope(t *testing.T) {
	model, asked := scriptedModel(t, `{"parts":[{"n":1,"status":"answered","text":"Yes.","sources":[1]}]}`)
	s := toolTestServer(t, model)
	seedToolCorpus(t, s)
	embedAll(t, s)
	raw, err := s.answerQuestion(toolTestIdent(), []byte(`{"question":"zebracake?","docs":[]}`))
	if err != nil || !strings.Contains(string(raw), `"confidence":"none"`) || !strings.Contains(string(raw), `"passages":[]`) || len(*asked) != 0 {
		t.Errorf("in no document: %s, %v, asked %d", raw, err, len(*asked))
	}
	raw, err = s.answerQuestion(toolTestIdent(), []byte(`{"question":"zebracake?","exclude_docs":["orchard/notes.md"]}`))
	if err != nil || strings.Contains(string(raw), "notes.md") || !strings.Contains(string(raw), "widget.go") {
		t.Errorf("without the notes: %s, %v", raw, err)
	}
}

func TestAnswerRefuses(t *testing.T) {
	model, asked := scriptedModel(t)
	s := toolTestServer(t, model)
	seedToolCorpus(t, s)
	for _, c := range []struct{ body, want string }{
		{`{"question":" "}`, "question is required"},
		{`{"question":"` + strings.Repeat("a", 4001) + `"}`, "4000-byte limit"},
		{`{"question":"a","style":"` + strings.Repeat("a", 4001) + `"}`, "style is"},
		{`{"question":"zebracake"}`, "the script is over"},
	} {
		if _, err := s.answerQuestion(toolTestIdent(), []byte(c.body)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%.40s: %v, want %q", c.body, err, c.want)
		}
	}
	before := len(*asked)
	over := plugin.WithQuota(toolTestIdent(), plugin.Quota{MaxAISpendCents: 0})
	if _, err := s.answerQuestion(over, []byte(`{"question":"zebracake"}`)); err == nil || !strings.Contains(err.Error(), "quota") || len(*asked) != before {
		t.Errorf("over the quota: %v, asked %d more", err, len(*asked)-before)
	}
	s.llm = llm.New(llm.Config{})
	if _, err := s.answerQuestion(toolTestIdent(), []byte(`{"question":"zebracake"}`)); err == nil || !strings.Contains(err.Error(), "LLM_ENDPOINT") {
		t.Errorf("without a model: %v", err)
	}
}
