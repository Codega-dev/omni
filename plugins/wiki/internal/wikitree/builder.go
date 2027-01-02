package wikitree

import (
	"bytes"
	"sort"
	"strings"
)

// BuildTree converts a slug→Page map into a sorted tree of PageNodes for the
// sidebar. Hierarchy comes from directory structure; display order comes from
// the weight/order front matter field (ascending; 0 = unweighted, sorted
// alphabetically after weighted entries).
//
// index.md and _index.md in a directory become that directory's own node
// (their title and weight apply to the directory entry, and clicking the
// directory navigates to the index page). With both, _index.md is the folder's
// page and index.md is left out, named in the node's ShadowedPage. A deck,
// _index.ss, is the page of a folder that has neither. The root's page is no
// node: see RootPage.
//
// Pages whose front matter says hidden (or bookHidden) are left out, and a
// hidden folder page leaves out the whole folder; a folder with no page of its
// own and nothing visible inside is left out too. BuildTreeFor keeps them.
func BuildTree(pages map[string]*Page) []*PageNode {
	return BuildTreeFor(pages, false)
}

// BuildTreeFor is BuildTree with the choice of showing hidden pages. With
// includeHidden they stay in the tree, marked Hidden, so an editor or a draft
// reviewer sees every page; nothing is left out.
//
// **Requires:** pages values are non-nil.
// **Ensures:** the page set is unchanged; the same pages always give the
// same tree.
func BuildTreeFor(pages map[string]*Page, includeHidden bool) []*PageNode {
	return BuildFolder(pages, "", includeHidden)
}

// BuildFolder is BuildTreeFor for what is in the folder dir only, "" for the root.
// The folder itself is no node; slugs and paths stay whole.
func BuildFolder(pages map[string]*Page, dir string, includeHidden bool) []*PageNode {
	type dirMeta struct {
		title    string
		weight   float64
		slug     string // slug of the index page, "" if no index
		hidden   bool
		expanded bool
		page     string
		shadowed string
	}

	// Pass 1: collect directory metadata from index pages.
	dirs := map[string]*dirMeta{}
	for slug, page := range pages {
		parts := strings.Split(slug, "/")
		last := parts[len(parts)-1]
		if !isIndex(last) {
			continue
		}
		parentPath := strings.Join(parts[:len(parts)-1], "/")
		own, shadowed := ownPage(pages, parentPath)
		if own != page {
			continue
		}
		title := page.Meta.Title
		if title == "" && len(parts) >= 2 {
			title = Titleize(parts[len(parts)-2])
		}
		dirs[parentPath] = &dirMeta{
			title:    title,
			weight:   page.Meta.Weight,
			slug:     slug,
			hidden:   page.Meta.Hidden,
			expanded: page.Meta.Expanded,
			page:     page.Path,
			shadowed: shadowed,
		}
	}

	// Pass 2: register all intermediate directories and collect leaf children.
	leafChildren := map[string][]*PageNode{} // dir path → leaf nodes
	seenDirs := map[string]bool{"": true}    // "" = root is always present
	dirChildPaths := map[string][]string{}   // dir path → direct sub-dir paths

	for slug, page := range pages {
		parts := strings.Split(slug, "/")
		last := parts[len(parts)-1]

		// Register each ancestor directory.
		for i := 1; i < len(parts); i++ {
			d := strings.Join(parts[:i], "/")
			if !seenDirs[d] {
				seenDirs[d] = true
				parent := strings.Join(parts[:i-1], "/")
				dirChildPaths[parent] = append(dirChildPaths[parent], d)
			}
		}

		if isIndex(last) {
			continue // directory metadata only, not a leaf page
		}

		parent := strings.Join(parts[:len(parts)-1], "/")
		if page.Meta.Hidden && !includeHidden {
			continue
		}
		node := &PageNode{
			Slug:   slug,
			Title:  page.DisplayTitle(),
			Weight: page.Meta.Weight,
			Hidden: page.Meta.Hidden,
		}
		leafChildren[parent] = append(leafChildren[parent], node)
	}

	// Recursively build the tree.
	var build func(dir string) []*PageNode
	build = func(dir string) []*PageNode {
		var result []*PageNode
		result = append(result, leafChildren[dir]...)

		for _, subDir := range dirChildPaths[dir] {
			meta := dirs[subDir]
			parts := strings.Split(subDir, "/")

			var title string
			var weight float64
			var slug, page, shadowed string
			hidden, expanded := false, false
			if meta != nil {
				title = meta.title
				weight = meta.weight
				slug, page, shadowed = meta.slug, meta.page, meta.shadowed
				hidden, expanded = meta.hidden, meta.expanded
			}
			if hidden && !includeHidden {
				continue
			}
			if title == "" {
				title = Titleize(parts[len(parts)-1])
			}

			children := build(subDir)
			if slug == "" && len(children) == 0 && !includeHidden {
				continue // no page of its own and nothing visible inside
			}
			dirNode := &PageNode{
				Slug:         slug,
				Title:        title,
				Weight:       weight,
				Hidden:       hidden,
				Collapsed:    !expanded,
				Children:     children,
				Folder:       subDir,
				Page:         page,
				ShadowedPage: shadowed,
			}
			result = append(result, dirNode)
		}

		sortNodes(result)
		return result
	}

	return build(dir)
}

// RootPage is the root folder's own page (_index.md, else index.md, else _index.ss) as a node
// with no children, or nil when there is none. A hidden one is left out unless
// includeHidden, as in BuildTreeFor; it hides nothing else.
//
// **Requires:** pages values are non-nil.
func RootPage(pages map[string]*Page, includeHidden bool) *PageNode {
	return FolderPage(pages, "", includeHidden)
}

// FolderPage is RootPage for the folder dir, taken as a root of its own.
func FolderPage(pages map[string]*Page, dir string, includeHidden bool) *PageNode {
	p, shadowed := ownPage(pages, dir)
	if p == nil || (p.Meta.Hidden && !includeHidden) {
		return nil
	}
	title := p.Meta.Title
	if title == "" {
		title = p.heading()
	}
	if title == "" {
		title = "Home"
	}
	return &PageNode{
		Slug: p.Slug, Title: title, Weight: p.Meta.Weight, Hidden: p.Meta.Hidden,
		Page: p.Path, ShadowedPage: shadowed,
	}
}

// ownPage is the page of the folder dir ("" = root): _index, else index, else
// the deck _index.ss, else nil. shadowed is the path of the next of them, which
// the first displaces.
func ownPage(pages map[string]*Page, dir string) (own *Page, shadowed string) {
	if dir != "" {
		dir += "/"
	}
	for _, name := range []string{"_index", "index", deckIndex} {
		switch p := pages[dir+name]; {
		case p == nil:
		case own == nil:
			own = p
		case shadowed == "":
			shadowed = p.Path
		}
	}
	return own, shadowed
}

// Merge is the nodes of several trees as one level, in display order.
func Merge(trees ...[]*PageNode) []*PageNode {
	var out []*PageNode
	for _, t := range trees {
		out = append(out, t...)
	}
	sortNodes(out)
	return out
}

// sortNodes sorts in place: weighted entries first (ascending weight > 0),
// then unweighted (weight <= 0). Equals go by title, in either case alike, and then
// by slug: the pages come from a map, and without a last word their order would
// change from one build to the next.
func sortNodes(nodes []*PageNode) {
	sort.SliceStable(nodes, func(i, j int) bool {
		a, b := nodes[i], nodes[j]
		aw := a.Weight > 0
		bw := b.Weight > 0
		if aw != bw {
			return aw
		}
		if aw && a.Weight != b.Weight {
			return a.Weight < b.Weight
		}
		if at, bt := strings.ToLower(a.Title), strings.ToLower(b.Title); at != bt {
			return at < bt
		}
		return a.Slug < b.Slug
	})
}

// extractH1 returns the text of the first top-level heading, or "".
func extractH1(body []byte) string {
	for _, line := range bytes.Split(body, []byte("\n")) {
		s := strings.TrimSpace(string(line))
		if strings.HasPrefix(s, "# ") {
			return strings.TrimSpace(s[2:])
		}
	}
	return ""
}

// Titleize converts a slug segment into a readable title:
// "getting-started" → "Getting Started".
func Titleize(s string) string {
	s = strings.NewReplacer("-", " ", "_", " ").Replace(s)
	words := strings.Fields(s)
	for i, w := range words {
		if len(w) > 0 {
			words[i] = strings.ToUpper(w[:1]) + w[1:]
		}
	}
	return strings.Join(words, " ")
}
