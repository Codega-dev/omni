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

// DraftChanges lists the files that a draft changes, shows what changed in the one selected,
// and takes a change back.
type DraftChanges struct{}

// Build lays out this widget's initial child tree. Garnish reads and
// rewrites this method in place — anything else in the file (the struct
// definition, helpers, comments, imports you've added) is preserved.
func (draftChanges *DraftChanges) Build() {
	draftChanges.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_differ_note := inputs.NewLabel("wiki-differ-note", "Loading…")
	wiki_differ_note.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	wiki_differ_note.Wrap = true
	draftChanges.AddChild(wiki_differ_note)
	wiki_differ_error := inputs.NewLabel("wiki-differ-error", "")
	wiki_differ_error.SetVisible(false)
	wiki_differ_error.TextColor = theme.ColorValue{Token: "Error"}
	wiki_differ_error.Wrap = true
	draftChanges.AddChild(wiki_differ_error)
	wiki_differ_columns := inputs.NewContainer("wiki-differ-columns")
	catalog.ApplyVariant(wiki_differ_columns, "Container", "Plain")
	wiki_differ_columns.SetLayout(layout.NewAutoGridLayout(theme.Active().Tokens.Space(104), theme.Active().Tokens.Space(theme.GapUnitLoose), theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_differ_columns.SetStretch(1, 0)
	wiki_differ_list := inputs.NewTree("wiki-differ-list")
	wiki_differ_list.SetVisible(false)
	wiki_differ_list.SuppressHierarchy = true
	wiki_differ_list.SuppressHeader = true
	wiki_differ_list.HideRoot = true
	wiki_differ_list.OverflowY = inputs.OverflowAuto
	wiki_differ_list.MinimalChrome = true
	wiki_differ_list.SetStretch(1, 0)
	wiki_differ_list.SetFixedSize(0, theme.Active().Tokens.Space(100))
	wiki_differ_columns.AddChild(wiki_differ_list)
	wiki_differ_change := inputs.NewContainer("wiki-differ-change")
	catalog.ApplyVariant(wiki_differ_change, "Container", "Plain")
	wiki_differ_change.SetLayout(layout.NewVerticalLayout(0))
	wiki_differ_change.OverflowY = inputs.OverflowAuto
	wiki_differ_change.SetFixedSize(0, theme.Active().Tokens.Space(100))
	wiki_differ_columns.AddChild(wiki_differ_change)
	draftChanges.AddChild(wiki_differ_columns)
	wiki_differ_actions := inputs.NewContainer("wiki-differ-actions")
	catalog.ApplyVariant(wiki_differ_actions, "Container", "Plain")
	wiki_differ_actions.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_differ_actions.SetStyle(&render.Style{Padding: render.Box{Top: theme.Active().Tokens.Space(theme.InsetUnitSm), Bottom: theme.Active().Tokens.Space(theme.InsetUnitMd)}})
	wiki_differ_actions.SetStretch(1, 0)
	wiki_differ_undo := inputs.NewButton("wiki-differ-undo", "Undo the change…")
	catalog.ApplyVariant(wiki_differ_undo, "Button", "Text")
	wiki_differ_undo.SetVisible(false)
	wiki_differ_actions.AddChild(wiki_differ_undo)
	wiki_differ_back := inputs.NewButton("wiki-differ-back", "Bring it back")
	catalog.ApplyVariant(wiki_differ_back, "Button", "Text")
	wiki_differ_back.SetVisible(false)
	wiki_differ_actions.AddChild(wiki_differ_back)
	wiki_differ_spacer := inputs.NewSpacer("wiki-differ-spacer")
	wiki_differ_actions.AddChild(wiki_differ_spacer)
	wiki_differ_close := inputs.NewButton("wiki-differ-close", "Close")
	catalog.ApplyVariant(wiki_differ_close, "Button", "Text")
	wiki_differ_actions.AddChild(wiki_differ_close)
	wiki_differ_open := inputs.NewButton("wiki-differ-open", "Open")
	catalog.ApplyVariant(wiki_differ_open, "Button", "Filled")
	wiki_differ_open.SetEnabled(false)
	wiki_differ_actions.AddChild(wiki_differ_open)
	draftChanges.AddChild(wiki_differ_actions)

	// Wires
	wiki_differ_list.SubscribeActivated(func(v inputs.RowActivated) { draftChanges.openRow(v) })
	wiki_differ_undo.SubscribeClicked(func() { draftChanges.undo() })
	wiki_differ_back.SubscribeClicked(func() { draftChanges.undo() })
	wiki_differ_close.SubscribeClicked(func() { draftChanges.close() })
	wiki_differ_open.SubscribeClicked(func() { draftChanges.open() })
}

func (draftChanges *DraftChanges) openRow(_ inputs.RowActivated) {}
func (draftChanges *DraftChanges) undo()                         {}
func (draftChanges *DraftChanges) close()                        {}
func (draftChanges *DraftChanges) open()                         {}

// DraftChangesBindings is the data half: wiki.draft.details has the files and what may be
// done with each. The host shows a change, and takes one back, since the page may be open
// with text that is not saved. draft and path, the page it is opened from, are the host's.
const DraftChangesBindings = `{
  "Title": "Changes in this draft",
  "Width": "lg",
  "Lists": [{"Target": "wiki-differ-list", "Handler": "wiki.draft.details", "On": ["wiki.changed"], "Args": [{"Name": "rows", "Value": "changes"}, {"Name": "draft", "Param": "draft"}, {"Name": "front", "Param": "path"}]}],
  "Records": [
    {
      "Target": "draftChanges-root",
      "List": "wiki-differ-list",
      "Fields": [
        {"Target": "wiki-differ-note", "Column": "note"},
        {"Target": "wiki-differ-note", "Column": "note", "Property": "Visible"},
        {"Target": "wiki-differ-error", "Column": "error"},
        {"Target": "wiki-differ-error", "Column": "error", "Property": "Visible"},
        {"Target": "wiki-differ-list", "Column": "listed", "Property": "Visible"},
        {"Target": "wiki-differ-columns", "Column": "listed", "Property": "Visible"}
      ]
    },
    {
      "Target": "draftChanges-root",
      "List": "wiki-differ-list",
      "Selected": true,
      "Fields": [
        {"Target": "wiki-differ-open", "Column": "page", "Property": "Enabled"},
        {"Target": "wiki-differ-undo", "Column": "undo", "Property": "Visible"},
        {"Target": "wiki-differ-back", "Column": "back", "Property": "Visible"}
      ]
    }
  ],
  "Slots": [{"Target": "wiki-differ-change", "Name": "changed_file", "Args": [{"Name": "draft", "Widget": "wiki-differ-list", "Column": "draft"}, {"Name": "path", "Widget": "wiki-differ-list", "Column": "path"}, {"Name": "status", "Widget": "wiki-differ-list", "Column": "status"}, {"Name": "version", "Widget": "wiki-differ-list", "Column": "version"}, {"Name": "before", "Widget": "wiki-differ-list", "Column": "before"}]}],
  "Wires": [
    {"SenderID": "wiki-differ-list", "Signal": "Activated", "Command": "open_page", "Args": [{"Name": "draft", "Column": "draft"}, {"Name": "path", "Column": "path"}]},
    {"SenderID": "wiki-differ-undo", "Signal": "Clicked", "Command": "undo_change", "Args": [{"Name": "draft", "Widget": "wiki-differ-list", "Column": "draft"}, {"Name": "path", "Widget": "wiki-differ-list", "Column": "path"}, {"Name": "status", "Widget": "wiki-differ-list", "Column": "status"}, {"Name": "title", "Widget": "wiki-differ-list", "Column": "title"}]},
    {"SenderID": "wiki-differ-back", "Signal": "Clicked", "Command": "undo_change", "Args": [{"Name": "draft", "Widget": "wiki-differ-list", "Column": "draft"}, {"Name": "path", "Widget": "wiki-differ-list", "Column": "path"}, {"Name": "status", "Widget": "wiki-differ-list", "Column": "status"}, {"Name": "title", "Widget": "wiki-differ-list", "Column": "title"}]},
    {"SenderID": "wiki-differ-close", "Signal": "Clicked", "Command": "close"},
    {"SenderID": "wiki-differ-open", "Signal": "Clicked", "Command": "open_page", "Args": [{"Name": "draft", "Widget": "wiki-differ-list", "Column": "draft"}, {"Name": "path", "Widget": "wiki-differ-list", "Column": "path"}]}
  ]
}`
