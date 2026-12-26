package main

import (
	"context"
	"log"
	"path"
	"slices"
	"strings"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/manifest"
	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni-plugin-wiki/internal/wikitree"
)

// This file is the guides of a wiki that are files of their own (manifest.Ext): where
// they are read, and the menu they make instead of the folders. A page can be a guide
// too, but only for printing (pdf_handlers.go).

// guideFile is the text of a guide file at one version.
type guideFile struct {
	version string
	text    []byte
}

// listAll lists the pages of a store, and its other files where the store lists those.
func listAll(ctx context.Context, src backend.Reader) (pages, others []backend.FileMeta, err error) {
	if store, ok := src.(backend.Store); ok {
		if blobs, ok := backend.As[backend.Blobs](store, backend.CapBlobs); ok {
			l, err := blobs.Listing(ctx)
			return l.Pages, l.Assets, err
		}
	}
	pages, err = src.List(ctx)
	return pages, nil, err
}

// loadGuides reads the guide files among files, by path. One that is in have at the same
// version is not read again. One that cannot be read is left out and logged.
func loadGuides(ctx context.Context, src backend.Reader, files []backend.FileMeta, have map[string]guideFile) map[string]guideFile {
	known := map[string]guideFile{}
	for _, g := range have {
		known[g.version] = g
	}
	out := map[string]guideFile{}
	for _, f := range files {
		if !strings.HasSuffix(f.Path, manifest.Ext) {
			continue
		}
		g, ok := known[f.Version]
		if !ok || f.Version == "" {
			raw, err := src.Read(ctx, f.Path)
			if err != nil {
				log.Printf("wiki: read %s: %v", f.Path, err)
				continue
			}
			g = guideFile{f.Version, raw}
		}
		out[f.Path] = g
	}
	return out
}

// guideIn is a guide file read in one language of the wiki.
type guideIn struct {
	manifest.Manifest
	// root is the folder its paths are relative to, "" for the wiki's own.
	root string
	// lang is the language, "" in a wiki with one.
	lang string
	// files are the pages under root, relative to it.
	files []string
}

// guideAt reads the guide at file in a language of l. all are the wiki's pages, and read
// gives the text of a guide file.
//
// **Ensures:** a guide in a language folder is in that language, whatever lang is.
func guideAt(l validate.Languages, file, lang string, all []string, read func(string) ([]byte, bool)) guideIn {
	g := guideIn{lang: lang}
	if folder, code := l.Folder(file); folder != "" {
		g.root, g.lang = folder, code
	} else if len(l.Codes) > 0 {
		g.root = path.Join(l.Dir, lang)
	}
	for _, p := range all {
		if g.root == "" {
			g.files = append(g.files, p)
		} else if rel, ok := strings.CutPrefix(p, g.root+"/"); ok {
			g.files = append(g.files, rel)
		}
	}
	text, _ := read(file)
	m, _ := manifest.Parse(text)
	g.Manifest = m.Inline(file, read)
	return g
}

// frontPage is the page of the guide at file itself, "" when it has none: the page with
// the guide's name in the language folder, else beside the guide. In both it may end in
// the language.
func (g guideIn) frontPage(file string, all []string) string {
	stem := strings.TrimSuffix(file, manifest.Ext)
	name, _ := manifest.Parse([]byte(path.Base(stem) + ".md"))
	if found, _ := name.Resolve(g.lang, g.files); len(found) > 0 {
		return path.Join(g.root, found[0].Place)
	}
	for _, e := range append(validate.Endings(g.lang), "") {
		if p := stem + e + ".md"; slices.Contains(all, p) {
			return p
		}
	}
	return ""
}

// guideMenu is the menu that the wiki's guide files make: a node for each, with its
// sections and pages in its own order. Guides themselves are in the order of their front
// pages. Pages and sections that a language does not have are left out, and so is a guide
// with nothing in it.
//
// An editor (hidden) also gets a last node with the pages that no guide has, in their
// folders; readers find those by search and by links only.
//
// **Requires:** guides is not empty.
func guideMenu(l validate.Languages, lang string, pages map[string]*wikitree.Page, guides map[string]guideFile, hidden bool) []*wikitree.PageNode {
	all := make([]string, 0, len(pages))
	for _, p := range pages {
		all = append(all, p.Path)
	}
	slices.Sort(all)
	read := func(file string) ([]byte, bool) { g, ok := guides[file]; return g.text, ok }
	at := func(file string) *wikitree.Page { return pages[strings.TrimSuffix(file, ".md")] }
	listed := map[string]bool{}

	var nodes []*wikitree.PageNode
	for file := range guides {
		if folder, code := l.Folder(file); folder != "" && !strings.EqualFold(code, lang) {
			continue
		}
		g := guideAt(l, file, lang, all, read)
		own := g.frontPage(file, all)
		node := &wikitree.PageNode{Guide: file, Collapsed: true}
		if p := at(own); own != "" && p != nil && (hidden || !p.Meta.Hidden) {
			listed[own] = true
			node.Slug, node.Page, node.Title, node.Weight, node.Hidden = p.Slug, p.Path, p.DisplayTitle(), p.Meta.Weight, p.Meta.Hidden
			node.Collapsed = !p.Meta.Expanded
		} else if own != "" && p != nil {
			continue // its own page hides the guide
		} else {
			node.Title = guideTitle(l, file, all, at, read)
		}

		in := []*wikitree.PageNode{node} // the sections we are in, by depth
		entries, _ := g.Resolve(g.lang, g.files)
		for _, e := range entries {
			in = in[:e.Level]
			n := &wikitree.PageNode{Title: e.Section}
			place := e.Place
			if e.Section != "" {
				n.Collapsed, place = true, e.Intro
			}
			if place != "" {
				p := at(path.Join(g.root, place))
				listed[p.Path] = true
				if p.Meta.Hidden && !hidden {
					n.Hidden = true // taken out below, with what is under it
				} else {
					n.Slug, n.Title, n.Hidden = p.Slug, p.DisplayTitle(), p.Meta.Hidden
					if e.Section != "" {
						n.Page, n.Collapsed = p.Path, !p.Meta.Expanded
					}
				}
			}
			parent := in[len(in)-1]
			parent.Children = append(parent.Children, n)
			if e.Section != "" {
				in = append(in, n)
			}
		}
		prune(node, hidden)
		if node.Slug != "" || len(node.Children) > 0 {
			nodes = append(nodes, node)
		}
	}
	// The map's order is random, and equal titles stay as they are.
	slices.SortFunc(nodes, func(a, b *wikitree.PageNode) int { return strings.Compare(a.Guide, b.Guide) })
	nodes = wikitree.Merge(nodes)

	if hidden {
		rest := map[string]*wikitree.Page{}
		for slug, p := range pages {
			if !listed[p.Path] {
				rest[slug] = p
			}
		}
		if left := folderMenu(l, lang, rest, true); len(left) > 0 {
			nodes = append(nodes, &wikitree.PageNode{Title: "Not in a guide", Hidden: true, Collapsed: true, Unlisted: true, Children: left})
		}
	}
	return nodes
}

// prune takes out what is hidden, unless hidden, and sections with no page in them.
func prune(n *wikitree.PageNode, hidden bool) {
	n.Children = slices.DeleteFunc(n.Children, func(c *wikitree.PageNode) bool {
		prune(c, hidden)
		return c.Hidden && !hidden || c.Slug == "" && len(c.Children) == 0
	})
}

// guideTitle names a guide without a page of its own in the language: as its page in the
// default language does, else by its file.
func guideTitle(l validate.Languages, file string, all []string, at func(string) *wikitree.Page, read func(string) ([]byte, bool)) string {
	if len(l.Codes) > 0 {
		if own := guideAt(l, file, l.Codes[0], all, read).frontPage(file, all); own != "" {
			return at(own).DisplayTitle()
		}
	}
	return wikitree.Titleize(strings.TrimSuffix(path.Base(file), manifest.Ext))
}
