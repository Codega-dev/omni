package main

import (
	"context"
	"log"
	"reflect"
	"slices"
	"time"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/wikitree"
)

// changedChannel is the ephemeral channel, and the event type, that says what
// the wiki answers has changed. wiki.dsl declares it, roles.txt grants every
// role its subscription, and clients listen with events(types:
// ["wiki.changed"]).
//
// A repository of a group announces on wiki.repo.changed instead (publishFor).
const changedChannel = "wiki.changed"

const (
	// maxEventPaths is the most paths an event lists; with more, it lists none.
	maxEventPaths = 50
	// announceTimeout bounds one publish of the event, so a slow server delays
	// the request that changed something only this long.
	announceTimeout = 5 * time.Second
)

// changeEvent is wiki.changed's payload. It names what changed and never what
// is in it: every subscriber may already list drafts and their paths
// (wiki.drafts.list, wiki.draft.details).
//
// **invariant:** Draft "" is the published branch. Head is the commit the
// change made or was read at, "" when not known. Paths are repository paths,
// absent when there are more than maxEventPaths or they are not known.
type changeEvent struct {
	Draft string   `json:"draft"`
	Head  string   `json:"head,omitempty"`
	Paths []string `json:"paths,omitempty"`
}

// announce publishes wiki.changed.
//
// **Requires:** the new state is already what wiki.tree, wiki.page and the
// draft handlers answer; paths are not used by the caller afterwards.
// **Ensures:** the plugin's own key publishes it, never the caller's. Without
// s.publish (a server built by hand) nothing happens.
// **On error:** logged and dropped. The change stands, and the event is a
// hint: it has no replay.
func (s *server) announce(draft, head string, paths []string) {
	if s.publish == nil {
		return
	}
	slices.Sort(paths)
	paths = slices.Compact(paths)
	if len(paths) > maxEventPaths {
		paths = nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), announceTimeout)
	defer cancel()
	if err := s.publish(ctx, changedChannel, changeEvent{Draft: draft, Head: head, Paths: paths}); err != nil {
		log.Printf("wiki: publish %s: %v", changedChannel, err)
	}
}

// opPaths are the paths a commit's ops touch.
func opPaths(ops []backend.CommitOp) []string {
	out := make([]string, 0, len(ops))
	for _, op := range ops {
		out = append(out, op.Path)
	}
	return out
}

// changedPaths are the paths of the pages that were added, removed or changed
// between two page sets.
func changedPaths(old, next map[string]*wikitree.Page) []string {
	var out []string
	for slug, p := range next {
		if q, ok := old[slug]; !ok || !reflect.DeepEqual(p, q) {
			out = append(out, p.Path)
		}
	}
	for slug, q := range old {
		if _, ok := next[slug]; !ok {
			out = append(out, q.Path)
		}
	}
	return out
}
