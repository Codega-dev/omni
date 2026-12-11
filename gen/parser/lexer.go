package parser

import "strings"

// lineKind classifies a source line.
type lineKind int

const (
	lineBlank lineKind = iota
	lineComment
	lineTableOpen
	lineSeriesOpen
	lineFileOpen
	lineTicketOpen
	lineRenameOpen
	lineChannelOpen
	lineTableClose
	lineDirective
	lineField
)

// srcLine is one classified source line.
type srcLine struct {
	num    int
	kind   lineKind
	text   string
	tokens []string // set only when kind == lineField
}

// lex splits src into classified lines. It never fails: structural problems
// surface in the parser, which has the context to describe them well.
func lex(src []byte) []srcLine {
	raw := strings.Split(string(src), "\n")
	lines := make([]srcLine, 0, len(raw))
	for i, r := range raw {
		text := strings.TrimSpace(strings.TrimRight(r, "\r"))
		ln := srcLine{num: i + 1, text: text}
		switch {
		case text == "":
			ln.kind = lineBlank
		case strings.HasPrefix(text, "#"):
			ln.kind = lineComment
		case text == "}":
			ln.kind = lineTableClose
		case text == "table" || (strings.HasPrefix(text, "table") && !isIdentByte(text[5])):
			ln.kind = lineTableOpen
		case text == "series" || (strings.HasPrefix(text, "series") && !isIdentByte(text[6])):
			ln.kind = lineSeriesOpen
		case text == "file" || (strings.HasPrefix(text, "file") && !isIdentByte(text[4])):
			ln.kind = lineFileOpen
		case text == "ticket" || (strings.HasPrefix(text, "ticket") && !isIdentByte(text[6])):
			ln.kind = lineTicketOpen
		case text == "rename" || (strings.HasPrefix(text, "rename") && !isIdentByte(text[6])):
			ln.kind = lineRenameOpen
		case text == "channel" || (strings.HasPrefix(text, "channel") && !isIdentByte(text[7])):
			ln.kind = lineChannelOpen
		case strings.HasPrefix(text, "@"):
			ln.kind = lineDirective
		default:
			ln.kind = lineField
			ln.tokens = tokenizeField(text)
		}
		lines = append(lines, ln)
	}
	return lines
}

// isIdentByte reports whether b may appear in an identifier.
func isIdentByte(b byte) bool {
	return b == '_' ||
		(b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9')
}

// tokenizeField splits a field line into tokens. Whitespace separates tokens,
// with two exceptions: a balanced `(...)` group keeps any whitespace inside it
// within the same token — so `enum(a, b)`, `default(now())`, and
// `check(amount > 0)` are each one token — and a `"..."` quoted string is one
// token. A single-quoted literal inside parentheses is skipped whole, so a
// `)` within it does not close the group.
func tokenizeField(s string) []string {
	var tokens []string
	i, n := 0, len(s)
	for i < n {
		for i < n && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= n {
			break
		}
		start := i
		if s[i] == '"' {
			i++
			for i < n && s[i] != '"' {
				i++
			}
			if i < n {
				i++ // include the closing quote
			}
			tokens = append(tokens, s[start:i])
			continue
		}
		depth := 0
	scan:
		for i < n {
			switch c := s[i]; {
			case c == '(':
				depth++
				i++
			case c == ')':
				if depth > 0 {
					depth--
				}
				i++
			case depth > 0 && c == '\'':
				i++
				for i < n && s[i] != '\'' {
					i++
				}
				if i < n {
					i++
				}
			case depth == 0 && (c == ' ' || c == '\t'):
				break scan
			default:
				i++
			}
		}
		tokens = append(tokens, s[start:i])
	}
	return tokens
}
