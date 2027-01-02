//go:build ignore

// Package views holds the wiki plugin's served glimmer files (pages/ — full views). See
// drafts.glimmer.go for the format contract: real glimmer file, parsed
// with go/ast, never executed, //go:build ignore keeps it out of the
// headless plugin binary.
package views

import (
	"github.com/ricochet2200/glimmer/catalog"
	"github.com/ricochet2200/glimmer/core"
	"github.com/ricochet2200/glimmer/inputs"
	"github.com/ricochet2200/glimmer/layout"
	"github.com/ricochet2200/glimmer/render"
	"github.com/ricochet2200/glimmer/selection"
	"github.com/ricochet2200/glimmer/theme"
)

// PrintChoice asks which parts of a document print, and says which links would lead
// nowhere then.
type PrintChoice struct{}

// Build lays out this widget's initial child tree. Garnish reads and
// rewrites this method in place — anything else in the file (the struct
// definition, helpers, comments, imports you've added) is preserved.
func (printChoice *PrintChoice) Build() {
	printChoice.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_print_title := inputs.NewLabel("wiki-print-title", "Loading…")
	wiki_print_title.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	wiki_print_title.Wrap = true
	printChoice.AddChild(wiki_print_title)
	wiki_print_error := inputs.NewLabel("wiki-print-error", "")
	wiki_print_error.SetVisible(false)
	wiki_print_error.TextColor = theme.ColorValue{Token: "Error"}
	wiki_print_error.Wrap = true
	printChoice.AddChild(wiki_print_error)
	wiki_print_head := inputs.NewContainer("wiki-print-head")
	catalog.ApplyVariant(wiki_print_head, "Container", "Plain")
	wiki_print_head.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_print_head.SetLayoutCrossAlign(core.AlignCenter)
	wiki_print_head.SetStretch(1, 0)
	wiki_print_filter := inputs.NewTextInput("wiki-print-filter")
	wiki_print_filter.SetLabel("Filter")
	wiki_print_filter.SetStretch(1, 0)
	wiki_print_head.AddChild(wiki_print_filter)
	wiki_print_all := inputs.NewButton("wiki-print-all", "Select all")
	catalog.ApplyVariant(wiki_print_all, "Button", "Text")
	wiki_print_head.AddChild(wiki_print_all)
	wiki_print_none := inputs.NewButton("wiki-print-none", "Clear")
	catalog.ApplyVariant(wiki_print_none, "Button", "Text")
	wiki_print_head.AddChild(wiki_print_none)
	printChoice.AddChild(wiki_print_head)
	wiki_print_list := inputs.NewTree("wiki-print-list")
	wiki_print_list.SuppressHeader = true
	wiki_print_list.CellTruncate = inputs.TruncateEllipsis
	wiki_print_list.HideRoot = true
	wiki_print_list.OverflowY = inputs.OverflowAuto
	wiki_print_list.ClickTogglesRow = true
	wiki_print_list.Selection = selection.Multi
	wiki_print_list.SelectionStyle = selection.Checkbox
	wiki_print_list.MinimalChrome = true
	wiki_print_list.EmptyTitle = "Nothing matches"
	wiki_print_list.SetStretch(1, 0)
	wiki_print_list.SetMinSize(theme.Active().Tokens.Space(85), 0)
	wiki_print_list.SetFixedSize(0, theme.Active().Tokens.Space(90))
	printChoice.AddChild(wiki_print_list)
	wiki_print_links := inputs.NewContainer("wiki-print-links")
	catalog.ApplyVariant(wiki_print_links, "Container", "Plain")
	wiki_print_links.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitTight)))
	wiki_print_links.SetVisible(false)
	wiki_print_links.SetStretch(1, 0)
	wiki_print_links_say := inputs.NewNotice("wiki-print-links-say", "")
	wiki_print_links_say.Severity = inputs.NoticeWarning
	wiki_print_links_say.SetStretch(1, 0)
	wiki_print_links.AddChild(wiki_print_links_say)
	wiki_print_links_do := inputs.NewContainer("wiki-print-links-do")
	catalog.ApplyVariant(wiki_print_links_do, "Container", "Plain")
	wiki_print_links_do.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_print_back := inputs.NewButton("wiki-print-back", "Put back")
	catalog.ApplyVariant(wiki_print_back, "Button", "Text")
	wiki_print_links_do.AddChild(wiki_print_back)
	wiki_print_remove := inputs.NewButton("wiki-print-remove", "Also remove")
	catalog.ApplyVariant(wiki_print_remove, "Button", "Text")
	wiki_print_links_do.AddChild(wiki_print_remove)
	wiki_print_links.AddChild(wiki_print_links_do)
	printChoice.AddChild(wiki_print_links)
	wiki_print_actions := inputs.NewContainer("wiki-print-actions")
	catalog.ApplyVariant(wiki_print_actions, "Container", "Plain")
	wiki_print_actions.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_print_actions.SetLayoutCrossAlign(core.AlignCenter)
	wiki_print_actions.SetStyle(&render.Style{Padding: render.Box{Top: theme.Active().Tokens.Space(theme.InsetUnitSm), Bottom: theme.Active().Tokens.Space(theme.InsetUnitMd)}})
	wiki_print_count := inputs.NewLabel("wiki-print-count", "")
	wiki_print_count.Typography = theme.UITextStyleCaption
	wiki_print_actions.AddChild(wiki_print_count)
	wiki_print_spacer := inputs.NewSpacer("wiki-print-spacer")
	wiki_print_actions.AddChild(wiki_print_spacer)
	wiki_print_cancel := inputs.NewButton("wiki-print-cancel", "Cancel")
	catalog.ApplyVariant(wiki_print_cancel, "Button", "Text")
	wiki_print_actions.AddChild(wiki_print_cancel)
	wiki_print_ok := inputs.NewButton("wiki-print-ok", "Generate PDF")
	catalog.ApplyVariant(wiki_print_ok, "Button", "Filled")
	wiki_print_ok.SetEnabled(false)
	wiki_print_actions.AddChild(wiki_print_ok)
	printChoice.AddChild(wiki_print_actions)

	// Wires
	wiki_print_filter.SubscribeChanged(func(_ string) { printChoice.refresh() })
	wiki_print_all.SubscribeClicked(func() { printChoice.all() })
	wiki_print_none.SubscribeClicked(func() { printChoice.none() })
	wiki_print_list.SubscribeSelectionChanged(func(_ *inputs.TreeNode) { printChoice.refresh() })
	wiki_print_back.SubscribeClicked(func() { printChoice.putBack() })
	wiki_print_remove.SubscribeClicked(func() { printChoice.remove() })
	wiki_print_cancel.SubscribeClicked(func() { printChoice.close() })
	wiki_print_ok.SubscribeClicked(func() { printChoice.print() })
}

func (printChoice *PrintChoice) refresh() {}
func (printChoice *PrintChoice) all()     {}
func (printChoice *PrintChoice) none()    {}
func (printChoice *PrintChoice) putBack() {}
func (printChoice *PrintChoice) remove()  {}
func (printChoice *PrintChoice) close()   {}
func (printChoice *PrintChoice) print()   {}

// PrintChoiceBindings is the data half: wiki.pdf.outline gets the boxes and the choice that
// it answered before, and answers how both are now. The host names the document in one of
// path, folder and guide, and makes the PDF without what is in exclude.
const PrintChoiceBindings = `{
  "Title": "{title}",
  "Width": "sm",
  "Lists": [
    {
      "Target": "wiki-print-list",
      "Handler": "wiki.pdf.outline",
      "Args": [
        {"Name": "rows", "Value": true},
        {"Name": "path", "Param": "path"},
        {"Name": "folder", "Param": "folder"},
        {"Name": "guide", "Param": "guide"},
        {"Name": "draft", "Param": "draft"},
        {"Name": "lang", "Param": "lang"},
        {"Name": "find", "Widget": "wiki-print-filter"},
        {"Name": "exclude", "List": "wiki-print-list", "Column": "exclude"},
        {"Name": "checked", "Widget": "wiki-print-list", "Output": "checked"},
        {"Name": "unchecked", "Widget": "wiki-print-list", "Output": "unchecked"}
      ]
    }
  ],
  "Records": [
    {
      "Target": "printChoice-root",
      "List": "wiki-print-list",
      "Fields": [
        {"Target": "wiki-print-title", "Column": "title"},
        {"Target": "wiki-print-error", "Column": "error"},
        {"Target": "wiki-print-error", "Column": "error", "Property": "Visible"},
        {"Target": "wiki-print-links", "Column": "links", "Property": "Visible"},
        {"Target": "wiki-print-links-say", "Column": "links", "Property": "Body"},
        {"Target": "wiki-print-back", "Column": "back"},
        {"Target": "wiki-print-remove", "Column": "remove"},
        {"Target": "wiki-print-count", "Column": "count"},
        {"Target": "wiki-print-ok", "Column": "ready", "Property": "Enabled"}
      ]
    }
  ],
  "Wires": [
    {"SenderID": "wiki-print-filter", "Signal": "Changed", "Command": "refresh", "Wait": 300},
    {"SenderID": "wiki-print-all", "Signal": "Clicked", "Command": "refresh", "Args": [{"Name": "do", "Value": "all"}]},
    {"SenderID": "wiki-print-none", "Signal": "Clicked", "Command": "refresh", "Args": [{"Name": "do", "Value": "none"}]},
    {"SenderID": "wiki-print-list", "Signal": "SelectionChanged", "Command": "refresh"},
    {"SenderID": "wiki-print-back", "Signal": "Clicked", "Command": "refresh", "Args": [{"Name": "do", "Value": "back"}]},
    {"SenderID": "wiki-print-remove", "Signal": "Clicked", "Command": "refresh", "Args": [{"Name": "do", "Value": "remove"}]},
    {"SenderID": "wiki-print-cancel", "Signal": "Clicked", "Command": "close"},
    {"SenderID": "wiki-print-ok", "Signal": "Clicked", "Command": "print", "Args": [{"Name": "exclude", "List": "wiki-print-list", "Column": "exclude"}]}
  ]
}`
