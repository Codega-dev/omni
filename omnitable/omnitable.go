package omnitable

import (
	"fmt"
	"strings"
)

// Fence is the info string that marks an embedded query block.
const Fence = "omni-table"

// Block is one parsed omni-table block: what to query and how to present it.
type Block struct {
	// Query names the query kind. "requirements" is the only kind today;
	// renderers must reject kinds they don't understand rather than guess.
	Query string
	// Component is the canonical component path the query is scoped to,
	// e.g. "glimmer/inputs/combobox". Required for the requirements query.
	Component string
	// Columns selects and orders the rendered columns. Empty means the
	// query kind's default column set.
	Columns []string
	// Ancestors includes requirements inherited from ancestor components
	// (package- and repo-level invariants). Defaults to true.
	Ancestors bool
	// Params holds any keys this version doesn't model, so newer documents
	// degrade gracefully in older renderers.
	Params map[string]string
}

// Placement is one omni-table block found in a document, with the byte span
// of the whole fenced block (opening ``` through closing ``` inclusive).
type Placement struct {
	Start int // offset of the opening fence line
	End   int // offset one past the closing fence line (incl. trailing newline if present)
	Body  string
	Block Block
	Err   error // non-nil when Body failed to parse; Block is zero then
}

// Parse parses the body of an omni-table block (the lines between the
// fences). Lines are "key: value"; blank lines and lines starting with #
// are ignored. Unknown keys land in Params.
func Parse(body string) (Block, error) {
	b := Block{Ancestors: true, Params: map[string]string{}}
	for ln, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, val, ok := strings.Cut(line, ":")
		if !ok {
			return Block{}, fmt.Errorf("omni-table line %d: %q is not key: value", ln+1, line)
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		switch key {
		case "query":
			b.Query = val
		case "component":
			b.Component = val
		case "columns":
			b.Columns = splitList(val)
		case "ancestors":
			switch val {
			case "true":
				b.Ancestors = true
			case "false":
				b.Ancestors = false
			default:
				return Block{}, fmt.Errorf("omni-table: ancestors must be true or false, got %q", val)
			}
		default:
			b.Params[key] = val
		}
	}
	if b.Query == "" {
		return Block{}, fmt.Errorf("omni-table: missing required key %q", "query")
	}
	if b.Query == "requirements" && b.Component == "" {
		return Block{}, fmt.Errorf("omni-table: query %q requires a component", b.Query)
	}
	return b, nil
}

// splitList parses "[a, b, c]" or "a, b, c" into trimmed elements.
func splitList(val string) []string {
	val = strings.TrimSpace(val)
	val = strings.TrimPrefix(val, "[")
	val = strings.TrimSuffix(val, "]")
	var out []string
	for _, part := range strings.Split(val, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// Find scans a GLFM document for omni-table fenced blocks. It matches only
// top-level triple-backtick fences whose info string is exactly Fence;
// other fenced blocks (including longer fences that could contain an
// omni-table example, like the one in this package's doc comment) pass
// through untouched because their info string differs.
func Find(doc string) []Placement {
	var out []Placement
	lines := strings.SplitAfter(doc, "\n")
	offset := 0
	inOther := false // inside a non-omni-table fence; skip until it closes
	var otherFence string
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		trimmed := strings.TrimRight(line, "\r\n")
		if inOther {
			offset += len(line)
			if isClosingFence(trimmed, otherFence) {
				inOther = false
			}
			continue
		}
		fence, info, ok := openFence(trimmed)
		if !ok {
			offset += len(line)
			continue
		}
		if info != Fence {
			inOther, otherFence = true, fence
			offset += len(line)
			continue
		}
		// Collect until the closing fence.
		start := offset
		offset += len(line)
		var body strings.Builder
		closed := false
		for j := i + 1; j < len(lines); j++ {
			inner := strings.TrimRight(lines[j], "\r\n")
			if isClosingFence(inner, fence) {
				offset += len(lines[j])
				i = j
				closed = true
				break
			}
			body.WriteString(lines[j])
			offset += len(lines[j])
			i = j
		}
		if !closed {
			// Unterminated fence: treat the rest of the doc as the block
			// body so the error is visible rather than silently eaten.
			p := Placement{Start: start, End: offset, Body: body.String()}
			p.Err = fmt.Errorf("omni-table: unterminated fence")
			out = append(out, p)
			return out
		}
		p := Placement{Start: start, End: offset, Body: strings.TrimSuffix(body.String(), "\n")}
		p.Block, p.Err = Parse(p.Body)
		out = append(out, p)
	}
	return out
}

// openFence reports whether line opens a code fence, returning the fence
// characters and the trimmed info string.
func openFence(line string) (fence, info string, ok bool) {
	rest := line
	n := 0
	for strings.HasPrefix(rest, "`") {
		rest = rest[1:]
		n++
	}
	if n < 3 {
		return "", "", false
	}
	return strings.Repeat("`", n), strings.TrimSpace(rest), true
}

// isClosingFence reports whether line closes a fence opened with fence:
// at least as many backticks and nothing else but whitespace.
func isClosingFence(line, fence string) bool {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, fence) {
		return false
	}
	return strings.Trim(trimmed, "`") == ""
}

// Materialize replaces every omni-table block in doc with the markdown that
// render returns for it. Blocks that failed to parse, and blocks whose
// render returns an error, are replaced with a visible GLFM error note
// rather than dropped — a reader (human or model) must see that content
// belongs there.
func Materialize(doc string, render func(Block) (string, error)) string {
	placements := Find(doc)
	if len(placements) == 0 {
		return doc
	}
	var out strings.Builder
	prev := 0
	for _, p := range placements {
		out.WriteString(doc[prev:p.Start])
		switch {
		case p.Err != nil:
			fmt.Fprintf(&out, "> ⚠ omni-table block could not be parsed: %v\n", p.Err)
		default:
			md, err := render(p.Block)
			if err != nil {
				fmt.Fprintf(&out, "> ⚠ omni-table %q for %s failed to render: %v\n", p.Block.Query, p.Block.Component, err)
			} else {
				out.WriteString(md)
				if !strings.HasSuffix(md, "\n") {
					out.WriteString("\n")
				}
			}
		}
		prev = p.End
	}
	out.WriteString(doc[prev:])
	return out.String()
}
