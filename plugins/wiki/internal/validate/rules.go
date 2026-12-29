package validate

import (
	"fmt"
	"slices"
	"sort"
	"strings"
)

// Findings runs the rules over page p of the view: front matter, links,
// images and the text the page prints.
//
// **Ensures:** one finding per problem link, in document order; for a file that is
// not a page, what its FileKind finds. Rules:
//   - empty_link (warning): a link with no destination;
//   - broken_link (error): a link to a file the tree does not hold, with a
//     fix when one repair is unambiguous;
//   - broken_anchor (error): a #anchor naming no heading of the page it
//     leads to, with a fix when one heading is the obvious meant one;
//   - unprintable_character (warning): a character of the page's text no
//     bundled font can draw, which prints as an empty box.
//   - conflict_markers (error): the lines git leaves where it could not merge;
//   - translation_differs (warning): a translation built otherwise than the
//     default language's page (translationFinding);
//   - not_a_deck (error) and deck_markup (warning): a deck of slides that
//     cannot be read as one, or a part of it that is not shown as meant.
//
// Of a deck the links, the images and the two rules of its own are checked;
// front matter, #anchors in it and characters are not.
//
// External targets and links inside code are not checked. A character inside
// code is not checked either.
//
// Images are checked by imageFindings (broken_image), what the page holds by
// contentFindings, as far as the wiki's Policy asks, front matter by the
// engine's schema, when it has one, and the page's text by printableFindings.
// The result lists the schema findings first, then the links, images and
// unprintable characters in document order.
func (v *View) Findings(p string) []Finding {
	pg := v.page(p)
	if pg == nil {
		return slices.Clone(v.otherFindings()[p])
	}
	var out []Finding
	if sc := v.snap.schema; sc != nil && !pg.deck {
		out = sc.findings(pg.meta, p)
	}
	var body []Finding
	for _, lk := range pg.Links {
		if f, ok := v.check(p, pg, lk); ok {
			body = append(body, f)
		}
	}
	body = append(body, v.contentFindings(pg)...)
	body = append(body, v.imageFindings(p, pg)...)
	if pg.deck {
		body = append(body, pg.problems...)
	} else {
		body = append(body, printableFindings(pg)...)
		body = append(body, conflictFindings(pg)...)
		if f, ok := v.translationFinding(p, pg); ok {
			body = append(body, f)
		}
	}
	sort.SliceStable(body, func(i, j int) bool {
		if body[i].Line != body[j].Line {
			return body[i].Line < body[j].Line
		}
		return body[i].Column < body[j].Column
	})
	return append(out, body...)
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
		if !hasAnchor || anc == "" || pg.deck {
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
	if res.Away != "" {
		return Finding{}, false
	}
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
	if d := decode(anchor); d != anchor {
		_, ok := ids[d]
		return ok
	}
	return false
}
