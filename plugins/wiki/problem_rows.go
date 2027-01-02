package main

import (
	"context"
	"fmt"
	"net/url"

	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni/plugin"
)

// problemsOpen is how many pages the list shows with their problems open. More are for
// looking one up.
const problemsOpen = 50

// problemWindow is what the page asks wiki.problems for: a window of the pages that
// have an error, or with warnings true any finding.
type problemWindow struct {
	Warnings bool `json:"warnings"`
	plugin.Window
}

// problemList is what the page problems.glimmer.go shows.
type problemList struct {
	Note     string `json:"note"`     // how many problems there are, in words
	Listed   bool   `json:"listed"`   // there are rows, in some window
	Warnings bool   `json:"warnings"` // there are warnings, listed or not
	plugin.Rows
}

// problemRows lists the pages that have findings, the findings of each below it. A row's
// record has the href of the page.
func (s *server) problemRows(ctx context.Context, snap *validate.Snapshot, res validate.Result, draft bool, w problemWindow) problemList {
	files := res.Files
	if !w.Warnings {
		files = onlyErrors(files)
	}
	part, total := plugin.Cut(files, w.Window)
	out := problemList{Note: problemNote(res.Counts, draft), Listed: total > 0, Warnings: res.Counts.Warnings > 0,
		Rows: plugin.Rows{Rows: []plugin.Row{}, Total: total}}
	for i, f := range part {
		at := map[string]any{"href": (&url.URL{Path: "/" + f.Path}).EscapedPath()}
		row := plugin.Row{Key: f.Path, Label: s.titleOf(ctx, snap, f.Path) + "  ·  /" + f.Path, Icon: "description",
			Open: w.Offset+i < problemsOpen, Record: at}
		for j, fd := range f.Findings {
			kid := plugin.Row{Key: fmt.Sprintf("%s#%d", f.Path, j), Label: "Page settings", Detail: fd.Message, Icon: "warning", Record: at}
			if fd.Line > 0 {
				kid.Label = fmt.Sprintf("Line %d", fd.Line)
			}
			if fd.Severity == validate.SeverityError {
				kid.Icon = "error"
			}
			row.Kids = append(row.Kids, kid)
		}
		out.Rows.Rows = append(out.Rows.Rows, row)
	}
	return out
}

func problemNote(c validate.Counts, draft bool) string {
	where := "The published pages have "
	if draft {
		where = "This draft has "
	}
	number := func(n int, of string) string {
		if n != 1 {
			of += "s"
		}
		return fmt.Sprintf("%d %s", n, of)
	}
	switch {
	case c.Errors == 0 && c.Warnings == 0:
		return where + "no problems."
	case c.Warnings == 0:
		return where + number(c.Errors, "error") + "."
	}
	return where + number(c.Errors, "error") + " and " + number(c.Warnings, "warning") + "."
}
