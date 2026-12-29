// Package urlize derives page file names from page titles, so authors never
// type file names and links keep the same form as the published site's URLs.
//
// The rules are Hugo's URLize rules as the wiki's page editor applies them to
// a new page's title: lower-case, white space and underscores become one
// hyphen, every character Hugo disallows in a path is dropped (so "&" is
// dropped, not expanded to "and"), and Unicode letters, digits and marks are
// kept. No Hugo import: the rules are small and fixed.
//
// **invariant:** Slug never returns "" and never contains "/", "\\" or white
// space, so a slug is always one safe path segment.
package urlize

import (
	"path"
	"strconv"
	"strings"
	"unicode"
)

// untitled is the slug of a title that has no usable characters.
const untitled = "untitled"

// Slug converts a page title to a file stem.
//
// **Ensures:** `My New Page!` becomes `my-new-page`; `Q&A notes` becomes
// `qa-notes`; `Ünïcode Title` becomes `ünïcode-title`; a blank title, or one
// with no letter, digit or kept symbol, becomes `untitled`. Kept symbols are
// `. # + ~ - @`; runs of hyphens collapse and leading and trailing hyphens
// are trimmed.
func Slug(title string) string {
	lower := strings.ToLower(trimJS(title))
	var b strings.Builder
	pendingHyphen := false
	flush := func() {
		if pendingHyphen {
			b.WriteByte('-')
			pendingHyphen = false
		}
	}
	for _, r := range lower {
		switch {
		case isJSSpace(r) || r == '_':
			pendingHyphen = true
		case keep(r):
			flush()
			b.WriteRune(r)
		}
		// everything else is dropped without leaving a hyphen
	}
	out := collapseHyphens(strings.Trim(b.String(), "-"))
	if out == "" {
		return untitled
	}
	return out
}

// keep reports whether r survives in a slug: Unicode letters, numbers and
// marks, plus . # + ~ - @ (Hugo's allowed path characters that are safe in
// one file name).
func keep(r rune) bool {
	if unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r) {
		return true
	}
	switch r {
	case '.', '#', '+', '~', '-', '@':
		return true
	}
	return false
}

// isJSSpace reports whether r is white space in the editor's sense (the
// characters JavaScript's \s matches), so the Go and TypeScript rules agree.
func isJSSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0xa0, 0x1680, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000, 0xfeff:
		return true
	}
	return r >= 0x2000 && r <= 0x200a
}

func trimJS(s string) string {
	return strings.TrimFunc(s, isJSSpace)
}

func collapseHyphens(s string) string {
	for strings.Contains(s, "--") {
		s = strings.ReplaceAll(s, "--", "-")
	}
	return s
}

// Unique returns the first free path for a page titled title in folder.
//
// With folderPage false the path is `<folder>/<slug>.md`; with it true the
// title names a new folder and the path is `<folder>/<slug>/_index.md`. While
// the stem (`<folder>/<slug>`) is taken, `-2`, `-3` and so on are appended to
// the slug. A stem is taken when `<stem>.md` or the deck `<stem>.ss` exists or any path lies under
// `<stem>/` (they would be served at the same URL), compared without regard
// to letter case so the pages stay distinct on a case-insensitive disk.
//
// **Requires:** folder is a clean repo-relative folder ("" is the root);
// existing holds repo-relative paths.
// **Ensures:** the returned path is not in existing; slug is the page's slug
// (the path without `.md`).
func Unique(folder, title string, folderPage bool, existing []string) (filePath, slug string) {
	stem := uniqueStem(folder, title, folderPage, existing)
	return stem + ".md", stem
}

// UniqueDeck is Unique for a deck of slides: the path ends in .ss, and the slug
// of a deck is its whole path.
func UniqueDeck(folder, title string, folderPage bool, existing []string) (filePath, slug string) {
	file := uniqueStem(folder, title, folderPage, existing) + ".ss"
	return file, file
}

func uniqueStem(folder, title string, folderPage bool, existing []string) string {
	taken := make(map[string]bool, len(existing))
	for _, p := range existing {
		taken[strings.ToLower(p)] = true
	}
	under := func(stem string) bool {
		prefix := strings.ToLower(stem) + "/"
		for p := range taken {
			if strings.HasPrefix(p, prefix) {
				return true
			}
		}
		return false
	}
	base := Slug(title)
	stem := path.Join(folder, base)
	for i := 2; taken[strings.ToLower(stem+".md")] || taken[strings.ToLower(stem+".ss")] || under(stem); i++ {
		stem = path.Join(folder, base+"-"+strconv.Itoa(i))
	}
	if folderPage {
		return stem + "/_index"
	}
	return stem
}
