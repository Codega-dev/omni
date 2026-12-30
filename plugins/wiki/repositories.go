package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"regexp"
	"slices"
	"strings"

	"example.com/omni/plugin"
)

// Several repositories in one wiki.
//
// WIKI_REPOSITORIES lists the repositories beside the plugin's first one. Each
// belongs to a group, and what somebody may do in it is what the wiki roles they
// hold for that group (or one above it) say: a role for one repository is nothing
// in another. Every handler and tool takes "repo", the repository's name; without
// it the call is about the first.
//
// A server (server.go) knows one repository and nothing of the others. The
// repositories value stands in front of them.
//
// **invariant:** every handler and tool that reads or changes a repository is
// registered through repositories.handle, the one place that finds the repository
// of a call and asks omni whether the caller's grant reaches its group.

// repoNameRE is what a repository's name may be: it is part of addresses.
var repoNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

// repoSettings are the settings that say what one repository is, so an entry of
// WIKI_REPOSITORIES that leaves one out has none, and not the first repository's.
// All others are the first's unless the entry has its own.
var repoSettings = []string{
	"WIKI_TITLE", "WIKI_DESCRIPTION", "WIKI_GROUP_ID", "WIKI_GIT_REPO", "WIKI_GIT_WORKTREE",
	"WIKI_CONTENT_DIR", "WIKI_LANGUAGE_FOLDERS", "WIKI_RULES_PAGE",
}

// loadRepositories reads WIKI_REPOSITORIES: a JSON list on one line, whose entries
// have a "name" and any of the plugin's other settings, WIKI_CONTENT_DIR as
// "content_dir".
//
// **Ensures:** one Config per entry in the order of the list, each complete as if
// the plugin served that repository alone. With any, every repository and the first
// name a group.
// **On a list that says anything it does not know:** the reason, so that a typing
// mistake never opens a repository to the wrong people.
func loadRepositories(values map[string]string, first Config) ([]Config, string) {
	list := strings.TrimSpace(values["WIKI_REPOSITORIES"])
	if list == "" {
		return nil, ""
	}
	fault := func(format string, args ...any) ([]Config, string) {
		return nil, "WIKI_REPOSITORIES: " + fmt.Sprintf(format, args...)
	}
	if first.Backend != "git" {
		return fault("needs WIKI_BACKEND = git")
	}
	if first.GroupID == "" {
		return fault("with more than one repository the first needs its group too: set WIKI_GROUP_ID")
	}
	var entries []map[string]any
	dec := json.NewDecoder(strings.NewReader(list))
	if err := dec.Decode(&entries); err != nil {
		return fault("not a JSON list of repositories: %v", err)
	}
	if dec.More() {
		return fault("there is text after the list")
	}
	known := declareValues(Config{})
	for _, key := range []string{"OMNI_ENDPOINT", "WIKI_BACKEND", "WIKI_REPOSITORIES"} {
		delete(known, key)
	}
	names, searched := map[string]bool{}, map[string]bool{first.SearchRepoID: true}
	var out []Config
	for _, entry := range entries {
		name, _ := entry["name"].(string)
		switch {
		case !repoNameRE.MatchString(name):
			return fault("%q is not a name: use lower-case letters, digits and hyphens, at most 40", fmt.Sprint(entry["name"]))
		case names[name]:
			return fault("%q is there twice", name)
		case name == first.SearchRepoID:
			// Signatures are kept under both (signs.repo).
			return fault("%q is the first repository's WIKI_SEARCH_REPO_ID: use another name", name)
		}
		names[name] = true

		own := maps.Clone(values)
		for _, key := range repoSettings {
			delete(own, key)
		}
		delete(own, "WIKI_REPOSITORIES")
		own["WIKI_GIT_REPO"] = name
		if first.SearchRepoID != "-" {
			own["WIKI_SEARCH_REPO_ID"] = first.SearchRepoID + "-" + name
		}
		for k, v := range entry {
			if k == "name" {
				continue
			}
			key := "WIKI_" + strings.ToUpper(k)
			if _, ok := known[key]; !ok || k != strings.ToLower(k) {
				return fault("%q has an unknown setting %q", name, k)
			}
			switch v.(type) {
			case string, bool, float64:
				own[key] = fmt.Sprint(v)
			default:
				return fault("%s of %q is neither a text, a number nor true or false", k, name)
			}
		}
		cfg, reason := loadWikiConfigFrom(own)
		if reason != "" {
			return fault("%q: %s", name, reason)
		}
		cfg.Name = name
		if cfg.GroupID == "" {
			return fault("%q has no group_id: only the group's roles say who may use it", name)
		}
		if id := cfg.SearchRepoID; id != "-" {
			if searched[id] {
				return fault("%q has the search_repo_id %q of another repository", name, id)
			}
			searched[id] = true
		}
		out = append(out, cfg)
	}
	return out, ""
}

// repository is one repository: its configuration and the server that knows it.
type repository struct {
	cfg      Config
	srv      *server
	handlers map[string]plugin.HandleFunc
}

// repositories are what the plugin serves, the first one first.
type repositories struct {
	list   []*repository
	byName map[string]*repository
	// mayInvoke asks omni whether the caller's grant on a handler reaches a group;
	// main sets Client.CallerMayInvoke.
	mayInvoke func(ctx context.Context, handler, groupID string) (bool, error)
}

func newRepositories(mayInvoke func(ctx context.Context, handler, groupID string) (bool, error)) *repositories {
	return &repositories{byName: map[string]*repository{}, mayInvoke: mayInvoke}
}

// add puts srv in front of nobody yet: register does.
func (rs *repositories) add(cfg Config, srv *server) {
	r := &repository{cfg: cfg, srv: srv, handlers: map[string]plugin.HandleFunc{}}
	for _, h := range srv.handlers() {
		r.handlers[h.name] = h.fn
	}
	registerWikiTools(toolCollector(r.handlers), srv)
	rs.list, rs.byName[cfg.Name] = append(rs.list, r), r
}

// ungated are the handlers that have no repository: they say what the plugin is.
var ungated = map[string]bool{"wiki.views.describe": true}

// register registers every handler and tool on p.
func (rs *repositories) register(p registrar) {
	for _, h := range rs.list[0].srv.handlers() {
		if ungated[h.name] {
			p.Handle(h.name, h.fn)
			continue
		}
		p.Handle(h.name, rs.handle(h.name))
	}
	if len(rs.list) == 1 {
		p.Handle("wiki.repos", rs.repos)
	} else {
		// The model tools take the names this one answers.
		p.ToolReadOnly("wiki.repos", wikiReposDescription, json.RawMessage(`{"type":"object","properties":{}}`), rs.repos)
	}
	registerWikiTools(gatedTools{p: p, rs: rs}, rs.list[0].srv)
}

// handle is the handler name of the repository a call names with "repo"; "" is the
// first.
//
// **Ensures:** with a repository that has a group, the caller's grant on this very
// handler reaches that group. One without a group is the only repository there is
// (loadRepositories), and nothing is asked: omni has checked the grant.
// **On a repository that does not exist or that the caller may not use:** the same
// NOT_FOUND, which does not tell the two apart. On a question omni does not answer:
// an error, and the handler does not run.
func (rs *repositories) handle(name string) plugin.HandleFunc {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		var req struct {
			Repo string `json:"repo"`
		}
		if len(bytes.TrimSpace(body)) > 0 {
			if err := json.Unmarshal(body, &req); err != nil {
				return nil, err
			}
		}
		r := rs.byName[req.Repo]
		if r == nil {
			return nil, noRepository(req.Repo)
		}
		if group := r.cfg.GroupID; group != "" {
			ok, err := rs.mayInvoke(ctx, name, group)
			if errors.Is(err, plugin.ErrNoCaller) {
				ok = false
			} else if err != nil {
				return nil, fmt.Errorf("wiki: ask whether the caller may use the repository: %w", err)
			}
			if !ok {
				return nil, noRepository(req.Repo)
			}
			ctx = withRepoGroup(ctx, group)
		}
		return r.handlers[name](ctx, body)
	}
}

func noRepository(name string) error {
	return plugin.Refusef(plugin.CodeNotFound, "wiki: there is no repository %q", name)
}

// wikiRepository is one entry of wiki.repos.
type wikiRepository struct {
	// Repo is what the other handlers take as "repo", "" for the first repository.
	Repo        string `json:"repo"`
	Title       string `json:"title"`
	Description string `json:"description,omitempty"`
	// GroupID is the repository's group, which its events are published for; ""
	// with one repository that has none.
	GroupID string     `json:"group_id,omitempty"`
	Access  wikiAccess `json:"access"`
}

const wikiReposDescription = `List the wiki's repositories that the person asking may read, as JSON: each with its repo name, title, description and what they may do in it. The other wiki tools take the name as "repo"; without it they are about the first repository, whose name is "". Read-only.`

// repos is wiki.repos: the repositories the caller may read, in the configured
// order, and what they may do in each.
//
// **Ensures:** access is wiki.access's answer for the repository. One the caller may
// not read is not there, and nothing says so.
// **On error:** as wiki.access.
//
// With rows it answers those that the caller may index again ready to show, for a page's
// list (upkeep_rows.go).
func (rs *repositories) repos(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Rows bool `json:"rows"`
		plugin.Window
	}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, err
		}
	}
	servers := make([]*server, len(rs.list))
	for i, r := range rs.list {
		servers[i] = r.srv
	}
	accesses, err := accessTo(ctx, servers)
	if err != nil {
		return nil, err
	}
	out := struct {
		Repos []wikiRepository `json:"repos"`
	}{Repos: []wikiRepository{}}
	for i, r := range rs.list {
		if !accesses[i].Read {
			continue
		}
		title := r.cfg.Title
		if title == "" {
			title = r.cfg.Name
		}
		if title == "" {
			title = "Wiki"
		}
		out.Repos = append(out.Repos, wikiRepository{Repo: r.cfg.Name, Title: title, Description: r.cfg.Description, GroupID: r.cfg.GroupID, Access: accesses[i]})
	}
	if req.Rows {
		return json.Marshal(repoRows(out.Repos, req.Window))
	}
	return json.Marshal(out)
}

// reloadFor reloads the repositories the git plugin's repository gitRepo is read
// through.
func (rs *repositories) reloadFor(gitRepo string) {
	for _, r := range rs.list {
		if r.cfg.GitRepo != gitRepo {
			continue
		}
		if err := r.srv.reload(); err != nil {
			log.Printf("wiki plugin: reload %q on %s: %v", r.cfg.Name, gitChangedEvent, err)
		}
	}
}

// registrar is the part of plugin.Plugin that registers handlers and tools.
type registrar interface {
	Handle(name string, fn plugin.HandleFunc)
	toolRegistrar
}

// toolRegistrar is the part that registers tools.
type toolRegistrar interface {
	Tool(name, description string, inputSchema json.RawMessage, fn plugin.HandleFunc)
	ToolReadOnly(name, description string, inputSchema json.RawMessage, fn plugin.HandleFunc)
}

// toolCollector keeps the function of every tool that is registered on it.
type toolCollector map[string]plugin.HandleFunc

func (c toolCollector) Tool(name, _ string, _ json.RawMessage, fn plugin.HandleFunc) { c[name] = fn }

func (c toolCollector) ToolReadOnly(name, _ string, _ json.RawMessage, fn plugin.HandleFunc) {
	c[name] = fn
}

// gatedTools registers the tools of every repository as one tool each, behind
// repositories.handle.
type gatedTools struct {
	p  registrar
	rs *repositories
}

func (g gatedTools) Tool(name, description string, inputSchema json.RawMessage, _ plugin.HandleFunc) {
	g.p.Tool(name, description, g.schema(inputSchema), g.rs.handle(name))
}

func (g gatedTools) ToolReadOnly(name, description string, inputSchema json.RawMessage, _ plugin.HandleFunc) {
	if name == checkTextTool && !slices.ContainsFunc(g.rs.list, func(r *repository) bool { return r.cfg.RulesPage != "" }) {
		return // nothing it could hold a text against
	}
	g.p.ToolReadOnly(name, description, g.schema(inputSchema), g.rs.handle(name))
}

// schema adds the argument "repo" when there is a choice. The names are not in it:
// everybody who has the tool reads its schema.
func (g gatedTools) schema(in json.RawMessage) json.RawMessage {
	var schema map[string]any
	if len(g.rs.list) == 1 || json.Unmarshal(in, &schema) != nil {
		return in
	}
	props, _ := schema["properties"].(map[string]any)
	if props == nil {
		props = map[string]any{}
		schema["properties"] = props
	}
	props["repo"] = map[string]any{"type": "string", "description": "the repository's name from wiki_repos; leave it out for the first repository"}
	out, err := json.Marshal(schema)
	if err != nil {
		return in
	}
	return out
}

type repoGroupKey struct{}

// withRepoGroup says which group the repository of a call belongs to.
func withRepoGroup(ctx context.Context, group string) context.Context {
	return context.WithValue(ctx, repoGroupKey{}, group)
}

// repoGroup is the group of the call's repository, "" for one that has none. What
// is made from a repository's content (a picture's copy, a PDF) is kept there and
// nowhere else, whatever other groups the caller is in: the people of another group
// may read that group's files.
func repoGroup(ctx context.Context) string {
	g, _ := ctx.Value(repoGroupKey{}).(string)
	return g
}

// publishFor is how a repository announces: a wiki without groups on wiki.*, as
// p.Publish does, and a repository of a group on the scoped wiki.repo.*, which only
// those hear whose grant reaches the group, with its name in the payload.
func publishFor(p *plugin.Plugin, cfg Config) func(ctx context.Context, eventType string, payload any) error {
	if cfg.GroupID == "" {
		return p.Publish
	}
	return func(ctx context.Context, eventType string, payload any) error {
		channel, named, err := repoEvent(cfg.Name, eventType, payload)
		if err != nil {
			return err
		}
		return p.PublishTo(ctx, cfg.GroupID, channel, named)
	}
}

// repoEvent is the event of a repository of a group for the event a wiki without
// groups publishes.
func repoEvent(repo, eventType string, payload any) (string, map[string]any, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", nil, err
	}
	named := map[string]any{}
	if err := json.Unmarshal(raw, &named); err != nil {
		return "", nil, fmt.Errorf("wiki: the payload of %s is no object: %w", eventType, err)
	}
	named["repo"] = repo
	return "wiki.repo." + strings.TrimPrefix(eventType, "wiki."), named, nil
}

// signedElsewhere are the names signature rows of the other repositories carry:
// this repository's are all but those.
func signedElsewhere(cfg Config, all []Config) []string {
	var names []string
	for _, c := range all {
		if c.Name != cfg.Name {
			names = append(names, signRepo(c))
		}
	}
	slices.Sort(names)
	return names
}

// signRepo is the name a repository's signature rows carry. The first keeps the one
// it had when it was alone, its search id.
func signRepo(cfg Config) string {
	switch {
	case cfg.Name != "":
		return cfg.Name
	case cfg.SearchRepoID != defaultSearchRepoID:
		return cfg.SearchRepoID
	}
	return ""
}

// repoSigns is gqlSigns for one of several repositories: it reads no row of the
// others. A page's path says nothing of the repository it is in, so without this
// the signatures of one repository's page would be shown for another's.
type repoSigns struct {
	gqlSigns
	elsewhere []string
}

func (g repoSigns) here(filter map[string]any) map[string]any {
	filter["repo"] = map[string]any{"_nin": g.elsewhere}
	return filter
}

func (g repoSigns) Request(ctx context.Context, requestIDs ...string) ([]signRow, error) {
	if len(requestIDs) == 0 {
		return nil, nil
	}
	return g.all(ctx, g.here(map[string]any{"requestId": map[string]any{"_in": requestIDs}}))
}

func (g repoSigns) Batches(ctx context.Context, ids []string) ([]signRow, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	return g.all(ctx, g.here(map[string]any{"batchId": map[string]any{"_in": ids}}))
}

func (g repoSigns) Page(ctx context.Context, path string, limit int) ([]signRow, error) {
	return g.newest(ctx, g.here(map[string]any{"pagePath": map[string]any{"_eq": path}}), limit)
}

// pageLink is the address of a page of the repository, from the wiki's root: the
// repository's name comes first, but for the first one's pages.
func (s *server) pageLink(slug string) string {
	if s.repo == "" {
		return "/" + slug
	}
	return "/" + s.repo + "/" + slug
}

// gitRepoOf is the git plugin's repository a git.changed event is about.
func gitRepoOf(e plugin.Event) string {
	var changed struct {
		Repo string `json:"repo"`
	}
	_ = json.Unmarshal(e.Payload, &changed) // without one it is the first
	return changed.Repo
}
