//go:build ignore

// Package views holds the wiki plugin's served glimmer files (pages/ — full views).
//
// Real glimmer files — the same Build + Wires format garnish designs.
// Garnish opens them directly in development (goread.Parse) and parses
// the served bytes at runtime (goread.ParseSource). Compilable Go
// configuration: parsed with go/ast, never executed. //go:build ignore
// keeps the headless plugin binary from compiling them.
package views

import (
	"github.com/ricochet2200/glimmer/inputs"
	"github.com/ricochet2200/glimmer/layout"
	"github.com/ricochet2200/glimmer/theme"
)

// Drafts is the wiki plugin's draft dialog: heading plus a push-only
// detail scope (the host pushes the draft row) with publish / discard.
type Drafts struct{}

// Build lays out this widget's initial child tree. Garnish reads and
// rewrites this method in place — anything else in the file (the struct
// definition, helpers, comments, imports you've added) is preserved.
func (drafts *Drafts) Build() {
	drafts.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(2)))
	wiki_drafts_heading := inputs.NewLabel("wiki-drafts-heading", "Draft")
	drafts.AddChild(wiki_drafts_heading)
	wiki_drafts_detail := inputs.NewContainer("wiki-drafts-detail")
	wiki_drafts_detail.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(1)))
	wiki_drafts_name := inputs.NewLabel("wiki-drafts-name", "")
	wiki_drafts_detail.AddChild(wiki_drafts_name)
	wiki_drafts_pages := inputs.NewLabel("wiki-drafts-pages", "")
	wiki_drafts_detail.AddChild(wiki_drafts_pages)
	wiki_drafts_actions := inputs.NewContainer("wiki-drafts-actions")
	wiki_drafts_actions.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(1)))
	wiki_drafts_publish := inputs.NewButton("wiki-drafts-publish", "Publish")
	wiki_drafts_actions.AddChild(wiki_drafts_publish)
	wiki_drafts_discard := inputs.NewButton("wiki-drafts-discard", "Discard")
	wiki_drafts_actions.AddChild(wiki_drafts_discard)
	wiki_drafts_detail.AddChild(wiki_drafts_actions)
	drafts.AddChild(wiki_drafts_detail)

	// Wires
	wiki_drafts_publish.SubscribeClicked(func() { drafts.draftPublish() })
	wiki_drafts_discard.SubscribeClicked(func() { drafts.draftDiscard() })
}

// draftPublish handles the draft.publish command. Stub — parsed, never
// executed; the runtime mapping lives in DraftsBindings below.
func (drafts *Drafts) draftPublish() {}

// draftDiscard handles the draft.discard command. Stub — parsed, never
// executed; the runtime mapping lives in DraftsBindings below.
func (drafts *Drafts) draftDiscard() {}

// DraftsBindings is the data half: push-only record scope plus controller
// command wires. See SearchBindings in the search plugin's
// search.glimmer.go for the format contract. Keep SenderIDs in sync with
// the Subscribe calls above.
const DraftsBindings = `{
  "Records": [
    {
      "Target": "wiki-drafts-detail",
      "Table": "",
      "Fields": [
        {"Target": "wiki-drafts-name", "Column": "name"},
        {"Target": "wiki-drafts-pages", "Column": "pages"}
      ]
    }
  ],
  "Wires": [
    {"SenderID": "wiki-drafts-publish", "Signal": "Clicked", "Command": "draft.publish", "Args": []},
    {"SenderID": "wiki-drafts-discard", "Signal": "Clicked", "Command": "draft.discard", "Args": []}
  ]
}`
