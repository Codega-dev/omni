//go:build ignore

// Package views holds the wiki plugin's served glimmer files (pages/ — full views). See
// drafts.glimmer.go for the format contract: real glimmer file, parsed
// with go/ast, never executed, //go:build ignore keeps it out of the
// headless plugin binary.
package views

import (
	"github.com/ricochet2200/glimmer/editors"
	"github.com/ricochet2200/glimmer/inputs"
	"github.com/ricochet2200/glimmer/layout"
	"github.com/ricochet2200/glimmer/theme"
)

// History is the wiki plugin's history dialog: heading plus a push-only
// detail scope showing one revision's message and diff.
type History struct{}

// Build lays out this widget's initial child tree. Garnish reads and
// rewrites this method in place — anything else in the file (the struct
// definition, helpers, comments, imports you've added) is preserved.
func (history *History) Build() {
	history.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(2)))
	wiki_history_heading := inputs.NewLabel("wiki-history-heading", "History")
	history.AddChild(wiki_history_heading)
	wiki_history_detail := inputs.NewContainer("wiki-history-detail")
	wiki_history_detail.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(1)))
	wiki_history_message := inputs.NewLabel("wiki-history-message", "")
	wiki_history_detail.AddChild(wiki_history_message)
	wiki_history_diff := editors.NewEditor("wiki-history-diff", nil)
	wiki_history_detail.AddChild(wiki_history_diff)
	history.AddChild(wiki_history_detail)
}

// HistoryBindings is the data half: push-only record scope, no wires.
const HistoryBindings = `{
  "Records": [
    {
      "Target": "wiki-history-detail",
      "Table": "",
      "Fields": [
        {"Target": "wiki-history-message", "Column": "message"},
        {"Target": "wiki-history-diff", "Column": "diff"}
      ]
    }
  ],
  "Wires": []
}`
