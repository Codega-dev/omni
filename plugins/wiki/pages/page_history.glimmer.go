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

// PageHistory lists the versions a page has had, with the changes of the one selected,
// which can be read as it was, saved as the PDF kept of it, and put back into a draft.
type PageHistory struct{}

// Build lays out this widget's initial child tree. Garnish reads and
// rewrites this method in place — anything else in the file (the struct
// definition, helpers, comments, imports you've added) is preserved.
func (pageHistory *PageHistory) Build() {
	pageHistory.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_past_columns := inputs.NewContainer("wiki-past-columns")
	catalog.ApplyVariant(wiki_past_columns, "Container", "Plain")
	wiki_past_columns.SetLayout(layout.NewAutoGridLayout(theme.Active().Tokens.Space(104), theme.Active().Tokens.Space(theme.GapUnitLoose), theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_past_columns.SetStretch(1, 0)
	wiki_past_list := inputs.NewTree("wiki-past-list")
	wiki_past_list.SuppressHierarchy = true
	wiki_past_list.SuppressHeader = true
	wiki_past_list.HideRoot = true
	wiki_past_list.OverflowY = inputs.OverflowAuto
	wiki_past_list.MinimalChrome = true
	wiki_past_list.SetStretch(1, 0)
	wiki_past_list.SetFixedSize(0, theme.Active().Tokens.Space(48))
	wiki_past_columns.AddChild(wiki_past_list)
	wiki_past_side := inputs.NewContainer("wiki-past-side")
	catalog.ApplyVariant(wiki_past_side, "Container", "Plain")
	wiki_past_side.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_past_side.OverflowY = inputs.OverflowAuto
	wiki_past_side.SetFixedSize(0, theme.Active().Tokens.Space(120))
	wiki_past_note := inputs.NewLabel("wiki-past-note", "Loading…")
	wiki_past_note.Wrap = true
	wiki_past_side.AddChild(wiki_past_note)
	wiki_past_error := inputs.NewLabel("wiki-past-error", "")
	wiki_past_error.SetVisible(false)
	wiki_past_error.Wrap = true
	wiki_past_side.AddChild(wiki_past_error)
	wiki_past_tools := inputs.NewContainer("wiki-past-tools")
	catalog.ApplyVariant(wiki_past_tools, "Container", "Plain")
	wiki_past_tools.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitTight)))
	wiki_past_tools.SetVisible(false)
	wiki_past_open := inputs.NewButton("wiki-past-open", "Open")
	catalog.ApplyVariant(wiki_past_open, "Button", "Outlined")
	wiki_past_open.SetIconName("visibility")
	wiki_past_open.SetSize(theme.ButtonSizeSmall)
	wiki_past_open.SetTooltip("Read the page as it was")
	wiki_past_tools.AddChild(wiki_past_open)
	wiki_past_pdf := inputs.NewButton("wiki-past-pdf", "PDF")
	catalog.ApplyVariant(wiki_past_pdf, "Button", "Outlined")
	wiki_past_pdf.SetIconName("picture_as_pdf")
	wiki_past_pdf.SetSize(theme.ButtonSizeSmall)
	wiki_past_pdf.SetTooltip("Save the PDF kept of this version")
	wiki_past_tools.AddChild(wiki_past_pdf)
	wiki_past_restore := inputs.NewButton("wiki-past-restore", "Restore…")
	catalog.ApplyVariant(wiki_past_restore, "Button", "Outlined")
	wiki_past_restore.SetIconName("undo")
	wiki_past_restore.SetSize(theme.ButtonSizeSmall)
	wiki_past_restore.SetTooltip("Put this version into a draft")
	wiki_past_tools.AddChild(wiki_past_restore)
	wiki_past_side.AddChild(wiki_past_tools)
	wiki_past_told := inputs.NewLabel("wiki-past-told", "")
	wiki_past_told.Wrap = true
	wiki_past_side.AddChild(wiki_past_told)
	wiki_past_changes := inputs.NewContainer("wiki-past-changes")
	catalog.ApplyVariant(wiki_past_changes, "Container", "Plain")
	wiki_past_changes.SetLayout(layout.NewVerticalLayout(0))
	wiki_past_changes.SetStretch(1, 0)
	wiki_past_side.AddChild(wiki_past_changes)
	wiki_past_columns.AddChild(wiki_past_side)
	pageHistory.AddChild(wiki_past_columns)
	wiki_past_actions := inputs.NewContainer("wiki-past-actions")
	catalog.ApplyVariant(wiki_past_actions, "Container", "Plain")
	wiki_past_actions.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_past_actions.SetStyle(&render.Style{Padding: render.Box{Top: theme.Active().Tokens.Space(theme.InsetUnitSm), Bottom: theme.Active().Tokens.Space(theme.InsetUnitMd)}})
	wiki_past_spacer := inputs.NewSpacer("wiki-past-spacer")
	wiki_past_actions.AddChild(wiki_past_spacer)
	wiki_past_close := inputs.NewButton("wiki-past-close", "Close")
	catalog.ApplyVariant(wiki_past_close, "Button", "Text")
	wiki_past_actions.AddChild(wiki_past_close)
	pageHistory.AddChild(wiki_past_actions)

	// Wires
	wiki_past_open.SubscribeClicked(func() { pageHistory.openVersion() })
	wiki_past_pdf.SubscribeClicked(func() { pageHistory.savePDF() })
	wiki_past_restore.SubscribeClicked(func() { pageHistory.restore() })
	wiki_past_close.SubscribeClicked(func() { pageHistory.close() })
}

func (pageHistory *PageHistory) openVersion() {}
func (pageHistory *PageHistory) savePDF()     {}
func (pageHistory *PageHistory) restore()     {}
func (pageHistory *PageHistory) close()       {}

// PageHistoryBindings is the data half: wiki.history fills the list. path, title and draft
// are the host's, which also opens a version, saves a PDF, restores and marks the changes,
// since it has the pages open.
const PageHistoryBindings = `{
  "Title": "History of “{title}”",
  "Width": "lg",
  "Lists": [
    {
      "Target": "wiki-past-list",
      "Handler": "wiki.history",
      "SelectFirst": true,
      "Args": [
        {"Name": "rows", "Value": true},
        {"Name": "path", "Param": "path"},
        {"Name": "draft", "Param": "draft"}
      ]
    }
  ],
  "Records": [
    {
      "Target": "page_history-root",
      "List": "wiki-past-list",
      "Fields": [
        {"Target": "wiki-past-note", "Column": "note"},
        {"Target": "wiki-past-note", "Column": "note", "Property": "Visible"},
        {"Target": "wiki-past-error", "Column": "error"},
        {"Target": "wiki-past-error", "Column": "error", "Property": "Visible"}
      ]
    },
    {
      "Target": "wiki-past-side",
      "List": "wiki-past-list",
      "Selected": true,
      "Fields": [
        {"Target": "wiki-past-told", "Column": "told"},
        {"Target": "wiki-past-tools", "Column": "can", "Property": "Visible"},
        {"Target": "wiki-past-open", "Column": "can_open", "Property": "Visible"},
        {"Target": "wiki-past-pdf", "Column": "can_save", "Property": "Visible"},
        {"Target": "wiki-past-restore", "Column": "can_restore", "Property": "Visible"}
      ]
    }
  ],
  "Slots": [
    {
      "Target": "wiki-past-changes",
      "Name": "comparison",
      "Args": [
        {"Name": "version", "Widget": "wiki-past-list", "Column": "version"},
        {"Name": "before", "Widget": "wiki-past-list", "Column": "before"},
        {"Name": "lines", "Widget": "wiki-past-list", "Column": "changes"}
      ]
    }
  ],
  "Wires": [
    {
      "SenderID": "wiki-past-open",
      "Signal": "Clicked",
      "Command": "open_version",
      "Args": [
        {"Name": "version", "Widget": "wiki-past-list", "Column": "version"},
        {"Name": "date", "Widget": "wiki-past-list", "Column": "date"},
        {"Name": "summary", "Widget": "wiki-past-list", "Column": "summary"}
      ]
    },
    {"SenderID": "wiki-past-pdf", "Signal": "Clicked", "Command": "save_pdf", "Args": [{"Name": "name", "Widget": "wiki-past-list", "Column": "pdf"}]},
    {
      "SenderID": "wiki-past-restore",
      "Signal": "Clicked",
      "Command": "restore",
      "Args": [
        {"Name": "version", "Widget": "wiki-past-list", "Column": "version"},
        {"Name": "date", "Widget": "wiki-past-list", "Column": "date"}
      ],
      "Confirm": {"Title": "Restore this version?", "Body": {"Widget": "wiki-past-list", "Column": "question"}, "OK": "Restore"}
    },
    {"SenderID": "wiki-past-close", "Signal": "Clicked", "Command": "close"}
  ]
}`
