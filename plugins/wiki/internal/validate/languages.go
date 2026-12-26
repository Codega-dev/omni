package validate

import (
	"path"
	"slices"
	"strings"
)

// Languages says how a wiki keeps its languages: a folder each, side by side.
// The zero value is a wiki with one language.
//
// A file may also end in its language, "tides-de.md": in the German folder, or
// beside "tides.md". Links and guides leave the ending out.
type Languages struct {
	// Dir is the folder the language folders are in, "" for the wiki's root.
	Dir string
	// Codes are the folders' names, the default language's first.
	Codes []string
}

// Folder is the language folder file is in and its language, both "" when it is
// in none.
func (l Languages) Folder(file string) (folder, code string) {
	rest := file
	if l.Dir != "" {
		var ok bool
		if rest, ok = strings.CutPrefix(file, l.Dir+"/"); !ok {
			return "", ""
		}
	}
	first, _, ok := strings.Cut(rest, "/")
	if !ok || !slices.ContainsFunc(l.Codes, func(c string) bool { return strings.EqualFold(c, first) }) {
		return "", ""
	}
	return path.Join(l.Dir, first), first
}

// Endings are what a file name in a language may end in before ".md": "-pt_BR"
// and "-pt-BR" for pt_BR.
func Endings(code string) []string {
	if code == "" {
		return nil
	}
	out := []string{"-" + code}
	if dashed := strings.ReplaceAll(code, "_", "-"); dashed != code {
		out = append(out, "-"+dashed)
	}
	return out
}

// language is the language of the page at file: its folder's, else the one its
// name ends in, else "".
func (l Languages) language(file string) string {
	if _, code := l.Folder(file); code != "" {
		return code
	}
	stem := strings.TrimSuffix(file, ".md")
	for _, c := range l.Codes {
		for _, e := range Endings(c) {
			if strings.HasSuffix(stem, e) {
				return c
			}
		}
	}
	return ""
}

// places lists the paths a link in the page at from may stand for, in order. p is
// the path it was joined to, "" or "." for the root.
//
// A link from the root is looked for in the folder of the page's own language,
// then as it is written, which finds "/de/tides" and pages outside the language
// folders, then in the default language, where a page that is not translated is.
func (l Languages) places(from, p string, rooted bool) []string {
	if !rooted || len(l.Codes) == 0 {
		return []string{p}
	}
	var out []string
	add := func(p string) {
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	if code := l.language(from); code != "" {
		add(path.Join(l.Dir, code, p))
	}
	add(p)
	add(path.Join(l.Dir, l.Codes[0], p))
	return out
}

// files lists the files the place p of a link in the page at from may stand for,
// in order: candidates, and each page among them with its language's ending.
// Inside a language folder the ending is of that language and comes after the
// plain name; elsewhere, where "tides.md" is the default language's, it is of the
// page's own and comes first.
func (l Languages) files(from, p string) []string {
	plain := candidates(p)
	if len(l.Codes) == 0 {
		return plain
	}
	_, code := l.Folder(p + "/")
	inside := code != ""
	if !inside {
		code = l.language(from)
	}
	endings := Endings(code)
	if len(endings) == 0 {
		return plain
	}
	var out []string
	for i, c := range plain {
		stem, page := strings.CutSuffix(c, ".md")
		var ended []string
		if page {
			for _, e := range endings {
				ended = append(ended, stem+e+".md")
			}
		}
		// A link that names a file means that file.
		if inside || i == 0 && strings.HasSuffix(p, ".md") {
			out = append(append(out, c), ended...)
		} else {
			out = append(append(out, ended...), c)
		}
	}
	return out
}
