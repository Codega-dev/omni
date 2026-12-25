package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"example.com/omni/plugin"
)

// wikiSearchFake stands in for omni's /plugin/search.query: it records every
// request it receives and answers with a canned search.query response, so a
// test can prove what wiki.search sent and what it did with the answer.
type wikiSearchFake struct {
	t      *testing.T
	mu     sync.Mutex
	reqs   []recordedRequest
	result map[string]any
}

type recordedRequest struct {
	path          string
	authorization string
	body          map[string]any
}

// newWikiSearchFake starts the fake and returns its endpoint, the fake, and
// the callerBearer the server carries in production: the Bearer of a plugin
// client over it.
func newWikiSearchFake(t *testing.T, result map[string]any) (*wikiSearchFake, string, func(ctx context.Context) string) {
	t.Helper()
	f := &wikiSearchFake{t: t, result: result}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		f.mu.Lock()
		f.reqs = append(f.reqs, recordedRequest{
			path:          r.URL.Path,
			authorization: r.Header.Get("Authorization"),
			body:          body,
		})
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(f.result)
	}))
	t.Cleanup(ts.Close)
	client, err := plugin.NewClient(plugin.Credentials{Endpoint: ts.URL + "/query", APIKey: "plugin-key"})
	if err != nil {
		t.Fatal(err)
	}
	return f, ts.URL, client.Bearer
}

// searchServer builds a server with the wiki search client pointed at the
// fake, indexing under repoID.
func searchServer(t *testing.T, bearer func(ctx context.Context) string, repoID string, result map[string]any) (*server, *wikiSearchFake) {
	t.Helper()
	f, endpoint, clientBearer := newWikiSearchFake(t, result)
	if bearer == nil {
		bearer = clientBearer
	}
	s := &server{
		searchClient: newSearchClient(omniClient(t, endpoint, "plugin-key"), repoID),
		callerBearer: bearer,
	}
	return s, f
}

func (f *wikiSearchFake) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs)
}

func (f *wikiSearchFake) only(t *testing.T) recordedRequest {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.reqs) != 1 {
		t.Fatalf("requests = %d, want exactly 1", len(f.reqs))
	}
	return f.reqs[0]
}

// callerCtx is a relayed request's context: the caller token omni minted for
// the person, exactly as the SDK attaches it before dispatch.
func callerCtx(ctx context.Context) context.Context {
	return plugin.WithCallerToken(ctx, "caller-tok")
}

// TestWikiSearchRunsAsCallerOnWikiRepo proves the search rides the caller's
// delegated token, scoped to the wiki repository, with GLFM sources asked for.
func TestWikiSearchRunsAsCallerOnWikiRepo(t *testing.T) {
	s, f := searchServer(t, nil, "wiki-repo", map[string]any{
		"results":      []any{},
		"results_glfm": "",
	})
	out, err := s.searchTool(callerCtx(context.Background()), []byte(`{"query":"install"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = out
	req := f.only(t)
	if req.path != "/plugin/search.query" {
		t.Errorf("path = %s, want /plugin/search.query", req.path)
	}
	if req.authorization != "Bearer caller-tok" {
		t.Errorf("Authorization = %q, want %q", req.authorization, "Bearer caller-tok")
	}
	repos, _ := req.body["allowed_repos"].([]any)
	if len(repos) != 1 || repos[0] != "wiki-repo" {
		t.Errorf("allowed_repos = %v, want [wiki-repo]", req.body["allowed_repos"])
	}
	include, _ := req.body["include"].(map[string]any)
	if include == nil || include["glfm"] != true {
		t.Errorf("include.glfm = %v, want true", req.body["include"])
	}
	if include["results"] != true {
		t.Errorf("include.results = %v, want true", include["results"])
	}
	if include["content"] != "excerpt" {
		t.Errorf("include.content = %v, want excerpt", include["content"])
	}
}

// TestWikiSearchEndsWithSourcesVerbatim proves the tool text ends with the
// search plugin's results_glfm byte for byte, and that every hit carries its
// page link.
func TestWikiSearchEndsWithSourcesVerbatim(t *testing.T) {
	const sources = "## Sources\n\n1. [setup/install.md](https://omni.test/wiki/setup/install)\n2. [guides/x.md](https://omni.test/wiki/guides/x)\n"
	s, f := searchServer(t, nil, "wiki-repo", map[string]any{
		"results": []any{
			map[string]any{"rank": 1, "breadcrumb": "Setup § Install", "section_title": "Install", "path": "setup/install.md", "url": "https://omni.test/wiki/setup/install", "excerpt": "  Run make.  "},
			map[string]any{"rank": 2, "section_title": "Guide", "path": "guides/x.md", "url": "https://omni.test/wiki/guides/x", "excerpt": "Body."},
		},
		"results_glfm": sources,
	})
	out, err := s.searchTool(callerCtx(context.Background()), []byte(`{"query":"install","k":2}`))
	if err != nil {
		t.Fatal(err)
	}
	text := string(out)
	if !strings.HasSuffix(text, sources) {
		t.Fatalf("text does not end with results_glfm:\n%q", text)
	}
	if !strings.Contains(text, "Page link: [Setup § Install](https://omni.test/wiki/setup/install)") {
		t.Errorf("first hit's page link missing:\n%s", text)
	}
	if !strings.Contains(text, "Page link: [Guide](https://omni.test/wiki/guides/x)") {
		t.Errorf("second hit's page link missing:\n%s", text)
	}
	if !strings.Contains(text, `Read a whole page with wiki_get_page {"slug": "setup/install.md"}.`) {
		t.Errorf("top-hit pointer missing:\n%s", text)
	}
	if strings.Contains(text, "Run make.  ") {
		t.Errorf("excerpt not trimmed:\n%q", text)
	}
	if f.count() != 1 {
		t.Errorf("requests = %d, want 1", f.count())
	}
}

// TestWikiSearchRefusesWithoutCaller proves the tool never falls back to the
// plugin's own key: no caller token is a refusal, and nothing is sent.
func TestWikiSearchRefusesWithoutCaller(t *testing.T) {
	s, f := searchServer(t, nil, "wiki-repo", map[string]any{"results": []any{}, "results_glfm": ""})
	_, err := s.searchTool(context.Background(), []byte(`{"query":"install"}`))
	if err == nil {
		t.Fatal("no error for a request with no caller token")
	}
	var coded *plugin.CodedError
	if !errors.As(err, &coded) {
		t.Fatalf("err = %T (%v), want *plugin.CodedError", err, err)
	}
	if coded.Code != plugin.CodeNotAllowed {
		t.Errorf("code = %s, want %s", coded.Code, plugin.CodeNotAllowed)
	}
	if f.count() != 0 {
		t.Errorf("requests = %d, want 0", f.count())
	}
}

// TestWikiSearchNotConfigured proves the "-" repository (no search client at
// all) reports the configuration reason rather than sending anything.
func TestWikiSearchNotConfigured(t *testing.T) {
	s := &server{callerBearer: func(ctx context.Context) string { return "caller-tok" }}
	_, err := s.searchTool(callerCtx(context.Background()), []byte(`{"query":"install"}`))
	if err == nil {
		t.Fatal("no error for an unconfigured search client")
	}
	if !strings.Contains(err.Error(), "WIKI_SEARCH_REPO_ID") {
		t.Fatalf("err = %v, want the error naming WIKI_SEARCH_REPO_ID", err)
	}
}

// TestWikiSearchNoMatches proves zero hits answer with the no-match text and
// no sources section.
func TestWikiSearchNoMatches(t *testing.T) {
	s, f := searchServer(t, nil, "wiki-repo", map[string]any{
		"results":      []any{},
		"results_glfm": "",
	})
	out, err := s.searchTool(callerCtx(context.Background()), []byte(`{"query":"zzz"}`))
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != `No wiki page matches "zzz".` {
		t.Fatalf("got %q", out)
	}
	if strings.Contains(string(out), "## Sources") {
		t.Errorf("no-match text carries a sources section:\n%s", out)
	}
	if f.count() != 1 {
		t.Errorf("requests = %d, want 1", f.count())
	}
}
