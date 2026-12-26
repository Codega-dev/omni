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

// Of is the language of the page at file (its folder's, else the one its name ends
// in), or "" for a page of no one language, among all of which has knows: outside the
// language folders a plain "tides.md" is the default language's as soon as another
// language has its own beside it.
func (l Languages) Of(has func(file string) bool, file string) string {
	if code := l.language(file); code != "" || len(l.Codes) == 0 {
		return code
	}
	for _, code := range l.Codes[1:] {
		if l.In(has, code, file) != "" {
			return l.Codes[0]
		}
	}
	return ""
}

// In is the file that is the page at file in the language code, "" when has knows
// none. Pages are the same page when their addresses are, without language folder and
// ending: "de/tides-de.md" is "en/tides.md", and "en/guides/_index.md" may be
// "de/guides.md". For a page of no one language see Of.
//
// **Ensures:** the page at file is itself in its own language.
func (l Languages) In(has func(file string) bool, code, file string) string {
	stem, ok := strings.CutSuffix(file, ".md")
	if !ok || len(l.Codes) == 0 {
		return ""
	}
	folder, own := l.Folder(file)
	if own == "" {
		own = l.language(file)
	}
	if strings.EqualFold(own, code) && has(file) {
		return file
	}
	for _, e := range Endings(own) {
		if s, ok := strings.CutSuffix(stem, e); ok {
			stem = s
			break
		}
	}
	if b := path.Base(stem); b == "_index" || b == "index" {
		stem = strings.TrimSuffix(strings.TrimSuffix(stem, b), "/")
	}
	at, plain := stem, strings.EqualFold(code, l.Codes[0])
	if folder != "" {
		at, plain = path.Join(l.Dir, code, strings.TrimPrefix(stem, folder)), true
	}
	stems := []string{path.Join(at, "_index"), path.Join(at, "index")}
	if at != "" && at != path.Join(l.Dir, code) {
		stems = append([]string{at}, stems...)
	}
	for _, s := range stems {
		if plain && has(s+".md") {
			return s + ".md"
		}
		for _, e := range Endings(code) {
			if has(s + e + ".md") {
				return s + e + ".md"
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
