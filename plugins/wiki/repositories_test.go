package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"example.com/omni/plugin"
)

// roleIn is the role a caller written as "role@group role@group" has in group.
func roleIn(who, group string) string {
	for _, r := range strings.Fields(who) {
		if role, in, _ := strings.Cut(r, "@"); in == group {
			return role
		}
	}
	return ""
}

// twoRepos is a wiki of two repositories, each with a page of its own, a page of the
// same name and a draft of the same name; the caller's token says their roles.
func twoRepos(t *testing.T) (rs *repositories, first, second *wtRepo) {
	t.Helper()
	client, _ := canPerformServer(t)
	roles, _ := wikiRoles(t)
	rs = newRepositories(func(ctx context.Context, handler, group string) (bool, error) {
		callerCtx, err := plugin.AsCaller(ctx)
		if err != nil {
			return false, err
		}
		return roles[roleIn(client.Bearer(callerCtx), group)][handler], nil
	})
	repo := func(cfg Config, title string) *wtRepo {
		s, r := wtServer(t, map[string]string{"home.md": page(title+" home", title+" text"), cfg.GroupID + ".md": page("Only "+title, "")})
		r.newDraft("plan", "cam@example.com", map[string]*string{"plan.md": str(page(title+" plan", ""))})
		s.graph, s.repo, s.group = client, cfg.Name, cfg.GroupID
		rs.add(cfg, s)
		return r
	}
	first = repo(Config{GroupID: "docs", Title: "Docs"}, "Docs")
	second = repo(Config{Name: "sops", GroupID: "lab"}, "Lab")
	return rs, first, second
}

// caller is a request of ana with these roles, as "role@group".
func caller(roles string) context.Context {
	return plugin.WithCallerToken(plugin.WithIdentity(context.Background(), plugin.Identity{
		Kind: "human", UserID: anaID, Email: "ana@example.com", GroupIDs: []string{"docs", "lab"},
	}), roles)
}

// registered is what the plugin would register.
type registered struct {
	fns     map[string]plugin.HandleFunc
	schemas map[string]string
}

func (r registered) Handle(name string, fn plugin.HandleFunc) { r.fns[name] = fn }
func (r registered) Tool(name, _ string, schema json.RawMessage, fn plugin.HandleFunc) {
	r.fns[name], r.schemas[name] = fn, string(schema)
}
func (r registered) ToolReadOnly(name, d string, schema json.RawMessage, fn plugin.HandleFunc) {
	r.Tool(name, d, schema, fn)
}

func register(rs *repositories) registered {
	r := registered{map[string]plugin.HandleFunc{}, map[string]string{}}
	rs.register(r)
	return r
}

func isCode(err error, code string) bool {
	var ce *plugin.CodedError
	return errors.As(err, &ce) && ce.Code == code
}

// The whole of it: whoever may do everything in one repository may do nothing in the
// other, whichever handler or tool they try and however they name it.
func TestRepositories_ARoleInOneIsNothingInAnother(t *testing.T) {
	rs, _, _ := twoRepos(t)
	ran := ""
	for _, r := range rs.list {
		for name := range r.handlers {
			r.handlers[name] = func(context.Context, []byte) ([]byte, error) { ran = "ran " + r.cfg.Name; return nil, nil }
		}
	}
	reg := register(rs)
	if len(reg.fns) < 40 {
		t.Fatalf("only %d handlers", len(reg.fns))
	}
	docs, sops := caller("wiki_publisher@docs"), caller("wiki_publisher@lab")
	for name, fn := range reg.fns {
		if ungated[name] || name == "wiki.repos" {
			continue
		}
		for _, c := range []struct {
			ctx  context.Context
			body string
			want string
		}{
			{docs, ``, "ran "},
			{docs, `{"repo":""}`, "ran "},
			{docs, `{"repo":"sops"}`, ""},
			{docs, `{"Repo":"sops"}`, ""}, // encoding/json takes any case
			{docs, `{"repo":"","repo":"sops"}`, ""},
			{sops, `{"repo":"sops"}`, "ran sops"},
			{sops, `{}`, ""},
			{sops, `{"repo":"nowhere"}`, ""},
			{sops, `{"repo":"docs"}`, ""}, // the first has no name but ""
			{plugin.WithIdentity(context.Background(), plugin.Identity{Kind: "human"}), `{"repo":"sops"}`, ""},
		} {
			ran = ""
			_, err := fn(c.ctx, []byte(c.body))
			if ran != c.want || (c.want == "") != isCode(err, plugin.CodeNotFound) {
				t.Errorf("%s %s: %q, %v; want %q", name, c.body, ran, err, c.want)
			}
		}
	}
}

// The role within a repository is the role held for it: a reader of one who edits
// the other cannot save where they only read.
func TestRepositories_EachWithItsOwnRole(t *testing.T) {
	rs, docs, sops := twoRepos(t)
	fns := register(rs).fns
	ctx := caller("wiki_reader@docs wiki_publisher@lab")

	var got struct {
		Title string `json:"title"`
	}
	for repo, want := range map[string]string{"": "Docs home", "sops": "Lab home"} {
		if err := call(ctx, fns["wiki.page"], map[string]any{"repo": repo, "path": "home.md"}, &got); err != nil || got.Title != want {
			t.Errorf("page of %q: %q, %v", repo, got.Title, err)
		}
	}
	save := func(repo string) map[string]any {
		return map[string]any{"repo": repo, "message": "New", "files": []map[string]any{{"path": "new.md", "source": page("New", ""), "base_version": ""}}}
	}
	if err := call(ctx, fns["wiki.save_many"], save(""), nil); !isCode(err, plugin.CodeNotFound) {
		t.Errorf("a reader's save: %v", err)
	}
	if err := call(ctx, fns["wiki.save_many"], save("sops"), nil); err != nil {
		t.Errorf("an editor's save: %v", err)
	}
	if len(docs.drafts) != 1 || len(sops.drafts) != 2 {
		t.Errorf("%d drafts in docs and %d in sops", len(docs.drafts), len(sops.drafts))
	}
	for repo, r := range map[string]*wtRepo{"": docs, "sops": sops} {
		err := call(ctx, fns["wiki.draft.publish"], map[string]any{"repo": repo, "draft": "plan"}, nil)
		if (err == nil) != (repo == "sops") || len(r.published) != map[string]int{"": 0, "sops": 1}[repo] {
			t.Errorf("publish in %q: %v, %d published", repo, err, len(r.published))
		}
	}
}

func TestRepos_ListsWhatTheCallerReads(t *testing.T) {
	rs, _, _ := twoRepos(t)
	list := func(roles string) string {
		t.Helper()
		raw, err := rs.repos(caller(roles), nil)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	docs := `{"repo":"","title":"Docs","group_id":"docs","access":{"read":true,"edit":false,"publish":false,"improve":false}}`
	sops := `{"repo":"sops","title":"sops","group_id":"lab","access":{"read":true,"edit":true,"publish":true,"improve":false}}`
	for roles, want := range map[string]string{
		"wiki_reader@docs wiki_publisher@lab": docs + "," + sops,
		"wiki_reader@docs":                    docs,
		"wiki_publisher@lab":                  sops,
		"wiki_publisher@elsewhere":            "",
	} {
		if got := list(roles); got != `{"repos":[`+want+`]}` {
			t.Errorf("%s: %s", roles, got)
		}
	}
	if _, err := rs.repos(asAna(), nil); !isCode(err, plugin.CodeNotAllowed) {
		t.Errorf("without a caller: %v", err)
	}
	// wiki.access speaks of the repository, not of any role anywhere.
	raw, err := register(rs).fns["wiki.access"](caller("wiki_reader@docs wiki_publisher@lab"), nil)
	if err != nil || string(raw) != `{"read":true,"edit":false,"publish":false,"improve":false}` {
		t.Errorf("access to the first: %s, %v", raw, err)
	}
}

// One repository without a group asks nothing, and the tools are as they were.
func TestRepositories_OneIsAsBefore(t *testing.T) {
	s, _ := wtServer(t, map[string]string{"home.md": page("Home", "")})
	rs := newRepositories(nil)
	rs.add(Config{}, s)
	reg := register(rs)
	if _, err := reg.fns["wiki.tree"](context.Background(), []byte(`{}`)); err != nil {
		t.Error(err)
	}
	if reg.schemas["wiki.get_page"] != wikiGetPageSchema {
		t.Errorf("the tool has the schema %s", reg.schemas["wiki.get_page"])
	}
	if _, tool := reg.schemas["wiki.repos"]; tool {
		t.Error("wiki.repos is a tool where there is nothing to choose")
	}
	if _, tool := reg.schemas[checkTextTool]; tool {
		t.Error("a text can be checked without rules")
	}
	many, _, _ := twoRepos(t)
	many.list[1].cfg.RulesPage = "rules.md"
	reg = register(many)
	for _, sp := range wikiToolSpecs() {
		if !strings.Contains(reg.schemas[sp.Name], `"repo":{`) || strings.Contains(reg.schemas[sp.Name], "sops") {
			t.Errorf("%s: %s", sp.Name, reg.schemas[sp.Name])
		}
	}
	if _, tool := reg.schemas["wiki.repos"]; !tool {
		t.Error("no tool says which repositories there are")
	}
}

func TestLoadRepositories(t *testing.T) {
	values := map[string]string{
		"WIKI_GROUP_ID": "g0", "WIKI_TITLE": "Docs", "WIKI_CONTENT_DIR": "content", "WIKI_LANGUAGE_FOLDERS": "content/en, content/de",
		"WIKI_SEARCH_REPO_ID": "wiki", "WIKI_GIT_WORKTREE": "w", "WIKI_BRAND_DIR": "",
		"WIKI_REPOSITORIES": `[{"name":"sops","group_id":"g1","title":"SOPs","content_dir":"pages"},{"name":"labs","group_id":"g2","git_repo":"lab-notes","search_repo_id":"-"}]`,
	}
	cfg, reason := loadWikiConfigFrom(values)
	if reason != "" || len(cfg.Repositories) != 2 {
		t.Fatalf("%q, %+v", reason, cfg.Repositories)
	}
	sops, labs := cfg.Repositories[0], cfg.Repositories[1]
	if sops.Name != "sops" || sops.Title != "SOPs" || sops.GroupID != "g1" || sops.GitRepo != "sops" || sops.ContentDir != "pages" ||
		sops.LanguageFolders != "" || sops.GitWorktree != "" || sops.SearchRepoID != "wiki-sops" || len(sops.Repositories) != 0 {
		t.Errorf("sops: %+v", sops)
	}
	if labs.Title != "" || labs.GitRepo != "lab-notes" || labs.ContentDir != "" || labs.SearchRepoID != "-" {
		t.Errorf("labs: %+v", labs)
	}
	if cfg.Name != "" || cfg.GitRepo != "" {
		t.Errorf("the first: %+v", cfg)
	}
	if got := signedElsewhere(labs, append([]Config{cfg}, cfg.Repositories...)); !slices.Equal(got, []string{"sops", "wiki"}) {
		t.Errorf("signed elsewhere: %v", got)
	}

	for list, says := range map[string]string{
		`{}`:                              "not a JSON list",
		`[] []`:                           "text after",
		`[{"group_id":"g"}]`:              "is not a name",
		`[{"name":"a/b","group_id":"g"}]`: "is not a name",
		`[{"name":"a"}]`:                  "no group_id",
		`[{"name":"a","group_id":" "}]`:   "no group_id",
		`[{"name":"a","group":"g"}]`:      `unknown setting "group"`,
		`[{"name":"a","group_id":"g","repositories":"[]"}]`:         "unknown setting",
		`[{"name":"a","group_id":["g"]}]`:                           "neither a text",
		`[{"name":"a","group_id":"g"},{"name":"a","group_id":"g"}]`: "twice",
		`[{"name":"wiki","group_id":"g"}]`:                          "use another name",
		`[{"name":"a","group_id":"g","search_repo_id":"wiki"}]`:     "of another repository",
		`[{"name":"a","group_id":"g","content_dir":"../x"}]`:        "WIKI_CONTENT_DIR",
	} {
		values["WIKI_REPOSITORIES"] = list
		if _, reason := loadWikiConfigFrom(values); !strings.HasPrefix(reason, "WIKI_REPOSITORIES: ") || !strings.Contains(reason, says) {
			t.Errorf("%s: %q, want %q", list, reason, says)
		}
	}
	values["WIKI_REPOSITORIES"], values["WIKI_GROUP_ID"] = `[{"name":"a","group_id":"g"}]`, ""
	if _, reason := loadWikiConfigFrom(values); !strings.Contains(reason, "set WIKI_GROUP_ID") {
		t.Errorf("the first without a group: %q", reason)
	}
}

func TestRepoEvent(t *testing.T) {
	channel, payload, err := repoEvent("sops", changedChannel, changeEvent{Draft: "plan", Head: "h"})
	if err != nil || channel != "wiki.repo.changed" || !reflect.DeepEqual(payload, map[string]any{"draft": "plan", "head": "h", "repo": "sops"}) {
		t.Errorf("%s %v %v", channel, payload, err)
	}
	dsl, err := os.ReadFile("wiki.dsl")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"wiki.repo.*", "doc.wiki_repo.*"} {
		if !regexp.MustCompile(`(?s)channel ` + regexp.QuoteMeta(c) + ` "[^"]*" \{\s*access scoped`).Match(dsl) {
			t.Errorf("%s is not a scoped channel: a role in one group would hear the others", c)
		}
	}
}

// What is made from a repository's pages stays in its group.
func TestRepoGroup_FilesStayInTheRepositorysGroup(t *testing.T) {
	ctx := withRepoGroup(caller(""), "lab")
	if g, err := callerReadGroup(ctx); g != "lab" || err != nil {
		t.Errorf("%q, %v", g, err)
	}
	for group, want := range map[string]bool{"lab": true, "docs": false} {
		if callerOwnsGroup(ctx, group) != want || pdfCallerIn(ctx, group) != want {
			t.Errorf("a file in %s", group)
		}
	}
	if g, _ := callerReadGroup(caller("")); g != "docs" {
		t.Errorf("without a repository's group: %q", g)
	}
}

// Every question to the signature table leaves the other repositories' rows out.
func TestRepoSigns_ReadsNoOtherRepositorysRows(t *testing.T) {
	var filters []map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Variables struct {
				Filter map[string]any `json:"filter"`
			} `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		filters = append(filters, req.Variables.Filter)
		_, _ = w.Write([]byte(`{"data":{"wikiSignatures":[]}}`))
	}))
	defer ts.Close()
	g := repoSigns{gqlSigns{omniClient(t, ts.URL+"/query", "k")}, []string{"sops"}}
	ctx := context.Background()
	if _, err := g.Page(ctx, "a.md", 5); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Request(ctx, "r"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Batches(ctx, []string{"b"}); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"_nin": []any{"sops"}}
	if len(filters) != 3 {
		t.Fatalf("%d questions", len(filters))
	}
	for _, f := range filters {
		if !reflect.DeepEqual(f["repo"], want) || len(f) != 2 {
			t.Errorf("asked for %v", f)
		}
	}
}

// The search index follows the grant to read, and a page's address there starts with
// the repository.
func TestSearchClient_RegistersTheReadGrant(t *testing.T) {
	var body map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body = nil
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer ts.Close()
	c := newSearchClient(omniClient(t, ts.URL+"/query", "k"), "wiki-sops")
	c.of(Config{Name: "sops", GroupID: "lab"})
	if err := c.ensureRepo(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"repo_id": "wiki-sops", "display_name": "sops", "base_url": "/sops", "allowed_groups": []any{"lab"},
		"read_grant": map[string]any{"handler": "wiki.page", "group_id": "lab"}}
	if !reflect.DeepEqual(body, want) {
		t.Errorf("%v", body)
	}
}

// The git backend names its repository in every call, and none for the first.
func TestGitBackend_NamesItsRepository(t *testing.T) {
	var body map[string]any
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body = nil
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = w.Write([]byte(`{"files":[]}`))
	}))
	defer ts.Close()
	for _, repo := range []string{"", "sops"} {
		src, err := gitOpener(omniClient(t, ts.URL+"/query", "k"), repo, "")("a-draft")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := src.List(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got, _ := body["repo"].(string); got != repo || body["worktree"] != "a-draft" {
			t.Errorf("%q: sent %v", repo, body)
		}
	}
}

func TestTools_PageLinksNameTheRepository(t *testing.T) {
	rs, _, _ := twoRepos(t)
	fns := register(rs).fns
	ctx := caller("wiki_reader@docs wiki_reader@lab")
	for repo, want := range map[string]string{"": "](/home)", "sops": "](/sops/home)"} {
		for name, req := range map[string]map[string]any{"wiki.find_pages": {"repo": repo, "query": "home"}, "wiki.get_page": {"repo": repo, "slug": "home"}} {
			raw, _ := json.Marshal(req)
			if out, err := fns[name](ctx, raw); err != nil || !strings.Contains(string(out), want) {
				t.Errorf("%s in %q: %s, %v", name, repo, out, err)
			}
		}
	}
}
