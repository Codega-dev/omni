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

// Guides lists the wiki's guides, with how many lines of each need a look, and in a draft
// makes and deletes them.
type Guides struct{}

// Build lays out this widget's initial child tree. Garnish reads and
// rewrites this method in place — anything else in the file (the struct
// definition, helpers, comments, imports you've added) is preserved.
func (guides *Guides) Build() {
	guides.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_guides_note := inputs.NewLabel("wiki-guides-note", "Loading…")
	wiki_guides_note.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	wiki_guides_note.Wrap = true
	guides.AddChild(wiki_guides_note)
	wiki_guides_error := inputs.NewLabel("wiki-guides-error", "")
	wiki_guides_error.SetVisible(false)
	wiki_guides_error.TextColor = theme.ColorValue{Token: "Error"}
	wiki_guides_error.Wrap = true
	guides.AddChild(wiki_guides_error)
	wiki_guides_list := inputs.NewTree("wiki-guides-list")
	wiki_guides_list.SetVisible(false)
	wiki_guides_list.SuppressHeader = true
	wiki_guides_list.HideRoot = true
	wiki_guides_list.OverflowY = inputs.OverflowAuto
	wiki_guides_list.MinimalChrome = true
	wiki_guides_list.SetStretch(1, 0)
	wiki_guides_list.SetMinSize(theme.Active().Tokens.Space(85), 0)
	wiki_guides_list.SetFixedSize(0, theme.Active().Tokens.Space(70))
	guides.AddChild(wiki_guides_list)
	wiki_guides_form := inputs.NewContainer("wiki-guides-form")
	catalog.ApplyVariant(wiki_guides_form, "Container", "Plain")
	wiki_guides_form.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_guides_form.SetLayoutCrossAlign(core.AlignCenter)
	wiki_guides_form.SetVisible(false)
	wiki_guides_form.SetStretch(1, 0)
	wiki_guides_title := inputs.NewTextInput("wiki-guides-title")
	wiki_guides_title.SetPlaceholder("Title of the new guide")
	wiki_guides_title.SetStretch(1, 0)
	wiki_guides_form.AddChild(wiki_guides_title)
	wiki_guides_create := inputs.NewButton("wiki-guides-create", "Create")
	catalog.ApplyVariant(wiki_guides_create, "Button", "Filled")
	wiki_guides_form.AddChild(wiki_guides_create)
	guides.AddChild(wiki_guides_form)
	wiki_guides_actions := inputs.NewContainer("wiki-guides-actions")
	catalog.ApplyVariant(wiki_guides_actions, "Container", "Plain")
	wiki_guides_actions.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_guides_actions.SetStyle(&render.Style{Padding: render.Box{Top: theme.Active().Tokens.Space(theme.InsetUnitSm), Bottom: theme.Active().Tokens.Space(theme.InsetUnitMd)}})
	wiki_guides_new := inputs.NewButton("wiki-guides-new", "New guide…")
	catalog.ApplyVariant(wiki_guides_new, "Button", "Text")
	wiki_guides_new.SetVisible(false)
	wiki_guides_actions.AddChild(wiki_guides_new)
	wiki_guides_delete := inputs.NewButton("wiki-guides-delete", "Delete…")
	catalog.ApplyVariant(wiki_guides_delete, "Button", "Text")
	wiki_guides_delete.SetVisible(false)
	wiki_guides_delete.SetEnabled(false)
	wiki_guides_actions.AddChild(wiki_guides_delete)
	wiki_guides_spacer := inputs.NewSpacer("wiki-guides-spacer")
	wiki_guides_actions.AddChild(wiki_guides_spacer)
	wiki_guides_close := inputs.NewButton("wiki-guides-close", "Close")
	catalog.ApplyVariant(wiki_guides_close, "Button", "Text")
	wiki_guides_actions.AddChild(wiki_guides_close)
	wiki_guides_open := inputs.NewButton("wiki-guides-open", "Open")
	catalog.ApplyVariant(wiki_guides_open, "Button", "Filled")
	wiki_guides_open.SetEnabled(false)
	wiki_guides_actions.AddChild(wiki_guides_open)
	guides.AddChild(wiki_guides_actions)

	// Wires
	wiki_guides_list.SubscribeActivated(func(v inputs.RowActivated) { guides.openRow(v) })
	wiki_guides_title.SubscribeSubmitted(func() { guides.create() })
	wiki_guides_create.SubscribeClicked(func() { guides.create() })
	wiki_guides_new.SubscribeClicked(func() { guides.toggleForm() })
	wiki_guides_delete.SubscribeClicked(func() { guides.delete() })
	wiki_guides_close.SubscribeClicked(func() { guides.close() })
	wiki_guides_open.SubscribeClicked(func() { guides.openPicked() })
}

func (guides *Guides) openRow(_ inputs.RowActivated) {}
func (guides *Guides) create()                       {}
func (guides *Guides) toggleForm()                   {}
func (guides *Guides) delete()                       {}
func (guides *Guides) close()                        {}
func (guides *Guides) openPicked()                   {}

// GuidesBindings is the data half: wiki.guides has the list and says what may be done,
// wiki.guide.create makes a guide, which opens. The host deletes one, since it may be open.
const GuidesBindings = `{
  "Title": "Guides",
  "Lists": [{"Target": "wiki-guides-list", "Handler": "wiki.guides", "Args": [{"Name": "rows", "Value": true}, {"Name": "draft", "Param": "draft"}], "On": ["wiki.changed"]}],
  "Records": [
    {
      "Target": "guides-root",
      "List": "wiki-guides-list",
      "Fields": [
        {"Target": "wiki-guides-note", "Column": "note"},
        {"Target": "wiki-guides-note", "Column": "note", "Property": "Visible"},
        {"Target": "wiki-guides-error", "Column": "error"},
        {"Target": "wiki-guides-error", "Column": "error", "Property": "Visible"},
        {"Target": "wiki-guides-list", "Column": "listed", "Property": "Visible"},
        {"Target": "wiki-guides-new", "Column": "may", "Property": "Visible"},
        {"Target": "wiki-guides-delete", "Column": "may", "Property": "Visible"}
      ]
    },
    {
      "Target": "guides-root",
      "List": "wiki-guides-list",
      "Selected": true,
      "Fields": [
        {"Target": "wiki-guides-open", "Column": "path", "Property": "Enabled"},
        {"Target": "wiki-guides-delete", "Column": "delete", "Property": "Enabled"}
      ]
    }
  ],
  "Wires": [
    {"SenderID": "wiki-guides-list", "Signal": "Activated", "Command": "open_page", "Args": [{"Name": "draft", "Column": "draft"}, {"Name": "path", "Column": "path"}]},
    {"SenderID": "wiki-guides-title", "Signal": "Submitted", "Command": "wiki.guide.create", "Args": [{"Name": "draft", "Param": "draft"}, {"Name": "title", "Widget": "wiki-guides-title"}], "Then": [{"Command": "open_page", "Args": [{"Name": "draft", "Answer": "draft"}, {"Name": "path", "Answer": "path"}]}, {"Command": "refresh"}]},
    {"SenderID": "wiki-guides-create", "Signal": "Clicked", "Command": "wiki.guide.create", "Args": [{"Name": "draft", "Param": "draft"}, {"Name": "title", "Widget": "wiki-guides-title"}], "Then": [{"Command": "open_page", "Args": [{"Name": "draft", "Answer": "draft"}, {"Name": "path", "Answer": "path"}]}, {"Command": "refresh"}]},
    {"SenderID": "wiki-guides-new", "Signal": "Clicked", "Command": "toggle", "Args": [{"Value": "wiki-guides-form"}]},
    {
      "SenderID": "wiki-guides-delete",
      "Signal": "Clicked",
      "Command": "delete_file",
      "Args": [{"Name": "draft", "Param": "draft"}, {"Name": "path", "Widget": "wiki-guides-list", "Column": "path"}, {"Name": "title", "Widget": "wiki-guides-list", "Column": "title"}],
      "Confirm": {"Title": "Delete this guide?", "Body": {"Widget": "wiki-guides-list", "Column": "ask"}, "OK": "Delete"}
    },
    {"SenderID": "wiki-guides-close", "Signal": "Clicked", "Command": "close"},
    {"SenderID": "wiki-guides-open", "Signal": "Clicked", "Command": "open_page", "Args": [{"Name": "draft", "Param": "draft"}, {"Name": "path", "Widget": "wiki-guides-list", "Column": "path"}]}
  ]
}`
