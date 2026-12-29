//go:build e2e

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// useTool calls a tool at /mcp, as a person's agent does, and decodes what it says into
// out: a *string gets the text as it is.
func (p *person) useTool(name string, args, out any) error {
	var got struct {
		Error  *struct{ Message string }
		Result struct {
			IsError bool
			Content []struct{ Text string }
		}
	}
	if err := p.post("/mcp", obj{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": obj{"name": name, "arguments": args}}, nil, &got); err != nil {
		return err
	}
	if got.Error != nil {
		return errors.New(got.Error.Message)
	}
	if len(got.Result.Content) != 1 || got.Result.IsError {
		return fmt.Errorf("%s: %+v", name, got.Result.Content)
	}
	if text, ok := out.(*string); ok {
		*text = got.Result.Content[0].Text
		return nil
	}
	return json.Unmarshal([]byte(got.Result.Content[0].Text), out)
}

// tools are the wiki's tools that p's agent is offered.
func (p *person) tools(t *testing.T) []string {
	t.Helper()
	var got struct {
		Result struct{ Tools []struct{ Name string } }
	}
	if err := p.post("/mcp", obj{"jsonrpc": "2.0", "id": 1, "method": "tools/list"}, nil, &got); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, tool := range got.Result.Tools {
		if strings.HasPrefix(tool.Name, "wiki_") {
			out = append(out, tool.Name)
		}
	}
	return out
}

// toolModel answers what the wiki's tools ask a model.
func toolModel(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Messages []struct{ Content any } }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) == 0 {
			http.Error(w, "no", http.StatusNotFound)
			return
		}
		prompt := fmt.Sprint(req.Messages[len(req.Messages)-1].Content)
		answer := `{"path":"guides/watch.md","anchorText":"Keep the light.","insertion":"Ring the bell at six.","rationale":"It is about the watch.","claims":[{"text":"The bell rings at six.","kind":"process","sourceQuote":"Ring the bell at six."}]}`
		if strings.Contains(prompt, "=== TEXT TO CHECK ===") {
			answer = `{"compliant":true,"summary":"Fine."}`
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, choice := range []obj{{"index": 0, "delta": obj{"content": answer}}, {"index": 0, "delta": obj{}, "finish_reason": "stop"}} {
			raw, _ := json.Marshal(obj{"choices": []obj{choice}})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestWikiE2ETools is the wiki for agents: every tool once through /mcp, as somebody who
// may use it.
func TestWikiE2ETools(t *testing.T) {
	e := newE2EEnv(t)
	pages := harbour()
	pages["policies/words.md"] = mdPage("title: Words", strings.Repeat("Say berth and never parking place. ", 10))
	o := operate(t, e.newInstall(t, pages))
	o.newGroup("Harbour")
	o.enable()
	w := newWorld(t, o)
	o.configure("wiki", "WIKI_RULES_PAGE = policies/words.md")
	if err := w.addChatWith(w.eli, toolModel(t)); err != nil {
		t.Fatal(err)
	}
	w.answers(t, w.rita)
	refs := w.refs()
	use := func(t *testing.T, name string, args obj, out any) {
		t.Helper()
		if err := w.eli.useTool(name, args, out); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}

	o.run(t, "who is offered what", func(t *testing.T) {
		reader := []string{"wiki_find_pages", "wiki_get_draft", "wiki_get_history", "wiki_get_page", "wiki_grep", "wiki_list_drafts", "wiki_search"}
		editor := append(slices.Clone(reader), "wiki_apply_addition", "wiki_apply_additions", "wiki_check_coverage", "wiki_check_text", "wiki_extract_additions", "wiki_plan_addition", "wiki_save_page")
		slices.Sort(editor)
		for p, want := range map[*person][]string{w.rita: reader, w.eli: editor, w.olga: nil} {
			got := p.tools(t)
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Errorf("%s has %q, want %q", p.email, got, want)
			}
		}
		if err := w.rita.useTool("wiki_save_page", obj{"path": "x.md", "content": "x", "message": "x"}, new(string)); err == nil || !strings.Contains(err.Error(), "not authorized") {
			t.Errorf("a reader saves: %v", err)
		}
	})

	o.run(t, "read", func(t *testing.T) {
		var page struct{ Path, Source string }
		use(t, "wiki_get_page", obj{"slug": "/guides/setup/", "source": true}, &page)
		if page.Path != "guides/setup.md" || page.Source != pages["guides/setup.md"] {
			t.Errorf("page: %+v", page)
		}
		var found struct {
			Hits []struct {
				Path string
				Line int
			}
		}
		use(t, "wiki_grep", obj{"query": "smoking"}, &found)
		if len(found.Hits) != 1 || found.Hits[0].Path != "old.md" || found.Hits[0].Line != 4 {
			t.Errorf("grep: %+v", found)
		}
		var history json.RawMessage
		use(t, "wiki_get_history", obj{"path": "old.md"}, &history)
		if !strings.Contains(string(history), "+No smoking.") {
			t.Errorf("history: %s", history)
		}
		var checked struct {
			Compliant bool
			Rules     string
		}
		use(t, "wiki_check_text", obj{"text": "Your berth is ready."}, &checked)
		if !checked.Compliant || checked.Rules != "/policies/words" {
			t.Errorf("text: %+v", checked)
		}
		if err := w.eli.useTool("wiki_check_coverage", obj{"question": "x", "answer": "y"}, new(string)); err == nil || !strings.Contains(err.Error(), "WIKI_SEARCH_REPO_ID") {
			t.Errorf("coverage without a search: %v", err)
		}
	})

	o.run(t, "write", func(t *testing.T) {
		var saved struct {
			Draft            string
			ValidationErrors []struct{ Path, Rule string } `json:"validation_errors"`
		}
		use(t, "wiki_save_page", obj{"path": "guides/bell.md", "content": mdPage("title: Bell", "See [Rope](/guides/rope/)."), "message": "Add the bell"}, &saved)
		if saved.Draft == "" || len(saved.ValidationErrors) != 1 || saved.ValidationErrors[0].Path != "guides/bell.md" {
			t.Fatalf("saved: %+v", saved)
		}
		use(t, "wiki_save_page", obj{"path": "guides/rope.md", "content": mdPage("title: Rope", "Coil it."), "message": "Add the rope", "draft": saved.Draft}, &saved)
		if len(saved.ValidationErrors) != 0 {
			t.Errorf("saved the other: %+v", saved)
		}
		var drafts struct {
			Drafts []struct {
				Draft string
				Pages []string
			}
		}
		use(t, "wiki_list_drafts", obj{"mine": true}, &drafts)
		if len(drafts.Drafts) != 1 || len(drafts.Drafts[0].Pages) != 2 {
			t.Errorf("drafts: %+v", drafts)
		}
		var draft struct {
			Changes []struct{ Path, Status string }
		}
		use(t, "wiki_get_draft", obj{"draft": saved.Draft}, &draft)
		if len(draft.Changes) != 2 {
			t.Errorf("draft: %+v", draft)
		}
	})

	o.run(t, "add a fact", func(t *testing.T) {
		var claims struct{ Claims []struct{ Text string } }
		use(t, "wiki_extract_additions", obj{"text": "Ring the bell at six."}, &claims)
		if len(claims.Claims) != 1 {
			t.Errorf("claims: %+v", claims)
		}
		plan := obj{}
		use(t, "wiki_plan_addition", obj{"text": "Ring the bell at six.", "path": "guides/watch.md"}, &plan)
		if plan["path"] != "guides/watch.md" || plan["anchor_text"] != "Keep the light." {
			t.Fatalf("plan: %+v", plan)
		}
		request := obj{}
		for _, key := range []string{"path", "operation", "anchor_text", "insertion", "rationale", "text", "duplicates"} {
			if v, ok := plan[key]; ok {
				request[key] = v
			}
		}
		var added struct{ Draft, Status string }
		use(t, "wiki_apply_addition", request, &added)
		if rev := w.review(t, w.eli, added.Draft, "guides/watch.md"); added.Status != "suggested" || rev.ids() == "" {
			t.Errorf("added: %+v, %+v", added, rev)
		}
		use(t, "wiki_apply_additions", obj{"draft_name": "Two", "additions": []obj{request, {"path": "old.md", "anchor_text": "No smoking.", "insertion": "No fires."}}}, &added)
		if got := w.publish(t, w.pat, added.Draft); got.Status != "unresolved" || len(got.Suggestions) != 2 {
			t.Errorf("publish a draft of suggestions: %+v", got)
		}
		// Eli may use the model; Emma, an editor too, may not.
		if err := w.emma.useTool("wiki_plan_addition", obj{"text": "x", "path": "old.md"}, new(string)); err == nil || !strings.Contains(err.Error(), "NOT_ALLOWED") {
			t.Errorf("somebody without chat_user: %v", err)
		}
	})
	if got := w.git(w.origin, "rev-parse", "main"); !strings.Contains(refs, got) {
		t.Error("a tool published something")
	}
}
