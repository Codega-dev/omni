package validate

import (
	"fmt"
	"net/url"
	"strings"
)

// Findings runs the link rules over page p of the view.
//
// **Ensures:** one finding per problem link, in document order; none for a
// path that is not a page of the view. Rules:
//   - empty_link (warning): a link with no destination;
//   - broken_link (error): a link to a file the tree does not hold, with a
//     fix when one repair is unambiguous;
//   - broken_anchor (error): a #anchor naming no heading of the page it
//     leads to, with a fix when one heading is the obvious meant one.
//
// External targets, images, and links inside code are not checked.
func (v *View) Findings(p string) []Finding {
	pg := v.page(p)
	if pg == nil {
		return nil
	}
	var out []Finding
	for _, lk := range pg.Links {
		if f, ok := v.check(p, pg, lk); ok {
			out = append(out, f)
		}
	}
	return out
}

func (v *View) check(from string, pg *Parsed, lk Link) (Finding, bool) {
	anchor := Anchor{Kind: AnchorLink, Target: lk.Target, Occurrence: lk.Occurrence}
	base := Finding{Anchor: anchor, Line: lk.Line, Column: lk.Col}

	if lk.Target == "" {
		base.Severity, base.Code = SeverityWarning, CodeEmptyLink
		base.Message = "This link has no destination."
		return base, true
	}
	if external(lk.Target) {
		return Finding{}, false
	}
	written, anc, hasAnchor := splitTarget(lk.Target)
	base.Severity = SeverityError

	// Same-page anchor.
	if written == "" {
		if !hasAnchor || anc == "" {
			return Finding{}, false
		}
		if hasHeading(pg.Headings, anc) {
			return Finding{}, false
		}
		base.Code = CodeBrokenAnchor
		base.Message = fmt.Sprintf("No heading on this page has the anchor #%s.", anc)
		if s, ok := suggestAnchor(anc, pg.Headings); ok {
			base.Fixes = []Fix{{Label: "Change to #" + s, Replace: "#" + s}}
		}
		return base, true
	}

	res := resolve(v, from, lk.Target)
	if res.File == "" {
		base.Code = CodeBrokenLink
		base.Message = fmt.Sprintf("This links to %s, which doesn't exist.", written)
		base.Fixes = res.Fixes
		return base, true
	}
	if !hasAnchor || anc == "" || !strings.HasSuffix(res.File, ".md") {
		return Finding{}, false
	}
	target := v.page(res.File)
	if target == nil || hasHeading(target.Headings, anc) {
		return Finding{}, false
	}
	base.Code = CodeBrokenAnchor
	base.Message = fmt.Sprintf("%s has no heading with the anchor #%s.", res.File, anc)
	if s, ok := suggestAnchor(anc, target.Headings); ok {
		base.Fixes = []Fix{{Label: "Change to #" + s, Replace: written + "#" + s}}
	}
	return base, true
}

// hasHeading reports whether anchor names a heading id, as written or
// percent-decoded.
func hasHeading(ids map[string]string, anchor string) bool {
	if _, ok := ids[anchor]; ok {
		return true
	}
	if d, err := url.PathUnescape(anchor); err == nil {
		_, ok := ids[d]
		return ok
	}
	return false
}
