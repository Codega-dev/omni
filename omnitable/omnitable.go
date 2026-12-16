package omnitable

import (
	"fmt"
	"strings"
)

// Fence is the info string of the fenced code block that carries an omni-table
// block.
const Fence = "omni-table"

// Block describes one omni-table fenced block: the query kind to run, the
// columns to render, and the parameters that configure it.
type Block struct {
	Query     string
	Component string
	Columns   []string
	Ancestors bool
	Params    map[string]string
}

// Placement is one omni-table fenced block located within a document.
type Placement struct {
	Start int
	End   int
	Body  string
	Block Block
	Err   error
}

// splitList parses a comma-separated list, optionally wrapped in brackets.
func splitList(s string) []string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func openFence(line string) bool {
	t := strings.TrimSpace(line)
	if !strings.HasPrefix(t, "```") {
		return false
	}
	rest := strings.TrimLeft(t, "`")
	return strings.TrimSpace(rest) == Fence
}

func isClosingFence(line string) bool {
	t := strings.TrimSpace(line)
	if !strings.HasPrefix(t, "```") {
		return false
	}
	rest := strings.TrimLeft(t, "`")
	return strings.TrimSpace(rest) == ""
}

// Parse turns a fence body into a Block.
func Parse(body string) (Block, error) {
	block := Block{Ancestors: true, Params: map[string]string{}}
	lines := strings.Split(body, "\n")
	for i, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			return Block{}, fmt.Errorf("omni-table line %d: %q is not key: value", i+1, line)
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		switch key {
		case "query":
			block.Query = value
		case "component":
			block.Component = value
		case "columns":
			block.Columns = splitList(value)
		case "ancestors":
			if value != "true" && value != "false" {
				return Block{}, fmt.Errorf("omni-table: ancestors must be true or false, got %q", value)
			}
			block.Ancestors = value == "true"
		default:
			block.Params[key] = value
		}
	}
	if block.Query == "" {
		return Block{}, fmt.Errorf("omni-table: missing required key %q", "query")
	}
	if block.Query == "requirements" && strings.TrimSpace(block.Component) == "" {
		return Block{}, fmt.Errorf("omni-table: query %q requires a component", "requirements")
	}
	return block, nil
}

// Find locates every omni-table fenced block in doc.
func Find(doc string) []Placement {
	lines := strings.Split(doc, "\n")
	starts := make([]int, len(lines))
	off := 0
	for i := range lines {
		starts[i] = off
		off += len(lines[i])
		if i < len(lines)-1 {
			off++
		}
	}
	var placements []Placement
	i := 0
	for i < len(lines) {
		if openFence(lines[i]) {
			j := i + 1
			for j < len(lines) && !isClosingFence(lines[j]) {
				j++
			}
			if j >= len(lines) {
				body := strings.Join(lines[i+1:], "\n")
				placements = append(placements, Placement{
					Start: starts[i],
					End:   len(doc),
					Body:  body,
					Err:   fmt.Errorf("omni-table: unterminated fence"),
				})
				break
			}
			body := strings.Join(lines[i+1:j], "\n")
			block, err := Parse(body)
			end := starts[j] + len(lines[j])
			placements = append(placements, Placement{
				Start: starts[i],
				End:   end,
				Body:  body,
				Block: block,
				Err:   err,
			})
			i = j + 1
			continue
		}
		i++
	}
	if placements == nil {
		placements = []Placement{}
	}
	return placements
}

// Materialize replaces each omni-table fenced block in doc with the text
// returned by render for that block.
func Materialize(doc string, render func(Block) (string, error)) string {
	placements := Find(doc)
	if len(placements) == 0 {
		return doc
	}
	var b strings.Builder
	pos := 0
	for _, p := range placements {
		b.WriteString(doc[pos:p.Start])
		if p.Err != nil {
			fmt.Fprintf(&b, "> ⚠ omni-table block could not be parsed: %v\n", p.Err)
		} else {
			text, err := render(p.Block)
			if err != nil {
				fmt.Fprintf(&b, "> ⚠ omni-table %q for %s failed to render: %v\n", p.Block.Query, p.Block.Component, err)
			} else {
				b.WriteString(text)
			}
		}
		pos = p.End
	}
	b.WriteString(doc[pos:])
	return b.String()
}
EOF
echo done