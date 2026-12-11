package pipeline

import "strings"

// ParagraphParser splits content on blank lines (one or more consecutive
// empty lines). Each paragraph becomes a Level-0 Section with no heading
// hierarchy. Suitable for prose that has no heading structure (chat messages,
// short descriptions, ticket bodies without h-tags).
//
// **invariant:** none — see individual exported symbols.
type ParagraphParser struct{}

func (ParagraphParser) Parse(content []byte) []Section {
	text := string(content)
	// Split on runs of blank lines.
	rawParas := strings.Split(text, "\n\n")

	var out []Section
	line := 1 // 1-based line the current raw paragraph starts on
	for _, p := range rawParas {
		start := line
		// Each split consumed a "\n\n": the paragraph's own newlines plus
		// the two the separator contributes.
		line += strings.Count(p, "\n") + 2

		body := strings.TrimSpace(p)
		if body == "" {
			continue
		}
		// Blank lines trimmed off the front still shift the body's first line.
		lead := strings.Count(p[:strings.Index(p, body)], "\n")
		out = append(out, Section{
			Content:   body,
			StartLine: start + lead,
			EndLine:   start + lead + strings.Count(body, "\n"),
		})
	}
	return out
}
