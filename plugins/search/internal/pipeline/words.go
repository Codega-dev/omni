package pipeline

import (
	"regexp"
	"strings"
)

// This file is what markdown is to an embedder. The vectors of a passage are to be about
// what it says, and an address, a tag or a table's bars say nothing.

var (
	mdImage = regexp.MustCompile(`!\[([^\]]*)\]\((?:[^()\n]|\([^()\n]*\))*\)`)
	mdLink  = regexp.MustCompile(`\[([^\]]*)\]\((?:[^()\n]|\([^()\n]*\))*\)`)
	mdTag   = regexp.MustCompile(`(?s)</?[A-Za-z][^>\n]*>|<!--.*?-->`)
	// A table's rule, under its header.
	mdTableRule = regexp.MustCompile(`^\s*\|?\s*:?-+:?\s*(?:\|\s*:?-+:?\s*)*\|?\s*$`)
)

// markdownWords is a passage of markdown for the embedder:
//
//   - a picture is its description and a link its text;
//   - HTML tags and comments are left out;
//   - a table's row says which column each value is in ("Flour: Rye. Oven: 230."), as the
//     header is far from the last rows;
//   - a mermaid diagram is what its nodes and arrows say ("Mix to Bake: when risen");
//   - other code stays as it is.
func markdownWords(text string) string {
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	var header []string
	fence, mermaid := "", false
	names := map[string]string{}
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if fence != "" {
			switch {
			case strings.HasPrefix(t, fence) && strings.Trim(t, fence[:1]) == "":
				if fence = ""; !mermaid {
					out = append(out, line)
				}
			case mermaid:
				if s := mermaidWords(t, names); s != "" {
					out = append(out, s)
				}
			default:
				out = append(out, line)
			}
			continue
		}
		if fenceMarker(line) {
			info := strings.TrimLeft(t, t[:1])
			fence = t[:len(t)-len(info)]
			if mermaid = strings.HasPrefix(strings.TrimSpace(info), "mermaid"); !mermaid {
				out = append(out, line)
			}
			continue
		}
		line = mdImage.ReplaceAllString(line, "$1")
		line = mdLink.ReplaceAllString(line, "$1")
		line = mdTag.ReplaceAllString(line, " ")
		switch cells := tableCells(line); {
		case cells == nil:
			header = nil
		case header == nil && i+1 < len(lines) && strings.Contains(lines[i+1], "-") && mdTableRule.MatchString(lines[i+1]):
			header = cells
			continue
		case header != nil && mdTableRule.MatchString(line):
			continue
		case header != nil:
			line = rowWords(header, cells)
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// tableCells is the cells of a table's row, nil for a line that is none.
func tableCells(line string) []string {
	t := strings.TrimSpace(line)
	if len(t) < 2 || t[0] != '|' {
		return nil
	}
	t = strings.ReplaceAll(strings.TrimSuffix(t[1:], "|"), `\|`, "\x00")
	cells := strings.Split(t, "|")
	for i, c := range cells {
		cells[i] = strings.TrimSpace(strings.ReplaceAll(c, "\x00", "|"))
	}
	return cells
}

func rowWords(header, cells []string) string {
	var out []string
	for i, c := range cells {
		switch {
		case c == "":
		case i < len(header) && header[i] != "":
			out = append(out, header[i]+": "+c+".")
		default:
			out = append(out, c+".")
		}
	}
	return strings.Join(out, " ")
}

var (
	// A node with its label: a[Text], a("Text"), a{Text}.
	mermaidNode  = regexp.MustCompile(`([\pL\pN_-]+)\s*(?:\[+|\(+|\{+)[/\\"\s]*([^\]\)\}"]+?)[/\\"\s]*(?:\]+|\)+|\}+)+`)
	mermaidArrow = regexp.MustCompile(`\s*(?:--|==|-\.)\s+([^-=.|>]+?)\s*(?:-+>|=+>|\.->)\s*|\s*(?:-+>>[+-]?|<?--+[>xo]?|<?==+>?|<?-\.+->?)\s*(?:\|([^|]*)\|)?\s*`)
	// Lines that set the drawing up and say nothing of what is drawn.
	mermaidSetup = regexp.MustCompile(`^(?:%%.*|(?:graph|flowchart|direction)\b.*|end|(?:style|classDef|class|click|linkStyle)\s.*|\w+Diagram(?:-v2)?|participant\s+\w+|autonumber|gantt|pie|mindmap)$`)
)

// mermaidWords is what a line of a diagram says. names holds the labels of nodes that
// lines before it gave.
func mermaidWords(line string, names map[string]string) string {
	line = strings.TrimSuffix(strings.TrimSpace(line), ";")
	if line == "" || mermaidSetup.MatchString(line) {
		return ""
	}
	line = mdTag.ReplaceAllString(line, " ")
	line = mermaidNode.ReplaceAllStringFunc(line, func(m string) string {
		p := mermaidNode.FindStringSubmatch(m)
		names[p[1]] = p[2]
		return p[1]
	})
	arrows := mermaidArrow.FindAllStringSubmatchIndex(line, -1)
	if arrows == nil {
		return named(strings.TrimPrefix(line, "subgraph "), names)
	}
	var out []string
	from := named(line[:arrows[0][0]], names)
	for i, a := range arrows {
		end := len(line)
		if i+1 < len(arrows) {
			end = arrows[i+1][0]
		}
		to := line[a[1]:end]
		// A sequence diagram has its message after a colon.
		to, said, _ := strings.Cut(to, ":")
		to = named(to, names)
		for _, g := range []int{2, 4} {
			if a[g] >= 0 {
				said = line[a[g]:a[g+1]]
			}
		}
		s := from + " to " + to
		if said = strings.TrimSpace(said); said != "" {
			s += ": " + said
		}
		if !strings.ContainsAny(s[len(s)-1:], ".?!") {
			s += "."
		}
		out = append(out, s)
		from = to
	}
	return strings.Join(out, " ")
}

func named(id string, names map[string]string) string {
	id = strings.TrimSpace(id)
	if n := names[id]; n != "" {
		return n
	}
	return id
}
