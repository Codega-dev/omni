package validate

import (
	"crypto/sha256"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/ricochet2200/glimmer/editors"
	"github.com/yuin/goldmark/ast"
)

// Codes of the rules about what a page holds.
const (
	// CodeOutsideImage is a picture from a site the wiki does not take pictures
	// from (error).
	CodeOutsideImage = "outside_image"
	// CodeInlineImage is a picture a change puts into the text itself, as a data:
	// address (error).
	CodeInlineImage = "inline_image"
	// CodeUnknownIcon is an icon address that names no icon (error).
	CodeUnknownIcon = "unknown_icon"
	// CodeHiddenHTML is a tag no page shows (warning).
	CodeHiddenHTML = "hidden_html"
	// CodeStrayBackslash is a paragraph that ends in a "\", which prints (warning).
	CodeStrayBackslash = "stray_backslash"
)

// Policy is what a wiki lets its pages hold. The zero Policy lets them hold
// anything.
type Policy struct {
	// OnlyImageHosts turns on outside_image: pictures and embeds come from the
	// wiki itself and from ImageHosts, a host standing for its subdomains too.
	OnlyImageHosts bool
	ImageHosts     []string
	// NoInlineImages turns on inline_image.
	NoInlineImages bool
	// Icons are the names an icon address may have. Empty turns unknown_icon off.
	Icons []string
	// OwnIcons says Icons has the icons of sets too, whose names have a "/". Without
	// it such a name is not checked: only the app that shows the page knows its sets.
	OwnIcons bool
}

// WithPolicy holds pages to p.
func WithPolicy(p Policy) Option {
	slices.Sort(p.Icons)
	return func(e *Engine) { e.policy = p }
}

// contentFindings runs the rules about what page pg holds, but for the one about
// a change (see inlineImages).
func (v *View) contentFindings(pg *Parsed) []Finding {
	var out []Finding
	p := v.snap.policy
	for _, im := range pg.Images {
		f := Finding{
			Severity: SeverityError, Line: im.Line, Column: im.Col,
			Anchor: Anchor{Kind: AnchorImage, Target: im.Target, Occurrence: im.Occurrence},
		}
		if host, outside := imageHost(im.Target); p.OnlyImageHosts && outside && !p.allows(host) {
			f.Code = CodeOutsideImage
			from := host
			if from == "" {
				from = "another site"
			}
			f.Message = "This picture comes from " + from + ", which may not show it to every reader. Save it in the wiki and use that copy."
			out = append(out, f)
		}
		if name, ok := p.unknownIcon(im.Target); ok {
			f.Code = CodeUnknownIcon
			f.Message = fmt.Sprintf("There is no icon named %q.", name)
			for _, n := range nearestIcons(name, p.Icons) {
				to := "icon:" + n + im.Target[len("icon:")+len(name):]
				f.Fixes = append(f.Fixes, Fix{Label: "Change to " + to, Replace: to})
			}
			out = append(out, f)
		}
	}
	return append(out, hiddenFindings(pg)...)
}

// imageHost is the host a picture comes from. outside is false for one of the
// wiki and for an address that is no web address.
func imageHost(target string) (host string, outside bool) {
	low := strings.ToLower(target)
	if !strings.HasPrefix(low, "//") && !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") {
		return "", false
	}
	u, err := url.Parse(target)
	if err != nil {
		return "", true
	}
	return strings.ToLower(u.Hostname()), true
}

func (p Policy) allows(host string) bool {
	return host != "" && slices.ContainsFunc(p.ImageHosts, func(h string) bool {
		h = strings.ToLower(h)
		return host == h || strings.HasSuffix(host, "."+h)
	})
}

// unknownIcon is the name in an icon address that names no icon.
func (p Policy) unknownIcon(target string) (name string, unknown bool) {
	rest, ok := strings.CutPrefix(target, "icon:")
	if !ok || len(p.Icons) == 0 {
		return "", false
	}
	name, _, _ = strings.Cut(rest, "?")
	if strings.Contains(name, "/") && !p.OwnIcons {
		return "", false
	}
	_, known := slices.BinarySearch(p.Icons, name)
	return name, !known
}

const maxIconFixes = 3

// nearestIcons are the names somebody who wrote want most likely meant, the
// likeliest first: the same name written another way, one a slip or two away, or
// one that has want in it.
func nearestIcons(want string, names []string) []string {
	plain := func(s string) string {
		return strings.Map(func(r rune) rune {
			switch r {
			case ' ', '-', '.', '_':
				return '_'
			}
			return r
		}, strings.ToLower(s))
	}
	type near struct {
		name string
		far  int
	}
	want = plain(want)
	if len(want) < 2 {
		return nil
	}
	slips := 1
	if len(want) >= 5 {
		slips = 2
	}
	var found []near
	for _, n := range names {
		p := plain(n)
		d := levenshtein(want, p)
		switch {
		case d <= slips:
			found = append(found, near{n, d})
		case len(want) >= 3 && (strings.Contains(p, want) || len(p) >= 3 && strings.Contains(want, p)):
			found = append(found, near{n, slips + d})
		}
	}
	slices.SortStableFunc(found, func(a, b near) int { return a.far - b.far })
	var out []string
	for _, f := range found[:min(len(found), maxIconFixes)] {
		out = append(out, f.name)
	}
	return out
}

// hiddenFindings finds what a page does not show as its author wrote it: a tag that
// is no element or draws nothing (`<your name>`), and a "\" that ends a paragraph,
// where it breaks no line and prints. Code shows both as they are.
//
// The rules are the ones the editor runs as a page is typed, for files that come
// by git.
func hiddenFindings(pg *Parsed) []Finding {
	if pg.doc == nil { // no markdown
		return nil
	}
	var out []Finding
	starts := lineStarts(pg.body)
	seen := map[string]int{}
	add := func(code, target, message string, off int) {
		line, col := position(starts, off)
		out = append(out, Finding{
			Severity: SeverityWarning, Code: code, Message: message, Line: line, Column: col,
			Anchor: Anchor{Kind: AnchorText, Target: target, Occurrence: seen[target]},
		})
		seen[target]++
	}
	html := func(source string, off int) {
		if tag, ok := editors.FirstHiddenTag(source); ok {
			add(CodeHiddenHTML, tag, clip(tag)+" looks like an HTML tag, so the page does not show it.", off+max(0, strings.Index(source, tag)))
		}
	}
	_ = ast.Walk(pg.doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.RawHTML:
			if n.Segments.Len() > 0 {
				html(string(n.Segments.Value(pg.body)), n.Segments.At(0).Start)
			}
		case *ast.HTMLBlock:
			if n.Lines().Len() > 0 {
				source := string(n.Lines().Value(pg.body))
				if n.HasClosure() {
					source += string(n.ClosureLine.Value(pg.body))
				}
				html(source, n.Lines().At(0).Start)
			}
		case *ast.Paragraph, *ast.TextBlock, *ast.Heading:
			if off, ok := strayBackslash(n, pg.body); ok {
				add(CodeStrayBackslash, `\`, `This paragraph ends with a \, which the page prints.`, off)
			}
		}
		return ast.WalkContinue, nil
	})
	return out
}

// strayBackslash is where block ends in a "\" that nothing escapes.
func strayBackslash(block ast.Node, src []byte) (off int, ok bool) {
	last := block.LastChild()
	for last != nil && last.LastChild() != nil {
		if _, code := last.(*ast.CodeSpan); code {
			return 0, false
		}
		last = last.LastChild()
	}
	t, ok := last.(*ast.Text)
	if !ok || t.IsRaw() {
		return 0, false
	}
	text := string(t.Segment.Value(src))
	n := len(text) - len(strings.TrimRight(text, `\`))
	return t.Segment.Stop - 1, n%2 == 1
}

func clip(s string) string {
	if r := []rune(s); len(r) > 60 {
		return string(r[:57]) + "…"
	}
	return s
}

// maxTarget is how much of a data: address a finding names. The rest is the
// picture, which the client has.
const maxTarget = 64

// inlineImages finds the pictures a change puts into the text of page p. One the
// wiki has in its text anywhere already is not new: editing, moving, splitting or
// translating a page that holds pictures is not where they came from.
func inlineImages(before, after *View, p string) []Finding {
	pg := after.page(p)
	if pg == nil || !after.snap.policy.NoInlineImages {
		return nil
	}
	var out []Finding
	var had map[[sha256.Size]byte]bool
	seen := map[string]int{}
	for _, im := range pg.Images {
		sum, ok := inlineImage(im.Target)
		if !ok {
			continue
		}
		target := im.Target
		if len(target) > maxTarget {
			target = target[:maxTarget] + "…"
		}
		nth := seen[target]
		seen[target]++
		if had == nil {
			had = before.inlineImages()
		}
		if had[sum] {
			continue
		}
		out = append(out, Finding{
			Severity: SeverityError, Code: CodeInlineImage, New: true, Line: im.Line, Column: im.Col,
			Anchor:  Anchor{Kind: AnchorImage, Target: target, Occurrence: nth},
			Message: "This picture is part of the page's text, which makes the page slow to open, search and compare. Save it as a file and show that.",
		})
	}
	return out
}

// inlineImages are the pictures in the text of the view's pages.
func (v *View) inlineImages() map[[sha256.Size]byte]bool {
	out := map[[sha256.Size]byte]bool{}
	for _, p := range v.Pages() {
		pg := v.page(p)
		if pg == nil {
			continue
		}
		for _, im := range pg.Images {
			if sum, ok := inlineImage(im.Target); ok {
				out[sum] = true
			}
		}
	}
	return out
}

// inlineImage tells one picture in the text from another, whatever its lines
// were wrapped at.
func inlineImage(target string) (sum [sha256.Size]byte, ok bool) {
	if len(target) < len("data:image/") || !strings.EqualFold(target[:len("data:image/")], "data:image/") {
		return sum, false
	}
	return sha256.Sum256([]byte(strings.Join(strings.Fields(target), ""))), true
}
