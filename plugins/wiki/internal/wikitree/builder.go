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
// directory navigates to the index page).
func BuildTree(pages map[string]*Page) []*PageNode {
	type dirMeta struct {
		title  string
		weight float64
		slug   string // slug of the index page, "" if no index
	}

	// Pass 1: collect directory metadata from index pages.
	dirs := map[string]*dirMeta{}
	for slug, page := range pages {
		parts := strings.Split(slug, "/")
		last := parts[len(parts)-1]
		if last != "index" && last != "_index" {
			continue
		}
		parentPath := strings.Join(parts[:len(parts)-1], "/")
		title := page.Meta.Title
		if title == "" && len(parts) >= 2 {
			title = titleize(parts[len(parts)-2])
		}
		dirs[parentPath] = &dirMeta{
			title:  title,
			weight: page.Meta.Weight,
			slug:   slug,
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

		if last == "index" || last == "_index" {
			continue // directory metadata only, not a leaf page
		}

		parent := strings.Join(parts[:len(parts)-1], "/")
		title := page.Meta.Title
		if title == "" {
			title = extractH1(page.Body)
		}
		if title == "" {
			title = titleize(last)
		}
		node := &PageNode{
			Slug:   slug,
			Title:  title,
			Weight: page.Meta.Weight,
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
			var slug string
			if meta != nil {
				title = meta.title
				weight = meta.weight
				slug = meta.slug
			}
			if title == "" {
				title = titleize(parts[len(parts)-1])
			}

			dirNode := &PageNode{
				Slug:     slug,
				Title:    title,
				Weight:   weight,
				Children: build(subDir),
			}
			result = append(result, dirNode)
		}

		sortNodes(result)
		return result
	}

	return build("")
}

// sortNodes sorts in place: weighted entries first (ascending weight > 0),
// then unweighted (weight <= 0) alphabetically by title.
func sortNodes(nodes []*PageNode) {
	sort.SliceStable(nodes, func(i, j int) bool {
		a, b := nodes[i], nodes[j]
		aw := a.Weight > 0
		bw := b.Weight > 0
		switch {
		case aw && bw:
			return a.Weight < b.Weight
		case aw:
			return true
		case bw:
			return false
		default:
			return a.Title < b.Title
		}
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

// titleize converts a slug segment into a readable title:
// "getting-started" → "Getting Started".
func titleize(s string) string {
	s = strings.NewReplacer("-", " ", "_", " ").Replace(s)
	words := strings.Fields(s)
	for i, w := range words {
		if len(w) > 0 {
			words[i] = strings.ToUpper(w[:1]) + w[1:]
		}
	}
	return strings.Join(words, " ")
}
