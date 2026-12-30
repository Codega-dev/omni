package main

import (
	"cmp"
	"context"
	"fmt"
	"log"
	"slices"
	"strings"

	"example.com/omni/plugin"
)

// pastList is what the page page_history.glimmer.go shows.
type pastList struct {
	Note string `json:"note"`
	plugin.Rows
}

// pastRow is a version of a page, or a PDF of the archive that belongs to none of them:
// from before the wiki, or of a version that was published elsewhere.
type pastRow struct {
	historyRow
	alone bool // a PDF only
}

var archivedAs = map[string]string{
	sourcePublished: "Published PDF",
	sourceRegen:     "Regenerated PDF",
	sourceImported:  "Imported PDF",
}

// pastRows lists the versions of a page with the PDFs that belong to none of them. A
// row's record says what the version is (told, changes, version, before, pdf, date) and
// what can be done with it: can_open, can_restore, can_save its PDF, and can for any of
// them. Only who may edit is offered to restore, which edit says. question asks before the version goes into the draft called into, or into a new
// one for "".
func pastRows(versions []historyRow, archived []archivedPDF, more bool, into string, edit bool, w plugin.Window) pastList {
	rows := withArchived(versions, archived, w)
	out := pastList{}
	switch {
	case len(rows) == 0:
		out.Note = "This page has no history yet. Its first save will show here."
	case more:
		out.Note = fmt.Sprintf("These are the latest %d versions; there are older ones.", len(versions))
	}
	if into == "" {
		into = "a new draft"
	} else {
		into = "the draft “" + into + "”"
	}
	part, total := plugin.Cut(rows, w)
	out.Rows = plugin.Rows{Rows: make([]plugin.Row, len(part)), Total: total}
	for i, r := range part {
		text := r.Version != ""
		restore := edit && text && r.Version != versions[0].Version // the first is what the page is now
		out.Rows.Rows[i] = plugin.Row{Key: r.key(), Label: r.label(w), Record: map[string]any{
			"told": r.told(w), "changes": r.changes(), "version": r.Version, "before": r.Before, "pdf": r.PDF,
			"date": r.when(w), "summary": r.summary(), "can_open": text, "can_restore": restore, "can_save": r.PDF != "", "can": text || r.PDF != "",
			"question": "The page as it was on " + r.when(w) + " goes into " + into + ". What is published stays as it is until the draft is published.",
		}}
	}
	return out
}

// withArchived puts the PDFs that belong to no version among the versions by their day,
// after the versions of that day. Those without a date come last.
func withArchived(versions []historyRow, archived []archivedPDF, w plugin.Window) []pastRow {
	var rows []pastRow
	taken := map[string]bool{}
	for _, v := range versions {
		rows = append(rows, pastRow{historyRow: v})
		taken[v.PDF] = true
	}
	for _, a := range slices.Backward(archived) {
		if taken[a.Name] {
			continue
		}
		at := len(rows)
		if a.Date != "" {
			at = slices.IndexFunc(rows, func(r pastRow) bool {
				day, _, _ := strings.Cut(r.when(w), " ")
				return day < a.Date
			})
			if at < 0 {
				at = len(rows)
			}
		}
		r := pastRow{alone: true, historyRow: historyRow{DocVersion: a.Version, PDF: a.Name}}
		r.Date, r.Message = a.Date, archivedAs[a.Source]
		rows = slices.Insert(rows, at, r)
	}
	return rows
}

// key names the row: a commit is one version of the page, and a PDF has a name.
func (r pastRow) key() string {
	if r.alone {
		return "pdf:" + r.PDF
	}
	return r.Sha
}

// when is the version's time on the person's clock, or a PDF's day as its name has it.
func (r pastRow) when(w plugin.Window) string { return clock(r.Date, w) }

// who names those who wrote a version, or who published it when nobody else is known.
func (r pastRow) who() string {
	if len(r.Authors) > 0 {
		return strings.Join(r.Authors, ", ")
	}
	return r.Author
}

func (r pastRow) named() string {
	if r.DocVersion == "" {
		return ""
	}
	return "v" + r.DocVersion
}

// summary is the first line of the version's message.
func (r pastRow) summary() string {
	first, _, _ := strings.Cut(strings.TrimSpace(r.Message), "\n")
	return first
}

func (r pastRow) label(w plugin.Window) string {
	parts := slices.DeleteFunc([]string{r.named(), r.who(), r.summary()}, func(s string) bool { return s == "" })
	return strings.TrimSpace(r.when(w) + "  " + strings.Join(parts, " · "))
}

// told is the version's message, and who made it when.
func (r pastRow) told(w plugin.Window) string {
	when := r.when(w)
	if who := r.who(); who != "" {
		when += " by " + who
		if r.Author != "" && r.Author != who {
			when += ", published by " + r.Author
		}
	}
	if v := r.named(); v != "" {
		when += " · " + v
	}
	return strings.TrimSpace(r.Message) + "\n" + strings.TrimSpace(when)
}

// changes are git's lines about the version, without those about the file.
func (r pastRow) changes() string {
	if r.alone {
		return "Only the PDF is kept of this version."
	}
	if i := strings.Index(r.Diff, "\n@@ "); strings.HasPrefix(r.Diff, "diff ") && i > 0 {
		return r.Diff[i+1:]
	}
	if r.Diff == "" {
		return "This version changed nothing on this page."
	}
	return r.Diff
}

// draftNamed is what people call a draft, "" for no draft.
func (s *server) draftNamed(ctx context.Context, draft string) string {
	if draft == "" {
		return ""
	}
	d, err := s.detailsOf(ctx, draft)
	if err != nil {
		log.Printf("wiki: the name of the draft %s: %v", draft, err)
	}
	return cmp.Or(d.Name, draft)
}
