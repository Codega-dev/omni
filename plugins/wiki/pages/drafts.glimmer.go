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
// detail scope (the host pushes the draft's details: the wiki.draft.details
// answer, or a wiki.drafts.list row) with the names of its creator and
// assignee, times, pages, error count and comments, and publish / discard.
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
	wiki_drafts_people := inputs.NewContainer("wiki-drafts-people")
	wiki_drafts_people.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(1)))
	wiki_drafts_creator_caption := inputs.NewLabel("wiki-drafts-creator-caption", "Created by")
	wiki_drafts_people.AddChild(wiki_drafts_creator_caption)
	wiki_drafts_creator := inputs.NewLabel("wiki-drafts-creator", "")
	wiki_drafts_people.AddChild(wiki_drafts_creator)
	wiki_drafts_assignee_caption := inputs.NewLabel("wiki-drafts-assignee-caption", "Assigned to")
	wiki_drafts_people.AddChild(wiki_drafts_assignee_caption)
	wiki_drafts_assignee := inputs.NewLabel("wiki-drafts-assignee", "")
	wiki_drafts_people.AddChild(wiki_drafts_assignee)
	wiki_drafts_detail.AddChild(wiki_drafts_people)
	wiki_drafts_times := inputs.NewContainer("wiki-drafts-times")
	wiki_drafts_times.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(1)))
	wiki_drafts_created_caption := inputs.NewLabel("wiki-drafts-created-caption", "Created")
	wiki_drafts_times.AddChild(wiki_drafts_created_caption)
	wiki_drafts_created := inputs.NewLabel("wiki-drafts-created", "")
	wiki_drafts_times.AddChild(wiki_drafts_created)
	wiki_drafts_updated_caption := inputs.NewLabel("wiki-drafts-updated-caption", "Last changed")
	wiki_drafts_times.AddChild(wiki_drafts_updated_caption)
	wiki_drafts_updated := inputs.NewLabel("wiki-drafts-updated", "")
	wiki_drafts_times.AddChild(wiki_drafts_updated)
	wiki_drafts_detail.AddChild(wiki_drafts_times)
	wiki_drafts_pages_caption := inputs.NewLabel("wiki-drafts-pages-caption", "Pages")
	wiki_drafts_detail.AddChild(wiki_drafts_pages_caption)
	wiki_drafts_pages := inputs.NewLabel("wiki-drafts-pages", "")
	wiki_drafts_detail.AddChild(wiki_drafts_pages)
	wiki_drafts_errors_caption := inputs.NewLabel("wiki-drafts-errors-caption", "New errors")
	wiki_drafts_detail.AddChild(wiki_drafts_errors_caption)
	wiki_drafts_errors := inputs.NewLabel("wiki-drafts-errors", "")
	wiki_drafts_detail.AddChild(wiki_drafts_errors)
	wiki_drafts_check_error := inputs.NewLabel("wiki-drafts-check-error", "")
	wiki_drafts_detail.AddChild(wiki_drafts_check_error)
	wiki_drafts_comments_caption := inputs.NewLabel("wiki-drafts-comments-caption", "Comments")
	wiki_drafts_detail.AddChild(wiki_drafts_comments_caption)
	wiki_drafts_comments := inputs.NewLabel("wiki-drafts-comments", "")
	wiki_drafts_detail.AddChild(wiki_drafts_comments)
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
// the Subscribe calls above. "errors" is null for a draft that could not be
// checked, so its label stays empty (never "0"); "error" then says why.
const DraftsBindings = `{
  "Records": [
    {
      "Target": "wiki-drafts-detail",
      "Table": "",
      "Fields": [
        {"Target": "wiki-drafts-name", "Column": "name"},
        {"Target": "wiki-drafts-creator", "Column": "creator_name"},
        {"Target": "wiki-drafts-assignee", "Column": "assignee_name"},
        {"Target": "wiki-drafts-created", "Column": "created"},
        {"Target": "wiki-drafts-updated", "Column": "updated"},
        {"Target": "wiki-drafts-pages", "Column": "pages"},
        {"Target": "wiki-drafts-errors", "Column": "errors"},
        {"Target": "wiki-drafts-check-error", "Column": "error"},
        {"Target": "wiki-drafts-comments", "Column": "comments_text"}
      ]
    }
  ],
  "Wires": [
    {"SenderID": "wiki-drafts-publish", "Signal": "Clicked", "Command": "draft.publish", "Args": []},
    {"SenderID": "wiki-drafts-discard", "Signal": "Clicked", "Command": "draft.discard", "Args": []}
  ]
}`
