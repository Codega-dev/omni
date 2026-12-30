package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"example.com/omni/plugin"
)

// graphClient runs a GraphQL document on omni under whatever credential the
// context chose (plugin.AsCaller); *plugin.Client is the real one.
type graphClient interface {
	Execute(ctx context.Context, query string, vars map[string]any) (json.RawMessage, error)
}

// accessQuery asks the server's own permission engine, about whoever sends it,
// the question the plugin proxy asks before relaying each handler, for each of
// groups: the wiki.access of the repository that belongs to it, "" for one that
// belongs to none. The fields of the first are read0, edit0, publish0,
// improve0, reindex0, report0 and list0. models is the chat plugin's, which belongs to no repository.
func accessQuery(groups []string) string {
	var sb strings.Builder
	sb.WriteString("query {\n")
	for i, group := range groups {
		in := ""
		if group != "" {
			in = fmt.Sprintf(", groupId: %q", group)
		}
		for _, f := range [][2]string{{"read", "wiki.page"}, {"edit", "wiki.save_many"}, {"publish", "wiki.draft.publish"}, {"improve", "wiki.improve"}, {"reindex", "wiki.reindex"}, {"report", "wiki.search.feedback"}, {"list", "wiki.sheet.load"}} {
			fmt.Fprintf(&sb, "  %s%d: canPerform(resource: \"handler:%s\", action: \"invoke\"%s)\n", f[0], i, f[1], in)
		}
	}
	sb.WriteString("  models: canPerform(resource: \"handler:chat.openai.completions\", action: \"invoke\")\n}")
	return sb.String()
}

// wikiAccess is wiki.access's answer.
type wikiAccess struct {
	Read    bool `json:"read"`
	Edit    bool `json:"edit"`
	Publish bool `json:"publish"`
	Improve bool `json:"improve"`
	// Reindex, Report and List are for the plugin's own pages wiki_index and search, and no
	// part of the answer.
	Reindex bool `json:"-"`
	Report  bool `json:"-"`
	List    bool `json:"-"` // have a list of questions (wiki.sheet.*)
}

// access is wiki.access: what the caller may do, so a client can choose a
// read-only mode without probing. It is advice for the client only: nothing
// decides on it, and every handler keeps its own grant.
//
// **Requires:** a request with a caller token (a person or a service account).
// **Ensures:** read, edit and publish are the server's canPerform answers for
// invoking wiki.page, wiki.save_many and wiki.draft.publish; edit is false on a
// store with no commit capability, publish on one with no publish capability.
// improve is false when wiki.improve is switched off, and unless the caller may use
// the chat plugin's models too. Whether a model is set up is chat.models' to say.
// **invariant:** the question is asked with the caller's delegated token, never
// the plugin's own key, whose grants are not the caller's.
// **On error:** no caller token is NOT_ALLOWED with nothing sent; a failed or
// incomplete answer from the server is an error, never a guess.
func (s *server) access(ctx context.Context, _ []byte) ([]byte, error) {
	all, err := accessTo(ctx, []*server{s})
	if err != nil {
		return nil, err
	}
	return json.Marshal(all[0])
}

// accessTo is access for each of servers, asked at once.
func accessTo(ctx context.Context, servers []*server) ([]wikiAccess, error) {
	callerCtx, err := plugin.AsCaller(ctx)
	if err != nil {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "wiki: wiki.access answers only a request with a caller token")
	}
	groups := make([]string, len(servers))
	for i, s := range servers {
		if s.graph == nil {
			return nil, errors.New("wiki: access has no client for the caller's request")
		}
		groups[i] = s.group
	}
	raw, err := servers[0].graph.Execute(callerCtx, accessQuery(groups), nil)
	if err != nil {
		return nil, fmt.Errorf("wiki: ask what the caller may do: %w", err)
	}
	var got map[string]*bool
	if err := json.Unmarshal(raw, &got); err != nil {
		return nil, fmt.Errorf("wiki: decode what the caller may do: %w", err)
	}
	out := make([]wikiAccess, len(servers))
	for i, s := range servers {
		read, edit, publish := got[fmt.Sprint("read", i)], got[fmt.Sprint("edit", i)], got[fmt.Sprint("publish", i)]
		if read == nil || edit == nil || publish == nil {
			return nil, errors.New("wiki: the server did not say what the caller may do")
		}
		_, noCommit := s.committer()
		_, noPublish := s.publisher()
		improve, models := got[fmt.Sprint("improve", i)], got["models"]
		reindex, report, list := got[fmt.Sprint("reindex", i)], got[fmt.Sprint("report", i)], got[fmt.Sprint("list", i)]
		out[i] = wikiAccess{
			Read: *read, Edit: *edit && noCommit == nil, Publish: *publish && noPublish == nil,
			Improve: s.improver != nil && improve != nil && *improve && models != nil && *models,
			Reindex: reindex != nil && *reindex, Report: report != nil && *report, List: list != nil && *list,
		}
	}
	return out, nil
}
