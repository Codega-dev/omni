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

// AssignDraft asks who is to look after a draft.
type AssignDraft struct{}

// Build lays out this widget's initial child tree. Garnish reads and
// rewrites this method in place — anything else in the file (the struct
// definition, helpers, comments, imports you've added) is preserved.
func (assignDraft *AssignDraft) Build() {
	assignDraft.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_given_find := inputs.NewTextInput("wiki-given-find")
	wiki_given_find.SetLabel("Name or email address")
	wiki_given_find.SetStretch(1, 0)
	assignDraft.AddChild(wiki_given_find)
	wiki_given_note := inputs.NewLabel("wiki-given-note", "Loading…")
	wiki_given_note.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	wiki_given_note.Wrap = true
	assignDraft.AddChild(wiki_given_note)
	wiki_given_error := inputs.NewLabel("wiki-given-error", "")
	wiki_given_error.SetVisible(false)
	wiki_given_error.TextColor = theme.ColorValue{Token: "Error"}
	wiki_given_error.Wrap = true
	assignDraft.AddChild(wiki_given_error)
	wiki_given_list := inputs.NewTree("wiki-given-list")
	wiki_given_list.SetVisible(false)
	wiki_given_list.SuppressHierarchy = true
	wiki_given_list.SuppressHeader = true
	wiki_given_list.HideRoot = true
	wiki_given_list.OverflowY = inputs.OverflowAuto
	wiki_given_list.MinimalChrome = true
	wiki_given_list.SetStretch(1, 0)
	wiki_given_list.SetMinSize(theme.Active().Tokens.Space(85), 0)
	wiki_given_list.SetFixedSize(0, theme.Active().Tokens.Space(60))
	assignDraft.AddChild(wiki_given_list)
	wiki_given_actions := inputs.NewContainer("wiki-given-actions")
	catalog.ApplyVariant(wiki_given_actions, "Container", "Plain")
	wiki_given_actions.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_given_actions.SetStyle(&render.Style{Padding: render.Box{Top: theme.Active().Tokens.Space(theme.InsetUnitSm), Bottom: theme.Active().Tokens.Space(theme.InsetUnitMd)}})
	wiki_given_actions.SetStretch(1, 0)
	wiki_given_nobody := inputs.NewButton("wiki-given-nobody", "Assign to nobody")
	catalog.ApplyVariant(wiki_given_nobody, "Button", "Text")
	wiki_given_nobody.SetVisible(false)
	wiki_given_actions.AddChild(wiki_given_nobody)
	wiki_given_spacer := inputs.NewSpacer("wiki-given-spacer")
	wiki_given_actions.AddChild(wiki_given_spacer)
	wiki_given_close := inputs.NewButton("wiki-given-close", "Cancel")
	catalog.ApplyVariant(wiki_given_close, "Button", "Text")
	wiki_given_actions.AddChild(wiki_given_close)
	assignDraft.AddChild(wiki_given_actions)

	// Wires
	wiki_given_find.SubscribeChanged(func(_ string) { assignDraft.find() })
	wiki_given_list.SubscribeRowClicked(func(v inputs.RowActivated) { assignDraft.assign(v) })
	wiki_given_list.SubscribeActivated(func(v inputs.RowActivated) { assignDraft.assign(v) })
	wiki_given_nobody.SubscribeClicked(func() { assignDraft.assignNobody() })
	wiki_given_close.SubscribeClicked(func() { assignDraft.close() })
}

func (assignDraft *AssignDraft) find()                        {}
func (assignDraft *AssignDraft) assign(_ inputs.RowActivated) {}
func (assignDraft *AssignDraft) assignNobody()                {}
func (assignDraft *AssignDraft) close()                       {}

// AssignDraftBindings is the data half: wiki.people lists who a draft can be given to, and
// wiki.draft.assign gives it. draft, its title and who is assigned are the host's.
const AssignDraftBindings = `{
  "Title": "{title}",
  "Width": "sm",
  "Lists": [{"Target": "wiki-given-list", "Handler": "wiki.people", "Args": [{"Name": "rows", "Value": true}, {"Name": "query", "Widget": "wiki-given-find"}, {"Name": "assigned", "Param": "assigned"}]}],
  "Records": [
    {
      "Target": "assignDraft-root",
      "List": "wiki-given-list",
      "Fields": [
        {"Target": "wiki-given-note", "Column": "note"},
        {"Target": "wiki-given-note", "Column": "note", "Property": "Visible"},
        {"Target": "wiki-given-error", "Column": "error"},
        {"Target": "wiki-given-error", "Column": "error", "Property": "Visible"},
        {"Target": "wiki-given-list", "Column": "listed", "Property": "Visible"}
      ]
    },
    {"Target": "assignDraft-root", "Fields": [{"Target": "wiki-given-nobody", "Column": "assigned", "Property": "Visible"}]}
  ],
  "Wires": [
    {"SenderID": "wiki-given-find", "Signal": "Changed", "Command": "refresh", "Wait": 250},
    {"SenderID": "wiki-given-list", "Signal": "RowClicked", "Command": "wiki.draft.assign", "Args": [{"Name": "draft", "Param": "draft"}, {"Name": "assignee", "Column": "email"}], "Then": [{"Command": "close"}]},
    {"SenderID": "wiki-given-list", "Signal": "Activated", "Command": "wiki.draft.assign", "Args": [{"Name": "draft", "Param": "draft"}, {"Name": "assignee", "Column": "email"}], "Then": [{"Command": "close"}]},
    {"SenderID": "wiki-given-nobody", "Signal": "Clicked", "Command": "wiki.draft.assign", "Args": [{"Name": "draft", "Param": "draft"}, {"Name": "assignee", "Value": ""}], "Then": [{"Command": "close"}]},
    {"SenderID": "wiki-given-close", "Signal": "Clicked", "Command": "close"}
  ]
}`
