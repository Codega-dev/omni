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

// PluginList shows whoever looks after the server how its plugins do, restarts one, and changes
// its settings. It is one card, for a screen with others.
type PluginList struct{}

// Build lays out this widget's initial child tree. Garnish reads and
// rewrites this method in place — anything else in the file (the struct
// definition, helpers, comments, imports you've added) is preserved.
func (pluginList *PluginList) Build() {
	pluginList.SetLayout(layout.NewVerticalLayout(0))
	pluginList.SetStyle(&render.Style{BackgroundColorToken: "token:Theme/Surface"})
	pluginList.SetStretch(1, 0)
	plugins := inputs.NewContainer("plugins")
	catalog.ApplyVariant(plugins, "Container", "Plain")
	plugins.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	plugins.SetVisible(false)
	plugins.Fill = theme.ColorValue{Token: "SurfaceDim"}
	plugins.BorderColor = theme.ColorValue{Token: "OutlineVariant"}
	plugins.BorderWidth = theme.DimValue{Literal: 1}
	plugins.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitLg)}})
	plugins.SetStretch(1, 0)
	pluginList.AddChild(plugins)
	plugins_heading := inputs.NewLabel("plugins-heading", "Plugins")
	plugins_heading.Typography = theme.UITextStyleTitle
	plugins.AddChild(plugins_heading)
	plugins_hint := inputs.NewLabel("plugins-hint", "What the server runs, and its settings.")
	plugins_hint.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	plugins_hint.Wrap = true
	plugins.AddChild(plugins_hint)
	plugins_error := inputs.NewLabel("plugins-error", "")
	plugins_error.SetVisible(false)
	plugins_error.TextColor = theme.ColorValue{Token: "Error"}
	plugins_error.Wrap = true
	plugins.AddChild(plugins_error)
	plugins_list := inputs.NewContainer("plugins-list")
	catalog.ApplyVariant(plugins_list, "Container", "Plain")
	plugins_list.SetLayout(layout.NewVerticalLayout(0))
	plugins_list.SetVisible(false)
	plugins_list.Fill = theme.ColorValue{Token: "Surface"}
	plugins_list.BorderColor = theme.ColorValue{Token: "OutlineVariant"}
	plugins_list.BorderWidth = theme.DimValue{Literal: 1}
	plugins_list.SetStretch(1, 0)
	plugins.AddChild(plugins_list)
	plugins_list_row := inputs.NewContainer("plugins-list-row")
	catalog.ApplyVariant(plugins_list_row, "Container", "Plain")
	plugins_list_row.SetLayout(layout.NewVerticalLayout(0))
	plugins_list_row.SetStretch(1, 0)
	plugins_list.AddChild(plugins_list_row)
	plugins_list_row_rule := inputs.NewSeparator("plugins-list-row-rule")
	plugins_list_row_rule.SetVisible(false)
	plugins_list_row.AddChild(plugins_list_row_rule)
	plugins_list_row_head := inputs.NewContainer("plugins-list-row-head")
	catalog.ApplyVariant(plugins_list_row_head, "Container", "Plain")
	plugins_list_row_head.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitTight)))
	plugins_list_row_head.SetLayoutCrossAlign(core.AlignCenter)
	plugins_list_row_head.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(1), Right: theme.Active().Tokens.Space(theme.InsetUnitSm), Bottom: theme.Active().Tokens.Space(1)}})
	plugins_list_row_head.SetStretch(1, 0)
	plugins_list_row.AddChild(plugins_list_row_head)
	plugins_list_row_text := inputs.NewContainer("plugins-list-row-text")
	catalog.ApplyVariant(plugins_list_row_text, "Container", "Plain")
	plugins_list_row_text.SetLayout(layout.NewVerticalLayout(0))
	plugins_list_row_text.SetStretch(1, 0)
	plugins_list_row_head.AddChild(plugins_list_row_text)
	plugins_list_row_title := inputs.NewLabel("plugins-list-row-title", "")
	plugins_list_row_title.Typography = theme.UITextStyleSubtitle
	plugins_list_row_title.Wrap = true
	plugins_list_row_text.AddChild(plugins_list_row_title)
	plugins_list_row_state := inputs.NewChip("plugins-list-row-state", "")
	catalog.ApplyVariant(plugins_list_row_state, "Chip", "Soft")
	plugins_list_row_state.SetVisible(false)
	plugins_list_row_state.SetChipSize(inputs.ChipSizeSmall)
	plugins_list_row_head.AddChild(plugins_list_row_state)
	plugins_list_row_settings := inputs.NewButton("plugins-list-row-settings", "Settings")
	catalog.ApplyVariant(plugins_list_row_settings, "Button", "Text")
	plugins_list_row_head.AddChild(plugins_list_row_settings)
	plugins_list_row_restart := inputs.NewButton("plugins-list-row-restart", "Restart")
	catalog.ApplyVariant(plugins_list_row_restart, "Button", "Text")
	plugins_list_row_head.AddChild(plugins_list_row_restart)
	plugins_list_row_about := inputs.NewLabel("plugins-list-row-about", "")
	plugins_list_row_about.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	plugins_list_row_about.Typography = theme.UITextStyleCaption
	plugins_list_row_about.Wrap = true
	plugins_list_row_about.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitMd)}})
	plugins_list_row_about.SetStretch(1, 0)
	plugins_list_row.AddChild(plugins_list_row_about)
	plugins_list_row_more := inputs.NewLabel("plugins-list-row-more", "")
	plugins_list_row_more.SetVisible(false)
	plugins_list_row_more.Wrap = true
	plugins_list_row_more.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitLg)}})
	plugins_list_row_more.SetStretch(1, 0)
	plugins_list_row.AddChild(plugins_list_row_more)
	plugin_settings := inputs.NewContainer("plugin-settings")
	catalog.ApplyVariant(plugin_settings, "Container", "Plain")
	plugin_settings.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	plugin_settings.SetVisible(false)
	plugin_settings.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitLg)}})
	plugin_settings.SetStretch(1, 0)
	plugins_list_row.AddChild(plugin_settings)
	plugin_settings_error := inputs.NewLabel("plugin-settings-error", "")
	plugin_settings_error.SetVisible(false)
	plugin_settings_error.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	plugin_settings_error.Wrap = true
	plugin_settings.AddChild(plugin_settings_error)
	plugin_settings_wait := inputs.NewLabel("plugin-settings-wait", "Asking for the settings…")
	plugin_settings_wait.SetVisible(false)
	plugin_settings_wait.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	plugin_settings.AddChild(plugin_settings_wait)
	plugin_fields := inputs.NewContainer("plugin-fields")
	catalog.ApplyVariant(plugin_fields, "Container", "Plain")
	plugin_fields.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	plugin_fields.SetStretch(1, 0)
	plugin_settings.AddChild(plugin_fields)
	plugin_field := inputs.NewContainer("plugin-field")
	catalog.ApplyVariant(plugin_field, "Container", "Plain")
	plugin_field.SetLayout(layout.NewVerticalLayout(0))
	plugin_field.SetStretch(1, 0)
	plugin_fields.AddChild(plugin_field)
	plugin_field_line := inputs.NewContainer("plugin-field-line")
	catalog.ApplyVariant(plugin_field_line, "Container", "Plain")
	plugin_field_line.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	plugin_field_line.SetLayoutCrossAlign(core.AlignCenter)
	plugin_field_line.SetStretch(1, 0)
	plugin_field.AddChild(plugin_field_line)
	plugin_field_text := inputs.NewTextInput("plugin-field-text")
	plugin_field_text.SetLabel("")
	plugin_field_text.SetStretch(1, 0)
	plugin_field_line.AddChild(plugin_field_text)
	plugin_field_pick := inputs.NewComboBox("plugin-field-pick", []string{})
	plugin_field_pick.SetVisible(false)
	plugin_field_pick.SetStretch(1, 0)
	plugin_field_line.AddChild(plugin_field_pick)
	plugin_field_save := inputs.NewButton("plugin-field-save", "Save")
	catalog.ApplyVariant(plugin_field_save, "Button", "Outlined")
	plugin_field_line.AddChild(plugin_field_save)
	plugin_field_help := inputs.NewLabel("plugin-field-help", "")
	plugin_field_help.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	plugin_field_help.Typography = theme.UITextStyleCaption
	plugin_field_help.Wrap = true
	plugin_field.AddChild(plugin_field_help)

	// Wires
	plugins_list_row_settings.SubscribeClicked(func() { pluginList.settings() })
	plugins_list_row_restart.SubscribeClicked(func() { pluginList.restart() })
	plugin_field_save.SubscribeClicked(func() { pluginList.save() })
	plugin_field_text.SubscribeSubmitted(func() { pluginList.save() })
}

func (pluginList *PluginList) settings() {}
func (pluginList *PluginList) restart()  {}
func (pluginList *PluginList) save()     {}

// PluginListBindings is the data half. The settings of a plugin are asked for once they are
// opened, and saved one at a time: the plugin checks each and says whether it has to restart.
const PluginListBindings = `{
  "Title": "Plugins",
  "Lists": [
    {"Target": "plugins-list", "Card": "plugins-list-row", "Handler": "omni.plugins.list", "Args": [{"Name": "rows", "Value": true}]},
    {"Target": "plugin-fields", "Card": "plugin-field", "Handler": "omni.plugins.settings", "Lazy": true, "Args": [{"Name": "plugin", "FromKey": true}]},
    {"Target": "plugin-field-pick", "Column": "options"}
  ],
  "Records": [
    {
      "Target": "plugins-list-row",
      "List": "plugins-list",
      "Selected": true,
      "Fields": [
        {"Target": "plugins-list-row-title", "Column": "label"},
        {"Target": "plugins-list-row-about", "Column": "detail"},
        {"Target": "plugins-list-row-rule", "Column": "after", "Property": "Visible"},
        {"Target": "plugins-list-row-state", "Column": "state"},
        {"Target": "plugins-list-row-state", "Column": "state", "Property": "Visible"},
        {"Target": "plugins-list-row-state", "Column": "tone", "Property": "Color"},
        {"Target": "plugins-list-row-more", "Column": "more"},
        {"Target": "plugins-list-row-more", "Column": "more", "Property": "Visible"},
        {"Target": "plugins-list-row-settings", "Column": "connected", "Property": "Visible"},
        {"Target": "plugins-list-row-restart", "Column": "can_restart", "Property": "Visible"}
      ]
    },
    {
      "Target": "plugins",
      "List": "plugins-list",
      "Fields": [
        {"Target": "plugins", "Column": "listed", "Property": "Visible"},
        {"Target": "plugins-list", "Column": "listed", "Property": "Visible"},
        {"Target": "plugins-error", "Column": "error"},
        {"Target": "plugins-error", "Column": "error", "Property": "Visible"}
      ]
    },
    {
      "Target": "plugin-settings",
      "List": "plugin-fields",
      "Fields": [
        {"Target": "plugin-settings-wait", "Column": "asking", "Property": "Visible"},
        {"Target": "plugin-settings-error", "Column": "error"},
        {"Target": "plugin-settings-error", "Column": "error", "Property": "Visible"}
      ]
    },
    {
      "Target": "plugin-field",
      "List": "plugin-fields",
      "Selected": true,
      "Fields": [
        {"Target": "plugin-field-text", "Column": "label", "Property": "Label"},
        {"Target": "plugin-field-pick", "Column": "label", "Property": "Label"},
        {"Target": "plugin-field-text", "Column": "text", "Property": "Text"},
        {"Target": "plugin-field-pick", "Column": "text", "Property": "Value"},
        {"Target": "plugin-field-text", "Column": "typed", "Property": "Visible"},
        {"Target": "plugin-field-pick", "Column": "picked", "Property": "Visible"},
        {"Target": "plugin-field-text", "Column": "secret", "Property": "ReadOnly"},
        {"Target": "plugin-field-save", "Column": "open", "Property": "Visible"},
        {"Target": "plugin-field-help", "Column": "detail"},
        {"Target": "plugin-field-help", "Column": "helped", "Property": "Visible"}
      ]
    }
  ],
  "Wires": [
    {"SenderID": "plugins-list-row-settings", "Signal": "Clicked", "Command": "toggle", "Args": [{"Value": "plugin-settings"}]},
    {
      "SenderID": "plugins-list-row-restart",
      "Signal": "Clicked",
      "Command": "omni.plugins.restart",
      "Args": [{"Name": "plugin", "FromKey": true}, {"Name": "id", "Column": "id"}],
      "Confirm": {"Title": "Restart this plugin?", "Body": {"Name": "ask", "Column": "ask"}, "OK": "Restart"},
      "Then": [{"Command": "refresh", "Args": [{"Value": "plugins-list"}]}]
    },
    {
      "SenderID": "plugin-field-save",
      "Signal": "Clicked",
      "Command": "omni.plugins.set",
      "Args": [
        {"Name": "plugin", "Column": "plugin"},
        {"Name": "name", "FromKey": true},
        {"Name": "text", "Widget": "plugin-field-text", "Output": "value"},
        {"Name": "pick", "Widget": "plugin-field-pick", "Output": "value"}
      ],
      "Then": [{"Command": "refresh", "Args": [{"Value": "plugin-fields"}]}]
    },
    {
      "SenderID": "plugin-field-text",
      "Signal": "Submitted",
      "Command": "omni.plugins.set",
      "Args": [
        {"Name": "plugin", "Column": "plugin"},
        {"Name": "name", "FromKey": true},
        {"Name": "text", "Widget": "plugin-field-text", "Output": "value"},
        {"Name": "pick", "Widget": "plugin-field-pick", "Output": "value"}
      ],
      "Then": [{"Command": "refresh", "Args": [{"Value": "plugin-fields"}]}]
    }
  ]
}`
