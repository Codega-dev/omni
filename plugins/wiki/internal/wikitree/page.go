// Package wikitree builds and represents the sidebar page tree for the wiki
// plugin. Pages are discovered by walking a store; their hierarchy
// comes from directory structure, and display metadata comes from GLFM front
// matter.
//
// **invariant:** Slug is the forward-slash-separated relative path of a page
// without its .md extension; it is unique within a given tree.
package wikitree

import (
	"path"
	"path/filepath"
	"strings"

	"example.com/omni-plugin-wiki/internal/frontmatter"
)

// Page is a parsed wiki markdown file.
type Page struct {
	Slug string // e.g. "setup/install"
	Path string // e.g. "setup/install.md"
	Meta frontmatter.Meta
	// Front is what stands before Body in the file, the front matter: Front and
	// Body together are the file.
	Front string
	Body  []byte // content after front matter stripped
	// Version is the content-source version token (backend.FileMeta.Version)
	// of the file this page was parsed from. reload carries it so a later
	// reload can reuse this page when List reports the same version, skipping
	// the download. Set by the caller after ParsePage; ParsePage leaves it "".
	Version string
}

// PageNode is one entry in the sidebar tree returned to clients.
type PageNode struct {
	Slug   string  `json:"slug"`
	Title  string  `json:"title"`
	Weight float64 `json:"weight,omitempty"`
	// Hidden marks a page or folder whose front matter hides it from the
	// menu. It appears only in the editor view of the tree (BuildTreeFor with
	// includeHidden); the served tree leaves hidden pages out.
	Hidden bool `json:"hidden,omitempty"`
	// Collapsed is set on folder nodes that start collapsed, which is every
	// folder unless its page says bookCollapseSection: false. Absent on pages
	// and on folders that start open.
	Collapsed bool        `json:"collapsed,omitempty"`
	Children  []*PageNode `json:"children,omitempty"`
	// Folder is the path of a folder node's folder ("guides"). Absent on pages.
	Folder string `json:"folder,omitempty"`
	// Page is the path of a folder node's own page ("guides/_index.md"), set
	// on folders that have one and on the root page. Absent on other pages.
	Page string `json:"page,omitempty"`
	// ShadowedPage is the path of the folder's index.md when it has _index.md
	// too: the folder page is _index.md, and index.md is in no node.
	ShadowedPage string `json:"shadowed_page,omitempty"`
	// Guide is the path of the guide file ("crew.manifest") a node of the menu's first
	// level was made from. The nodes in it are the guide's sections and pages: a section
	// has no Folder, and a page may be in several guides.
	Guide string `json:"guide,omitempty"`
	// Unlisted marks the node that holds, in their folders, the pages no guide has. It
	// is no folder itself.
	Unlisted bool `json:"unlisted,omitempty"`
}

// ParsePage parses raw markdown file content into a Page.
// path is the file's relative path within the content source (e.g. "docs/setup.md").
func ParsePage(path string, raw []byte) (*Page, error) {
	meta, body, err := frontmatter.Extract(raw)
	if err != nil {
		return nil, err
	}
	return &Page{
		Slug:  slugOf(path),
		Path:  path,
		Meta:  meta,
		Front: string(raw[:len(raw)-len(body)]),
		Body:  body,
	}, nil
}

// DisplayTitle is the page's name in a menu: its title, else its first heading, else its
// file's name.
func (p *Page) DisplayTitle() string {
	if p.Meta.Title != "" {
		return p.Meta.Title
	}
	if h := extractH1(p.Body); h != "" {
		return h
	}
	name := path.Base(p.Slug)
	if dir := path.Dir(p.Slug); dir != "." && (name == "_index" || name == "index") {
		name = path.Base(dir)
	}
	return Titleize(name)
}

// At is the page as the file at path has it when that file has the same bytes:
// p itself when path is its own.
func (p *Page) At(path string) *Page {
	if path == p.Path {
		return p
	}
	q := *p
	q.Path, q.Slug = path, slugOf(path)
	return &q
}

func slugOf(path string) string {
	return filepath.ToSlash(strings.TrimSuffix(path, ".md"))
}
