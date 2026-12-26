package manifest

import (
	"sort"
	"strings"

	"example.com/omni-plugin-wiki/internal/pdf"
	"example.com/omni-plugin-wiki/internal/validate"
)

// Resolve turns the guide into pdf entries in order. lang chooses a file with
// a -<lang> suffix when the plain name is absent, and files lists every path in
// the language folder relative to it.
//
// A path may start with "/", which is the language folder too: paths are never
// relative to the guide's own page. For each path Resolve takes the first match in
// this order: the path exactly; the path with -<lang> before .md, or the same with
// the underscores of lang as hyphens; a file that differs from the first, then
// from the second, only by case (strings.EqualFold). If more than one file
// matches by case, the one that sorts first wins. The entry's Place is the
// real file name.
//
// A path that does not end in .md (compared without case) is skipped with kind
// not_markdown. A path that cannot be found is skipped with kind not_found.
// Both problems carry the line and the path. Section entries get their level;
// page entries sit one level below their section, or at level 1 outside a
// section. An intro is resolved the same way and set on its section.
func (m Manifest) Resolve(lang string, files []string) ([]pdf.Entry, []Problem) {
	sorted := append([]string(nil), files...)
	sort.Strings(sorted)
	have := make(map[string]bool, len(sorted))
	for _, f := range sorted {
		have[f] = true
	}

	var (
		entries      []pdf.Entry
		problems     []Problem
		sectionLevel int
	)
	resolve := func(p string, line int) (string, bool) {
		if !isMarkdown(p) {
			problems = append(problems, Problem{
				Line:    line,
				Path:    p,
				Kind:    "not_markdown",
				Message: "path is not a markdown file",
			})
			return "", false
		}
		plain := strings.TrimPrefix(p, "/")
		names := []string{plain}
		if stem := len(plain) - len(".md"); stem >= 0 {
			for _, ending := range validate.Endings(lang) {
				names = append(names, plain[:stem]+ending+plain[stem:])
			}
		}
		for _, name := range names {
			if have[name] {
				return name, true
			}
		}
		for _, name := range names {
			for _, f := range sorted {
				if strings.EqualFold(f, name) {
					return f, true
				}
			}
		}
		problems = append(problems, Problem{
			Line:    line,
			Path:    p,
			Kind:    "not_found",
			Message: "file not found",
		})
		return "", false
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
			sectionLevel = it.level
		case kindPage:
			place, ok := resolve(it.text, it.line)
			if !ok {
				continue
			}
			level := 1
			if sectionLevel > 0 {
				level = sectionLevel + 1
			}
			entries = append(entries, pdf.Entry{Level: level, Place: place})
		}
	}
	return entries, problems
}

// isMarkdown reports whether p ends in .md, compared without case.
func isMarkdown(p string) bool {
	return len(p) >= 3 && strings.EqualFold(p[len(p)-3:], ".md")
}
