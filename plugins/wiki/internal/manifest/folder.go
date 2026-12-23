package manifest

import (
	"path"
	"strings"

	"example.com/omni-plugin-wiki/internal/pdf"
	"example.com/omni-plugin-wiki/internal/wikitree"
)

// Folder lays out the folder node slug of the sidebar tree as pdf entries in
// sidebar order: the folder's own page (_index.md or index.md) first at level
// 1, then its pages at level 2, then each sub-folder as a section one level
// deeper whose intro is that sub-folder's own page, with its pages and
// sub-folders following recursively. Hidden nodes are not in the tree that
// wikitree.BuildTree returns and are therefore not included. An unknown slug
// gives nil.
func Folder(nodes []*wikitree.PageNode, slug string, pages map[string]*wikitree.Page) []pdf.Entry {
	want := folderSlug(slug)
	node := findFolder(nodes, want)
	if node == nil {
		return nil
	}
	var entries []pdf.Entry
	if own := ownPage(node, pages); own != nil {
		entries = append(entries, pageEntry(own, node.Title, 1))
	}
	appendFolder(&entries, node, 1, pages)
	return entries
}

// appendFolder adds the children of node, whose own heading is at level:
// first its pages one level deeper in sidebar order, then its sub-folders as
// sections one level deeper in sidebar order, whose own page is their intro,
// recursing into their children.
func appendFolder(out *[]pdf.Entry, node *wikitree.PageNode, level int, pages map[string]*wikitree.Page) {
	for _, child := range node.Children {
		if isFolderNode(child) {
			continue
		}
		if p := lookupPage(child, pages); p != nil {
			*out = append(*out, pageEntry(p, child.Title, level+1))
		}
	}
	for _, child := range node.Children {
		if !isFolderNode(child) {
			continue
		}
		section := pdf.Entry{Level: level + 1, Section: child.Title}
		if own := ownPage(child, pages); own != nil {
			section.Intro = ownPlace(own)
			section.Title = child.Title
			section.Markdown = string(own.Body)
		}
		*out = append(*out, section)
		appendFolder(out, child, level+1, pages)
	}
}

func pageEntry(p *wikitree.Page, title string, level int) pdf.Entry {
	return pdf.Entry{
		Level:    level,
		Place:    ownPlace(p),
		Title:    title,
		Markdown: string(p.Body),
	}
}

func ownPlace(p *wikitree.Page) string {
	if p.Path != "" {
		return p.Path
	}
	return p.Slug + ".md"
}

// lookupPage is the page node's entry in pages, matched by slug.
func lookupPage(node *wikitree.PageNode, pages map[string]*wikitree.Page) *wikitree.Page {
	if node == nil || node.Slug == "" {
		return nil
	}
	return pages[node.Slug]
}

// ownPage is a folder node's own page, taken from its index page slug or, for
// a folder without a slug, from index.md or _index.md in its directory.
func ownPage(node *wikitree.PageNode, pages map[string]*wikitree.Page) *wikitree.Page {
	if p := lookupPage(node, pages); p != nil {
		return p
	}
	dir := folderDir(node)
	if dir == "" {
		if p := pages["index"]; p != nil {
			return p
		}
		return pages["_index"]
	}
	if p := pages[dir+"/index"]; p != nil {
		return p
	}
	return pages[dir+"/_index"]
}

// isFolderNode reports whether n is a folder in the sidebar tree.
func isFolderNode(n *wikitree.PageNode) bool {
	if len(n.Children) > 0 {
		return true
	}
	_, ok := trimIndexSlug(n.Slug)
	return ok
}

// findFolder searches the tree for the folder whose directory path is want.
func findFolder(nodes []*wikitree.PageNode, want string) *wikitree.PageNode {
	for _, n := range nodes {
		if isFolderNode(n) && folderDir(n) == want {
			return n
		}
		if found := findFolder(n.Children, want); found != nil {
			return found
		}
	}
	return nil
}

// folderSlug is the directory path of a folder given either its directory or
// its index page slug.
func folderSlug(s string) string {
	s = strings.TrimSuffix(s, "/")
	if d, ok := trimIndexSlug(s); ok {
		return d
	}
	return s
}

// trimIndexSlug reports whether slug names an index page and gives its folder
// directory, "" at the top level.
func trimIndexSlug(slug string) (dir string, ok bool) {
	if slug == "index" || slug == "_index" {
		return "", true
	}
	switch {
	case strings.HasSuffix(slug, "/index"):
		return strings.TrimSuffix(slug, "/index"), true
	case strings.HasSuffix(slug, "/_index"):
		return strings.TrimSuffix(slug, "/_index"), true
	}
	return "", false
}

// folderDir is the directory path of a folder node. A folder with no own page
// has no slug, so its directory comes from its children.
func folderDir(n *wikitree.PageNode) string {
	if d, ok := trimIndexSlug(n.Slug); ok {
		return d
	}
	for _, c := range n.Children {
		if isFolderNode(c) {
			if d := folderDir(c); d != "" {
				if parent := path.Dir(d); parent != "." {
					return parent
				}
				return ""
			}
			continue
		}
		if c.Slug != "" {
			if parent := path.Dir(c.Slug); parent != "." {
				return parent
			}
			return ""
		}
	}
	return ""
}
