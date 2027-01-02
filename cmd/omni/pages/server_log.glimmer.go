//go:build ignore

// Package pages holds the server's own pages: glimmer files that a client reads and nobody
// compiles (docs/kb/plugins/views.md).
package pages

import (
	"github.com/ricochet2200/glimmer/catalog"
	"github.com/ricochet2200/glimmer/inputs"
	"github.com/ricochet2200/glimmer/layout"
	"github.com/ricochet2200/glimmer/render"
	"github.com/ricochet2200/glimmer/theme"
)

// ServerLog shows whoever looks after the server what it, or one of its plugins, has logged
// since it was started. It is one card, for a screen with others.
type ServerLog struct{}

// Build lays out this widget's initial child tree. Garnish reads and
// rewrites this method in place — anything else in the file (the struct
// definition, helpers, comments, imports you've added) is preserved.
func (serverLog *ServerLog) Build() {
	serverLog.SetLayout(layout.NewVerticalLayout(0))
	serverLog.SetStyle(&render.Style{BackgroundColorToken: "token:Theme/Surface"})
	serverLog.SetStretch(1, 0)
	log := inputs.NewContainer("log")
	catalog.ApplyVariant(log, "Container", "Plain")
	log.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	log.SetVisible(false)
	log.Fill = theme.ColorValue{Token: "SurfaceDim"}
	log.BorderColor = theme.ColorValue{Token: "OutlineVariant"}
	log.BorderWidth = theme.DimValue{Literal: 1}
	log.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitLg)}})
	log.SetStretch(1, 0)
	serverLog.AddChild(log)
	log_heading := inputs.NewLabel("log-heading", "Logs")
	log_heading.Typography = theme.UITextStyleTitle
	log.AddChild(log_heading)
	log_hint := inputs.NewLabel("log-hint", "The last lines of the server's log, or a plugin's, since it was started.")
	log_hint.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	log_hint.Wrap = true
	log.AddChild(log_hint)
	log_form := inputs.NewContainer("log-form")
	catalog.ApplyVariant(log_form, "Container", "Plain")
	log_form.SetLayout(layout.NewWrapLayout(theme.Active().Tokens.Space(theme.GapUnitDefault), theme.Active().Tokens.Space(theme.GapUnitDefault)))
	log_form.SetStretch(1, 0)
	log.AddChild(log_form)
	log_of := inputs.NewComboBox("log-of", []string{})
	log_of.SetLabel("Whose")
	log_of.SetFixedSize(theme.Active().Tokens.Space(44), 0)
	log_form.AddChild(log_of)
	log_contains := inputs.NewTextInput("log-contains")
	log_contains.SetLabel("Lines that contain…")
	log_contains.SetFixedSize(theme.Active().Tokens.Space(60), 0)
	log_form.AddChild(log_contains)
	log_lines := inputs.NewComboBox("log-lines", []string{"200", "1000", "3000"})
	log_lines.SetLabel("How many at most")
	log_lines.SetFixedSize(theme.Active().Tokens.Space(36), 0)
	log_form.AddChild(log_lines)
	log_show := inputs.NewButton("log-show", "Show")
	catalog.ApplyVariant(log_show, "Button", "Outlined")
	log_form.AddChild(log_show)
	log_error := inputs.NewLabel("log-error", "")
	log_error.SetVisible(false)
	log_error.TextColor = theme.ColorValue{Token: "Error"}
	log_error.Wrap = true
	log.AddChild(log_error)
	log_none := inputs.NewLabel("log-none", "No lines.")
	log_none.SetVisible(false)
	log.AddChild(log_none)
	log_found := inputs.NewContainer("log-found")
	catalog.ApplyVariant(log_found, "Container", "Plain")
	log_found.SetLayout(layout.NewVerticalLayout(0))
	log_found.SetVisible(false)
	log_found.SetStretch(1, 0)
	log.AddChild(log_found)
	log_text := inputs.NewTextInput("log-text")
	log_text.SetReadOnly(true)
	log_text.Multiline = true
	log_text.MinRows = 6
	log_text.MaxRows = 20
	log_text.SetStretch(1, 0)
	log_found.AddChild(log_text)

	// Wires
	log_show.SubscribeClicked(func() { serverLog.show() })
	log_of.SubscribeChanged(func(_ inputs.ComboChangeEvent) { serverLog.show() })
	log_lines.SubscribeChanged(func(_ inputs.ComboChangeEvent) { serverLog.show() })
	log_contains.SubscribeSubmitted(func() { serverLog.show() })
}

func (serverLog *ServerLog) show() {}

// ServerLogBindings is the data half. The card is not there until the log could be read, so it is
// not for who may not.
const ServerLogBindings = `{
  "Title": "Logs",
  "Lists": [
    {"Target": "log-of", "Handler": "omni.logs.sources", "SelectFirst": true},
    {
      "Target": "log-found",
      "Handler": "omni.logs.read",
      "Args": [
        {"Name": "of", "Widget": "log-of", "Output": "value"},
        {"Name": "contains", "Widget": "log-contains", "Output": "value"},
        {"Name": "lines", "Widget": "log-lines", "Output": "value"}
      ]
    }
  ],
  "Records": [
    {
      "Target": "log",
      "List": "log-found",
      "Fields": [
        {"Target": "log", "Column": "read", "Property": "Visible"},
        {"Target": "log-show", "Column": "asking", "Property": "Loading"},
        {"Target": "log-error", "Column": "error"},
        {"Target": "log-error", "Column": "error", "Property": "Visible"},
        {"Target": "log-none", "Column": "none", "Property": "Visible"},
        {"Target": "log-found", "Column": "some", "Property": "Visible"},
        {"Target": "log-text", "Column": "text", "Property": "Text"}
      ]
    }
  ],
  "Wires": [
    {"SenderID": "log-show", "Signal": "Clicked", "Command": "refresh", "Args": [{"Value": "log-found"}]},
    {"SenderID": "log-of", "Signal": "Changed", "Command": "refresh", "Args": [{"Value": "log-found"}]},
    {"SenderID": "log-lines", "Signal": "Changed", "Command": "refresh", "Args": [{"Value": "log-found"}]},
    {"SenderID": "log-contains", "Signal": "Submitted", "Command": "refresh", "Args": [{"Value": "log-found"}]}
  ]
}`
