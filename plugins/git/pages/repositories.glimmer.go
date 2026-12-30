//go:build ignore

// Package views holds the git plugin's served glimmer files (pages/ — whole screens and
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

// Repositories shows whoever looks after the server how its clones stand to their remotes, and
// pulls one. It is one card, for a screen with others.
type Repositories struct{}

// Build lays out this widget's initial child tree. Garnish reads and
// rewrites this method in place — anything else in the file (the struct
// definition, helpers, comments, imports you've added) is preserved.
func (repositories *Repositories) Build() {
	repositories.SetLayout(layout.NewVerticalLayout(0))
	repositories.SetStyle(&render.Style{BackgroundColorToken: "token:Theme/Surface"})
	repositories.SetStretch(1, 0)
	repos := inputs.NewContainer("repos")
	catalog.ApplyVariant(repos, "Container", "Plain")
	repos.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	repos.SetVisible(false)
	repos.Fill = theme.ColorValue{Token: "SurfaceDim"}
	repos.BorderColor = theme.ColorValue{Token: "OutlineVariant"}
	repos.BorderWidth = theme.DimValue{Literal: 1}
	repos.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitLg)}})
	repos.SetStretch(1, 0)
	repositories.AddChild(repos)
	repos_heading := inputs.NewLabel("repos-heading", "Repositories")
	repos_heading.Typography = theme.UITextStyleTitle
	repos.AddChild(repos_heading)
	repos_hint := inputs.NewLabel("repos-hint", "The server follows each by itself. Pull to have it look now.")
	repos_hint.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	repos_hint.Wrap = true
	repos.AddChild(repos_hint)
	repos_error := inputs.NewLabel("repos-error", "")
	repos_error.SetVisible(false)
	repos_error.TextColor = theme.ColorValue{Token: "Error"}
	repos_error.Wrap = true
	repos.AddChild(repos_error)
	repos_list := inputs.NewContainer("repos-list")
	catalog.ApplyVariant(repos_list, "Container", "Plain")
	repos_list.SetLayout(layout.NewVerticalLayout(0))
	repos_list.SetVisible(false)
	repos_list.Fill = theme.ColorValue{Token: "Surface"}
	repos_list.BorderColor = theme.ColorValue{Token: "OutlineVariant"}
	repos_list.BorderWidth = theme.DimValue{Literal: 1}
	repos_list.SetStretch(1, 0)
	repos.AddChild(repos_list)
	repos_list_row := inputs.NewContainer("repos-list-row")
	catalog.ApplyVariant(repos_list_row, "Container", "Plain")
	repos_list_row.SetLayout(layout.NewVerticalLayout(0))
	repos_list_row.SetStretch(1, 0)
	repos_list.AddChild(repos_list_row)
	repos_list_row_rule := inputs.NewSeparator("repos-list-row-rule")
	repos_list_row_rule.SetVisible(false)
	repos_list_row.AddChild(repos_list_row_rule)
	repos_list_row_head := inputs.NewContainer("repos-list-row-head")
	catalog.ApplyVariant(repos_list_row_head, "Container", "Plain")
	repos_list_row_head.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitTight)))
	repos_list_row_head.SetLayoutCrossAlign(core.AlignCenter)
	repos_list_row_head.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(1), Right: theme.Active().Tokens.Space(theme.InsetUnitSm), Bottom: theme.Active().Tokens.Space(1)}})
	repos_list_row_head.SetStretch(1, 0)
	repos_list_row.AddChild(repos_list_row_head)
	repos_list_row_text := inputs.NewContainer("repos-list-row-text")
	catalog.ApplyVariant(repos_list_row_text, "Container", "Plain")
	repos_list_row_text.SetLayout(layout.NewVerticalLayout(0))
	repos_list_row_text.SetStretch(1, 0)
	repos_list_row_head.AddChild(repos_list_row_text)
	repos_list_row_title := inputs.NewLabel("repos-list-row-title", "")
	repos_list_row_title.Typography = theme.UITextStyleSubtitle
	repos_list_row_title.Wrap = true
	repos_list_row_text.AddChild(repos_list_row_title)
	repos_list_row_state := inputs.NewChip("repos-list-row-state", "")
	catalog.ApplyVariant(repos_list_row_state, "Chip", "Soft")
	repos_list_row_state.SetVisible(false)
	repos_list_row_state.SetChipSize(inputs.ChipSizeSmall)
	repos_list_row_head.AddChild(repos_list_row_state)
	repos_list_row_pull := inputs.NewButton("repos-list-row-pull", "Pull now")
	catalog.ApplyVariant(repos_list_row_pull, "Button", "Text")
	repos_list_row_head.AddChild(repos_list_row_pull)
	repos_list_row_reset := inputs.NewButton("repos-list-row-reset", "Reset…")
	catalog.ApplyVariant(repos_list_row_reset, "Button", "Text")
	repos_list_row_head.AddChild(repos_list_row_reset)
	repos_list_row_about := inputs.NewLabel("repos-list-row-about", "")
	repos_list_row_about.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	repos_list_row_about.Typography = theme.UITextStyleCaption
	repos_list_row_about.Wrap = true
	repos_list_row_about.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitMd)}})
	repos_list_row_about.SetStretch(1, 0)
	repos_list_row.AddChild(repos_list_row_about)
	repos_list_row_more := inputs.NewLabel("repos-list-row-more", "")
	repos_list_row_more.SetVisible(false)
	repos_list_row_more.Wrap = true
	repos_list_row_more.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitLg)}})
	repos_list_row_more.SetStretch(1, 0)
	repos_list_row.AddChild(repos_list_row_more)

	// Wires
	repos_list_row_pull.SubscribeClicked(func() { repositories.pull() })
	repos_list_row_reset.SubscribeClicked(func() { repositories.reset() })
}

func (repositories *Repositories) pull()  {}
func (repositories *Repositories) reset() {}

// RepositoriesBindings is the data half: git.status says how each stands, git.pull changes it.
const RepositoriesBindings = `{
  "Title": "Repositories",
  "Lists": [{"Target": "repos-list", "Card": "repos-list-row", "Handler": "git.status", "Args": [{"Name": "rows", "Value": true}]}],
  "Records": [
    {
      "Target": "repos-list-row",
      "List": "repos-list",
      "Selected": true,
      "Fields": [
        {"Target": "repos-list-row-title", "Column": "label"},
        {"Target": "repos-list-row-about", "Column": "detail"},
        {"Target": "repos-list-row-rule", "Column": "after", "Property": "Visible"},
        {"Target": "repos-list-row-state", "Column": "state"},
        {"Target": "repos-list-row-state", "Column": "state", "Property": "Visible"},
        {"Target": "repos-list-row-state", "Column": "tone", "Property": "Color"},
        {"Target": "repos-list-row-more", "Column": "more"},
        {"Target": "repos-list-row-more", "Column": "more", "Property": "Visible"},
        {"Target": "repos-list-row-reset", "Column": "resettable", "Property": "Visible"}
      ]
    },
    {
      "Target": "repos",
      "List": "repos-list",
      "Fields": [
        {"Target": "repos", "Column": "listed", "Property": "Visible"},
        {"Target": "repos-list", "Column": "listed", "Property": "Visible"},
        {"Target": "repos-error", "Column": "error"},
        {"Target": "repos-error", "Column": "error", "Property": "Visible"}
      ]
    },
    {
      "Target": "repos-list-row",
      "List": "pulled",
      "Fields": [
        {"Target": "repos-list-row-pull", "Column": "asking", "Property": "Loading"},
        {"Target": "repos-list-row-more", "Column": "error"},
        {"Target": "repos-list-row-more", "Column": "error", "Property": "Visible"}
      ]
    }
  ],
  "Wires": [
    {
      "SenderID": "repos-list-row-pull",
      "Signal": "Clicked",
      "Command": "git.pull",
      "Args": [{"Name": "repo", "Column": "repo"}],
      "Answer": "pulled",
      "Then": [{"Command": "refresh", "Args": [{"Value": "repos-list"}]}]
    },
    {
      "SenderID": "repos-list-row-reset",
      "Signal": "Clicked",
      "Command": "git.pull",
      "Args": [{"Name": "repo", "Column": "repo"}, {"Name": "reset", "Value": true}],
      "Confirm": {"Title": "Follow the remote again?", "Body": {"Name": "ask", "Column": "ask"}, "OK": "Reset"},
      "Answer": "pulled",
      "Then": [{"Command": "refresh", "Args": [{"Value": "repos-list"}]}]
    }
  ]
}`
