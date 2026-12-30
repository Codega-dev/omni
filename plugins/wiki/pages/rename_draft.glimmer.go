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

// RenameDraft asks for another name for a draft.
type RenameDraft struct{}

// Build lays out this widget's initial child tree. Garnish reads and
// rewrites this method in place — anything else in the file (the struct
// definition, helpers, comments, imports you've added) is preserved.
func (renameDraft *RenameDraft) Build() {
	renameDraft.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_named_name := inputs.NewTextInput("wiki-named-name")
	wiki_named_name.SetLabel("Name")
	wiki_named_name.SetMinSize(theme.Active().Tokens.Space(85), 0)
	wiki_named_name.SetStretch(1, 0)
	renameDraft.AddChild(wiki_named_name)
	wiki_named_actions := inputs.NewContainer("wiki-named-actions")
	catalog.ApplyVariant(wiki_named_actions, "Container", "Plain")
	wiki_named_actions.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_named_actions.SetStyle(&render.Style{Padding: render.Box{Top: theme.Active().Tokens.Space(theme.InsetUnitSm), Bottom: theme.Active().Tokens.Space(theme.InsetUnitMd)}})
	wiki_named_actions.SetStretch(1, 0)
	wiki_named_spacer := inputs.NewSpacer("wiki-named-spacer")
	wiki_named_actions.AddChild(wiki_named_spacer)
	wiki_named_close := inputs.NewButton("wiki-named-close", "Cancel")
	catalog.ApplyVariant(wiki_named_close, "Button", "Text")
	wiki_named_actions.AddChild(wiki_named_close)
	wiki_named_ok := inputs.NewButton("wiki-named-ok", "Rename")
	catalog.ApplyVariant(wiki_named_ok, "Button", "Filled")
	wiki_named_actions.AddChild(wiki_named_ok)
	renameDraft.AddChild(wiki_named_actions)

	// Wires
	wiki_named_name.SubscribeSubmitted(func() { renameDraft.rename() })
	wiki_named_close.SubscribeClicked(func() { renameDraft.close() })
	wiki_named_ok.SubscribeClicked(func() { renameDraft.rename() })
}

func (renameDraft *RenameDraft) rename() {}
func (renameDraft *RenameDraft) close()  {}

// RenameDraftBindings is the data half: the host gives draft and its name, and
// wiki.draft.rename says why it refuses another.
const RenameDraftBindings = `{
  "Title": "Rename the draft",
  "Width": "xs",
  "Records": [{"Target": "renameDraft-root", "Fields": [{"Target": "wiki-named-name", "Column": "name", "Property": "Text", "Once": true}]}],
  "Wires": [
    {"SenderID": "wiki-named-name", "Signal": "Submitted", "Command": "wiki.draft.rename", "Args": [{"Name": "draft", "Param": "draft"}, {"Name": "name", "Widget": "wiki-named-name"}], "Then": [{"Command": "close"}]},
    {"SenderID": "wiki-named-ok", "Signal": "Clicked", "Command": "wiki.draft.rename", "Args": [{"Name": "draft", "Param": "draft"}, {"Name": "name", "Widget": "wiki-named-name"}], "Then": [{"Command": "close"}]},
    {"SenderID": "wiki-named-close", "Signal": "Clicked", "Command": "close"}
  ]
}`
