package manifest

import (
	"path"
	"slices"
	"strings"

	"example.com/omni-plugin-wiki/internal/validate"
)

// Line is a line of a guide that names a file, and what it leads to.
type Line struct {
	Line int
	// Path is as written, without '$'.
	Path string
	// Intro is a section's own page.
	Intro bool
	// Guide is another guide put in at this line.
	Guide bool
	// Files is the file in each language that has it, by code. The code is "" without
	// languages and for a guide.
	Files map[string]string
	// Missing are the languages without the page, in the wiki's order, when another has it.
	Missing []string
}

// Wiki is what the lines of guides can name: every file of a wiki.
type Wiki struct {
	langs validate.Languages
	all   []string
	have  map[string]bool
	roots map[string]Files
}

// NewWiki makes a wiki of its files. It is not safe for use by several goroutines.
func NewWiki(l validate.Languages, files []string) *Wiki {
	w := &Wiki{langs: l, all: files, have: make(map[string]bool, len(files)), roots: map[string]Files{}}
	for _, f := range files {
		w.have[f] = true
	}
	return w
}

// under is the files of the folder root, "" for all.
func (w *Wiki) under(root string) Files {
	x, ok := w.roots[root]
	if !ok {
		in := w.all
		if root != "" {
			in = nil
			for _, f := range w.all {
				if rel, ok := strings.CutPrefix(f, root+"/"); ok {
					in = append(in, rel)
				}
			}
		}
		x = Index(in)
		w.roots[root] = x
	}
	return x
}

// Read follows the lines of the guide at file, which has this text. The problems are
// those of Parse and, for a line that leads nowhere in any language, not_found, or
// not_markdown when it does not even look like a page.
//
// **Ensures:** a page that only some languages have is no problem: a guide outside the
// language folders is written once for all of them, and translations come later.
func (w *Wiki) Read(file string, text []byte) ([]Line, []Problem) {
	m, problems := Parse(text)
	// The folders the guide's paths start from, by language.
	type place struct{ root, code string }
	places := []place{{}}
	if folder, code := w.langs.Folder(file); folder != "" {
		places = []place{{folder, code}}
	} else if len(w.langs.Codes) > 0 {
		places = nil
		for _, c := range w.langs.Codes {
			places = append(places, place{path.Join(w.langs.Dir, c), c})
		}
	}

	var lines []Line
	add := func(l Line) {
		l.Files = map[string]string{}
		switch {
		case l.Guide:
			if at := path.Join(path.Dir(file), l.Path); w.have[at] {
				l.Files[""] = at
			}
		default:
			for _, p := range places {
				if f := w.under(p.root).Find(p.code, l.Path); f != "" {
					l.Files[p.code] = path.Join(p.root, f)
				} else if isMarkdown(l.Path) {
					l.Missing = append(l.Missing, p.code)
				}
			}
		}
		if len(l.Files) == 0 {
			l.Missing = nil
			p := Problem{Line: l.Line, Path: l.Path, Kind: "not_found", Message: "There is no file " + l.Path + "."}
			if name := strings.TrimLeft(l.Path, "#"); name != l.Path {
				p.Kind, p.Message = "not_markdown", "A section needs a space after its #, and has six of them at most."
			} else if !isMarkdown(l.Path) && !l.Guide && path.Ext(l.Path) == "" {
				p.Kind, p.Message = "not_markdown", l.Path+" is not a page. The path of a page ends in .md."
			}
			problems = append(problems, p)
		}
		lines = append(lines, l)
	}
	for _, it := range m.items {
		if it.hasIntro {
			add(Line{Line: it.introLine, Path: it.intro, Intro: true})
		}
		if it.kind != kindSection {
			add(Line{Line: it.line, Path: it.text, Guide: it.kind == kindGuide})
		}
	}
	slices.SortStableFunc(problems, func(a, b Problem) int { return a.Line - b.Line })
	return lines, problems
}
