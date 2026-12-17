// Package frontmatter extracts GLFM-compatible YAML front matter from
// markdown files.
//
// **invariant:** Extract is a pure function — it never modifies src.
package frontmatter

import (
	"bytes"
	"strconv"
	"strings"
)

// Meta holds the front matter fields used to build the wiki sidebar.
type Meta struct {
	Title       string
	Weight      float64 // 0 = unset; sort: weighted (>0) first, then alpha by title
	Description string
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
// If src does not begin with ---, meta is zero-value and body == src.
//
// Recognised keys: title, weight (alias: order), description.
// Unknown keys are silently ignored.
func Extract(src []byte) (Meta, []byte, error) {
	parts, ok := Split(src)
	if !ok {
		return Meta{}, []byte(parts.Body), nil
	}
	var meta Meta
	inner := strings.Split(strings.TrimSuffix(parts.Block, "\n"), "\n")
	// inner[0] is the opening ---, inner[len-1] the closing ---.
	for _, line := range inner[1 : len(inner)-1] {
		s := strings.TrimSpace(strings.TrimRight(line, "\r"))
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		colon := strings.IndexByte(s, ':')
		if colon < 0 {
			continue
		}
		key := strings.TrimSpace(s[:colon])
		val := unquote(strings.TrimSpace(s[colon+1:]))
		switch key {
		case "title":
			meta.Title = val
		case "weight", "order":
			if f, err := strconv.ParseFloat(val, 64); err == nil {
				meta.Weight = f
			}
		case "description":
			meta.Description = val
		}
	}
	return meta, []byte(parts.Body), nil
}

func unquote(s string) string {
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			return s[1 : len(s)-1]
		}
	}
	return s
}
