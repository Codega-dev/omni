package pdf

import (
	"html"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/ricochet2200/glimmer/core"
	"github.com/ricochet2200/glimmer/editors"
)

// preparedPage is one page ready to be drawn.
type preparedPage struct {
	page  Page
	name  string // the place the page declares
	level int    // the level of its title heading
	root  editors.Node
}

// clampLevel keeps a heading level within 1 to 6.
func clampLevel(l int) int { return min(max(l, 1), 6) }

// preparePage parses pg, puts its title over its text with the page's own
// headings below it, and puts alternative text where a picture cannot show.
func preparePage(flavor editors.MarkdownFlavor, pics *pictures, pg Page, i int) preparedPage {
	p := preparedPage{page: pg, name: pg.Place, level: clampLevel(pg.Level), root: flavor.Parse(pg.Markdown)}
	if p.name == "" {
		p.name = "page-" + strconv.Itoa(i+1)
	}
	replaceMissing(p.root, pics)
	if pg.Title == "" {
		return p
	}
	for j, n := range p.root.Children() {
		if headingLevel(n) == 0 {
			continue
		}
		if strings.EqualFold(plainText(n), strings.Join(strings.Fields(pg.Title), " ")) {
			p.root.RemoveChildAt(j)
		}
		break // only the first heading can repeat the title
	}
	if top := shallowest(p.root); top > 0 && top <= p.level {
		shiftHeadings(p.root, p.level+1-top)
	}
	title := editors.NewParagraphNode()
	title.SetAttr("headerLevel", p.level)
	title.AppendChild(editors.NewTextRunNode(pg.Title))
	p.root.InsertChildAt(0, title)
	return p
}

// headingLevel is n's heading level, 0 when n is not a heading.
func headingLevel(n editors.Node) int {
	l, _ := n.Attr("headerLevel").(int)
	return l
}

// shallowest is the lowest heading level under n, 0 when it has no heading.
func shallowest(n editors.Node) int {
	top := headingLevel(n)
	for _, c := range n.Children() {
		if l := shallowest(c); l > 0 && (top == 0 || l < top) {
			top = l
		}
	}
	return top
}

// shiftHeadings moves every heading under n deeper by levels, never past 6.
func shiftHeadings(n editors.Node, by int) {
	if l := headingLevel(n); l > 0 {
		n.SetAttr("headerLevel", clampLevel(l+by))
	}
	for _, c := range n.Children() {
		shiftHeadings(c, by)
	}
}

var backslashEscape = regexp.MustCompile("\\\\([!-/:-@\\[-`{-~])")

// plainText is a heading's text as paper shows it, on one line.
func plainText(n editors.Node) string {
	var b strings.Builder
	for _, c := range n.Children() {
		b.WriteString(c.Text())
	}
	s := html.UnescapeString(backslashEscape.ReplaceAllString(b.String(), "$1"))
	return strings.Join(strings.Fields(s), " ")
}

// replaceMissing swaps every picture under n that cannot show for its
// alternative text. A table keeps its cells as markdown, so theirs are
// rewritten there.
func replaceMissing(n editors.Node, pics *pictures) {
	for i, c := range n.Children() {
		eb, ok := c.(*editors.EmbedNode)
		if !ok {
			replaceMissing(c, pics)
			continue
		}
		switch kind, _ := eb.Attr("kind").(string); kind {
		case "image":
			address, _ := eb.Attr("url").(string)
			if pics.shows(address) {
				continue
			}
			alt, _ := eb.Attr("alt").(string)
			text := editors.NewTextRunNode(alt)
			if link, ok := eb.Attr("linkURL").(string); ok {
				text.SetAttr("linkURL", link)
			}
			n.ReplaceChild(i, text)
		case "table":
			if grid, ok := eb.Attr("grid").(map[string]any); ok {
				eb.SetAttr("grid", replaceInGrid(grid, pics))
			}
		}
	}
}

// cellImage matches a code span, which is kept, or an image with its
// alternative text and address.
var cellImage = regexp.MustCompile("`[^`]*`" +
	`|!\[((?:\\.|[^\[\]\\])*)\]\(\s*(<[^<>]*>|(?:\\.|\([^\s()]*\)|[^\s()\\])*)(?:\s+(?:"[^"]*"|'[^']*'))?\s*\)`)

// replaceInGrid is a table's grid with the cells' missing pictures replaced.
func replaceInGrid(v map[string]any, pics *pictures) map[string]any {
	var walk func(any) any
	walk = func(v any) any {
		switch t := v.(type) {
		case string:
			if !strings.Contains(t, "![") {
				return t
			}
			return cellImage.ReplaceAllStringFunc(t, func(m string) string {
				if strings.HasPrefix(m, "`") {
					return m
				}
				parts := cellImage.FindStringSubmatch(m)
				if pics.shows(strings.Trim(parts[2], "<>")) {
					return m
				}
				return parts[1]
			})
		case []any:
			out := make([]any, len(t))
			for i, e := range t {
				out[i] = walk(e)
			}
			return out
		case map[string]any:
			out := make(map[string]any, len(t))
			for k, e := range t {
				out[k] = walk(e)
			}
			return out
		}
		return v
	}
	return walk(v).(map[string]any)
}

// linkIndex resolves the links of a document's pages.
type linkIndex struct {
	pages    map[string]string // a path a link may name -> the page's place
	headings map[string]bool   // the places headings declare
}

func newLinkIndex(pages []Page) *linkIndex {
	x := &linkIndex{pages: map[string]string{}, headings: map[string]bool{}}
	for _, pg := range pages {
		if pg.Place != "" {
			x.pages[strings.TrimPrefix(path.Clean(pg.Place), "/")] = pg.Place
		}
	}
	return x
}

func (x *linkIndex) addHeading(place string) { x.headings[place] = true }

// find is the place of the page that a path written on the page at from
// names, "" when the document has no such page. The forms are the wiki's: the
// file itself, a page without its extension, and a folder page.
func (x *linkIndex) find(from, written string) string {
	if decoded, err := url.PathUnescape(written); err == nil {
		written = decoded
	}
	var p string
	if strings.HasPrefix(written, "/") {
		p = strings.TrimPrefix(path.Clean(written), "/")
	} else {
		p = path.Join(path.Dir(strings.TrimPrefix(from, "/")), written)
	}
	if p == ".." || strings.HasPrefix(p, "../") {
		return ""
	}
	forms := []string{p, p + ".md", p + "/_index.md", p + "/index.md", strings.TrimSuffix(p, ".md")}
	if p == "" || p == "." {
		forms = []string{"_index.md", "index.md"}
	}
	for _, f := range forms {
		if place, ok := x.pages[f]; ok {
			return place
		}
	}
	return ""
}

// resolver is editors.PrintOptions.Link for the page at from: web and mail
// addresses stay, a page of the document becomes its place, and anything else
// is left as plain text.
func (x *linkIndex) resolver(from string) func(string) (string, string) {
	return func(href string) (string, string) {
		href = strings.TrimSpace(href)
		kind := core.ClassifyLink(href).Kind
		if kind == core.LinkExternal {
			return href, ""
		}
		written, fragment, _ := strings.Cut(href, "#")
		var target string
		switch {
		case kind == core.LinkAnchor:
			target = from
		case kind == core.LinkInternal && !hasScheme(written):
			target = x.find(from, written)
		}
		if target == "" {
			return "", ""
		}
		if fragment != "" {
			if decoded, err := url.PathUnescape(fragment); err == nil {
				fragment = decoded
			}
			if place := target + "#" + slug(fragment); x.headings[place] {
				return "", place
			}
		}
		return "", target
	}
}

// hasScheme reports whether a link's path starts with a URI scheme.
func hasScheme(s string) bool {
	first, _, _ := strings.Cut(s, "/")
	return strings.Contains(first, ":")
}

// slug is the name glimmer gives a heading's text in a place.
func slug(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case r == ' ':
			b.WriteByte('-')
		case unicode.IsLetter(r), unicode.IsDigit(r), r == '-', r == '_':
			b.WriteRune(r)
		}
	}
	return b.String()
}
