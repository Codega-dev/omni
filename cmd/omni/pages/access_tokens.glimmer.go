//go:build ignore

// Package pages holds the server's own pages: glimmer files that a client reads and nobody
// compiles (docs/kb/plugins/views.md).
package pages

import (
	"github.com/ricochet2200/glimmer/catalog"
	"github.com/ricochet2200/glimmer/core"
	"github.com/ricochet2200/glimmer/inputs"
	"github.com/ricochet2200/glimmer/layout"
	"github.com/ricochet2200/glimmer/render"
	"github.com/ricochet2200/glimmer/theme"
)

// AccessTokens is where a person makes and revokes the API keys that programs use as them, and
// disconnects applications. An operator sees the keys of everybody below their own.
type AccessTokens struct{}

// Build lays out this widget's initial child tree. Garnish reads and
// rewrites this method in place — anything else in the file (the struct
// definition, helpers, comments, imports you've added) is preserved.
func (tokens *AccessTokens) Build() {
	tokens.SetLayout(layout.NewVerticalLayout(0))
	tokens.SetStyle(&render.Style{BackgroundColorToken: "token:Theme/Surface"})
	tokens.SetStretch(1, 1)
	tokens_head := inputs.NewContainer("tokens-head")
	catalog.ApplyVariant(tokens_head, "Container", "Plain")
	tokens_head.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	tokens_head.SetLayoutCrossAlign(core.AlignCenter)
	tokens_head.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitSm), Top: theme.Active().Tokens.Space(theme.InsetUnitSm), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitSm)}})
	tokens_head.SetStretch(1, 0)
	tokens.AddChild(tokens_head)
	tokens_back := inputs.NewButton("tokens-back", "")
	catalog.ApplyVariant(tokens_back, "Button", "Icon")
	tokens_back.SetIconName("arrow_back")
	tokens_back.SetTooltip("Back")
	tokens_head.AddChild(tokens_back)
	tokens_title := inputs.NewLabel("tokens-title", "Access tokens")
	tokens_title.Typography = theme.UITextStyleHeadline
	tokens_title.SetStretch(1, 0)
	tokens_head.AddChild(tokens_title)
	tokens_again := inputs.NewButton("tokens-again", "")
	catalog.ApplyVariant(tokens_again, "Button", "Icon")
	tokens_again.SetIconName("refresh")
	tokens_again.SetTooltip("Ask the server again")
	tokens_head.AddChild(tokens_again)
	tokens_rule := inputs.NewSeparator("tokens-rule")
	tokens.AddChild(tokens_rule)
	tokens_scroll := inputs.NewContainer("tokens-scroll")
	catalog.ApplyVariant(tokens_scroll, "Container", "Plain")
	tokens_scroll.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitLoose)))
	tokens_scroll.OverflowY = inputs.OverflowAuto
	tokens_scroll.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitLg)}})
	tokens_scroll.SetStretch(1, 1)
	tokens.AddChild(tokens_scroll)
	tokens_about := inputs.NewLabel("tokens-about", "A token lets a program act as you, such as an assistant on your computer or a script. It reaches only what you can reach, and stops working the moment you revoke it or your own access changes.")
	tokens_about.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	tokens_about.Wrap = true
	tokens_scroll.AddChild(tokens_about)
	tokens_new := inputs.NewContainer("tokens-new")
	catalog.ApplyVariant(tokens_new, "Container", "Plain")
	tokens_new.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	tokens_new.Fill = theme.ColorValue{Token: "SurfaceDim"}
	tokens_new.BorderColor = theme.ColorValue{Token: "OutlineVariant"}
	tokens_new.BorderWidth = theme.DimValue{Literal: 1}
	tokens_new.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitLg)}})
	tokens_new.SetStretch(1, 0)
	tokens_scroll.AddChild(tokens_new)
	tokens_new_heading := inputs.NewLabel("tokens-new-heading", "Create a token")
	tokens_new_heading.Typography = theme.UITextStyleTitle
	tokens_new.AddChild(tokens_new_heading)
	tokens_form := inputs.NewContainer("tokens-form")
	catalog.ApplyVariant(tokens_form, "Container", "Plain")
	tokens_form.SetLayout(layout.NewWrapLayout(theme.Active().Tokens.Space(theme.GapUnitDefault), theme.Active().Tokens.Space(theme.GapUnitDefault)))
	tokens_form.SetStretch(1, 0)
	tokens_new.AddChild(tokens_form)
	tokens_name := inputs.NewTextInput("tokens-name")
	tokens_name.SetLabel("What is it for?")
	tokens_name.SetFixedSize(theme.Active().Tokens.Space(70), 0)
	tokens_form.AddChild(tokens_name)
	tokens_access := inputs.NewComboBox("tokens-access", []string{})
	tokens_access.SetLabel("Access")
	tokens_access.SetFixedSize(theme.Active().Tokens.Space(52), 0)
	tokens_form.AddChild(tokens_access)
	tokens_days := inputs.NewComboBox("tokens-days", []string{})
	tokens_days.SetLabel("Expires")
	tokens_days.SetFixedSize(theme.Active().Tokens.Space(36), 0)
	tokens_form.AddChild(tokens_days)
	tokens_make := inputs.NewButton("tokens-make", "Create token")
	catalog.ApplyVariant(tokens_make, "Button", "Filled")
	tokens_form.AddChild(tokens_make)
	tokens_error := inputs.NewLabel("tokens-error", "")
	tokens_error.SetVisible(false)
	tokens_error.TextColor = theme.ColorValue{Token: "Error"}
	tokens_error.Wrap = true
	tokens_new.AddChild(tokens_error)
	tokens_made := inputs.NewContainer("tokens-made")
	catalog.ApplyVariant(tokens_made, "Container", "Plain")
	tokens_made.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	tokens_made.SetVisible(false)
	tokens_made.Fill = theme.ColorValue{Token: "Surface"}
	tokens_made.BorderColor = theme.ColorValue{Token: "Primary"}
	tokens_made.BorderWidth = theme.DimValue{Literal: 1}
	tokens_made.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitMd), Top: theme.Active().Tokens.Space(theme.InsetUnitMd), Right: theme.Active().Tokens.Space(theme.InsetUnitMd), Bottom: theme.Active().Tokens.Space(theme.InsetUnitMd)}})
	tokens_made.SetStretch(1, 0)
	tokens_new.AddChild(tokens_made)
	tokens_made_note := inputs.NewLabel("tokens-made-note", "This is your new token. Copy it now: it is not shown again.")
	tokens_made_note.Wrap = true
	tokens_made.AddChild(tokens_made_note)
	tokens_made_line := inputs.NewContainer("tokens-made-line")
	catalog.ApplyVariant(tokens_made_line, "Container", "Plain")
	tokens_made_line.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	tokens_made_line.SetLayoutCrossAlign(core.AlignCenter)
	tokens_made_line.SetStretch(1, 0)
	tokens_made.AddChild(tokens_made_line)
	tokens_key := inputs.NewTextInput("tokens-key")
	tokens_key.SetReadOnly(true)
	tokens_key.SetStretch(1, 0)
	tokens_made_line.AddChild(tokens_key)
	tokens_copy := inputs.NewButton("tokens-copy", "Copy")
	catalog.ApplyVariant(tokens_copy, "Button", "Filled")
	tokens_made_line.AddChild(tokens_copy)
	tokens_done := inputs.NewButton("tokens-done", "Done")
	catalog.ApplyVariant(tokens_done, "Button", "Text")
	tokens_made_line.AddChild(tokens_done)
	tokens_own := inputs.NewContainer("tokens-own")
	catalog.ApplyVariant(tokens_own, "Container", "Plain")
	tokens_own.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	tokens_own.Fill = theme.ColorValue{Token: "SurfaceDim"}
	tokens_own.BorderColor = theme.ColorValue{Token: "OutlineVariant"}
	tokens_own.BorderWidth = theme.DimValue{Literal: 1}
	tokens_own.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitLg)}})
	tokens_own.SetStretch(1, 0)
	tokens_scroll.AddChild(tokens_own)
	tokens_own_heading := inputs.NewLabel("tokens-own-heading", "Your tokens")
	tokens_own_heading.Typography = theme.UITextStyleTitle
	tokens_own.AddChild(tokens_own_heading)
	tokens_own_none := inputs.NewLabel("tokens-own-none", "You have no tokens yet.")
	tokens_own_none.SetVisible(false)
	tokens_own.AddChild(tokens_own_none)
	tokens_own_error := inputs.NewLabel("tokens-own-error", "")
	tokens_own_error.SetVisible(false)
	tokens_own_error.TextColor = theme.ColorValue{Token: "Error"}
	tokens_own_error.Wrap = true
	tokens_own.AddChild(tokens_own_error)
	tokens_own_list := inputs.NewContainer("tokens-own-list")
	catalog.ApplyVariant(tokens_own_list, "Container", "Plain")
	tokens_own_list.SetLayout(layout.NewVerticalLayout(0))
	tokens_own_list.SetVisible(false)
	tokens_own_list.Fill = theme.ColorValue{Token: "Surface"}
	tokens_own_list.BorderColor = theme.ColorValue{Token: "OutlineVariant"}
	tokens_own_list.BorderWidth = theme.DimValue{Literal: 1}
	tokens_own_list.SetStretch(1, 0)
	tokens_own.AddChild(tokens_own_list)
	tokens_own_list_row := inputs.NewContainer("tokens-own-list-row")
	catalog.ApplyVariant(tokens_own_list_row, "Container", "Plain")
	tokens_own_list_row.SetLayout(layout.NewVerticalLayout(0))
	tokens_own_list_row.SetStretch(1, 0)
	tokens_own_list.AddChild(tokens_own_list_row)
	tokens_own_list_row_rule := inputs.NewSeparator("tokens-own-list-row-rule")
	tokens_own_list_row_rule.SetVisible(false)
	tokens_own_list_row.AddChild(tokens_own_list_row_rule)
	tokens_own_list_row_head := inputs.NewContainer("tokens-own-list-row-head")
	catalog.ApplyVariant(tokens_own_list_row_head, "Container", "Plain")
	tokens_own_list_row_head.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitTight)))
	tokens_own_list_row_head.SetLayoutCrossAlign(core.AlignCenter)
	tokens_own_list_row_head.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(1), Right: theme.Active().Tokens.Space(theme.InsetUnitSm), Bottom: theme.Active().Tokens.Space(1)}})
	tokens_own_list_row_head.SetStretch(1, 0)
	tokens_own_list_row.AddChild(tokens_own_list_row_head)
	tokens_own_list_row_text := inputs.NewContainer("tokens-own-list-row-text")
	catalog.ApplyVariant(tokens_own_list_row_text, "Container", "Plain")
	tokens_own_list_row_text.SetLayout(layout.NewVerticalLayout(0))
	tokens_own_list_row_text.SetStretch(1, 0)
	tokens_own_list_row_head.AddChild(tokens_own_list_row_text)
	tokens_own_list_row_title := inputs.NewLabel("tokens-own-list-row-title", "")
	tokens_own_list_row_title.Typography = theme.UITextStyleSubtitle
	tokens_own_list_row_title.Wrap = true
	tokens_own_list_row_text.AddChild(tokens_own_list_row_title)
	tokens_own_list_row_state := inputs.NewChip("tokens-own-list-row-state", "")
	catalog.ApplyVariant(tokens_own_list_row_state, "Chip", "Soft")
	tokens_own_list_row_state.SetVisible(false)
	tokens_own_list_row_state.SetChipSize(inputs.ChipSizeSmall)
	tokens_own_list_row_head.AddChild(tokens_own_list_row_state)
	tokens_own_list_row_revoke := inputs.NewButton("tokens-own-list-row-revoke", "Revoke")
	catalog.ApplyVariant(tokens_own_list_row_revoke, "Button", "Text")
	tokens_own_list_row_head.AddChild(tokens_own_list_row_revoke)
	tokens_own_list_row_about := inputs.NewLabel("tokens-own-list-row-about", "")
	tokens_own_list_row_about.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	tokens_own_list_row_about.Typography = theme.UITextStyleCaption
	tokens_own_list_row_about.Wrap = true
	tokens_own_list_row_about.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitMd)}})
	tokens_own_list_row_about.SetStretch(1, 0)
	tokens_own_list_row.AddChild(tokens_own_list_row_about)
	tokens_apps := inputs.NewContainer("tokens-apps")
	catalog.ApplyVariant(tokens_apps, "Container", "Plain")
	tokens_apps.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	tokens_apps.SetVisible(false)
	tokens_apps.Fill = theme.ColorValue{Token: "SurfaceDim"}
	tokens_apps.BorderColor = theme.ColorValue{Token: "OutlineVariant"}
	tokens_apps.BorderWidth = theme.DimValue{Literal: 1}
	tokens_apps.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitLg)}})
	tokens_apps.SetStretch(1, 0)
	tokens_scroll.AddChild(tokens_apps)
	tokens_apps_heading := inputs.NewLabel("tokens-apps-heading", "Connected applications")
	tokens_apps_heading.Typography = theme.UITextStyleTitle
	tokens_apps.AddChild(tokens_apps_heading)
	tokens_apps_hint := inputs.NewLabel("tokens-apps-hint", "Applications that you allowed to use this server as you.")
	tokens_apps_hint.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	tokens_apps_hint.Wrap = true
	tokens_apps.AddChild(tokens_apps_hint)
	tokens_apps_error := inputs.NewLabel("tokens-apps-error", "")
	tokens_apps_error.SetVisible(false)
	tokens_apps_error.TextColor = theme.ColorValue{Token: "Error"}
	tokens_apps_error.Wrap = true
	tokens_apps.AddChild(tokens_apps_error)
	tokens_apps_list := inputs.NewContainer("tokens-apps-list")
	catalog.ApplyVariant(tokens_apps_list, "Container", "Plain")
	tokens_apps_list.SetLayout(layout.NewVerticalLayout(0))
	tokens_apps_list.SetVisible(false)
	tokens_apps_list.Fill = theme.ColorValue{Token: "Surface"}
	tokens_apps_list.BorderColor = theme.ColorValue{Token: "OutlineVariant"}
	tokens_apps_list.BorderWidth = theme.DimValue{Literal: 1}
	tokens_apps_list.SetStretch(1, 0)
	tokens_apps.AddChild(tokens_apps_list)
	tokens_apps_list_row := inputs.NewContainer("tokens-apps-list-row")
	catalog.ApplyVariant(tokens_apps_list_row, "Container", "Plain")
	tokens_apps_list_row.SetLayout(layout.NewVerticalLayout(0))
	tokens_apps_list_row.SetStretch(1, 0)
	tokens_apps_list.AddChild(tokens_apps_list_row)
	tokens_apps_list_row_rule := inputs.NewSeparator("tokens-apps-list-row-rule")
	tokens_apps_list_row_rule.SetVisible(false)
	tokens_apps_list_row.AddChild(tokens_apps_list_row_rule)
	tokens_apps_list_row_head := inputs.NewContainer("tokens-apps-list-row-head")
	catalog.ApplyVariant(tokens_apps_list_row_head, "Container", "Plain")
	tokens_apps_list_row_head.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitTight)))
	tokens_apps_list_row_head.SetLayoutCrossAlign(core.AlignCenter)
	tokens_apps_list_row_head.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(1), Right: theme.Active().Tokens.Space(theme.InsetUnitSm), Bottom: theme.Active().Tokens.Space(1)}})
	tokens_apps_list_row_head.SetStretch(1, 0)
	tokens_apps_list_row.AddChild(tokens_apps_list_row_head)
	tokens_apps_list_row_text := inputs.NewContainer("tokens-apps-list-row-text")
	catalog.ApplyVariant(tokens_apps_list_row_text, "Container", "Plain")
	tokens_apps_list_row_text.SetLayout(layout.NewVerticalLayout(0))
	tokens_apps_list_row_text.SetStretch(1, 0)
	tokens_apps_list_row_head.AddChild(tokens_apps_list_row_text)
	tokens_apps_list_row_title := inputs.NewLabel("tokens-apps-list-row-title", "")
	tokens_apps_list_row_title.Typography = theme.UITextStyleSubtitle
	tokens_apps_list_row_title.Wrap = true
	tokens_apps_list_row_text.AddChild(tokens_apps_list_row_title)
	tokens_apps_list_row_revoke := inputs.NewButton("tokens-apps-list-row-revoke", "Disconnect")
	catalog.ApplyVariant(tokens_apps_list_row_revoke, "Button", "Text")
	tokens_apps_list_row_head.AddChild(tokens_apps_list_row_revoke)
	tokens_apps_list_row_about := inputs.NewLabel("tokens-apps-list-row-about", "")
	tokens_apps_list_row_about.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	tokens_apps_list_row_about.Typography = theme.UITextStyleCaption
	tokens_apps_list_row_about.Wrap = true
	tokens_apps_list_row_about.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitMd)}})
	tokens_apps_list_row_about.SetStretch(1, 0)
	tokens_apps_list_row.AddChild(tokens_apps_list_row_about)
	tokens_all := inputs.NewContainer("tokens-all")
	catalog.ApplyVariant(tokens_all, "Container", "Plain")
	tokens_all.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	tokens_all.SetVisible(false)
	tokens_all.Fill = theme.ColorValue{Token: "SurfaceDim"}
	tokens_all.BorderColor = theme.ColorValue{Token: "OutlineVariant"}
	tokens_all.BorderWidth = theme.DimValue{Literal: 1}
	tokens_all.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitLg)}})
	tokens_all.SetStretch(1, 0)
	tokens_scroll.AddChild(tokens_all)
	tokens_all_heading := inputs.NewLabel("tokens-all-heading", "Everybody’s tokens")
	tokens_all_heading.Typography = theme.UITextStyleTitle
	tokens_all.AddChild(tokens_all_heading)
	tokens_all_error := inputs.NewLabel("tokens-all-error", "")
	tokens_all_error.SetVisible(false)
	tokens_all_error.TextColor = theme.ColorValue{Token: "Error"}
	tokens_all_error.Wrap = true
	tokens_all.AddChild(tokens_all_error)
	tokens_all_list := inputs.NewContainer("tokens-all-list")
	catalog.ApplyVariant(tokens_all_list, "Container", "Plain")
	tokens_all_list.SetLayout(layout.NewVerticalLayout(0))
	tokens_all_list.SetVisible(false)
	tokens_all_list.Fill = theme.ColorValue{Token: "Surface"}
	tokens_all_list.BorderColor = theme.ColorValue{Token: "OutlineVariant"}
	tokens_all_list.BorderWidth = theme.DimValue{Literal: 1}
	tokens_all_list.SetStretch(1, 0)
	tokens_all.AddChild(tokens_all_list)
	tokens_all_list_row := inputs.NewContainer("tokens-all-list-row")
	catalog.ApplyVariant(tokens_all_list_row, "Container", "Plain")
	tokens_all_list_row.SetLayout(layout.NewVerticalLayout(0))
	tokens_all_list_row.SetStretch(1, 0)
	tokens_all_list.AddChild(tokens_all_list_row)
	tokens_all_list_row_rule := inputs.NewSeparator("tokens-all-list-row-rule")
	tokens_all_list_row_rule.SetVisible(false)
	tokens_all_list_row.AddChild(tokens_all_list_row_rule)
	tokens_all_list_row_head := inputs.NewContainer("tokens-all-list-row-head")
	catalog.ApplyVariant(tokens_all_list_row_head, "Container", "Plain")
	tokens_all_list_row_head.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitTight)))
	tokens_all_list_row_head.SetLayoutCrossAlign(core.AlignCenter)
	tokens_all_list_row_head.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(1), Right: theme.Active().Tokens.Space(theme.InsetUnitSm), Bottom: theme.Active().Tokens.Space(1)}})
	tokens_all_list_row_head.SetStretch(1, 0)
	tokens_all_list_row.AddChild(tokens_all_list_row_head)
	tokens_all_list_row_text := inputs.NewContainer("tokens-all-list-row-text")
	catalog.ApplyVariant(tokens_all_list_row_text, "Container", "Plain")
	tokens_all_list_row_text.SetLayout(layout.NewVerticalLayout(0))
	tokens_all_list_row_text.SetStretch(1, 0)
	tokens_all_list_row_head.AddChild(tokens_all_list_row_text)
	tokens_all_list_row_title := inputs.NewLabel("tokens-all-list-row-title", "")
	tokens_all_list_row_title.Typography = theme.UITextStyleSubtitle
	tokens_all_list_row_title.Wrap = true
	tokens_all_list_row_text.AddChild(tokens_all_list_row_title)
	tokens_all_list_row_state := inputs.NewChip("tokens-all-list-row-state", "")
	catalog.ApplyVariant(tokens_all_list_row_state, "Chip", "Soft")
	tokens_all_list_row_state.SetVisible(false)
	tokens_all_list_row_state.SetChipSize(inputs.ChipSizeSmall)
	tokens_all_list_row_head.AddChild(tokens_all_list_row_state)
	tokens_all_list_row_revoke := inputs.NewButton("tokens-all-list-row-revoke", "Revoke")
	catalog.ApplyVariant(tokens_all_list_row_revoke, "Button", "Text")
	tokens_all_list_row_head.AddChild(tokens_all_list_row_revoke)
	tokens_all_list_row_about := inputs.NewLabel("tokens-all-list-row-about", "")
	tokens_all_list_row_about.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	tokens_all_list_row_about.Typography = theme.UITextStyleCaption
	tokens_all_list_row_about.Wrap = true
	tokens_all_list_row_about.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitMd)}})
	tokens_all_list_row_about.SetStretch(1, 0)
	tokens_all_list_row.AddChild(tokens_all_list_row_about)
	tokens_all_more := inputs.NewButton("tokens-all-more", "Show more")
	catalog.ApplyVariant(tokens_all_more, "Button", "Text")
	tokens_all_more.SetVisible(false)
	tokens_all.AddChild(tokens_all_more)

	// Wires
	tokens_back.SubscribeClicked(func() { tokens.back() })
	tokens_again.SubscribeClicked(func() { tokens.again() })
	tokens_make.SubscribeClicked(func() { tokens.make() })
	tokens_name.SubscribeSubmitted(func() { tokens.make() })
	tokens_copy.SubscribeClicked(func() { tokens.copyKey() })
	tokens_done.SubscribeClicked(func() { tokens.done() })
	tokens_own_list_row_revoke.SubscribeClicked(func() { tokens.revoke() })
	tokens_apps_list_row_revoke.SubscribeClicked(func() { tokens.revoke() })
	tokens_all_list_row_revoke.SubscribeClicked(func() { tokens.revoke() })
	tokens_all_more.SubscribeClicked(func() { tokens.more() })
}

func (tokens *AccessTokens) back()    {}
func (tokens *AccessTokens) again()   {}
func (tokens *AccessTokens) make()    {}
func (tokens *AccessTokens) copyKey() {}
func (tokens *AccessTokens) done()    {}
func (tokens *AccessTokens) revoke()  {}
func (tokens *AccessTokens) more()    {}

// AccessTokensBindings is the data half. The host may say with the parameter "access" what a
// key can be made for, as a list of {label, roles}, roles being role templates; without it the
// person chooses from all role templates of the server. It has the commands "close" and "copy" (text).
//
// A key is shown once, in the answer to omni.keys.make, until the person is done with it.
const AccessTokensBindings = `{
  "Title": "Access tokens",
  "Lists": [
    {
      "Target": "tokens-access",
      "Handler": "omni.keys.choices",
      "SelectFirst": true,
      "Args": [{"Name": "of", "Value": "access"}, {"Name": "access", "Param": "access"}]
    },
    {"Target": "tokens-days", "Handler": "omni.keys.choices", "SelectFirst": true, "Args": [{"Name": "of", "Value": "days"}]},
    {
      "Target": "tokens-own-list",
      "Card": "tokens-own-list-row",
      "Handler": "omni.keys.list",
      "Args": [{"Name": "rows", "Value": true}, {"Name": "access", "Param": "access"}]
    },
    {"Target": "tokens-apps-list", "Card": "tokens-apps-list-row", "Handler": "omni.grants.list", "Args": [{"Name": "rows", "Value": true}]},
    {
      "Target": "tokens-all-list",
      "Card": "tokens-all-list-row",
      "Handler": "omni.keys.everybody",
      "Args": [{"Name": "rows", "Value": true}, {"Name": "access", "Param": "access"}, {"Name": "everybody", "List": "tokens-own-list", "Column": "everybody"}],
      "Needs": ["everybody"],
      "Follow": true,
      "First": 50
    }
  ],
  "Records": [
    {
      "Target": "tokens-new",
      "List": "made",
      "Fields": [
        {"Target": "tokens-make", "Column": "asking", "Property": "Loading"},
        {"Target": "tokens-error", "Column": "error"},
        {"Target": "tokens-error", "Column": "error", "Property": "Visible"},
        {"Target": "tokens-key", "Column": "key", "Property": "Text"},
        {"Target": "tokens-made", "Column": "made", "Property": "Visible"}
      ]
    },
    {
      "Target": "tokens-own-list-row",
      "List": "tokens-own-list",
      "Selected": true,
      "Fields": [
        {"Target": "tokens-own-list-row-title", "Column": "label"},
        {"Target": "tokens-own-list-row-about", "Column": "detail"},
        {"Target": "tokens-own-list-row-rule", "Column": "after", "Property": "Visible"},
        {"Target": "tokens-own-list-row-state", "Column": "state"},
        {"Target": "tokens-own-list-row-state", "Column": "state", "Property": "Visible"},
        {"Target": "tokens-own-list-row-state", "Column": "tone", "Property": "Color"}
      ]
    },
    {
      "Target": "tokens-own",
      "List": "tokens-own-list",
      "Fields": [
        {"Target": "tokens-own-none", "Column": "none", "Property": "Visible"},
        {"Target": "tokens-own-list", "Column": "listed", "Property": "Visible"},
        {"Target": "tokens-own-error", "Column": "error"},
        {"Target": "tokens-own-error", "Column": "error", "Property": "Visible"}
      ]
    },
    {
      "Target": "tokens-apps-list-row",
      "List": "tokens-apps-list",
      "Selected": true,
      "Fields": [
        {"Target": "tokens-apps-list-row-title", "Column": "label"},
        {"Target": "tokens-apps-list-row-about", "Column": "detail"},
        {"Target": "tokens-apps-list-row-rule", "Column": "after", "Property": "Visible"}
      ]
    },
    {
      "Target": "tokens-apps",
      "List": "tokens-apps-list",
      "Fields": [
        {"Target": "tokens-apps", "Column": "listed", "Property": "Visible"},
        {"Target": "tokens-apps-list", "Column": "listed", "Property": "Visible"},
        {"Target": "tokens-apps-error", "Column": "error"},
        {"Target": "tokens-apps-error", "Column": "error", "Property": "Visible"}
      ]
    },
    {
      "Target": "tokens-all-list-row",
      "List": "tokens-all-list",
      "Selected": true,
      "Fields": [
        {"Target": "tokens-all-list-row-title", "Column": "label"},
        {"Target": "tokens-all-list-row-about", "Column": "detail"},
        {"Target": "tokens-all-list-row-rule", "Column": "after", "Property": "Visible"},
        {"Target": "tokens-all-list-row-state", "Column": "state"},
        {"Target": "tokens-all-list-row-state", "Column": "state", "Property": "Visible"},
        {"Target": "tokens-all-list-row-state", "Column": "tone", "Property": "Color"}
      ]
    },
    {
      "Target": "tokens-all",
      "List": "tokens-all-list",
      "Fields": [
        {"Target": "tokens-all", "Column": "listed", "Property": "Visible"},
        {"Target": "tokens-all-list", "Column": "listed", "Property": "Visible"},
        {"Target": "tokens-all-error", "Column": "error"},
        {"Target": "tokens-all-error", "Column": "error", "Property": "Visible"},
        {"Target": "tokens-all-more", "Column": "left", "Property": "Visible"}
      ]
    }
  ],
  "Wires": [
    {"SenderID": "tokens-back", "Signal": "Clicked", "Command": "close"},
    {"SenderID": "tokens-again", "Signal": "Clicked", "Command": "refresh"},
    {
      "SenderID": "tokens-own-list-row-revoke",
      "Signal": "Clicked",
      "Command": "omni.keys.revoke",
      "Args": [{"Name": "id", "FromKey": true}],
      "Confirm": {"Title": "Revoke this token?", "Body": {"Name": "ask", "Column": "ask"}, "OK": "Revoke"},
      "Then": [{"Command": "refresh", "Args": [{"Value": "tokens-own-list"}, {"Value": "tokens-all-list"}]}]
    },
    {
      "SenderID": "tokens-apps-list-row-revoke",
      "Signal": "Clicked",
      "Command": "omni.grants.revoke",
      "Args": [{"Name": "id", "FromKey": true}],
      "Confirm": {"Title": "Disconnect this application?", "Body": {"Name": "ask", "Column": "ask"}, "OK": "Disconnect"},
      "Then": [{"Command": "refresh", "Args": [{"Value": "tokens-apps-list"}]}]
    },
    {
      "SenderID": "tokens-all-list-row-revoke",
      "Signal": "Clicked",
      "Command": "omni.keys.revoke_any",
      "Args": [{"Name": "id", "FromKey": true}],
      "Confirm": {"Title": "Revoke this token?", "Body": {"Name": "ask", "Column": "ask"}, "OK": "Revoke"},
      "Then": [{"Command": "refresh", "Args": [{"Value": "tokens-own-list"}, {"Value": "tokens-all-list"}]}]
    },
    {"SenderID": "tokens-all-more", "Signal": "Clicked", "Command": "more", "Args": [{"Value": "tokens-all-list"}]},
    {
      "SenderID": "tokens-name",
      "Signal": "Submitted",
      "Command": "omni.keys.make",
      "Args": [
        {"Name": "name", "Widget": "tokens-name", "Output": "value"},
        {"Name": "access", "Widget": "tokens-access", "Output": "value"},
        {"Name": "days", "Widget": "tokens-days", "Output": "value"}
      ],
      "Answer": "made",
      "Then": [
        {"Command": "clear", "Args": [{"Value": "tokens-name"}]},
        {"Command": "refresh", "Args": [{"Value": "tokens-own-list"}, {"Value": "tokens-all-list"}]}
      ]
    },
    {
      "SenderID": "tokens-make",
      "Signal": "Clicked",
      "Command": "omni.keys.make",
      "Args": [
        {"Name": "name", "Widget": "tokens-name", "Output": "value"},
        {"Name": "access", "Widget": "tokens-access", "Output": "value"},
        {"Name": "days", "Widget": "tokens-days", "Output": "value"}
      ],
      "Answer": "made",
      "Then": [
        {"Command": "clear", "Args": [{"Value": "tokens-name"}]},
        {"Command": "refresh", "Args": [{"Value": "tokens-own-list"}, {"Value": "tokens-all-list"}]}
      ]
    },
    {"SenderID": "tokens-copy", "Signal": "Clicked", "Command": "copy", "Args": [{"Name": "text", "Widget": "tokens-key", "Output": "value"}]},
    {"SenderID": "tokens-done", "Signal": "Clicked", "Command": "clear", "Args": [{"Value": "tokens-key"}]},
    {
      "SenderID": "tokens-done",
      "Signal": "Clicked",
      "Command": "set",
      "Args": [{"Name": "widget", "Value": "tokens-made"}, {"Name": "property", "Value": "Visible"}, {"Name": "value", "Value": false}]
    }
  ]
}`
