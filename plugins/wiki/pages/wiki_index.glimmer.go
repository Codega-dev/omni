//go:build ignore

// Package views holds the wiki plugin's served glimmer files (pages/ — whole screens and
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

// WikiIndex sends the pages of a wiki to the search index again, for whoever looks after it.
// It is one card, for a screen with others.
type WikiIndex struct{}

// Build lays out this widget's initial child tree. Garnish reads and
// rewrites this method in place — anything else in the file (the struct
// definition, helpers, comments, imports you've added) is preserved.
func (wikiIndex *WikiIndex) Build() {
	wikiIndex.SetLayout(layout.NewVerticalLayout(0))
	wikiIndex.SetStyle(&render.Style{BackgroundColorToken: "token:Theme/Surface"})
	wikiIndex.SetStretch(1, 0)
	wikis := inputs.NewContainer("wikis")
	catalog.ApplyVariant(wikis, "Container", "Plain")
	wikis.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wikis.SetVisible(false)
	wikis.Fill = theme.ColorValue{Token: "SurfaceDim"}
	wikis.BorderColor = theme.ColorValue{Token: "OutlineVariant"}
	wikis.BorderWidth = theme.DimValue{Literal: 1}
	wikis.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitLg)}})
	wikis.SetStretch(1, 0)
	wikiIndex.AddChild(wikis)
	wikis_heading := inputs.NewLabel("wikis-heading", "Pages in the search")
	wikis_heading.Typography = theme.UITextStyleTitle
	wikis.AddChild(wikis_heading)
	wikis_hint := inputs.NewLabel("wikis-hint", "Send them again when search misses pages that are there, or finds some that are gone. Search goes on meanwhile.")
	wikis_hint.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	wikis_hint.Wrap = true
	wikis.AddChild(wikis_hint)
	wikis_error := inputs.NewLabel("wikis-error", "")
	wikis_error.SetVisible(false)
	wikis_error.TextColor = theme.ColorValue{Token: "Error"}
	wikis_error.Wrap = true
	wikis.AddChild(wikis_error)
	wikis_list := inputs.NewContainer("wikis-list")
	catalog.ApplyVariant(wikis_list, "Container", "Plain")
	wikis_list.SetLayout(layout.NewVerticalLayout(0))
	wikis_list.SetVisible(false)
	wikis_list.Fill = theme.ColorValue{Token: "Surface"}
	wikis_list.BorderColor = theme.ColorValue{Token: "OutlineVariant"}
	wikis_list.BorderWidth = theme.DimValue{Literal: 1}
	wikis_list.SetStretch(1, 0)
	wikis.AddChild(wikis_list)
	wikis_list_row := inputs.NewContainer("wikis-list-row")
	catalog.ApplyVariant(wikis_list_row, "Container", "Plain")
	wikis_list_row.SetLayout(layout.NewVerticalLayout(0))
	wikis_list_row.SetStretch(1, 0)
	wikis_list.AddChild(wikis_list_row)
	wikis_list_row_rule := inputs.NewSeparator("wikis-list-row-rule")
	wikis_list_row_rule.SetVisible(false)
	wikis_list_row.AddChild(wikis_list_row_rule)
	wikis_list_row_head := inputs.NewContainer("wikis-list-row-head")
	catalog.ApplyVariant(wikis_list_row_head, "Container", "Plain")
	wikis_list_row_head.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitTight)))
	wikis_list_row_head.SetLayoutCrossAlign(core.AlignCenter)
	wikis_list_row_head.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(1), Right: theme.Active().Tokens.Space(theme.InsetUnitSm), Bottom: theme.Active().Tokens.Space(1)}})
	wikis_list_row_head.SetStretch(1, 0)
	wikis_list_row.AddChild(wikis_list_row_head)
	wikis_list_row_text := inputs.NewContainer("wikis-list-row-text")
	catalog.ApplyVariant(wikis_list_row_text, "Container", "Plain")
	wikis_list_row_text.SetLayout(layout.NewVerticalLayout(0))
	wikis_list_row_text.SetStretch(1, 0)
	wikis_list_row_head.AddChild(wikis_list_row_text)
	wikis_list_row_title := inputs.NewLabel("wikis-list-row-title", "")
	wikis_list_row_title.Typography = theme.UITextStyleSubtitle
	wikis_list_row_title.Wrap = true
	wikis_list_row_text.AddChild(wikis_list_row_title)
	wikis_list_row_rebuild := inputs.NewButton("wikis-list-row-rebuild", "Send again")
	catalog.ApplyVariant(wikis_list_row_rebuild, "Button", "Text")
	wikis_list_row_head.AddChild(wikis_list_row_rebuild)
	wikis_list_row_about := inputs.NewLabel("wikis-list-row-about", "")
	wikis_list_row_about.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	wikis_list_row_about.Typography = theme.UITextStyleCaption
	wikis_list_row_about.Wrap = true
	wikis_list_row_about.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitMd)}})
	wikis_list_row_about.SetStretch(1, 0)
	wikis_list_row.AddChild(wikis_list_row_about)

	// Wires
	wikis_list_row_rebuild.SubscribeClicked(func() { wikiIndex.rebuild() })
}

func (wikiIndex *WikiIndex) rebuild() {}

// WikiIndexBindings is the data half.
const WikiIndexBindings = `{
  "Title": "Pages in the search",
  "Lists": [{"Target": "wikis-list", "Card": "wikis-list-row", "Handler": "wiki.repos", "Args": [{"Name": "rows", "Value": true}]}],
  "Records": [
    {
      "Target": "wikis-list-row",
      "List": "wikis-list",
      "Selected": true,
      "Fields": [
        {"Target": "wikis-list-row-title", "Column": "label"},
        {"Target": "wikis-list-row-about", "Column": "detail"},
        {"Target": "wikis-list-row-rule", "Column": "after", "Property": "Visible"},
        {"Target": "wikis-list-row-about", "Column": "described", "Property": "Visible"}
      ]
    },
    {
      "Target": "wikis",
      "List": "wikis-list",
      "Fields": [
        {"Target": "wikis", "Column": "listed", "Property": "Visible"},
        {"Target": "wikis-list", "Column": "listed", "Property": "Visible"},
        {"Target": "wikis-error", "Column": "error"},
        {"Target": "wikis-error", "Column": "error", "Property": "Visible"}
      ]
    },
    {"Target": "wikis-list-row", "List": "sent", "Fields": [{"Target": "wikis-list-row-rebuild", "Column": "asking", "Property": "Loading"}]}
  ],
  "Wires": [
    {
      "SenderID": "wikis-list-row-rebuild",
      "Signal": "Clicked",
      "Command": "wiki.reindex",
      "Args": [{"Name": "repo", "Column": "repo"}],
      "Answer": "sent",
      "Then": [{"Command": "refresh", "Args": [{"Value": "wikis-list"}]}]
    }
  ]
}`
