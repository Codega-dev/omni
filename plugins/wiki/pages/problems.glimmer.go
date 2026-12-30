//go:build ignore

// Package views holds the wiki plugin's served glimmer files (pages/ — full views). See
// drafts.glimmer.go for the format contract: real glimmer file, parsed
// with go/ast, never executed, //go:build ignore keeps it out of the
// headless plugin binary.
package views

import (
	"github.com/ricochet2200/glimmer/catalog"
	"github.com/ricochet2200/glimmer/inputs"
	"github.com/ricochet2200/glimmer/layout"
	"github.com/ricochet2200/glimmer/render"
	"github.com/ricochet2200/glimmer/theme"
)

// Problems lists what is wrong in the wiki, or in the draft shown, each problem below
// its page, which a click on it opens. For the person who looks after the wiki.
type Problems struct{}

// Build lays out this widget's initial child tree. Garnish reads and
// rewrites this method in place — anything else in the file (the struct
// definition, helpers, comments, imports you've added) is preserved.
func (problems *Problems) Build() {
	problems.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_problems_note := inputs.NewLabel("wiki-problems-note", "Checking every page…")
	wiki_problems_note.Wrap = true
	problems.AddChild(wiki_problems_note)
	wiki_problems_error := inputs.NewLabel("wiki-problems-error", "")
	wiki_problems_error.SetVisible(false)
	wiki_problems_error.Wrap = true
	problems.AddChild(wiki_problems_error)
	wiki_problems_warnings := inputs.NewCheckbox("wiki-problems-warnings", []string{"Warnings too"})
	wiki_problems_warnings.SetVisible(false)
	problems.AddChild(wiki_problems_warnings)
	wiki_problems_list := inputs.NewTree("wiki-problems-list")
	wiki_problems_list.SetVisible(false)
	wiki_problems_list.SuppressHeader = true
	wiki_problems_list.HideRoot = true
	wiki_problems_list.OverflowY = inputs.OverflowAuto
	wiki_problems_list.MinimalChrome = true
	wiki_problems_list.SetStretch(1, 0)
	wiki_problems_list.SetFixedSize(0, theme.Active().Tokens.Space(100))
	problems.AddChild(wiki_problems_list)
	wiki_problems_actions := inputs.NewContainer("wiki-problems-actions")
	catalog.ApplyVariant(wiki_problems_actions, "Container", "Plain")
	wiki_problems_actions.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_problems_actions.SetStyle(&render.Style{Padding: render.Box{Top: theme.Active().Tokens.Space(theme.InsetUnitSm), Bottom: theme.Active().Tokens.Space(theme.InsetUnitMd)}})
	wiki_problems_spacer := inputs.NewSpacer("wiki-problems-spacer")
	wiki_problems_actions.AddChild(wiki_problems_spacer)
	wiki_problems_close := inputs.NewButton("wiki-problems-close", "Close")
	catalog.ApplyVariant(wiki_problems_close, "Button", "Text")
	wiki_problems_actions.AddChild(wiki_problems_close)
	problems.AddChild(wiki_problems_actions)

	// Wires
	wiki_problems_warnings.SubscribeChanged(func(_ []int) { problems.refresh() })
	wiki_problems_list.SubscribeRowClicked(func(v inputs.RowActivated) { problems.open(v) })
	wiki_problems_list.SubscribeActivated(func(v inputs.RowActivated) { problems.open(v) })
	wiki_problems_close.SubscribeClicked(func() { problems.close() })
}

func (problems *Problems) refresh()                   {}
func (problems *Problems) open(_ inputs.RowActivated) {}
func (problems *Problems) close()                     {}

// ProblemsBindings is the data half: wiki.problems fills the list and the words above
// it. draft is the host's, "" for the published pages.
const ProblemsBindings = `{
  "Title": "Problems in the wiki",
  "Lists": [
    {
      "Target": "wiki-problems-list",
      "Handler": "wiki.problems",
      "Args": [
        {"Name": "rows", "Value": true},
        {"Name": "draft", "Param": "draft"},
        {"Name": "warnings", "Widget": "wiki-problems-warnings", "Output": "checked"}
      ]
    }
  ],
  "Records": [
    {
      "Target": "problems-root",
      "List": "wiki-problems-list",
      "Fields": [
        {"Target": "wiki-problems-note", "Column": "note"},
        {"Target": "wiki-problems-note", "Column": "note", "Property": "Visible"},
        {"Target": "wiki-problems-error", "Column": "error"},
        {"Target": "wiki-problems-error", "Column": "error", "Property": "Visible"},
        {"Target": "wiki-problems-warnings", "Column": "warnings", "Property": "Visible"},
        {"Target": "wiki-problems-list", "Column": "listed", "Property": "Visible"}
      ]
    }
  ],
  "Wires": [
    {"SenderID": "wiki-problems-warnings", "Signal": "Changed", "Command": "refresh"},
    {"SenderID": "wiki-problems-list", "Signal": "RowClicked", "Command": "open", "Args": [{"Name": "href", "Column": "href"}]},
    {"SenderID": "wiki-problems-list", "Signal": "Activated", "Command": "open", "Args": [{"Name": "href", "Column": "href"}]},
    {"SenderID": "wiki-problems-close", "Signal": "Clicked", "Command": "close"}
  ]
}`
