package pipeline

import (
	"strings"
	"unicode"
)

// CodeKeywords extracts keyword search terms from code identifiers so BM25
// can match split-word queries against camelCase symbols.
//
// Postgres' 'simple' dictionary tokenizes on non-alphanumerics but never
// splits camel humps: to_tsvector('simple', 'sizingRows') is 'sizingrows',
// so websearch_to_tsquery('simple', 'sizing rows') ('sizing' & 'rows')
// never matches — even though section titles already carry the symbol
// ("func Inspector.sizingRows"). Storing these split forms in a keywords
// column folded into content_fts closes that gap without touching display
// text or embeddings.
//
// "Inspector.sizingRows" -> "inspector sizing rows sizingrows"
// "SizeHints"              -> "size hints sizehints"
// "buildSizeSection"       -> "build size section buildsizesection"
func CodeKeywords(parts ...string) string {
	seen := map[string]bool{}
	var out []string
	add := func(tok string) {
		tok = strings.ToLower(tok)
		if len(tok) < 2 || seen[tok] {
			return
		}
		seen[tok] = true
		out = append(out, tok)
	}
	for _, p := range parts {
		// First split on anything that is not a letter or digit
		// (dots, underscores, slashes, spaces, "H/V").
		for _, raw := range strings.FieldsFunc(p, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		}) {
			if raw == "" {
				continue
			}
			add(raw)
			for _, sub := range splitCamel(raw) {
				add(sub)
			}
		}
	}
	return strings.Join(out, " ")
}

// splitCamel cuts s on lower→Upper, letter↔digit boundaries:
// "sizingRows" -> ["sizing", "Rows"], "SizeHints" -> ["Size", "Hints"],
// "H264Decoder" -> ["H", "264", "Decoder"]. Acronym runs ("HTTPServer"
// -> ["HTTP", "Server"]) stay whole on the left side.
func splitCamel(s string) []string {
	rs := []rune(s)
	if len(rs) < 2 {
		return nil
	}
	var parts []string
	start := 0
	flush := func(end int) {
		if end > start {
			parts = append(parts, string(rs[start:end]))
		}
		start = end
	}
	for i := 1; i < len(rs); i++ {
		prev, cur := rs[i-1], rs[i]
		switch {
		case isLowerOrDigit(prev) && unicode.IsUpper(cur):
			// sizingRows, h264Decoder (digit→Upper also splits)
			flush(i)
		case unicode.IsUpper(prev) && unicode.IsUpper(cur):
			// Inside an acronym run: split before the last upper when
			// it starts a new word (HTTPServer -> HTTP|Server).
			if i+1 < len(rs) && unicode.IsLower(rs[i+1]) {
				flush(i)
			}
		case isLetter(prev) != isLetter(cur):
			// letter↔digit: H264, v2
			flush(i)
		}
	}
	flush(len(rs))
	if len(parts) <= 1 {
		return nil
	}
	return parts
}

func isLowerOrDigit(r rune) bool {
	return unicode.IsLower(r) || unicode.IsDigit(r)
}

func isLetter(r rune) bool {
	return unicode.IsLetter(r)
}
