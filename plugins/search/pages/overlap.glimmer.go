//go:build ignore

// Package views holds the search plugin's served glimmer files (pages/ — whole screens and
// parts of one). The plugin never compiles them.
package views

import (
	"github.com/ricochet2200/glimmer/catalog"
	"github.com/ricochet2200/glimmer/core"
	"github.com/ricochet2200/glimmer/inputs"
	"github.com/ricochet2200/glimmer/layout"
	"github.com/ricochet2200/glimmer/render"
	"github.com/ricochet2200/glimmer/theme"
)

// Overlap lists what one repository says more than once, for whoever looks after it. It is one card, for a screen with others.
type Overlap struct{}

// Build lays out this widget's initial child tree. Garnish reads and
// rewrites this method in place — anything else in the file (the struct
// definition, helpers, comments, imports you've added) is preserved.
func (overlap *Overlap) Build() {
	overlap.SetLayout(layout.NewVerticalLayout(0))
	overlap.SetStyle(&render.Style{BackgroundColorToken: "token:Theme/Surface"})
	overlap.SetStretch(1, 0)
	overlap_card := inputs.NewContainer("overlap-card")
	catalog.ApplyVariant(overlap_card, "Container", "Plain")
	overlap_card.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	overlap_card.SetVisible(false)
	overlap_card.Fill = theme.ColorValue{Token: "SurfaceDim"}
	overlap_card.BorderColor = theme.ColorValue{Token: "OutlineVariant"}
	overlap_card.BorderWidth = theme.DimValue{Literal: 1}
	overlap_card.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitLg)}})
	overlap_card.SetStretch(1, 0)
	overlap.AddChild(overlap_card)
	overlap_card_heading := inputs.NewLabel("overlap-card-heading", "Content analysis")
	overlap_card_heading.Typography = theme.UITextStyleTitle
	overlap_card.AddChild(overlap_card_heading)
	overlap_card_hint := inputs.NewLabel("overlap-card-hint", "Passages of different pages that say nearly the same. Where their figures differ, one of them may be out of date.")
	overlap_card_hint.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	overlap_card_hint.Wrap = true
	overlap_card.AddChild(overlap_card_hint)
	overlap_line := inputs.NewContainer("overlap-line")
	catalog.ApplyVariant(overlap_line, "Container", "Plain")
	overlap_line.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	overlap_line.SetLayoutCrossAlign(core.AlignCenter)
	overlap_line.SetStretch(1, 0)
	overlap_card.AddChild(overlap_line)
	overlap_of := inputs.NewComboBox("overlap-of", []string{})
	overlap_of.SetLabel("Where")
	overlap_of.SetStretch(1, 0)
	overlap_line.AddChild(overlap_of)
	overlap_look := inputs.NewButton("overlap-look", "Look for repetition")
	catalog.ApplyVariant(overlap_look, "Button", "Outlined")
	overlap_line.AddChild(overlap_look)
	overlap_again := inputs.NewButton("overlap-again", "Look again")
	catalog.ApplyVariant(overlap_again, "Button", "Outlined")
	overlap_again.SetVisible(false)
	overlap_line.AddChild(overlap_again)
	overlap_found := inputs.NewContainer("overlap-found")
	catalog.ApplyVariant(overlap_found, "Container", "Plain")
	overlap_found.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	overlap_found.SetVisible(false)
	overlap_found.SetStretch(1, 0)
	overlap_card.AddChild(overlap_found)
	overlap_says := inputs.NewLabel("overlap-says", "")
	overlap_says.Wrap = true
	overlap_found.AddChild(overlap_says)
	overlap_wait := inputs.NewLabel("overlap-wait", "Comparing every passage with every other…")
	overlap_wait.SetVisible(false)
	overlap_found.AddChild(overlap_wait)
	overlap_error := inputs.NewLabel("overlap-error", "")
	overlap_error.SetVisible(false)
	overlap_error.TextColor = theme.ColorValue{Token: "Error"}
	overlap_error.Wrap = true
	overlap_found.AddChild(overlap_error)
	overlap_list := inputs.NewContainer("overlap-list")
	catalog.ApplyVariant(overlap_list, "Container", "Plain")
	overlap_list.SetLayout(layout.NewVerticalLayout(0))
	overlap_list.SetVisible(false)
	overlap_list.Fill = theme.ColorValue{Token: "Surface"}
	overlap_list.BorderColor = theme.ColorValue{Token: "OutlineVariant"}
	overlap_list.BorderWidth = theme.DimValue{Literal: 1}
	overlap_list.SetStretch(1, 0)
	overlap_found.AddChild(overlap_list)
	overlap_list_row := inputs.NewContainer("overlap-list-row")
	catalog.ApplyVariant(overlap_list_row, "Container", "Plain")
	overlap_list_row.SetLayout(layout.NewVerticalLayout(0))
	overlap_list_row.SetStretch(1, 0)
	overlap_list.AddChild(overlap_list_row)
	overlap_list_row_rule := inputs.NewSeparator("overlap-list-row-rule")
	overlap_list_row_rule.SetVisible(false)
	overlap_list_row.AddChild(overlap_list_row_rule)
	overlap_list_row_head := inputs.NewContainer("overlap-list-row-head")
	catalog.ApplyVariant(overlap_list_row_head, "Container", "Plain")
	overlap_list_row_head.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitTight)))
	overlap_list_row_head.SetLayoutCrossAlign(core.AlignCenter)
	overlap_list_row_head.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(1), Right: theme.Active().Tokens.Space(theme.InsetUnitSm), Bottom: theme.Active().Tokens.Space(1)}})
	overlap_list_row_head.SetStretch(1, 0)
	overlap_list_row.AddChild(overlap_list_row_head)
	overlap_list_row_text := inputs.NewContainer("overlap-list-row-text")
	catalog.ApplyVariant(overlap_list_row_text, "Container", "Plain")
	overlap_list_row_text.SetLayout(layout.NewVerticalLayout(0))
	overlap_list_row_text.SetStretch(1, 0)
	overlap_list_row_head.AddChild(overlap_list_row_text)
	overlap_list_row_title := inputs.NewLabel("overlap-list-row-title", "")
	overlap_list_row_title.Typography = theme.UITextStyleSubtitle
	overlap_list_row_title.Wrap = true
	overlap_list_row_text.AddChild(overlap_list_row_title)
	overlap_list_row_state := inputs.NewChip("overlap-list-row-state", "")
	catalog.ApplyVariant(overlap_list_row_state, "Chip", "Soft")
	overlap_list_row_state.SetVisible(false)
	overlap_list_row_state.SetChipSize(inputs.ChipSizeSmall)
	overlap_list_row_head.AddChild(overlap_list_row_state)
	overlap_list_row_show := inputs.NewButton("overlap-list-row-show", "Show")
	catalog.ApplyVariant(overlap_list_row_show, "Button", "Text")
	overlap_list_row_head.AddChild(overlap_list_row_show)
	overlap_list_row_hide := inputs.NewButton("overlap-list-row-hide", "Hide")
	overlap_list_row_hide.SetVisible(false)
	catalog.ApplyVariant(overlap_list_row_hide, "Button", "Text")
	overlap_list_row_head.AddChild(overlap_list_row_hide)
	overlap_list_row_about := inputs.NewLabel("overlap-list-row-about", "")
	overlap_list_row_about.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	overlap_list_row_about.Typography = theme.UITextStyleCaption
	overlap_list_row_about.Wrap = true
	overlap_list_row_about.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitMd)}})
	overlap_list_row_about.SetStretch(1, 0)
	overlap_list_row.AddChild(overlap_list_row_about)
	overlap_texts := inputs.NewLabel("overlap-texts", "")
	overlap_texts.SetVisible(false)
	overlap_texts.Wrap = true
	overlap_texts.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitLg)}})
	overlap_texts.SetStretch(1, 0)
	overlap_list_row.AddChild(overlap_texts)

	// Wires
	overlap_look.SubscribeClicked(func() { overlap.look() })
	overlap_again.SubscribeClicked(func() { overlap.again() })
	overlap_list_row_show.SubscribeClicked(func() { overlap.show() })
	overlap_list_row_hide.SubscribeClicked(func() { overlap.show() })
}

func (overlap *Overlap) look()  {}
func (overlap *Overlap) again() {}
func (overlap *Overlap) show()  {}

// OverlapBindings is the data half. Comparing is work, so it begins when the person asks for it.
const OverlapBindings = `{
  "Title": "Content analysis",
  "Lists": [
    {"Target": "overlap-of", "Handler": "search.overlap", "SelectFirst": true, "Args": [{"Name": "repos", "Value": true}]},
    {"Target": "overlap-card", "Handler": "search.overlap", "Args": [{"Name": "repos", "Value": true}]},
    {
      "Target": "overlap-list",
      "Card": "overlap-list-row",
      "Handler": "search.overlap",
      "Lazy": true,
      "Args": [{"Name": "rows", "Value": true}, {"Name": "repo_id", "Widget": "overlap-of", "Output": "value"}]
    }
  ],
  "Records": [
    {
      "Target": "overlap-list-row",
      "List": "overlap-list",
      "Selected": true,
      "Fields": [
        {"Target": "overlap-list-row-title", "Column": "label"},
        {"Target": "overlap-list-row-about", "Column": "detail"},
        {"Target": "overlap-list-row-rule", "Column": "after", "Property": "Visible"},
        {"Target": "overlap-list-row-state", "Column": "state"},
        {"Target": "overlap-list-row-state", "Column": "state", "Property": "Visible"},
        {"Target": "overlap-list-row-state", "Column": "tone", "Property": "Color"},
        {"Target": "overlap-texts", "Column": "texts"}
      ]
    },
    {"Target": "overlap-card", "List": "overlap-card", "Fields": [{"Target": "overlap-card", "Column": "total", "Property": "Visible"}]},
    {
      "Target": "overlap-found",
      "List": "overlap-list",
      "Fields": [
        {"Target": "overlap-wait", "Column": "asking", "Property": "Visible"},
        {"Target": "overlap-says", "Column": "answered", "Property": "Visible"},
        {"Target": "overlap-says", "Column": "says"},
        {"Target": "overlap-list", "Column": "listed", "Property": "Visible"},
        {"Target": "overlap-error", "Column": "error"},
        {"Target": "overlap-error", "Column": "error", "Property": "Visible"}
      ]
    }
  ],
  "Wires": [
    {
      "SenderID": "overlap-look",
      "Signal": "Clicked",
      "Command": "toggle",
      "Args": [{"Value": "overlap-look"}, {"Value": "overlap-again"}, {"Value": "overlap-found"}]
    },
    {"SenderID": "overlap-again", "Signal": "Clicked", "Command": "refresh", "Args": [{"Value": "overlap-list"}]},
    {
      "SenderID": "overlap-list-row-show",
      "Signal": "Clicked",
      "Command": "toggle",
      "Args": [{"Value": "overlap-list-row-show"}, {"Value": "overlap-list-row-hide"}, {"Value": "overlap-texts"}]
    },
    {
      "SenderID": "overlap-list-row-hide",
      "Signal": "Clicked",
      "Command": "toggle",
      "Args": [{"Value": "overlap-list-row-show"}, {"Value": "overlap-list-row-hide"}, {"Value": "overlap-texts"}]
    }
  ]
}`
