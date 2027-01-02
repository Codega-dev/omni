package manifest

import (
	"path"
	"slices"
	"strings"

	"example.com/omni-plugin-wiki/internal/pdf"
	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni-plugin-wiki/internal/wikitree"
)

// Files are the files of a language folder, relative to it.
type Files struct {
	have map[string]bool
	fold map[string]string // lower case -> the file that sorts first
}

// Index makes files ready to be found by the paths of guides.
func Index(files []string) Files {
	x := Files{have: make(map[string]bool, len(files)), fold: make(map[string]string, len(files))}
	for _, f := range files {
		x.have[f] = true
		if low := strings.ToLower(f); x.fold[low] == "" || f < x.fold[low] {
			x.fold[low] = f
		}
	}
	return x
}

// Find is the file that a guide's line means by the path p in the language lang, "" for
// none: see Resolve for the order.
func (x Files) Find(lang, p string) string {
	plain := strings.TrimPrefix(p, "/")
	names := []string{plain}
	if isPage(plain) {
		stem := len(plain) - len(path.Ext(plain))
		for _, ending := range validate.Endings(lang) {
			names = append(names, plain[:stem]+ending+plain[stem:])
		}
	}
	if i := slices.IndexFunc(names, func(n string) bool { return x.have[n] }); i >= 0 {
		return names[i]
	}
	for _, name := range names {
		if f := x.fold[strings.ToLower(name)]; f != "" {
			return f
		}
	}
	return ""
}

// Resolve turns the guide into pdf entries in order. lang chooses a file with
// a -<lang> suffix when the plain name is absent, and files lists every path in
// the language folder relative to it.
//
// A path may start with "/", which is the language folder too: paths are never
// relative to the guide's own page. For each path Resolve takes the first match in
// this order: the path exactly; the path with -<lang> before its .md or .ss, or the same with
// the underscores of lang as hyphens; a file that differs from the first, then
// from the second, only by case (strings.EqualFold). If more than one file
// matches by case, the one that sorts first wins. The entry's Place is the
// real file name.
//
// A path that ends neither in .md nor in .ss, a deck of slides (compared without
// case), is skipped with kind not_markdown. A path that cannot be found is skipped with kind not_found.
// Both problems carry the line and the path. Section entries get their depth, whatever
// their number of '#'; page entries sit one level below their section, or at level 1
// outside a section. An intro is resolved the same way and set on its section. The line
// of another guide gives nothing: see Inline.
func (m Manifest) Resolve(lang string, files []string) ([]pdf.Entry, []Problem) {
	index := Index(files)
	var (
		entries  []pdf.Entry
		problems []Problem
	)
	resolve := func(p string, line int) (string, bool) {
		if !isPage(p) {
			problems = append(problems, Problem{
				Line:    line,
				Path:    p,
				Kind:    "not_markdown",
				Message: "path is not a markdown file or a deck of slides",
			})
			return "", false
		}
		file := index.Find(lang, p)
		if file == "" {
			problems = append(problems, Problem{
				Line:    line,
				Path:    p,
				Kind:    "not_found",
				Message: "file not found",
			})
		}
		return file, file != ""
	}

	for _, it := range m.items {
		switch it.kind {
		case kindSection:
			e := pdf.Entry{Level: it.level, Section: it.text}
			if it.hasIntro {
				if place, ok := resolve(it.intro, it.introLine); ok {
					e.Intro = place
				}
			}
			entries = append(entries, e)
		case kindPage:
			place, ok := resolve(it.text, it.line)
			if !ok {
				continue
			}
			entries = append(entries, pdf.Entry{Level: it.level, Place: place})
		}
	}
	return entries, problems
}

// isPage is wikitree.IsPage compared without case.
func isPage(p string) bool { return wikitree.IsPage(strings.ToLower(p)) }
