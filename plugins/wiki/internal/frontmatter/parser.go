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

// Extract parses the YAML front matter (--- delimited) from src, returning
// the parsed Meta, the body without the front matter block, and any error.
// If src does not begin with ---, meta is zero-value and body == src.
//
// Recognised keys: title, weight (alias: order), description.
// Unknown keys are silently ignored.
func Extract(src []byte) (Meta, []byte, error) {
	// Strip UTF-8 BOM
	src = bytes.TrimPrefix(src, []byte("\xef\xbb\xbf"))

	lines := bytes.Split(src, []byte("\n"))
	if len(lines) == 0 {
		return Meta{}, src, nil
	}
	// Opening --- (tolerate trailing \r)
	if !bytes.Equal(bytes.TrimRight(lines[0], "\r"), []byte("---")) {
		return Meta{}, src, nil
	}

	// Find closing ---
	closeIdx := -1
	for i := 1; i < len(lines); i++ {
		if bytes.Equal(bytes.TrimRight(lines[i], "\r"), []byte("---")) {
			closeIdx = i
			break
		}
	}
	if closeIdx < 0 {
		return Meta{}, src, nil
	}

	var meta Meta
	for _, line := range lines[1:closeIdx] {
		s := strings.TrimSpace(string(bytes.TrimRight(line, "\r")))
		if s == "" || strings.HasPrefix(s, "#") {
			continue
		}
		colon := strings.IndexByte(s, ':')
		if colon < 0 {
			continue
		}
		key := strings.TrimSpace(s[:colon])
		val := strings.TrimSpace(s[colon+1:])
		val = unquote(val)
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

	// Body is everything after the closing ---, leading blank lines stripped.
	bodyLines := lines[closeIdx+1:]
	for len(bodyLines) > 0 && len(bytes.TrimSpace(bodyLines[0])) == 0 {
		bodyLines = bodyLines[1:]
	}
	body := bytes.Join(bodyLines, []byte("\n"))
	return meta, body, nil
}

func unquote(s string) string {
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			return s[1 : len(s)-1]
		}
	}
	return s
}
