package pipeline

import "strings"

// Slug converts a heading title to a GitHub Flavored Markdown anchor slug:
// lowercase, non-alphanumeric/hyphen characters removed, spaces replaced by
// hyphens, leading/trailing hyphens trimmed.
//
// This function must produce the same output as the wiki's markdown renderer
// so that anchor links constructed at index time resolve correctly in the
// browser.
func Slug(title string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(title) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			b.WriteRune(r)
		case r == ' ':
			b.WriteByte('-')
		}
	}
	return strings.Trim(b.String(), "-")
}
