package pipeline

import (
	"strings"
)

// MarkdownParser extracts sections by scanning ATX headings (lines starting
// with one or more `#` characters). Each heading opens a new section whose
// content is everything until the next heading of equal or higher level.
// Text before the first heading is emitted as a Level-0 section so it is
// not silently dropped.
//
// **invariant:** none — see individual exported symbols.
type MarkdownParser struct{}

func (MarkdownParser) Parse(content []byte) []Section {
	lines := strings.Split(string(content), "\n")

	type pending struct {
		level     int
		parents   []string
		title     string
		body      []string
		startLine int // 1-based line the section opens on
	}

	flush := func(p pending, endLine int) Section {
		text := strings.TrimSpace(strings.Join(p.body, "\n"))
		kind := ""
		if text == "" {
			text = p.title // heading with no body: use the title as content
		}
		if p.level > 0 {
			kind = "heading"
		}
		parents := make([]string, len(p.parents))
		copy(parents, p.parents)
		return Section{
			Level:     p.level,
			Parents:   parents,
			Title:     p.title,
			Content:   text,
			StartLine: p.startLine,
			EndLine:   endLine,
			Kind:      kind,
		}
	}

	// ancestor stack: index = level-1; value = title
	stack := make([]string, 6)

	var cur *pending
	var out []Section

	// inFence tracks ``` / ~~~ code spans across lines; see the loop.
	inFence := false

	for i, line := range lines {
		lineNo := i + 1 // 1-based, matching editors and go/token
		// A heading marker inside a fenced code block is example text, not
		// structure: web docs fence samples containing `## usage` constantly,
		// and each one used to open a phantom section.
		if fenceMarker(line) {
			inFence = !inFence
		}
		level, title, ok := parseHeading(line)
		if ok && !inFence {
			if cur != nil {
				s := flush(*cur, lineNo-1)
				if s.Content != "" {
					out = append(out, s)
				}
			}
			// Update ancestor stack: clear levels >= current, set current.
			for i := level - 1; i < 6; i++ {
				stack[i] = ""
			}
			stack[level-1] = title

			var parents []string
			for i := 0; i < level-1; i++ {
				if stack[i] != "" {
					parents = append(parents, stack[i])
				}
			}
			cur = &pending{level: level, parents: parents, title: title, startLine: lineNo}
		} else {
			if cur == nil {
				cur = &pending{level: 0, startLine: lineNo}
			}
			cur.body = append(cur.body, line)
		}
	}
	if cur != nil {
		s := flush(*cur, len(lines))
		if s.Content != "" {
			out = append(out, s)
		}
	}
	return out
}

// fenceMarker reports whether the line opens or closes a fenced code
// block: ``` or ~~~ as the first non-space run. Info strings after the
// run still count as a fence line.
func fenceMarker(line string) bool {
	t := strings.TrimLeft(line, " \t")
	for _, m := range []string{"```", "~~~"} {
		if strings.HasPrefix(t, m) {
			return true
		}
	}
	return false
}

// parseHeading detects ATX headings: one-to-six `#` characters followed by a
// space and the heading text. Returns (level, title, true) or (0, "", false).
func parseHeading(line string) (int, string, bool) {
	if len(line) == 0 || line[0] != '#' {
		return 0, "", false
	}
	level := 0
	for level < len(line) && level < 6 && line[level] == '#' {
		level++
	}
	if level >= len(line) || line[level] != ' ' {
		return 0, "", false
	}
	title := strings.TrimSpace(line[level+1:])
	if title == "" {
		return 0, "", false
	}
	return level, title, true
}
