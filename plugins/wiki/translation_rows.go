package main

import (
	"path"
	"slices"
	"strconv"
	"strings"

	"example.com/omni/plugin"
)

// The lists of the page languages.glimmer.go, as "rows" of wiki.translations names them.
const (
	rowsFiles     = "files"     // the pages in their folders, with a chip for each language
	rowsLanguages = "languages" // the languages, with how much is missing
)

// translationWindow is what that page asks wiki.translations for beside a draft.
type translationWindow struct {
	Rows string `json:"rows"`
	Find string `json:"find"` // only the pages whose path has it
	plugin.Window
}

// followJobs is after how many seconds a page asks again while a translation runs.
const followJobs = 2

// translationPart is what the page shows. Title and Hint are said in place of the lists
// when there is nothing to list.
type translationPart struct {
	Listed bool   `json:"listed"`
	Empty  bool   `json:"empty"`
	Title  string `json:"title"`
	Hint   string `json:"hint"`
	todo
	plugin.Rows
}

// todo is what can be translated of something: the words for doing all of it, and for
// making only what there is none of, which is said when that is less.
type todo struct {
	All   string `json:"all"`
	Some  string `json:"some"`
	Where string `json:"where"`
}

func (c counted) todo(model bool, draft string) todo {
	if !model || c.missing+c.old == 0 {
		return todo{}
	}
	out := todo{Where: "Into this draft"}
	switch {
	case c.old == 0:
		out.All = "Make " + numbered(c.missing, "translation")
	case c.missing == 0:
		out.All = "Bring " + numbered(c.old, "translation") + " up to date"
	default:
		out.All = "Make " + numbered(c.missing, "translation") + " and bring " + strconv.Itoa(c.old) + " up to date"
		out.Some = "Only make what is missing"
	}
	if draft == "" {
		out.Where = "Into your draft “" + translationDraftName + "”, for you to read and publish"
	}
	return out
}

// noTranslations is the answer in a wiki with one language.
func noTranslations() translationPart {
	return translationPart{Empty: true, Title: "This wiki has one language",
		Hint: "An administrator of the server gives it more: a folder for each, in the wiki plugin's settings.",
		Rows: plugin.Rows{Rows: []plugin.Row{}}}
}

// translationRows is one of the lists of t. exists says of a file whether it is there.
func translationRows(t translationsOut, w translationWindow, exists func(string) bool, running bool) translationPart {
	all := &fileRow{pages: t.Pages}
	out := translationPart{Listed: true, todo: all.count("", exists).todo(t.Model, t.Draft)}
	if w.Rows == rowsLanguages {
		out.Rows.Rows = languageRows(t, exists)
	} else {
		out.Rows.Rows = fileRows(t, strings.ToLower(strings.TrimSpace(w.Find)), exists)
		out.Columns = []plugin.Column{{Title: "File", Field: "name", Stretch: true}}
		for _, l := range t.Languages[1:] {
			out.Columns = append(out.Columns, plugin.Column{Title: l.Name, Field: l.Code, Chip: true})
		}
	}
	out.Rows.Rows, out.Total = plugin.Cut(out.Rows.Rows, w.Window)
	if running {
		out.Again = followJobs
	}
	return out
}

// languageRows has a row for each language but the default one.
func languageRows(t translationsOut, exists func(string) bool) []plugin.Row {
	out := []plugin.Row{}
	all := &fileRow{pages: t.Pages}
	for _, l := range t.Languages[1:] {
		do, guidance := all.count(l.Code, exists).todo(t.Model, t.Draft), "Guidance"
		if !l.HasGuidance {
			guidance = "Write guidance"
		}
		out = append(out, plugin.Row{Key: l.Code, Label: l.Name, Record: map[string]any{
			"counts": l.Code + " · " + l.told(), "guidance": guidance, "languages": []string{l.Code},
			"all": do.All, "some": do.Some, "where": do.Where,
		}})
	}
	return out
}

// told says how much of the wiki is in the language.
func (l translatedLanguage) told() string {
	var parts []string
	for _, c := range []struct {
		n    int
		what string
	}{{l.Missing, "not translated"}, {l.Stale, "out of date"}, {l.Failed, "failed"}} {
		if c.n > 0 {
			parts = append(parts, strconv.Itoa(c.n)+" "+c.what)
		}
	}
	if len(parts) == 0 {
		return "all " + numbered(l.Pages, "page") + " up to date"
	}
	return strings.Join(parts, ", ") + " of " + numbered(l.Pages, "page")
}

// fileRow is a page of the default language, or a folder with what is in it.
type fileRow struct {
	path, name string
	folder     bool
	pages      []translatedPage // it, or all that are in the folder
	kids       []*fileRow
}

// fileRows are the pages of the default language in their folders, a folder's own page
// first and then as the names sort. A folder is open that holds something to do, and any
// one while something is looked for.
func fileRows(t translationsOut, find string, exists func(string) bool) []plugin.Row {
	base := strings.Trim(t.Languages[0].Folder, "/")
	root := &fileRow{path: base, folder: true}
	dirs := map[string]*fileRow{base: root}
	var dir func(string) *fileRow
	dir = func(at string) *fileRow {
		if d := dirs[at]; d != nil {
			return d
		}
		if at == "." || at == "/" || at == "" {
			return root
		}
		d := &fileRow{path: at, name: path.Base(at), folder: true}
		dirs[at] = d
		up := dir(path.Dir(at))
		up.kids = append(up.kids, d)
		return d
	}
	own := func(file string) bool { return path.Base(file) == "_index.md" }
	for _, p := range t.Pages {
		if find != "" && !strings.Contains(strings.ToLower(strings.TrimPrefix(p.Path, base+"/")), find) {
			continue
		}
		name := path.Base(p.Path)
		if own(p.Path) {
			name = "Folder page"
		}
		in := dir(path.Dir(p.Path))
		in.kids = append(in.kids, &fileRow{path: p.Path, name: name, pages: []translatedPage{p}})
	}
	var rows func(f *fileRow) []plugin.Row
	rows = func(f *fileRow) []plugin.Row {
		slices.SortFunc(f.kids, func(a, b *fileRow) int {
			if own(a.path) != own(b.path) {
				if own(a.path) {
					return -1
				}
				return 1
			}
			return strings.Compare(strings.ToLower(a.name), strings.ToLower(b.name))
		})
		out := []plugin.Row{}
		for _, k := range f.kids {
			row := plugin.Row{Key: k.path, Label: k.name, Icon: "description", Kids: rows(k)}
			if find != "" { // rows of their own: what was closed before must not hide what is found
				row.Key = find + ":" + k.path
			}
			if k.folder {
				row.Icon = "folder"
				for _, in := range k.kids {
					k.pages = append(k.pages, in.pages...)
				}
			} else {
				row.Kids = nil
			}
			all := k.count("", exists)
			row.Open = k.folder && (find != "" || all.missing+all.old > 0)
			row.Record = map[string]any{"name": k.name}
			if !k.folder {
				row.Record["draft"], row.Record["page"] = t.Draft, k.path
			}
			for _, l := range t.Languages[1:] {
				row.Record[l.Code] = k.cell(t, l, exists)
			}
			out = append(out, row)
		}
		return out
	}
	return rows(root)
}

// counted is how many translations of some pages are to be made, and to be made again.
type counted struct{ missing, old int }

// count counts the translations of the row into a language, or into all with "".
func (f *fileRow) count(code string, exists func(string) bool) (out counted) {
	for _, p := range f.pages {
		for in, tr := range p.Translations {
			switch {
			case code != "" && in != code || tr.State == translationCurrent:
			case tr.missing(exists):
				out.missing++
			default:
				out.old++
			}
		}
	}
	return out
}

// missing reports whether there is no such file: a translation that failed may have been
// there before.
func (tr translationOut) missing(exists func(string) bool) bool {
	return tr.State == translationMissing || tr.State == translationFailed && !exists(tr.Path)
}

// chipOf is what the chip of a state says when it is pointed at, and its color, the worst
// state last: a folder has the worst of what is in it.
var chipOf = []struct{ state, says, color string }{
	{translationCurrent, "Up to date", "Success"},
	{translationStale, "Out of date", "Warning"},
	{translationMissing, "Not translated", "Default"},
	{translationFailed, "The last translation failed", "Error"},
}

// cell is the chip of the row in a language, with what can be done there: all and some
// for a folder; open, act and paths for a page.
func (f *fileRow) cell(t translationsOut, l translatedLanguage, exists func(string) bool) map[string]any {
	at, why := 0, ""
	for _, p := range f.pages {
		tr := p.Translations[l.Code]
		if i := slices.IndexFunc(chipOf, func(c struct{ state, says, color string }) bool { return c.state == tr.State }); i > at {
			at, why = i, tr.Error
		}
	}
	out := map[string]any{"label": strings.ToUpper(l.Code), "color": chipOf[at].color, "tip": l.Name + ": " + chipOf[at].says,
		"languages": []string{l.Code}, "draft": t.Draft}
	if f.folder {
		do := f.count(l.Code, exists).todo(t.Model, t.Draft)
		out["folder"], out["all"], out["some"], out["where"] = f.path, do.All, do.Some, do.Where
		return out
	}
	tr := f.pages[0].Translations[l.Code]
	missing := tr.missing(exists)
	out["why"], out["pages"] = why, []string{f.path}
	if !missing {
		out["path"] = tr.Path
	}
	if t.Model {
		out["act"] = "Translate again"
		if missing {
			out["act"] = "Translate"
		} else if tr.State == translationStale {
			out["act"] = "Bring up to date"
		}
	}
	if !missing && tr.State != translationCurrent {
		out["paths"] = []string{tr.Path} // that somebody may find to be up to date
	}
	return out
}

// jobPart is what the page shows of the translator's jobs.
type jobPart struct {
	Listed bool `json:"listed"`
	plugin.Rows
}

// jobRows has a row for each job that is not over, and for those of the person me that
// are, until they put them away.
func jobRows(jobs []*translateJob, me string) jobPart {
	out := jobPart{Rows: plugin.Rows{Rows: []plugin.Row{}}}
	for _, j := range jobs {
		o := j.snapshot()
		over := o.State == jobDone || o.State == jobCancelled
		if over && (o.By != me || j.isRead()) {
			continue
		}
		title, act := "Translating: "+strconv.Itoa(o.Done)+" of "+numbered(o.Total, "page"), "Cancel"
		switch {
		case o.State == jobQueued:
			title = "Waiting to translate " + numbered(o.Total, "page")
		case o.Stopped != "":
			title = "The translation stopped: " + o.Stopped
		case o.State == jobCancelled:
			title = "The translation was cancelled"
		case over:
			title = "Translated"
		}
		var note []string
		say := func(files []string) {
			note = append(note, files[:min(len(files), maxTold)]...)
		}
		if over {
			act = "Close"
			if o.Message != "" {
				note = append(note, strings.ToUpper(o.Message[:1])+o.Message[1:])
			}
		} else {
			out.Again = followJobs
			say(o.Now)
		}
		var problems []string
		for _, p := range append(slices.Clone(o.Failed), o.Review...) {
			problems = append(problems, p.Path+": "+p.Message)
		}
		if say(problems); len(problems) > maxTold {
			note = append(note, "and "+strconv.Itoa(len(problems)-maxTold)+" more")
		}
		out.Rows.Rows = append(out.Rows.Rows, plugin.Row{Key: o.ID, Label: title, Record: map[string]any{
			"note": strings.Join(note, "\n"), "done": float64(o.Done) / float64(max(o.Total, 1)), "running": !over, "act": act,
		}})
	}
	out.Total = len(out.Rows.Rows)
	out.Listed = out.Total > 0
	return out
}

// maxTold is how many files a job's row names of each kind.
const maxTold = 3

func (j *translateJob) isRead() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.read
}

// running reports whether a job of the draft is not over.
func (q *translateJobs) running(draft string) bool {
	return slices.ContainsFunc(q.of(&draft), func(j *translateJob) bool { return !j.over() })
}
