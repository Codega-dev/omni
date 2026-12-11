package pipeline

import "strings"

// LengthParser treats the entire document as a single flat section and
// returns it as a Level-0 Section with no title. The Chunker then applies
// N/M splitting as needed. Use this as the default for tickets, log excerpts,
// and any content without meaningful structural boundaries.
//
// **invariant:** none — see individual exported symbols.
type LengthParser struct{}

func (LengthParser) Parse(content []byte) []Section {
	raw := string(content)
	body := strings.TrimSpace(raw)
	if body == "" {
		return nil
	}
	start := 1 + strings.Count(raw[:strings.Index(raw, body)], "\n")
	return []Section{{
		Content:   body,
		StartLine: start,
		EndLine:   start + strings.Count(body, "\n"),
	}}
}
