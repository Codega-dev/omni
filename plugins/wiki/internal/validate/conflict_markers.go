package validate

import (
	"regexp"

	"github.com/yuin/goldmark/ast"
)

// conflictMarkers is what git leaves where it could not merge two versions of
// some lines.
var conflictMarkers = regexp.MustCompile(`(?ms)^<<<<<<<[^\n]*\n.*?^=======\r?\n.*?^>>>>>>>[^\n]*$`)

// conflictFindings runs the conflict_markers rule over a page: one error for
// every merge nobody finished, at its first line. A page that shows the markers
// as code, such as a guide to git, has none.
func conflictFindings(p *Parsed) []Finding {
	found := conflictMarkers.FindAllIndex(p.body, -1)
	if len(found) == 0 {
		return nil
	}
	starts := lineStarts(p.body)
	code := codeSpans(p.doc)
	var out []Finding
next:
	for _, at := range found {
		for _, c := range code {
			if at[0] >= c[0] && at[0] < c[1] {
				continue next
			}
		}
		line, col := position(starts, at[0])
		out = append(out, Finding{
			Severity: SeverityError, Code: CodeConflictMarkers, Line: line, Column: col,
			Anchor:  Anchor{Kind: AnchorFile, Target: string(p.body[at[0]:at[1]])},
			Message: "Two versions of this text are left from a merge. Keep one, and delete the lines that start with <<<<<<<, ======= and >>>>>>>.",
		})
	}
	return out
}

// codeSpans are the byte ranges of the page's code blocks.
func codeSpans(doc ast.Node) [][2]int {
	var out [][2]int
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering || n.Type() != ast.TypeBlock {
			return ast.WalkContinue, nil
		}
		switch n.(type) {
		case *ast.FencedCodeBlock, *ast.CodeBlock:
			if l := n.Lines(); l.Len() > 0 {
				out = append(out, [2]int{l.At(0).Start, l.At(l.Len() - 1).Stop})
			}
			return ast.WalkSkipChildren, nil
		}
		return ast.WalkContinue, nil
	})
	return out
}
