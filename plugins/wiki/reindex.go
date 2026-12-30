package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
)

// upkeepHandlers are for whoever looks after the wiki, not for writing in it. They come
// with wiki_publisher's wildcard, and wiki_editor does not name them.
var upkeepHandlers = []string{"wiki.reindex", "wiki.search.reports"}

// reindex serves wiki.reindex: every published page goes to the search index again,
// and what the index holds of pages that are gone leaves it. A reload sends only what
// changed since the plugin started, so this is for an index that is not what it should
// be: the search plugin was away or was set up anew, or a page was deleted while this
// plugin was not running.
//
// **Ensures:** the index goes on answering with what it has; each page is replaced when
// its turn comes. The answer does not wait for that.
// **On no index:** an error (WIKI_SEARCH_REPO_ID is "-").
func (s *server) reindex(ctx context.Context, _ []byte) ([]byte, error) {
	if s.searchClient == nil {
		return nil, errors.New("wiki: this wiki has no search index")
	}
	if !s.isLoaded() {
		return nil, s.waitingErr()
	}
	if err := s.searchClient.ensureRepo(ctx); err != nil {
		return nil, fmt.Errorf("wiki: register with the search plugin: %w", err)
	}
	indexed, err := s.searchClient.invalidate(ctx)
	if err != nil {
		return nil, fmt.Errorf("wiki: ask the search plugin to start over: %w", err)
	}
	old := make(map[string]string, len(indexed))
	for _, slug := range indexed {
		old[slug] = "" // no page's hash, so the page is sent
	}
	s.mu.Lock()
	pages := s.pages
	hashes := computeHashes(pages)
	s.hashes = maps.Clone(hashes)
	s.mu.Unlock()
	log.Printf("wiki: sending %d pages to the search index again", len(hashes))
	go s.syncSearch(old, hashes, pages)
	return json.Marshal(map[string]any{"ok": true, "pages": len(hashes), "message": fmt.Sprintf("Its %d pages go to the index again.", len(hashes))})
}

// invalidate has the search plugin forget that it knows the wiki's pages, and names
// those it has.
func (c *searchClient) invalidate(ctx context.Context) ([]string, error) {
	var out struct {
		Documents []string `json:"documents"`
	}
	err := c.call(ctx, "search.repo.invalidate", map[string]any{"repo_id": c.repoID}, &out)
	return out.Documents, err
}
