// Package manifest parses guide files, resolves the pages they name and lays
// out a folder in sidebar order.
package manifest

import "strings"

// Problem is one thing wrong with a guide or one of the files it names.
type Problem struct {
	Line    int
	Path    string
	Kind    string
	Message string
}

type itemKind int

const (
	kindSection itemKind = iota
	kindPage
)

type item struct {
	kind      itemKind
	line      int
	level     int
	text      string
	intro     string
	introLine int
	hasIntro  bool
}

// Manifest is a parsed guide. It keeps the line of every item so problems
// found later can point at a line.
type Manifest struct {
	items []item
}

// Parse reads a guide from src. Each line is a section (one to six '#' then a
// space and its name), a path to a markdown file relative to the language
// folder, a '$' followed by the path of the intro page of the section above
// it, or empty. Trailing spaces and tabs are trimmed.
//
// Problems are reported as section_without_name, orphan_section (a section
// deeper than level 1 with no section of the level above it before it) and
// intro_without_section (a '$' line with no section above it).
func Parse(src []byte) (Manifest, []Problem) {
	var (
		m                 Manifest
		problems          []Problem
		levels            []int
		sections          []int
		skippedSectionAgo bool
	)
	lines := strings.Split(string(src), "\n")
	for i, raw := range lines {
		lineNo := i + 1
		line := strings.TrimRight(raw, " \t\r")
		if line == "" {
			continue
		}

		if level, name, ok := sectionLine(line); ok {
			if name == "" {
				problems = append(problems, Problem{
					Line:    lineNo,
					Kind:    "section_without_name",
					Message: "section has no name",
				})
				skippedSectionAgo = true
				continue
			}
			for len(levels) > 0 && levels[len(levels)-1] >= level {
				levels = levels[:len(levels)-1]
				sections = sections[:len(sections)-1]
			}
			if level > 1 && (len(levels) == 0 || levels[len(levels)-1] != level-1) {
				problems = append(problems, Problem{
					Line:    lineNo,
					Kind:    "orphan_section",
					Message: "section has no section of the level above it",
				})
				skippedSectionAgo = true
				continue
			}
			levels = append(levels, level)
			sections = append(sections, len(m.items))
			skippedSectionAgo = false
			m.items = append(m.items, item{kind: kindSection, line: lineNo, level: level, text: name})
			continue
		}

		if strings.HasPrefix(line, "$") {
			if len(sections) == 0 || skippedSectionAgo {
				problems = append(problems, Problem{
					Line:    lineNo,
					Kind:    "intro_without_section",
					Message: "intro page has no section above it",
				})
				continue
			}
			idx := sections[len(sections)-1]
			m.items[idx].intro = strings.TrimSpace(line[1:])
			m.items[idx].introLine = lineNo
			m.items[idx].hasIntro = true
			continue
		}

		m.items = append(m.items, item{kind: kindPage, line: lineNo, text: line})
	}
	return m, problems
}

// sectionLine reads a section heading line. ok is false when the line is not
// a section: it needs one to six '#' followed by a space or nothing.
func sectionLine(line string) (level int, name string, ok bool) {
	n := 0
	for n < len(line) && line[n] == '#' {
		n++
	}
	if n < 1 || n > 6 {
		return 0, "", false
	}
	if n < len(line) && line[n] != ' ' {
		return 0, "", false
	}
	if n < len(line) {
		name = strings.TrimSpace(line[n+1:])
	}
	return n, name, true
}
