package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"example.com/omni-plugin-search/internal/cache"
	"example.com/omni-plugin-search/internal/db"
	"example.com/omni-plugin-search/internal/dbtest"
	"example.com/omni-plugin-search/internal/llm"
	"example.com/omni-plugin-search/internal/search"
	"example.com/omni/plugin"
)

const toolTestMarkdown = `# Orchard Notes

The zebracake is a mythical striped pastry.
It appears only in test fixtures.
`

const toolTestVIPMarkdown = `# VIP Notes

The vip-secret-word opens the restricted orchard gate.
Only members may read it.
`

const toolTestGoSrc = `package orchard

// Widget is a test widget.
type Widget struct {
	// Name is the widget name.
	Name string
	hidden int
}

// Render renders the widget.
func (w *Widget) Render() string { return w.Name }

// NewWidget builds a widget.
func NewWidget(name string) *Widget { return &Widget{Name: name} }
`

const toolTestVIPGoSrc = `package orchard

// SecretWidget guards the restricted orchard.
type SecretWidget struct {
	// Code is the secret code.
	Code string
}
`

// toolTestServer builds a server over a scratch database. llmClient is
// attached as the summariser; nil leaves summaries unconfigured.
func toolTestServer(t *testing.T, llmClient *llm.Client) *server {
	t.Helper()
	d := dbtest.Open(t)
	vecs := dbtest.ClusteredVectors(7, 4, 1)
	qc, stop := cache.New(10, time.Minute, time.Minute)
	t.Cleanup(stop)
	return &server{
		db:            d,
		pgSearch:      search.NewPGClient(d.Pool()),
		queryEmbedder: fixedEmbedder{vec: vecs[0]},
		llm:           llmClient,
		qcache:        newQueryIDStore(qc),
	}
}

func toolTestIdent(groupIDs ...string) context.Context {
	return plugin.WithIdentity(context.Background(), plugin.Identity{
		UserID:   "u-tools",
		GroupIDs: groupIDs,
	})
}

func mustInsertRepo(t *testing.T, s *server, repo db.Repo) {
	t.Helper()
	if repo.IndexName == "" {
		repo.IndexName = collectionNameFor(repo.RepoID)
	}
	if err := s.db.InsertRepo(context.Background(), repo); err != nil {
		t.Fatalf("insert repo %s: %v", repo.RepoID, err)
	}
}

func mustIndex(t *testing.T, s *server, req indexRequest) {
	t.Helper()
	if _, _, err := s.indexDocument(context.Background(), req); err != nil {
		t.Fatalf("index %s/%s: %v", req.RepoID, req.DocID, err)
	}
}

// seedToolCorpus indexes a public repo (visible to everyone) and a
// restricted repo (visible only to group:vip) with markdown and Go docs.
func seedToolCorpus(t *testing.T, s *server) {
	t.Helper()
	mustInsertRepo(t, s, db.Repo{RepoID: "tools-pub", DisplayName: "pub", BaseURL: ""})
	mustInsertRepo(t, s, db.Repo{RepoID: "tools-vip", DisplayName: "vip", BaseURL: "", AllowedGroups: []string{"group:vip"}})
	mustIndex(t, s, indexRequest{RepoID: "tools-pub", DocID: "orchard/notes.md", SourceType: "markdown", Content: toolTestMarkdown, Path: "orchard/notes.md"})
	mustIndex(t, s, indexRequest{RepoID: "tools-vip", DocID: "vip/notes.md", SourceType: "markdown", Content: toolTestVIPMarkdown, Path: "vip/notes.md"})
	mustIndex(t, s, indexRequest{RepoID: "tools-pub", DocID: "orchard/widget.go", SourceType: "go", Content: toolTestGoSrc, Path: "orchard/widget.go"})
	mustIndex(t, s, indexRequest{RepoID: "tools-vip", DocID: "vip/secret.go", SourceType: "go", Content: toolTestVIPGoSrc, Path: "vip/secret.go"})
}

func callTool(t *testing.T, fn func(context.Context, []byte) ([]byte, error), ctx context.Context, body string) (string, error) {
	t.Helper()
	out, err := fn(ctx, []byte(body))
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// ---- search.find ------------------------------------------------------------

func TestFindToolTextOutput(t *testing.T) {
	s := toolTestServer(t, nil)
	seedToolCorpus(t, s)
	ctx := toolTestIdent("group:vip")

	got, err := callTool(t, s.find, ctx, `{"query":"zebracake","mode":"text"}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"### 1.",
		"Orchard Notes",
		"repo `tools-pub`",
		"doc `orchard/notes.md`",
		"orchard/notes.md#L",
		"zebracake",
		"search_read",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("find output missing %q:\n%s", want, got)
		}
	}
	for _, marker := range []string{`"results"`, `"query_id"`, `"excerpt"`} {
		if strings.Contains(got, marker) {
			t.Errorf("find output looks like a JSON envelope (%s), want plain text:\n%s", marker, got)
		}
	}
}

func TestFindToolDefaults(t *testing.T) {
	s := toolTestServer(t, nil)
	seedToolCorpus(t, s)
	ctx := toolTestIdent("group:vip")

	// Only the required argument: k defaults to 8, mode to hybrid.
	got, err := callTool(t, s.find, ctx, `{"query":"zebracake"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "zebracake") || !strings.Contains(got, "tools-pub") {
		t.Errorf("find with defaults found nothing:\n%s", got)
	}
}

func TestFindToolMissingQuery(t *testing.T) {
	s := toolTestServer(t, nil)
	seedToolCorpus(t, s)

	if _, err := callTool(t, s.find, toolTestIdent(), `{}`); err == nil || !strings.Contains(err.Error(), "query is required") {
		t.Errorf("find {} err = %v, want query is required", err)
	}
	if _, err := callTool(t, s.find, toolTestIdent(), `{"mode":"text"}`); err == nil {
		t.Errorf("find without query succeeded, want an error")
	}
}

func TestFindToolVisibility(t *testing.T) {
	s := toolTestServer(t, nil)
	seedToolCorpus(t, s)
	// The caller is outside group:vip: the restricted hit must not appear.
	ctx := toolTestIdent("group:other")

	got, err := callTool(t, s.find, ctx, `{"query":"vip-secret-word","mode":"text"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "No matches") {
		t.Errorf("find as outsider = %q, want no matches", got)
	}
	if strings.Contains(got, "vip-secret-word") && !strings.HasPrefix(got, "No matches") {
		t.Errorf("find leaked restricted content:\n%s", got)
	}
}

func TestFindToolSummaryFirst(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Summary stub: the cake is striped."}}]}`))
	}))
	defer stub.Close()
	s := toolTestServer(t, llm.New(llm.Config{Endpoint: stub.URL, Model: "stub"}))
	seedToolCorpus(t, s)
	ctx := toolTestIdent("group:vip")

	got, err := callTool(t, s.find, ctx, `{"query":"zebracake","mode":"text","summary":true}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, "Summary stub: the cake is striped.") {
		t.Errorf("summary does not come first:\n%s", got)
	}
	if !strings.Contains(got, "zebracake") {
		t.Errorf("summary output lost the hits:\n%s", got)
	}
}

// ---- search.read ------------------------------------------------------------

func TestReadToolTextOutput(t *testing.T) {
	s := toolTestServer(t, nil)
	seedToolCorpus(t, s)
	ctx := toolTestIdent("group:vip")

	got, err := callTool(t, s.read, ctx, `{"repo_id":"tools-pub","doc_id":"orchard/notes.md"}`)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitN(got, "\n", 2)
	if !strings.Contains(lines[0], "orchard/notes.md") || !strings.Contains(lines[0], "#L") {
		t.Errorf("read header = %q, want path and line range", lines[0])
	}
	if !strings.Contains(got, "mythical striped pastry") {
		t.Errorf("read lost the content:\n%s", got)
	}
	if strings.Contains(got, `"content"`) {
		t.Errorf("read output looks like a JSON envelope, want plain text:\n%s", got)
	}
}

func TestReadToolDefaults(t *testing.T) {
	s := toolTestServer(t, nil)
	seedToolCorpus(t, s)
	ctx := toolTestIdent("group:vip")

	// Granularity omitted: the whole file comes back, not an excerpt.
	got, err := callTool(t, s.read, ctx, `{"repo_id":"tools-pub","path":"orchard/notes.md"}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Orchard Notes", "mythical striped pastry", "test fixtures"} {
		if !strings.Contains(got, want) {
			t.Errorf("read with defaults missing %q:\n%s", want, got)
		}
	}
}

func TestReadToolMissingArgs(t *testing.T) {
	s := toolTestServer(t, nil)
	seedToolCorpus(t, s)
	ctx := toolTestIdent("group:vip")

	if _, err := callTool(t, s.read, ctx, `{}`); err == nil || !strings.Contains(err.Error(), "repo_id is required") {
		t.Errorf("read {} err = %v, want repo_id is required", err)
	}
	if _, err := callTool(t, s.read, ctx, `{"repo_id":"tools-pub"}`); err == nil || !strings.Contains(err.Error(), "doc_id (or path) is required") {
		t.Errorf("read without doc err = %v, want doc_id (or path) is required", err)
	}
}

func TestReadToolVisibility(t *testing.T) {
	s := toolTestServer(t, nil)
	seedToolCorpus(t, s)
	ctx := toolTestIdent("group:other")

	if _, err := callTool(t, s.read, ctx, `{"repo_id":"tools-vip","doc_id":"vip/notes.md"}`); err == nil {
		t.Errorf("read of a restricted document as outsider succeeded, want an error")
	} else if strings.Contains(err.Error(), "vip-secret-word") || strings.Contains(err.Error(), "mythical") {
		t.Errorf("read error leaked content: %v", err)
	}
	if _, err := callTool(t, s.read, ctx, `{"repo_id":"tools-vip","doc_id":"vip/notes.md","granularity":"chunk","chunk_index":0}`); err == nil {
		t.Errorf("chunk read of a restricted document as outsider succeeded, want an error")
	}
}

// ---- search.symbols ---------------------------------------------------------

func TestSymbolsToolTextOutput(t *testing.T) {
	s := toolTestServer(t, nil)
	seedToolCorpus(t, s)
	ctx := toolTestIdent("group:vip")

	got, err := callTool(t, s.symbols, ctx, `{"symbol":"Widget","view":"struct"}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"repo `tools-pub`",
		"Widget",
		"orchard/widget.go#L",
		"type Widget",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("symbols output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, `"matches"`) {
		t.Errorf("symbols output looks like a JSON envelope, want plain text:\n%s", got)
	}
}

func TestSymbolsToolDefaults(t *testing.T) {
	s := toolTestServer(t, nil)
	seedToolCorpus(t, s)
	ctx := toolTestIdent("group:vip")

	// Only the required argument: struct view over every visible repo.
	got, err := callTool(t, s.symbols, ctx, `{"symbol":"Widget"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "type Widget") || !strings.Contains(got, "tools-pub") {
		t.Errorf("symbols with defaults found nothing:\n%s", got)
	}
}

func TestSymbolsToolMissingSymbol(t *testing.T) {
	s := toolTestServer(t, nil)
	seedToolCorpus(t, s)

	if _, err := callTool(t, s.symbols, toolTestIdent(), `{}`); err == nil || !strings.Contains(err.Error(), "symbol is required") {
		t.Errorf("symbols {} err = %v, want symbol is required", err)
	}
}

func TestSymbolsToolVisibility(t *testing.T) {
	s := toolTestServer(t, nil)
	seedToolCorpus(t, s)
	ctx := toolTestIdent("group:other")

	got, err := callTool(t, s.symbols, ctx, `{"symbol":"SecretWidget"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "No symbols matching") {
		t.Errorf("symbols as outsider = %q, want no match", got)
	}
	if strings.Contains(got, "secret code") {
		t.Errorf("symbols leaked restricted content:\n%s", got)
	}
}

// ---- registration -----------------------------------------------------------

func TestSearchToolRegistration(t *testing.T) {
	specs := searchToolSpecs()
	if len(specs) != 3 {
		t.Fatalf("tool specs = %d, want exactly 3", len(specs))
	}
	want := map[string]string{
		"search.find":    "query",
		"search.read":    "repo_id",
		"search.symbols": "symbol",
	}
	for _, sp := range specs {
		key, ok := want[sp.Name]
		if !ok {
			t.Errorf("unexpected tool %q", sp.Name)
			continue
		}
		if !sp.ReadOnly {
			t.Errorf("tool %s is not read-only", sp.Name)
		}
		if strings.TrimSpace(sp.Description) == "" {
			t.Errorf("tool %s has an empty description", sp.Name)
		}
		var schema struct {
			Properties map[string]struct {
				Description string `json:"description"`
			} `json:"properties"`
			Required []string `json:"required"`
		}
		if err := json.Unmarshal(sp.InputSchema, &schema); err != nil {
			t.Errorf("tool %s schema is not JSON: %v", sp.Name, err)
			continue
		}
		if len(schema.Properties) == 0 {
			t.Errorf("tool %s schema has no properties", sp.Name)
		}
		for name, prop := range schema.Properties {
			if strings.TrimSpace(prop.Description) == "" {
				t.Errorf("tool %s property %q has no description", sp.Name, name)
			}
		}
		found := false
		for _, r := range schema.Required {
			if r == key {
				found = true
			}
		}
		if !found {
			t.Errorf("tool %s required %v, want %q among them", sp.Name, schema.Required, key)
		}
	}
	for _, sp := range specs {
		if sp.Name == "search.query" {
			t.Errorf("search.query is still advertised as a tool")
		}
	}

	creds := plugin.Credentials{Endpoint: "http://localhost:8080/query", APIKey: "test-key"}
	p, err := plugin.New(creds)
	if err != nil {
		t.Fatal(err)
	}
	registerSearchTools(p, &server{})
	if got := p.ToolCount(); got != 3 {
		t.Errorf("registered tool count = %d, want 3", got)
	}
}
