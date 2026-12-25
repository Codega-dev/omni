package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"example.com/omni/plugin"
)

// graphClient runs a GraphQL document on omni under whatever credential the
// context chose (plugin.AsCaller); *plugin.Client is the real one.
type graphClient interface {
	Execute(ctx context.Context, query string, vars map[string]any) (json.RawMessage, error)
}

// accessQuery asks the server's own permission engine, about whoever sends it,
// the question the plugin proxy asks before relaying each handler.
const accessQuery = `query {
  read: canPerform(resource: "handler:wiki.page", action: "invoke")
  edit: canPerform(resource: "handler:wiki.save_many", action: "invoke")
  publish: canPerform(resource: "handler:wiki.draft.publish", action: "invoke")
}`

// wikiAccess is wiki.access's answer.
type wikiAccess struct {
	Read    bool `json:"read"`
	Edit    bool `json:"edit"`
	Publish bool `json:"publish"`
}

// access is wiki.access: what the caller may do, so a client can choose a
// read-only mode without probing. It is advice for the client only: nothing
// decides on it, and every handler keeps its own grant.
//
// **Requires:** a request with a caller token (a person or a service account).
// **Ensures:** read, edit and publish are the server's canPerform answers for
// invoking wiki.page, wiki.save_many and wiki.draft.publish; edit is false on a
// store with no commit capability, publish on one with no publish capability.
// **invariant:** the question is asked with the caller's delegated token, never
// the plugin's own key, whose grants are not the caller's.
// **On error:** no caller token is NOT_ALLOWED with nothing sent; a failed or
// incomplete answer from the server is an error, never a guess.
func (s *server) access(ctx context.Context, _ []byte) ([]byte, error) {
	callerCtx, err := plugin.AsCaller(ctx)
	if err != nil {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "wiki: wiki.access answers only a request with a caller token")
	}
	if s.graph == nil {
		return nil, errors.New("wiki: access has no client for the caller's request")
	}
	raw, err := s.graph.Execute(callerCtx, accessQuery, nil)
	if err != nil {
		return nil, fmt.Errorf("wiki: ask what the caller may do: %w", err)
	}
	var got struct {
		Read    *bool `json:"read"`
		Edit    *bool `json:"edit"`
		Publish *bool `json:"publish"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		return nil, fmt.Errorf("wiki: decode what the caller may do: %w", err)
	}
	if got.Read == nil || got.Edit == nil || got.Publish == nil {
		return nil, errors.New("wiki: the server did not say what the caller may do")
	}
	_, noCommit := s.committer()
	_, noPublish := s.publisher()
	return json.Marshal(wikiAccess{
		Read:    *got.Read,
		Edit:    *got.Edit && noCommit == nil,
		Publish: *got.Publish && noPublish == nil,
	})
}
