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

// SearchReports lists what people said of a search, for whoever looks after the wiki.
// It is one card, for a screen with others.
type SearchReports struct{}

// Build lays out this widget's initial child tree. Garnish reads and
// rewrites this method in place — anything else in the file (the struct
// definition, helpers, comments, imports you've added) is preserved.
func (searchReports *SearchReports) Build() {
	searchReports.SetLayout(layout.NewVerticalLayout(0))
	searchReports.SetStyle(&render.Style{BackgroundColorToken: "token:Theme/Surface"})
	searchReports.SetStretch(1, 0)
	reports := inputs.NewContainer("reports")
	catalog.ApplyVariant(reports, "Container", "Plain")
	reports.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	reports.SetVisible(false)
	reports.Fill = theme.ColorValue{Token: "SurfaceDim"}
	reports.BorderColor = theme.ColorValue{Token: "OutlineVariant"}
	reports.BorderWidth = theme.DimValue{Literal: 1}
	reports.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitLg)}})
	reports.SetStretch(1, 0)
	searchReports.AddChild(reports)
	reports_heading := inputs.NewLabel("reports-heading", "Search feedback")
	reports_heading.Typography = theme.UITextStyleTitle
	reports.AddChild(reports_heading)
	reports_hint := inputs.NewLabel("reports-hint", "What people reported about a search, and questions that had no answer.")
	reports_hint.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	reports_hint.Wrap = true
	reports.AddChild(reports_hint)
	reports_none := inputs.NewLabel("reports-none", "Nobody has reported anything.")
	reports_none.SetVisible(false)
	reports.AddChild(reports_none)
	reports_error := inputs.NewLabel("reports-error", "")
	reports_error.SetVisible(false)
	reports_error.TextColor = theme.ColorValue{Token: "Error"}
	reports_error.Wrap = true
	reports.AddChild(reports_error)
	reports_list := inputs.NewContainer("reports-list")
	catalog.ApplyVariant(reports_list, "Container", "Plain")
	reports_list.SetLayout(layout.NewVerticalLayout(0))
	reports_list.SetVisible(false)
	reports_list.Fill = theme.ColorValue{Token: "Surface"}
	reports_list.BorderColor = theme.ColorValue{Token: "OutlineVariant"}
	reports_list.BorderWidth = theme.DimValue{Literal: 1}
	reports_list.SetStretch(1, 0)
	reports.AddChild(reports_list)
	reports_list_row := inputs.NewContainer("reports-list-row")
	catalog.ApplyVariant(reports_list_row, "Container", "Plain")
	reports_list_row.SetLayout(layout.NewVerticalLayout(0))
	reports_list_row.SetStretch(1, 0)
	reports_list.AddChild(reports_list_row)
	reports_list_row_rule := inputs.NewSeparator("reports-list-row-rule")
	reports_list_row_rule.SetVisible(false)
	reports_list_row.AddChild(reports_list_row_rule)
	reports_list_row_head := inputs.NewContainer("reports-list-row-head")
	catalog.ApplyVariant(reports_list_row_head, "Container", "Plain")
	reports_list_row_head.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitTight)))
	reports_list_row_head.SetLayoutCrossAlign(core.AlignCenter)
	reports_list_row_head.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(1), Right: theme.Active().Tokens.Space(theme.InsetUnitSm), Bottom: theme.Active().Tokens.Space(1)}})
	reports_list_row_head.SetStretch(1, 0)
	reports_list_row.AddChild(reports_list_row_head)
	reports_list_row_text := inputs.NewContainer("reports-list-row-text")
	catalog.ApplyVariant(reports_list_row_text, "Container", "Plain")
	reports_list_row_text.SetLayout(layout.NewVerticalLayout(0))
	reports_list_row_text.SetStretch(1, 0)
	reports_list_row_head.AddChild(reports_list_row_text)
	reports_list_row_title := inputs.NewLabel("reports-list-row-title", "")
	reports_list_row_title.Typography = theme.UITextStyleSubtitle
	reports_list_row_title.Wrap = true
	reports_list_row_text.AddChild(reports_list_row_title)
	reports_list_row_state := inputs.NewChip("reports-list-row-state", "")
	catalog.ApplyVariant(reports_list_row_state, "Chip", "Soft")
	reports_list_row_state.SetVisible(false)
	reports_list_row_state.SetChipSize(inputs.ChipSizeSmall)
	reports_list_row_head.AddChild(reports_list_row_state)
	reports_list_row_about := inputs.NewLabel("reports-list-row-about", "")
	reports_list_row_about.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	reports_list_row_about.Typography = theme.UITextStyleCaption
	reports_list_row_about.Wrap = true
	reports_list_row_about.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitMd)}})
	reports_list_row_about.SetStretch(1, 0)
	reports_list_row.AddChild(reports_list_row_about)
	reports_list_row_more := inputs.NewLabel("reports-list-row-more", "")
	reports_list_row_more.SetVisible(false)
	reports_list_row_more.Wrap = true
	reports_list_row_more.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitLg)}})
	reports_list_row_more.SetStretch(1, 0)
	reports_list_row.AddChild(reports_list_row_more)
	reports_more := inputs.NewButton("reports-more", "Show more")
	catalog.ApplyVariant(reports_more, "Button", "Text")
	reports_more.SetVisible(false)
	reports.AddChild(reports_more)

	// Wires
	reports_more.SubscribeClicked(func() { searchReports.more() })
}

func (searchReports *SearchReports) more() {}

// SearchReportsBindings is the data half.
const SearchReportsBindings = `{
  "Title": "Search feedback",
  "Lists": [{"Target": "reports-list", "Card": "reports-list-row", "Handler": "wiki.search.reports", "First": 20, "More": 50}],
  "Records": [
    {
      "Target": "reports-list-row",
      "List": "reports-list",
      "Selected": true,
      "Fields": [
        {"Target": "reports-list-row-title", "Column": "label"},
        {"Target": "reports-list-row-about", "Column": "detail"},
        {"Target": "reports-list-row-rule", "Column": "after", "Property": "Visible"},
        {"Target": "reports-list-row-state", "Column": "state"},
        {"Target": "reports-list-row-state", "Column": "state", "Property": "Visible"},
        {"Target": "reports-list-row-state", "Column": "tone", "Property": "Color"},
        {"Target": "reports-list-row-more", "Column": "more"},
        {"Target": "reports-list-row-more", "Column": "more", "Property": "Visible"}
      ]
    },
    {
      "Target": "reports",
      "List": "reports-list",
      "Fields": [
        {"Target": "reports", "Column": "read", "Property": "Visible"},
        {"Target": "reports-list", "Column": "listed", "Property": "Visible"},
        {"Target": "reports-none", "Column": "none", "Property": "Visible"},
        {"Target": "reports-more", "Column": "left", "Property": "Visible"},
        {"Target": "reports-error", "Column": "error"},
        {"Target": "reports-error", "Column": "error", "Property": "Visible"}
      ]
    }
  ],
  "Wires": [{"SenderID": "reports-more", "Signal": "Clicked", "Command": "more", "Args": [{"Value": "reports-list"}]}]
}`
