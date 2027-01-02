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

// SyncQuestions asks which side a draft is to have where both it and the published wiki
// changed the same and the texts cannot stand beside each other.
type SyncQuestions struct{}

// Build lays out this widget's initial child tree. Garnish reads and
// rewrites this method in place — anything else in the file (the struct
// definition, helpers, comments, imports you've added) is preserved.
func (syncQuestions *SyncQuestions) Build() {
	syncQuestions.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_clash_intro := inputs.NewLabel("wiki-clash-intro", "Which one should the draft have?")
	wiki_clash_intro.Wrap = true
	syncQuestions.AddChild(wiki_clash_intro)
	wiki_clash_error := inputs.NewLabel("wiki-clash-error", "")
	wiki_clash_error.SetVisible(false)
	wiki_clash_error.TextColor = theme.ColorValue{Token: "Error"}
	wiki_clash_error.Wrap = true
	syncQuestions.AddChild(wiki_clash_error)
	wiki_clash_scroll := inputs.NewContainer("wiki-clash-scroll")
	catalog.ApplyVariant(wiki_clash_scroll, "Container", "Plain")
	wiki_clash_scroll.SetLayout(layout.NewVerticalLayout(0))
	wiki_clash_scroll.OverflowY = inputs.OverflowAuto
	wiki_clash_scroll.SetStretch(1, 0)
	wiki_clash_scroll.SetMaxSize(0, theme.Active().Tokens.Space(120))
	wiki_clash_cards := inputs.NewContainer("wiki-clash-cards")
	catalog.ApplyVariant(wiki_clash_cards, "Container", "Plain")
	wiki_clash_cards.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_clash_cards.SetStretch(1, 0)
	wiki_clash_card := inputs.NewContainer("wiki-clash-card")
	catalog.ApplyVariant(wiki_clash_card, "Container", "Plain")
	wiki_clash_card.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitTight)))
	wiki_clash_card.SetStretch(1, 0)
	wiki_clash_rule := inputs.NewSeparator("wiki-clash-rule")
	wiki_clash_rule.SetVisible(false)
	wiki_clash_rule.SetStretch(1, 0)
	wiki_clash_card.AddChild(wiki_clash_rule)
	wiki_clash_about := inputs.NewLabel("wiki-clash-about", "")
	wiki_clash_about.Wrap = true
	wiki_clash_card.AddChild(wiki_clash_about)
	wiki_clash_take := inputs.NewRadioButton("wiki-clash-take", []string{"This draft", "Published"})
	catalog.ApplyVariant(wiki_clash_take, "RadioButton", "Card")
	wiki_clash_take.SetStretch(1, 0)
	wiki_clash_card.AddChild(wiki_clash_take)
	wiki_clash_cards.AddChild(wiki_clash_card)
	wiki_clash_scroll.AddChild(wiki_clash_cards)
	syncQuestions.AddChild(wiki_clash_scroll)
	wiki_clash_actions := inputs.NewContainer("wiki-clash-actions")
	catalog.ApplyVariant(wiki_clash_actions, "Container", "Plain")
	wiki_clash_actions.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_clash_actions.SetLayoutCrossAlign(core.AlignCenter)
	wiki_clash_actions.SetStyle(&render.Style{Padding: render.Box{Top: theme.Active().Tokens.Space(theme.InsetUnitSm), Bottom: theme.Active().Tokens.Space(theme.InsetUnitMd)}})
	wiki_clash_actions.SetStretch(1, 0)
	wiki_clash_left := inputs.NewLabel("wiki-clash-left", "")
	wiki_clash_left.Typography = theme.UITextStyleCaption
	wiki_clash_actions.AddChild(wiki_clash_left)
	wiki_clash_spacer := inputs.NewSpacer("wiki-clash-spacer")
	wiki_clash_actions.AddChild(wiki_clash_spacer)
	wiki_clash_close := inputs.NewButton("wiki-clash-close", "Cancel")
	catalog.ApplyVariant(wiki_clash_close, "Button", "Text")
	wiki_clash_actions.AddChild(wiki_clash_close)
	wiki_clash_ok := inputs.NewButton("wiki-clash-ok", "Bring in")
	catalog.ApplyVariant(wiki_clash_ok, "Button", "Filled")
	wiki_clash_ok.SetEnabled(false)
	wiki_clash_actions.AddChild(wiki_clash_ok)
	syncQuestions.AddChild(wiki_clash_actions)

	// Wires
	wiki_clash_take.SubscribeChanged(func(_ inputs.RadioChangeEvent) { syncQuestions.take() })
	wiki_clash_close.SubscribeClicked(func() { syncQuestions.close() })
	wiki_clash_ok.SubscribeClicked(func() { syncQuestions.bringIn() })
}

func (syncQuestions *SyncQuestions) take()    {}
func (syncQuestions *SyncQuestions) close()   {}
func (syncQuestions *SyncQuestions) bringIn() {}

// SyncQuestionsBindings is the data half: wiki.draft.sync with rows words the questions of
// the conflict that the host got, whose draft, head, trunk and choices it gives, and keeps
// what is chosen. The host sends the choices, as it does the first call.
const SyncQuestionsBindings = `{
  "Title": "Bring in published changes",
  "Width": "sm",
  "Lists": [
    {
      "Target": "wiki-clash-cards",
      "Card": "wiki-clash-card",
      "Handler": "wiki.draft.sync",
      "Args": [{"Name": "rows", "Value": true}, {"Name": "draft", "Param": "draft"}, {"Name": "asked", "Param": "choices"}, {"Name": "choices", "List": "wiki-clash-cards", "Column": "choices"}]
    }
  ],
  "Records": [
    {
      "Target": "syncQuestions-root",
      "List": "wiki-clash-cards",
      "Fields": [
        {"Target": "wiki-clash-error", "Column": "error"},
        {"Target": "wiki-clash-error", "Column": "error", "Property": "Visible"},
        {"Target": "wiki-clash-left", "Column": "left"},
        {"Target": "wiki-clash-ok", "Column": "ready", "Property": "Enabled"}
      ]
    },
    {
      "Target": "card",
      "List": "wiki-clash-cards",
      "Selected": true,
      "Fields": [
        {"Target": "wiki-clash-rule", "Column": "after", "Property": "Visible"},
        {"Target": "wiki-clash-about", "Column": "label"},
        {"Target": "wiki-clash-take", "Column": "sides", "Property": "Descriptions"}
      ]
    }
  ],
  "Wires": [
    {"SenderID": "wiki-clash-take", "Signal": "Changed", "Command": "refresh", "Args": [{"Name": "of", "FromKey": true}, {"Name": "take", "Widget": "wiki-clash-take"}]},
    {"SenderID": "wiki-clash-close", "Signal": "Clicked", "Command": "close"},
    {"SenderID": "wiki-clash-ok", "Signal": "Clicked", "Command": "bring_in", "Args": [{"Name": "draft", "Param": "draft"}, {"Name": "head", "Param": "head"}, {"Name": "trunk", "Param": "trunk"}, {"Name": "choices", "List": "wiki-clash-cards", "Column": "choices"}]}
  ]
}`
