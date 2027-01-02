//go:build ignore

// Package views holds the search plugin's served glimmer files (pages/ — whole screens and
// parts of one). The plugin never compiles them.
package views

import (
	"github.com/ricochet2200/glimmer/catalog"
	"github.com/ricochet2200/glimmer/inputs"
	"github.com/ricochet2200/glimmer/layout"
	"github.com/ricochet2200/glimmer/render"
	"github.com/ricochet2200/glimmer/theme"
)

// SearchIndex tells whoever looks after the index whether everything is in it. It is one card, for a screen with others.
type SearchIndex struct{}

// Build lays out this widget's initial child tree. Garnish reads and
// rewrites this method in place — anything else in the file (the struct
// definition, helpers, comments, imports you've added) is preserved.
func (searchIndex *SearchIndex) Build() {
	searchIndex.SetLayout(layout.NewVerticalLayout(0))
	searchIndex.SetStyle(&render.Style{BackgroundColorToken: "token:Theme/Surface"})
	searchIndex.SetStretch(1, 0)
	index := inputs.NewContainer("index")
	catalog.ApplyVariant(index, "Container", "Plain")
	index.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	index.SetVisible(false)
	index.Fill = theme.ColorValue{Token: "SurfaceDim"}
	index.BorderColor = theme.ColorValue{Token: "OutlineVariant"}
	index.BorderWidth = theme.DimValue{Literal: 1}
	index.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitLg)}})
	index.SetStretch(1, 0)
	searchIndex.AddChild(index)
	index_heading := inputs.NewLabel("index-heading", "Search index")
	index_heading.Typography = theme.UITextStyleTitle
	index.AddChild(index_heading)
	index_hint := inputs.NewLabel("index-hint", "Every passage is found by its words at once, and by its meaning as soon as the server has read it.")
	index_hint.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	index_hint.Wrap = true
	index.AddChild(index_hint)
	index_says := inputs.NewLabel("index-says", "")
	index_says.Wrap = true
	index.AddChild(index_says)
	index_error := inputs.NewLabel("index-error", "")
	index_error.SetVisible(false)
	index_error.TextColor = theme.ColorValue{Token: "Error"}
	index_error.Wrap = true
	index.AddChild(index_error)

	// Wires

}

// SearchIndexBindings is the data half. The card asks again while something waits.
const SearchIndexBindings = `{
  "Title": "Search index",
  "Lists": [{"Target": "index", "Handler": "search.embed.status", "Args": [{"Name": "rows", "Value": true}]}],
  "Records": [
    {
      "Target": "index",
      "List": "index",
      "Fields": [
        {"Target": "index", "Column": "read", "Property": "Visible"},
        {"Target": "index-says", "Column": "says"},
        {"Target": "index-error", "Column": "error"},
        {"Target": "index-error", "Column": "error", "Property": "Visible"}
      ]
    }
  ]
}`
