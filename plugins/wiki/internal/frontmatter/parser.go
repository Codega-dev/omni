// Package frontmatter extracts GLFM-compatible YAML front matter from
// markdown files.
//
// **invariant:** Extract is a pure function — it never modifies src.
package frontmatter

import (
	"bytes"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Meta holds the front matter fields the wiki acts on. Every other key is
// ignored here and stays in the file byte for byte.
type Meta struct {
	Title       string
	Weight      float64 // 0 = unset; sort: weighted (>0) first, then alpha by title
	Description string
	// Hidden is true when hidden or bookHidden is a YAML boolean true. The
	// page leaves the sidebar tree but is still served by its link.
	Hidden bool
	// Expanded is true when bookCollapseSection is the YAML boolean false: the
	// folder starts open. The zero value is the default, collapsed.
	Expanded bool
	Owner    string // owner: a scalar, or a list joined with ", "
	Version  string // version: the source text, so 1.10 stays "1.10"
	// Keys lists the top-level keys of the block in file order, spelled as
	// the file spells them. Empty for a block that is not valid YAML.
	Keys []string
}

// Parts is src split at the front-matter boundary. Concatenating
// BOM + Block + Gap + Body reproduces src byte for byte.
type Parts struct {
	BOM   string // "\xef\xbb\xbf" or ""
	Block string // opening --- through the closing --- line, terminator included; "" when none
	Gap   string // blank lines between the block and the body (Extract drops them)
	Body  string // everything after the gap
}

// Split locates the front-matter block in src without interpreting it. ok is
// false when src has no complete block (no opening ---, or no closing ---);
// then Parts.Body is src minus any BOM. Split is the single definition of
// "has front matter" shared by Extract and the wiki save path.
func Split(src []byte) (Parts, bool) {
	var p Parts
	if bytes.HasPrefix(src, []byte("\xef\xbb\xbf")) {
		p.BOM = "\xef\xbb\xbf"
		src = src[3:]
	}
	// line returns the [start,end) of the line at off, end including "\n".
	line := func(off int) (string, int) {
		nl := bytes.IndexByte(src[off:], '\n')
		if nl < 0 {
			return string(src[off:]), len(src)
		}
		return string(src[off : off+nl]), off + nl + 1
	}
	first, off := line(0)
	if len(src) == 0 || strings.TrimRight(first, "\r") != "---" {
		p.Body = string(src)
		return p, false
	}
	for off < len(src) {
		l, next := line(off)
		if strings.TrimRight(l, "\r") == "---" {
			p.Block = string(src[:next])
			gapEnd := next
			for gapEnd < len(src) {
				gl, gn := line(gapEnd)
				if strings.TrimSpace(gl) != "" {
					break
				}
				gapEnd = gn
			}
			p.Gap = string(src[next:gapEnd])
			p.Body = string(src[gapEnd:])
			return p, true
		}
		off = next
	}
	p.Body = string(src)
	return p, false
}

// Extract parses the YAML front matter (--- delimited) from src, returning
// the parsed Meta, the body without the front matter block, and any error.
// If src does not begin with ---, meta is zero-value and
// body == src. The block is read with a real YAML parse; when it is not valid
// YAML, a line-by-line fallback reads the same keys from plain "key: value"
// lines, so a half-edited page still gets its title in the sidebar.
//
// Recognised keys, matched exactly (Hidden is not hidden): title, weight
// (alias order), description, hidden (alias bookHidden), bookCollapseSection,
// owner, version. Only a YAML boolean counts for the flags: "true" in quotes
// does not. Unknown keys are silently ignored.
func Extract(src []byte) (Meta, []byte, error) {
	parts, ok := Split(src)
	if !ok {
		return Meta{}, []byte(parts.Body), nil
	}
	inner := strings.Split(strings.TrimSuffix(parts.Block, "\n"), "\n")
	// inner[0] is the opening ---, inner[len-1] the closing ---.
	text := strings.Join(inner[1:len(inner)-1], "\n")
	if meta, ok := parseYAML(text); ok {
		return meta, []byte(parts.Body), nil
	}
	return parseLines(inner[1 : len(inner)-1]), []byte(parts.Body), nil
}

// parseYAML reads the block's inner text as a YAML mapping. ok is false when
// the text is invalid YAML or its root is not a mapping.
func parseYAML(text string) (Meta, bool) {
	var meta Meta
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		return Meta{}, false
	}
	if doc.Kind == 0 { // empty block
		return meta, true
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return Meta{}, false
	}
	m := doc.Content[0]
	var weight, order *yaml.Node
	for i := 0; i+1 < len(m.Content); i += 2 {
		k, v := m.Content[i], m.Content[i+1]
		meta.Keys = append(meta.Keys, k.Value)
		switch k.Value {
		case "title":
			meta.Title = scalarText(v)
		case "description":
			meta.Description = scalarText(v)
		case "weight":
			weight = v
		case "order":
			order = v
		case "hidden", "bookHidden":
			if isTrue(v) {
				meta.Hidden = true
			}
		case "bookCollapseSection":
			if b, ok := boolValue(v); ok {
				meta.Expanded = !b
			}
		case "owner":
			meta.Owner = ownerText(v)
		case "version":
			meta.Version = scalarText(v)
		}
	}
	// weight wins over its alias order, wherever each sits in the file.
	for _, n := range []*yaml.Node{weight, order} {
		if n == nil {
			continue
		}
		if f, err := strconv.ParseFloat(scalarText(n), 64); err == nil {
			meta.Weight = f
			break
		}
	}
	return meta, true
}

// scalarText is a scalar's text as written (quotes resolved); "" for a
// mapping, list or null.
func scalarText(n *yaml.Node) string {
	if n.Kind != yaml.ScalarNode || n.Tag == "!!null" {
		return ""
	}
	return n.Value
}

// ownerText is a scalar, or a list of scalars joined with ", ".
func ownerText(n *yaml.Node) string {
	if n.Kind != yaml.SequenceNode {
		return scalarText(n)
	}
	var names []string
	for _, c := range n.Content {
		if s := scalarText(c); s != "" {
			names = append(names, s)
		}
	}
	return strings.Join(names, ", ")
}

// boolValue reports a YAML boolean's value; ok is false for anything else,
// including the quoted strings "true" and "false".
func boolValue(n *yaml.Node) (val, ok bool) {
	if n.Kind != yaml.ScalarNode || n.Tag != "!!bool" {
		return false, false
	}
	var b bool
	if err := n.Decode(&b); err != nil {
		return false, false
	}
	return b, true
}

func isTrue(n *yaml.Node) bool {
	b, ok := boolValue(n)
	return ok && b
}

// parseLines is the fallback for a block that is not valid YAML: it reads
// simple "key: value" lines and nothing else.
func parseLines(lines []string) Meta {
	var meta Meta
	var weight, order string
	for _, line := range lines {
		s := strings.TrimSpace(strings.TrimRight(line, "\r"))
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		colon := strings.IndexByte(s, ':')
		if colon < 0 {
			continue
		}
		key := strings.TrimSpace(s[:colon])
		raw := strings.TrimSpace(s[colon+1:])
		val := unquote(raw)
		quoted := val != raw
		switch key {
		case "title":
			meta.Title = val
		case "weight":
			weight = val
		case "order":
			order = val
		case "description":
			meta.Description = val
		case "hidden", "bookHidden":
			if !quoted && raw == "true" {
				meta.Hidden = true
			}
		case "bookCollapseSection":
			if !quoted && (raw == "true" || raw == "false") {
				meta.Expanded = raw == "false"
			}
		case "owner":
			meta.Owner = val
		case "version":
			meta.Version = val
		}
	}
	for _, w := range []string{weight, order} {
		if f, err := strconv.ParseFloat(w, 64); err == nil {
			meta.Weight = f
			break
		}
	}
	return meta
}

func unquote(s string) string {
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			return s[1 : len(s)-1]
		}
	}
	return s
}
