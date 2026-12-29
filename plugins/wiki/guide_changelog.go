package main

import (
	"context"
	"fmt"
	"log"
	"path"
	"slices"
	"strings"

	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni-plugin-wiki/internal/wikitree"
)

// owedLog is a guide with changed pages whose own page did not change with them.
type owedLog struct {
	Guide string `json:"guide"`
	Title string `json:"title"`
	// Page is the guide's own page, in the language of the changed pages.
	Page  string   `json:"page"`
	Pages []string `json:"pages"`
}

// changeLogGate refuses to publish a change to pages of a guide without one to the
// guide's own page: nil when there is nothing to ask.
//
// The own page of a guide is the front of its printed book, and in a wiki that turns
// WIKI_GUIDE_CHANGE_LOG on, the place where a reader learns what changed in it. A minor
// correction is not worth a line there, and the publisher can say that nothing else is
// (skip_change_logs).
func (s *server) changeLogGate(ctx context.Context, run publishRun, chk draftCheck) (*publishOutcome, error) {
	if !s.guideChangeLog || run.minor || run.skipLogs {
		return nil, nil
	}
	owed, err := s.owedLogs(ctx, chk.trees)
	if err != nil || len(owed) == 0 {
		return nil, err
	}
	var names []string
	for _, o := range owed {
		names = append(names, o.Page)
	}
	return &publishOutcome{
		Status: statusChangeLog, Draft: run.draft, Head: chk.head, Trunk: chk.trunk, ChangeLogs: owed,
		Message: "The draft changes pages of guides and says nothing about it on " + strings.Join(names, ", ") +
			". Write there what changed, or publish without.",
	}, nil
}

// owedLogs lists, by page, the guides with a page that the draft adds, changes or
// deletes, and an own page in that page's language that the draft leaves as it is. A
// guide without an own page has nowhere to say it.
func (s *server) owedLogs(ctx context.Context, t draftTrees) ([]owedLog, error) {
	changed := map[string]bool{}
	for _, f := range t.changes.Files {
		changed[f.Path] = true
	}
	l := languagesOf(s.scope)
	langs := l.Codes
	if len(langs) == 0 {
		langs = []string{""}
	}
	owed := map[string]*owedLog{} // by guide and own page
	// A page that the draft takes out of a guide is in the published one only.
	for _, tree := range []*validate.Snapshot{t.trunk, t.tree} {
		var all, guides []string
		for f := range tree.Files() {
			switch {
			case strings.HasSuffix(f, ".md"):
				all = append(all, f)
			case isGuide(f):
				guides = append(guides, f)
			}
		}
		slices.Sort(all)
		var failed error
		read := func(f string) ([]byte, bool) {
			version, ok := tree.Files()[f]
			if !ok {
				return nil, false
			}
			raw, err := s.val.Read(ctx, version)
			if err != nil {
				failed = fmt.Errorf("wiki: read %s: %w", f, err)
			}
			return raw, err == nil
		}
		for _, file := range guides {
			for _, lang := range langs {
				g := guideAt(l, file, lang, all, read)
				if g.lang != lang && len(l.Codes) > 0 {
					continue
				}
				own := g.frontPage(file, all)
				if own == "" || changed[own] {
					continue
				}
				entries, _ := g.Resolve(g.lang, g.files)
				for _, e := range entries {
					place := e.Place + e.Intro // an entry has one of them
					if place == "" || !changed[path.Join(g.root, place)] {
						continue
					}
					key := file + "\x00" + own
					if owed[key] == nil {
						owed[key] = &owedLog{Guide: file, Page: own, Title: s.titleOf(ctx, tree, own)}
					}
					if p := path.Join(g.root, place); !slices.Contains(owed[key].Pages, p) {
						owed[key].Pages = append(owed[key].Pages, p)
					}
				}
			}
			if failed != nil {
				return nil, failed
			}
		}
	}
	var out []owedLog
	for _, o := range owed {
		out = append(out, *o)
	}
	slices.SortFunc(out, func(a, b owedLog) int { return strings.Compare(a.Page+"\x00"+a.Guide, b.Page+"\x00"+b.Guide) })
	return out, nil
}

// titleOf is the title of a page of tree, its path when it cannot be read.
func (s *server) titleOf(ctx context.Context, tree *validate.Snapshot, file string) string {
	raw, err := s.val.Read(ctx, tree.Files()[file])
	if err != nil {
		log.Printf("wiki: read %s: %v", file, err)
		return file
	}
	p, err := wikitree.ParsePage(file, raw)
	if err != nil {
		return file
	}
	return p.DisplayTitle()
}
