// Package manifest parses guide files, resolves the pages they name and lays
// out a folder in sidebar order.
package manifest

import (
	"path"
	"slices"
	"strings"
)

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
	kindGuide
)

// item is a line that means something. level is its depth in the guide, from 1.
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

// Ext is the ending of a guide file. A page (.md) can be a guide too, by its text.
const Ext = ".manifest"

// Parse reads a guide from src. Each line is one of these; spaces around it do not
// count:
//
//   - a section: one to six '#', a space and its name. It is in the section before it
//     that has fewer '#';
//   - a path to a markdown file relative to the language folder: a page of the section
//     above it;
//   - '$' and such a path: the section's own page. The first one counts;
//   - a path that ends in .manifest, relative to this guide's folder: another guide,
//     whose items Inline puts here;
//   - empty, or a comment that starts with "//".
//
// Problems, by their Kind: section_without_name (the section is left out),
// orphan_section (a section deeper than level 1 with none above it, which is then one of
// the first level), intro_without_section (a '$' line with no section above it) and
// second_intro.
func Parse(src []byte) (Manifest, []Problem) {
	var (
		m        Manifest
		problems []Problem
		marks    []int // of the sections we are in: their number of '#'
		sections []int // and their items
		unnamed  bool  // the last section had no name
	)
	problem := func(line int, kind, message string) {
		problems = append(problems, Problem{Line: line, Kind: kind, Message: message})
	}
	for i, raw := range strings.Split(string(src), "\n") {
		lineNo, line := i+1, strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "//") {
			continue
		}
		if n, name, ok := sectionLine(line); ok {
			if unnamed = name == ""; unnamed {
				problem(lineNo, "section_without_name", "This section has no name.")
				continue
			}
			for len(marks) > 0 && marks[len(marks)-1] >= n {
				marks, sections = marks[:len(marks)-1], sections[:len(sections)-1]
			}
			if n > 1 && len(marks) == 0 {
				problem(lineNo, "orphan_section", "There is no section above this one that it could be in. Use one #.")
			}
			marks, sections = append(marks, n), append(sections, len(m.items))
			m.items = append(m.items, item{kind: kindSection, line: lineNo, level: len(marks), text: name})
			continue
		}
		if page, ok := strings.CutPrefix(line, "$"); ok {
			if len(sections) == 0 || unnamed {
				problem(lineNo, "intro_without_section", "A line with $ is the own page of a section, and there is no section above it.")
				continue
			}
			section := &m.items[sections[len(sections)-1]]
			if section.hasIntro {
				problem(lineNo, "second_intro", "The section “"+section.text+"” has a page of its own already. Only its first line with $ counts.")
				continue
			}
			section.intro, section.introLine, section.hasIntro = strings.TrimSpace(page), lineNo, true
			continue
		}
		kind := kindPage
		if strings.HasSuffix(line, Ext) {
			kind = kindGuide
		}
		m.items = append(m.items, item{kind: kind, line: lineNo, level: len(marks) + 1, text: line})
	}
	return m, problems
}

// Inline is m, the guide at file, with the items of the guides it names in place of
// their lines. They are chapters beside its own: wherever in a chapter the line is, they
// come after that whole chapter. read gives a guide file's text; a guide that does not
// exist, or that is being put in already, is left out.
func (m Manifest) Inline(file string, read func(file string) ([]byte, bool)) Manifest {
	return m.inline(file, read, []string{file})
}

func (m Manifest) inline(file string, read func(string) ([]byte, bool), in []string) Manifest {
	var out Manifest
	var later []item
	for _, it := range m.items {
		if it.level == 1 {
			out.items, later = append(out.items, later...), nil
		}
		if it.kind != kindGuide {
			out.items = append(out.items, it)
			continue
		}
		at := path.Join(path.Dir(file), it.text)
		src, ok := read(at)
		if !ok || slices.Contains(in, at) {
			continue
		}
		guide, _ := Parse(src)
		later = append(later, guide.inline(at, read, append(slices.Clone(in), at)).items...)
	}
	out.items = append(out.items, later...)
	return out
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
