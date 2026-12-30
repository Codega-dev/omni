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
	"github.com/ricochet2200/glimmer/theme"
)

// DraftList lists the drafts of the wiki, a card for each with how it is doing and what
// can be done with it. Opened, a card has what is still to do in the draft, the files it
// changes, and what people say about it.
type DraftList struct{}

// Build lays out this widget's initial child tree. Garnish reads and
// rewrites this method in place — anything else in the file (the struct
// definition, helpers, comments, imports you've added) is preserved.
func (draftList *DraftList) Build() {
	draftList.SetLayout(layout.NewVerticalLayout(0))
	wiki_listed_none := inputs.NewEmptyState("wiki-listed-none")
	wiki_listed_none.SetIcon("edit_note")
	wiki_listed_none.SetTitle("Loading the drafts…")
	wiki_listed_none.SetStretch(1, 1)
	draftList.AddChild(wiki_listed_none)
	wiki_listed_error := inputs.NewLabel("wiki-listed-error", "")
	wiki_listed_error.SetVisible(false)
	wiki_listed_error.Wrap = true
	wiki_listed_error.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg)}})
	draftList.AddChild(wiki_listed_error)
	wiki_listed_scroll := inputs.NewContainer("wiki-listed-scroll")
	catalog.ApplyVariant(wiki_listed_scroll, "Container", "Plain")
	wiki_listed_scroll.SetLayout(layout.NewVerticalLayout(0))
	wiki_listed_scroll.OverflowY = inputs.OverflowAuto
	wiki_listed_scroll.SetVisible(false)
	wiki_listed_scroll.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitLg)}})
	wiki_listed_scroll.SetStretch(1, 1)
	wiki_listed_cards := inputs.NewContainer("wiki-listed-cards")
	catalog.ApplyVariant(wiki_listed_cards, "Container", "Plain")
	wiki_listed_cards.Fill = theme.ColorValue{Token: "SurfaceDim"}
	wiki_listed_cards.BorderColor = theme.ColorValue{Token: "OutlineVariant"}
	wiki_listed_cards.BorderWidth = theme.DimValue{Literal: 1}
	wiki_listed_cards.SetLayout(layout.NewVerticalLayout(0))
	wiki_listed_cards.SetStretch(1, 0)
	wiki_listed_card := inputs.NewContainer("wiki-listed-card")
	catalog.ApplyVariant(wiki_listed_card, "Container", "Plain")
	wiki_listed_card.SetLayout(layout.NewVerticalLayout(0))
	wiki_listed_card.SetStretch(1, 0)
	wiki_listed_rule := inputs.NewSeparator("wiki-listed-rule")
	wiki_listed_card.AddChild(wiki_listed_rule)
	wiki_listed_head := inputs.NewContainer("wiki-listed-head")
	catalog.ApplyVariant(wiki_listed_head, "Container", "Plain")
	wiki_listed_head.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitTight)))
	wiki_listed_head.SetLayoutCrossAlign(core.AlignCenter)
	wiki_listed_head.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(theme.InsetUnitMd), Right: theme.Active().Tokens.Space(theme.InsetUnitSm), Bottom: theme.Active().Tokens.Space(theme.InsetUnitMd)}})
	wiki_listed_head.SetStretch(1, 0)
	wiki_listed_about := inputs.NewContainer("wiki-listed-about")
	catalog.ApplyVariant(wiki_listed_about, "Container", "Plain")
	wiki_listed_about.SetLayout(layout.NewVerticalLayout(0))
	wiki_listed_about.SetLayoutCrossAlign(core.AlignStart)
	wiki_listed_about.SetStretch(1, 0)
	wiki_listed_name := inputs.NewLink("wiki-listed-name", "")
	wiki_listed_name.TextColor = theme.ColorValue{Token: "OnSurface"}
	wiki_listed_name.Typography = theme.UITextStyleSubtitle
	wiki_listed_name.Truncate = inputs.TruncateEllipsis
	wiki_listed_about.AddChild(wiki_listed_name)
	wiki_listed_who := inputs.NewLabel("wiki-listed-who", "")
	wiki_listed_who.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	wiki_listed_who.Typography = theme.UITextStyleCaption
	wiki_listed_who.Wrap = true
	wiki_listed_about.AddChild(wiki_listed_who)
	wiki_listed_errors := inputs.NewChip("wiki-listed-errors", "")
	catalog.ApplyVariant(wiki_listed_errors, "Chip", "Soft")
	wiki_listed_errors.Color = inputs.WidgetColorError
	wiki_listed_errors.ChipSize = inputs.ChipSizeSmall
	wiki_listed_errors.Clickable = true
	wiki_listed_errors.SetTooltip("Show what is wrong")
	wiki_listed_about.AddChild(wiki_listed_errors)
	wiki_listed_head.AddChild(wiki_listed_about)
	wiki_listed_edit := inputs.NewButton("wiki-listed-edit", "")
	catalog.ApplyVariant(wiki_listed_edit, "Button", "Icon")
	wiki_listed_edit.SetIconName("edit")
	wiki_listed_edit.SetTooltip("Edit")
	wiki_listed_head.AddChild(wiki_listed_edit)
	wiki_listed_publish := inputs.NewButton("wiki-listed-publish", "Publish")
	catalog.ApplyVariant(wiki_listed_publish, "Button", "Text")
	wiki_listed_head.AddChild(wiki_listed_publish)
	wiki_listed_discard := inputs.NewButton("wiki-listed-discard", "")
	catalog.ApplyVariant(wiki_listed_discard, "Button", "Icon")
	wiki_listed_discard.TextColor = theme.ColorValue{Token: "Error"}
	wiki_listed_discard.SetIconName("delete")
	wiki_listed_discard.SetTooltip("Discard")
	wiki_listed_head.AddChild(wiki_listed_discard)
	wiki_listed_more := inputs.NewButton("wiki-listed-more", "")
	catalog.ApplyVariant(wiki_listed_more, "Button", "Icon")
	wiki_listed_more.SetIconName("expand_more")
	wiki_listed_more.SetTooltip("Show details")
	wiki_listed_head.AddChild(wiki_listed_more)
	wiki_listed_less := inputs.NewButton("wiki-listed-less", "")
	catalog.ApplyVariant(wiki_listed_less, "Button", "Icon")
	wiki_listed_less.SetVisible(false)
	wiki_listed_less.SetIconName("expand_less")
	wiki_listed_less.SetTooltip("Hide details")
	wiki_listed_head.AddChild(wiki_listed_less)
	wiki_listed_card.AddChild(wiki_listed_head)
	wiki_listed_details := inputs.NewContainer("wiki-listed-details")
	catalog.ApplyVariant(wiki_listed_details, "Container", "Plain")
	wiki_listed_details.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_listed_details.SetVisible(false)
	wiki_listed_details.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitLg)}})
	wiki_listed_details.SetStretch(1, 0)
	wiki_listed_actions := inputs.NewContainer("wiki-listed-actions")
	catalog.ApplyVariant(wiki_listed_actions, "Container", "Plain")
	wiki_listed_actions.SetLayout(layout.NewWrapLayout(theme.Active().Tokens.Space(theme.GapUnitTight), theme.Active().Tokens.Space(theme.GapUnitTight)))
	wiki_listed_actions.SetStretch(1, 0)
	wiki_listed_rename := inputs.NewButton("wiki-listed-rename", "Rename…")
	catalog.ApplyVariant(wiki_listed_rename, "Button", "Outlined")
	wiki_listed_rename.SetIconName("edit")
	wiki_listed_rename.SetSize(theme.ButtonSizeSmall)
	wiki_listed_actions.AddChild(wiki_listed_rename)
	wiki_listed_assign := inputs.NewButton("wiki-listed-assign", "Assign…")
	catalog.ApplyVariant(wiki_listed_assign, "Button", "Outlined")
	wiki_listed_assign.SetIconName("person_add")
	wiki_listed_assign.SetSize(theme.ButtonSizeSmall)
	wiki_listed_actions.AddChild(wiki_listed_assign)
	wiki_listed_link := inputs.NewButton("wiki-listed-link", "Copy link")
	catalog.ApplyVariant(wiki_listed_link, "Button", "Outlined")
	wiki_listed_link.SetIconName("link")
	wiki_listed_link.SetSize(theme.ButtonSizeSmall)
	wiki_listed_actions.AddChild(wiki_listed_link)
	wiki_listed_signs := inputs.NewButton("wiki-listed-signs", "Signatures…")
	catalog.ApplyVariant(wiki_listed_signs, "Button", "Outlined")
	wiki_listed_signs.SetIconName("draw")
	wiki_listed_signs.SetSize(theme.ButtonSizeSmall)
	wiki_listed_actions.AddChild(wiki_listed_signs)
	wiki_listed_details.AddChild(wiki_listed_actions)
	wiki_listed_todo_note := inputs.NewLabel("wiki-listed-todo-note", "Loading…")
	wiki_listed_todo_note.Wrap = true
	wiki_listed_details.AddChild(wiki_listed_todo_note)
	wiki_listed_todo := inputs.NewTree("wiki-listed-todo")
	wiki_listed_todo.SuppressHeader = true
	wiki_listed_todo.HideRoot = true
	wiki_listed_todo.MinimalChrome = true
	wiki_listed_todo.SetVisible(false)
	wiki_listed_todo.SetStretch(1, 0)
	wiki_listed_details.AddChild(wiki_listed_todo)
	wiki_listed_files_note := inputs.NewLabel("wiki-listed-files-note", "")
	wiki_listed_files_note.SetVisible(false)
	wiki_listed_files_note.Wrap = true
	wiki_listed_details.AddChild(wiki_listed_files_note)
	wiki_listed_changes := inputs.NewContainer("wiki-listed-changes")
	catalog.ApplyVariant(wiki_listed_changes, "Container", "Plain")
	wiki_listed_changes.SetLayout(layout.NewAutoGridLayout(theme.Active().Tokens.Space(80), theme.Active().Tokens.Space(theme.GapUnitLoose), theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_listed_changes.SetStretch(1, 0)
	wiki_listed_files := inputs.NewTree("wiki-listed-files")
	wiki_listed_files.SetVisible(false)
	wiki_listed_files.SuppressHierarchy = true
	wiki_listed_files.SuppressHeader = true
	wiki_listed_files.HideRoot = true
	wiki_listed_files.MinimalChrome = true
	wiki_listed_files.OverflowY = inputs.OverflowAuto
	wiki_listed_files.SetStretch(1, 0)
	wiki_listed_files.SetFixedSize(0, theme.Active().Tokens.Space(60))
	wiki_listed_changes.AddChild(wiki_listed_files)
	wiki_listed_change := inputs.NewContainer("wiki-listed-change")
	catalog.ApplyVariant(wiki_listed_change, "Container", "Plain")
	wiki_listed_change.SetLayout(layout.NewVerticalLayout(0))
	wiki_listed_change.SetGridSpan(2)
	wiki_listed_change.SetStretch(1, 0)
	wiki_listed_changes.AddChild(wiki_listed_change)
	wiki_listed_details.AddChild(wiki_listed_changes)
	wiki_listed_talk := inputs.NewContainer("wiki-listed-talk")
	catalog.ApplyVariant(wiki_listed_talk, "Container", "Plain")
	wiki_listed_talk.SetLayout(layout.NewVerticalLayout(0))
	wiki_listed_talk.SetStretch(1, 0)
	wiki_listed_details.AddChild(wiki_listed_talk)
	wiki_listed_card.AddChild(wiki_listed_details)
	wiki_listed_cards.AddChild(wiki_listed_card)
	wiki_listed_scroll.AddChild(wiki_listed_cards)
	draftList.AddChild(wiki_listed_scroll)

	// Wires
	wiki_listed_none.SubscribeActionClicked(func() { draftList.newDraft() })
	wiki_listed_name.SubscribeClicked(func() { draftList.open() })
	wiki_listed_errors.SubscribeClicked(func() { draftList.toggle() })
	wiki_listed_edit.SubscribeClicked(func() { draftList.open() })
	wiki_listed_publish.SubscribeClicked(func() { draftList.publish() })
	wiki_listed_discard.SubscribeClicked(func() { draftList.discard() })
	wiki_listed_more.SubscribeClicked(func() { draftList.toggle() })
	wiki_listed_less.SubscribeClicked(func() { draftList.toggle() })
	wiki_listed_rename.SubscribeClicked(func() { draftList.rename() })
	wiki_listed_assign.SubscribeClicked(func() { draftList.assign() })
	wiki_listed_link.SubscribeClicked(func() { draftList.copyLink() })
	wiki_listed_signs.SubscribeClicked(func() { draftList.signatures() })
	wiki_listed_todo.SubscribeRowClicked(func(v inputs.RowActivated) { draftList.openPage(v) })
	wiki_listed_todo.SubscribeActivated(func(v inputs.RowActivated) { draftList.openPage(v) })
}

func (draftList *DraftList) newDraft()                      {}
func (draftList *DraftList) open()                          {}
func (draftList *DraftList) toggle()                        {}
func (draftList *DraftList) publish()                       {}
func (draftList *DraftList) discard()                       {}
func (draftList *DraftList) rename()                        {}
func (draftList *DraftList) assign()                        {}
func (draftList *DraftList) copyLink()                      {}
func (draftList *DraftList) signatures()                    {}
func (draftList *DraftList) openPage(_ inputs.RowActivated) {}

// DraftListBindings is the data half: wiki.drafts.list makes the cards, and
// wiki.draft.details fills the two lists of a card once it is open. draft is the one that
// the person followed a link to, "" for none. The host draws a change and the discussion.
const DraftListBindings = `{
  "Title": "Drafts",
  "Lists": [
    {
      "Target": "wiki-listed-cards",
      "Card": "wiki-listed-card",
      "Handler": "wiki.drafts.list",
      "On": ["wiki.changed"],
      "Args": [{"Name": "rows", "Value": true}, {"Name": "wanted", "Param": "draft"}]
    },
    {
      "Target": "wiki-listed-todo",
      "Handler": "wiki.draft.details",
      "Lazy": true,
      "Args": [{"Name": "rows", "Value": "open"}, {"Name": "draft", "FromKey": true}]
    },
    {
      "Target": "wiki-listed-files",
      "Handler": "wiki.draft.details",
      "Lazy": true,
      "SelectFirst": true,
      "Args": [{"Name": "rows", "Value": "changes"}, {"Name": "draft", "FromKey": true}]
    }
  ],
  "Records": [
    {
      "Target": "draft-root",
      "List": "wiki-listed-cards",
      "Fields": [
        {"Target": "wiki-listed-none", "Column": "title", "Property": "Title"},
        {"Target": "wiki-listed-none", "Column": "hint", "Property": "Hint"},
        {"Target": "wiki-listed-none", "Column": "action", "Property": "ActionText"},
        {"Target": "wiki-listed-none", "Column": "none", "Property": "Visible"},
        {"Target": "wiki-listed-error", "Column": "error"},
        {"Target": "wiki-listed-error", "Column": "error", "Property": "Visible"},
        {"Target": "wiki-listed-scroll", "Column": "listed", "Property": "Visible"}
      ]
    },
    {
      "Target": "card",
      "List": "wiki-listed-cards",
      "Selected": true,
      "Fields": [
        {"Target": "wiki-listed-name", "Column": "label", "Property": "Text"},
        {"Target": "wiki-listed-who", "Column": "who"},
        {"Target": "wiki-listed-rule", "Column": "after", "Property": "Visible"},
        {"Target": "wiki-listed-errors", "Column": "errors"},
        {"Target": "wiki-listed-errors", "Column": "errors", "Property": "Visible"},
        {"Target": "wiki-listed-edit", "Column": "can_edit", "Property": "Visible"},
        {"Target": "wiki-listed-publish", "Column": "can_publish", "Property": "Visible"},
        {"Target": "wiki-listed-discard", "Column": "can_discard", "Property": "Visible"},
        {"Target": "wiki-listed-rename", "Column": "can_edit", "Property": "Visible"},
        {"Target": "wiki-listed-assign", "Column": "can_edit", "Property": "Visible"},
        {"Target": "wiki-listed-signs", "Column": "signed", "Property": "Visible"},
        {"Target": "wiki-listed-details", "Column": "open", "Property": "Visible", "Once": true},
        {"Target": "wiki-listed-more", "Column": "closed", "Property": "Visible", "Once": true},
        {"Target": "wiki-listed-less", "Column": "open", "Property": "Visible", "Once": true}
      ]
    },
    {
      "Target": "draft-root",
      "List": "wiki-listed-todo",
      "Fields": [
        {"Target": "wiki-listed-todo-note", "Column": "note"},
        {"Target": "wiki-listed-todo-note", "Column": "note", "Property": "Visible"},
        {"Target": "wiki-listed-todo", "Column": "listed", "Property": "Visible"}
      ]
    },
    {
      "Target": "draft-root",
      "List": "wiki-listed-files",
      "Fields": [
        {"Target": "wiki-listed-files-note", "Column": "note"},
        {"Target": "wiki-listed-files-note", "Column": "note", "Property": "Visible"},
        {"Target": "wiki-listed-files", "Column": "listed", "Property": "Visible"}
      ]
    }
  ],
  "Slots": [
    {
      "Target": "wiki-listed-change",
      "Name": "changed_file",
      "Args": [
        {"Name": "draft", "Widget": "wiki-listed-files", "Column": "draft"},
        {"Name": "path", "Widget": "wiki-listed-files", "Column": "path"},
        {"Name": "status", "Widget": "wiki-listed-files", "Column": "status"},
        {"Name": "version", "Widget": "wiki-listed-files", "Column": "version"},
        {"Name": "before", "Widget": "wiki-listed-files", "Column": "before"}
      ]
    },
    {"Target": "wiki-listed-talk", "Name": "discussion", "Args": [{"Name": "draft", "FromKey": true}]}
  ],
  "Wires": [
    {"SenderID": "wiki-listed-none", "Signal": "ActionClicked", "Command": "new_draft"},
    {"SenderID": "wiki-listed-name", "Signal": "Clicked", "Command": "open_draft", "Args": [{"Name": "draft", "FromKey": true}]},
    {"SenderID": "wiki-listed-errors", "Signal": "Clicked", "Command": "toggle", "Args": [{"Name": "details", "Value": "wiki-listed-details"}, {"Name": "more", "Value": "wiki-listed-more"}, {"Name": "less", "Value": "wiki-listed-less"}]},
    {"SenderID": "wiki-listed-edit", "Signal": "Clicked", "Command": "open_draft", "Args": [{"Name": "draft", "FromKey": true}]},
    {"SenderID": "wiki-listed-publish", "Signal": "Clicked", "Command": "publish", "Args": [{"Name": "draft", "FromKey": true}]},
    {"SenderID": "wiki-listed-discard", "Signal": "Clicked", "Command": "discard", "Args": [{"Name": "draft", "FromKey": true}]},
    {"SenderID": "wiki-listed-more", "Signal": "Clicked", "Command": "toggle", "Args": [{"Name": "details", "Value": "wiki-listed-details"}, {"Name": "more", "Value": "wiki-listed-more"}, {"Name": "less", "Value": "wiki-listed-less"}]},
    {"SenderID": "wiki-listed-less", "Signal": "Clicked", "Command": "toggle", "Args": [{"Name": "details", "Value": "wiki-listed-details"}, {"Name": "more", "Value": "wiki-listed-more"}, {"Name": "less", "Value": "wiki-listed-less"}]},
    {"SenderID": "wiki-listed-rename", "Signal": "Clicked", "Command": "rename", "Args": [{"Name": "draft", "FromKey": true}]},
    {"SenderID": "wiki-listed-assign", "Signal": "Clicked", "Command": "assign", "Args": [{"Name": "draft", "FromKey": true}]},
    {"SenderID": "wiki-listed-link", "Signal": "Clicked", "Command": "copy_link", "Args": [{"Name": "draft", "FromKey": true}]},
    {"SenderID": "wiki-listed-signs", "Signal": "Clicked", "Command": "signatures", "Args": [{"Name": "draft", "FromKey": true}]},
    {"SenderID": "wiki-listed-todo", "Signal": "RowClicked", "Command": "open_page", "Args": [{"Name": "draft", "Column": "draft"}, {"Name": "path", "Column": "path"}, {"Name": "at", "Column": "at"}]},
    {"SenderID": "wiki-listed-todo", "Signal": "Activated", "Command": "open_page", "Args": [{"Name": "draft", "Column": "draft"}, {"Name": "path", "Column": "path"}, {"Name": "at", "Column": "at"}]}
  ]
}`
