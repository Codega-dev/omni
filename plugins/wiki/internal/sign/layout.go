package sign

import (
	"strings"

	"example.com/omni-plugin-wiki/internal/frontmatter"
)

// signedKey is the front matter key that holds completed signatures.
const signedKey = "signed"

// layout is a page cut into the pieces that can be edited one at a time and
// put back together byte for byte.
//
// **invariant:** when has is true, bom+open+inner+closing+rest is the page.
type layout struct {
	has                       bool
	bom, open, inner, closing string
	rest                      string // blank gap and body
	eol                       string // line ending the block is written with
}

// split lays out src.
//
// **Ensures:** has is false, and the other fields are empty except rest, when
// src has no complete front matter block; then rest is src.
func split(src []byte) layout {
	parts, ok := frontmatter.Split(src)
	if !ok {
		return layout{rest: string(src)}
	}
	block := parts.Block
	open := strings.IndexByte(block, '\n') + 1
	body := block[open:]
	closeAt := strings.LastIndexByte(strings.TrimSuffix(body, "\n"), '\n') + 1
	l := layout{
		has: true, bom: parts.BOM, open: block[:open],
		inner: body[:closeAt], closing: body[closeAt:],
		rest: parts.Gap + parts.Body, eol: "\n",
	}
	if strings.HasSuffix(strings.TrimSuffix(l.open, "\n"), "\r") {
		l.eol = "\r\n"
	}
	return l
}

// join puts a layout back together.
func (l layout) join() []byte {
	return []byte(l.bom + l.open + l.inner + l.closing + l.rest)
}

// span is one top-level key of a front matter block: its line, and every line
// that belongs to its value, as byte offsets into the inner text. end is
// exclusive and includes the last line's terminator.
type span struct {
	name       string
	start, end int
}

// scanKeys finds the top-level keys of a block's inner text by their lines.
//
// A key line starts in column 0 and has a colon followed by a space or the
// end of the line. A value runs to the next key line, less any blank lines and
// column-0 comments at its end, which stay with whatever follows. Sequence
// items written in column 0 under a key belong to that key. The scan reads
// lines only, so it gives an answer for text that is not valid YAML too.
//
// **Ensures:** spans are in file order and do not overlap.
func scanKeys(inner string) []span {
	var spans []span
	for off := 0; off < len(inner); {
		end := len(inner)
		if nl := strings.IndexByte(inner[off:], '\n'); nl >= 0 {
			end = off + nl + 1
		}
		if name, ok := keyName(inner[off:end]); ok {
			if n := len(spans); n > 0 {
				spans[n-1].end = trimTail(inner, spans[n-1].start, off)
			}
			spans = append(spans, span{name: name, start: off})
		}
		off = end
	}
	if n := len(spans); n > 0 {
		spans[n-1].end = trimTail(inner, spans[n-1].start, len(inner))
	}
	return spans
}

// trimTail moves end back over the blank lines and column-0 comments that
// close a value, never past its first line.
func trimTail(inner string, start, end int) int {
	for end > start {
		cut := strings.LastIndexByte(inner[start:end-1], '\n')
		if cut < 0 {
			break
		}
		ls := start + cut + 1
		line := inner[ls:end]
		if strings.TrimSpace(line) != "" && line[0] != '#' {
			break
		}
		end = ls
	}
	return end
}

// keyName reports the key a line starts, if it starts one.
func keyName(line string) (string, bool) {
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return "", false
	}
	switch c := line[0]; c {
	case ' ', '\t', '#', '{', '[', '?', '|', '>':
		return "", false
	case '-':
		if len(line) == 1 || line[1] == ' ' || line[1] == '\t' {
			return "", false
		}
	case '"', '\'':
		i := 1
		for i < len(line) {
			if c == '"' && line[i] == '\\' {
				i += 2
				continue
			}
			if line[i] == c {
				if c == '\'' && i+1 < len(line) && line[i+1] == '\'' {
					i += 2
					continue
				}
				break
			}
			i++
		}
		if i >= len(line) {
			return "", false
		}
		rest := strings.TrimLeft(line[i+1:], " \t")
		if rest == "" || rest[0] != ':' || (len(rest) > 1 && rest[1] != ' ' && rest[1] != '\t') {
			return "", false
		}
		return line[1:i], true
	}
	for i := 0; i < len(line); i++ {
		if line[i] == ':' && (i+1 == len(line) || line[i+1] == ' ' || line[i+1] == '\t') {
			name := strings.TrimRight(line[:i], " \t")
			return name, name != ""
		}
	}
	return "", false
}

// signedSpans lists the `signed` keys of a layout.
func (l layout) signedSpans() []span {
	var out []span
	for _, s := range scanKeys(l.inner) {
		if s.name == signedKey {
			out = append(out, s)
		}
	}
	return out
}

// withoutSpans returns inner with the given spans cut out.
func withoutSpans(inner string, cut []span) string {
	var b strings.Builder
	at := 0
	for _, s := range cut {
		b.WriteString(inner[at:s.start])
		at = s.end
	}
	b.WriteString(inner[at:])
	return b.String()
}

// withEOL rewrites every line ending of s to eol.
func withEOL(s, eol string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	if eol == "\n" {
		return s
	}
	return strings.ReplaceAll(s, "\n", eol)
}
