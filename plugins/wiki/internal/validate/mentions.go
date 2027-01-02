package validate

import (
	"bytes"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

// Mention is a name that a text may use for a page, and the address a link to that
// page gets.
type Mention struct {
	Name, Target string
}

// LinkMentions returns src with a link on the first mention of each target, and how many
// it made. Names match whole words, in any case, and where one name is part of another
// the longer one counts.
//
// **Requires:** src is markdown without front matter; every Target is fit for a link's
// parentheses.
// **Ensures:** nothing but links is added. What is in a link, a heading, an image's
// description, code or HTML stays as it is, and so does a target that src links to
// already.
func LinkMentions(src []byte, names []Mention) ([]byte, int) {
	doc := pageMarkdown.Parser().Parse(text.NewReader(src))
	linked := map[string]bool{}
	var spans []text.Segment
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.Link:
			linked[string(n.Destination)] = true
			return ast.WalkSkipChildren, nil
		case *ast.Heading, *ast.Image, *ast.AutoLink, *ast.CodeSpan, *ast.RawHTML:
			return ast.WalkSkipChildren, nil
		case *ast.Text:
			// Text that a sign cuts in two ("R&D plan") is one stretch again.
			if k := len(spans) - 1; k >= 0 && n.PreviousSibling() != nil && n.PreviousSibling().Kind() == ast.KindText && spans[k].Stop == n.Segment.Start {
				spans[k].Stop = n.Segment.Stop
			} else {
				spans = append(spans, n.Segment)
			}
		}
		return ast.WalkContinue, nil
	})
	byLength := slices.Clone(names)
	slices.SortStableFunc(byLength, func(a, b Mention) int { return len(b.Name) - len(a.Name) })

	type found struct {
		from, to int
		target   string
	}
	var all []found
	for _, name := range byLength {
		if name.Name == "" || linked[name.Target] {
			continue
		}
		for _, sp := range spans {
			at := mentionIn(src[sp.Start:sp.Stop], name.Name, func(a, b int) bool {
				return !slices.ContainsFunc(all, func(f found) bool { return sp.Start+a < f.to && f.from < sp.Start+b })
			})
			if at < 0 {
				continue
			}
			all = append(all, found{sp.Start + at, sp.Start + at + len(name.Name), name.Target})
			linked[name.Target] = true
			break
		}
	}
	slices.SortFunc(all, func(a, b found) int { return a.from - b.from })
	var out bytes.Buffer
	last := 0
	for _, f := range all {
		out.Write(src[last:f.from])
		out.WriteString("[" + string(src[f.from:f.to]) + "](" + f.target + ")")
		last = f.to
	}
	out.Write(src[last:])
	return out.Bytes(), len(all)
}

// mentionIn is where name stands in s as words of its own, in a place that free takes,
// or -1.
func mentionIn(s []byte, name string, free func(from, to int) bool) int {
	word := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' }
	for at := 0; at+len(name) <= len(s); {
		_, size := utf8.DecodeRune(s[at:])
		end := at + len(name)
		if strings.EqualFold(string(s[at:end]), name) {
			before, _ := utf8.DecodeLastRune(s[:at])
			after, _ := utf8.DecodeRune(s[end:])
			if (at == 0 || !word(before)) && (end == len(s) || !word(after)) && free(at, end) {
				return at
			}
		}
		at += size
	}
	return -1
}
