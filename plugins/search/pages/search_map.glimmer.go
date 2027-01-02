//go:build ignore

// Package views holds the search plugin's served glimmer files (pages/ — whole screens).
// See cards/search.glimmer.go for the format.
package views

import (
	"github.com/ricochet2200/glimmer/catalog"
	"github.com/ricochet2200/glimmer/charts"
	"github.com/ricochet2200/glimmer/core"
	"github.com/ricochet2200/glimmer/editors"
	"github.com/ricochet2200/glimmer/inputs"
	"github.com/ricochet2200/glimmer/layout"
	"github.com/ricochet2200/glimmer/render"
	"github.com/ricochet2200/glimmer/theme"
)

// SearchMap shows the passages of the index as points, those that mean the same close
// together, for whoever looks after the index: what is written about, what is written twice
// and what is missing. A text of one's own can be put on it, and what is selected is listed
// beside it.
type SearchMap struct{}

// Build lays out this widget's initial child tree. Garnish reads and
// rewrites this method in place — anything else in the file (the struct
// definition, helpers, comments, imports you've added) is preserved.
func (searchMap *SearchMap) Build() {
	searchMap.SetLayout(layout.NewVerticalLayout(0))
	searchMap.SetStretch(1, 1)
	map_head := inputs.NewContainer("map-head")
	catalog.ApplyVariant(map_head, "Container", "Plain")
	map_head.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	map_head.SetLayoutCrossAlign(core.AlignCenter)
	map_head.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitSm), Top: theme.Active().Tokens.Space(theme.InsetUnitSm), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitSm)}})
	map_head.SetStretch(1, 0)
	map_lead := inputs.NewContainer("map-lead")
	catalog.ApplyVariant(map_lead, "Container", "Plain")
	map_lead.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	map_lead.SetLayoutCrossAlign(core.AlignCenter)
	map_lead.SetStretch(1, 0)
	map_back := inputs.NewButton("map-back", "")
	catalog.ApplyVariant(map_back, "Button", "Icon")
	map_back.SetIconName("arrow_back")
	map_back.SetTooltip("Back")
	map_lead.AddChild(map_back)
	map_words := inputs.NewContainer("map-words")
	catalog.ApplyVariant(map_words, "Container", "Plain")
	map_words.SetLayout(layout.NewVerticalLayout(0))
	map_words.SetStretch(1, 0)
	map_title := inputs.NewLabel("map-title", "Search map")
	map_title.Typography = theme.UITextStyleHeadline
	map_words.AddChild(map_title)
	map_about := inputs.NewLabel("map-about", "")
	map_about.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	map_about.Typography = theme.UITextStyleCaption
	map_about.Wrap = true
	map_words.AddChild(map_about)
	map_lead.AddChild(map_words)
	map_head.AddChild(map_lead)
	map_choice := inputs.NewContainer("map-choice")
	catalog.ApplyVariant(map_choice, "Container", "Plain")
	map_choice.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	map_choice.SetLayoutCrossAlign(core.AlignCenter)
	map_scope := inputs.NewContainer("map-scope")
	catalog.ApplyVariant(map_scope, "Container", "Plain")
	map_scope.SetLayout(layout.NewVerticalLayout(0))
	map_choice.AddChild(map_scope)
	map_rebuild := inputs.NewButton("map-rebuild", "Rebuild")
	catalog.ApplyVariant(map_rebuild, "Button", "Outlined")
	map_rebuild.SetTooltip("Build the map again from the index as it is now")
	map_rebuild.SetVisible(false)
	map_choice.AddChild(map_rebuild)
	map_head.AddChild(map_choice)
	searchMap.AddChild(map_head)
	map_progress := inputs.NewProgressBar("map-progress")
	map_progress.SetVisible(false)
	map_progress.SetStretch(1, 0)
	searchMap.AddChild(map_progress)
	map_rule := inputs.NewSeparator("map-rule")
	searchMap.AddChild(map_rule)
	map_state := inputs.NewEmptyState("map-state")
	map_state.SetStretch(1, 1)
	map_state.SetIcon("hourglass_empty")
	map_state.SetTitle("Loading the map…")
	searchMap.AddChild(map_state)
	map_failed := inputs.NewEmptyState("map-failed")
	map_failed.SetIcon("error")
	map_failed.SetTitle("The map could not be read")
	map_failed.ActionText = "Try again"
	map_failed.SetVisible(false)
	map_failed.SetStretch(1, 1)
	searchMap.AddChild(map_failed)
	map_tools := inputs.NewContainer("map-tools")
	catalog.ApplyVariant(map_tools, "Container", "Plain")
	map_tools.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitTight)))
	map_tools.SetLayoutCrossAlign(core.AlignCenter)
	map_tools.SetVisible(false)
	map_tools.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(theme.InsetUnitMd), Right: theme.Active().Tokens.Space(theme.InsetUnitSm), Bottom: theme.Active().Tokens.Space(theme.InsetUnitSm)}})
	map_tools.SetStretch(1, 0)
	map_ask := inputs.NewContainer("map-ask")
	catalog.ApplyVariant(map_ask, "Container", "Plain")
	map_ask.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitTight)))
	map_ask.SetLayoutCrossAlign(core.AlignCenter)
	map_ask.SetStretch(1, 0)
	map_query := inputs.NewTextInput("map-query")
	map_query.SetLabel("Where does this text belong?")
	map_query.SetStretch(1, 0)
	map_ask.AddChild(map_query)
	map_find := inputs.NewButton("map-find", "Show")
	catalog.ApplyVariant(map_find, "Button", "Filled")
	map_ask.AddChild(map_find)
	map_forget := inputs.NewButton("map-forget", "")
	catalog.ApplyVariant(map_forget, "Button", "Icon")
	map_forget.SetIconName("close")
	map_forget.SetTooltip("Take the text off the map")
	map_ask.AddChild(map_forget)
	map_tools.AddChild(map_ask)
	map_view := inputs.NewContainer("map-view")
	catalog.ApplyVariant(map_view, "Container", "Plain")
	map_view.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitTight)))
	map_view.SetLayoutCrossAlign(core.AlignCenter)
	map_box := inputs.NewButton("map-box", "")
	catalog.ApplyVariant(map_box, "Button", "Icon")
	map_box.SetIconName("select_all")
	map_box.SetTooltip("Select by dragging a box")
	map_view.AddChild(map_box)
	map_turn := inputs.NewButton("map-turn", "")
	catalog.ApplyVariant(map_turn, "Button", "Icon")
	map_turn.SetIconName("3d_rotation")
	map_turn.SetTooltip("Turn the map by dragging")
	map_turn.SetVisible(false)
	map_view.AddChild(map_turn)
	map_reset := inputs.NewButton("map-reset", "")
	catalog.ApplyVariant(map_reset, "Button", "Icon")
	map_reset.SetIconName("fit_screen")
	map_reset.SetTooltip("Show the whole map")
	map_view.AddChild(map_reset)
	map_tools.AddChild(map_view)
	searchMap.AddChild(map_tools)
	map_body := inputs.NewContainer("map-body")
	catalog.ApplyVariant(map_body, "Container", "Plain")
	map_body.SetLayout(layout.NewHorizontalLayout(0))
	map_body.SetVisible(false)
	map_body.SetStretch(1, 1)
	map_chart := charts.NewScatter3D("map-chart")
	catalog.ApplyVariant(map_chart, "Scatter3D", "Cloud")
	map_chart.X = "x"
	map_chart.Y = "y"
	map_chart.Z = "z"
	map_chart.ColorBy = "group"
	map_chart.LabelBy = "title"
	map_chart.DetailBy = "text"
	map_chart.EqualScale = true
	map_chart.SetStretch(1, 1)
	map_body.AddChild(map_chart)
	map_side := inputs.NewContainer("map-side")
	catalog.ApplyVariant(map_side, "Container", "Plain")
	map_side.SetLayout(layout.NewVerticalLayout(0))
	map_side.SetVisible(false)
	map_side.SetStretch(0, 1)
	map_side.SetFixedSize(theme.Active().Tokens.Space(90), 0)
	map_side_head := inputs.NewContainer("map-side-head")
	catalog.ApplyVariant(map_side_head, "Container", "Plain")
	map_side_head.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	map_side_head.SetLayoutCrossAlign(core.AlignCenter)
	map_side_head.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitMd), Top: theme.Active().Tokens.Space(theme.InsetUnitSm), Right: theme.Active().Tokens.Space(theme.InsetUnitSm), Bottom: theme.Active().Tokens.Space(theme.InsetUnitSm)}})
	map_side_head.SetStretch(1, 0)
	map_count := inputs.NewLabel("map-count", "0")
	map_count.Typography = theme.UITextStyleSubtitle
	map_side_head.AddChild(map_count)
	map_selected := inputs.NewLabel("map-selected", "selected")
	map_selected.Typography = theme.UITextStyleSubtitle
	map_selected.SetStretch(1, 0)
	map_side_head.AddChild(map_selected)
	map_clear := inputs.NewButton("map-clear", "Clear all")
	catalog.ApplyVariant(map_clear, "Button", "Text")
	map_side_head.AddChild(map_clear)
	map_side.AddChild(map_side_head)
	map_rest := inputs.NewLabel("map-rest", "The first 50 are listed.")
	map_rest.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	map_rest.Typography = theme.UITextStyleCaption
	map_rest.SetVisible(false)
	map_rest.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitMd), Bottom: theme.Active().Tokens.Space(theme.InsetUnitSm)}})
	map_side.AddChild(map_rest)
	map_scroll := inputs.NewContainer("map-scroll")
	catalog.ApplyVariant(map_scroll, "Container", "Plain")
	map_scroll.SetLayout(layout.NewVerticalLayout(0))
	map_scroll.OverflowY = inputs.OverflowAuto
	map_scroll.SetStretch(1, 1)
	map_list := inputs.NewContainer("map-list")
	catalog.ApplyVariant(map_list, "Container", "Plain")
	map_list.SetLayout(layout.NewVerticalLayout(0))
	map_list.SetStretch(1, 0)
	map_row := inputs.NewContainer("map-passage")
	catalog.ApplyVariant(map_row, "Container", "Plain")
	map_row.SetLayout(layout.NewVerticalLayout(0))
	map_row.SetStretch(1, 0)
	map_passage_rule := inputs.NewSeparator("map-passage-rule")
	map_row.AddChild(map_passage_rule)
	map_passage := inputs.NewContainer("map-passage-body")
	catalog.ApplyVariant(map_passage, "Container", "Plain")
	map_passage.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitTight)))
	map_passage.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitMd), Top: theme.Active().Tokens.Space(theme.InsetUnitSm), Right: theme.Active().Tokens.Space(theme.InsetUnitSm), Bottom: theme.Active().Tokens.Space(theme.InsetUnitSm)}})
	map_passage.SetStretch(1, 0)
	map_passage_head := inputs.NewContainer("map-passage-head")
	catalog.ApplyVariant(map_passage_head, "Container", "Plain")
	map_passage_head.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitTight)))
	map_passage_head.SetLayoutCrossAlign(core.AlignCenter)
	map_passage_head.SetStretch(1, 0)
	map_passage_title := inputs.NewLabel("map-passage-title", "")
	map_passage_title.Typography = theme.UITextStyleSubtitle
	map_passage_title.Wrap = true
	map_passage_title.SetStretch(1, 0)
	map_passage_head.AddChild(map_passage_title)
	map_passage_remove := inputs.NewButton("map-passage-remove", "")
	catalog.ApplyVariant(map_passage_remove, "Button", "Icon")
	map_passage_remove.SetIconName("close")
	map_passage_remove.SetTooltip("Deselect")
	map_passage_head.AddChild(map_passage_remove)
	map_passage.AddChild(map_passage_head)
	map_passage_path := inputs.NewLabel("map-passage-path", "")
	map_passage_path.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	map_passage_path.Typography = theme.UITextStyleCaption
	map_passage_path.Wrap = true
	map_passage.AddChild(map_passage_path)
	map_passage_excerpt := inputs.NewLabel("map-passage-excerpt", "")
	map_passage_excerpt.Wrap = true
	map_passage.AddChild(map_passage_excerpt)
	catalog.ApplyVariant(map_passage_text, "Editor", "Markdown Document")
	map_passage_whole := inputs.NewContainer("map-passage-whole")
	catalog.ApplyVariant(map_passage_whole, "Container", "Plain")
	map_passage_whole.SetLayout(layout.NewVerticalLayout(0))
	map_passage_whole.SetVisible(false)
	map_passage_whole.SetStretch(1, 0)
	map_passage_body := inputs.NewContainer("map-passage-read")
	catalog.ApplyVariant(map_passage_body, "Container", "Plain")
	map_passage_body.SetLayout(layout.NewVerticalLayout(0))
	map_passage_body.SetStretch(1, 0)
	map_passage_wait := inputs.NewLabel("map-passage-wait", "Reading the passage…")
	map_passage_wait.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	map_passage_wait.SetVisible(false)
	map_passage_body.AddChild(map_passage_wait)
	map_passage_error := inputs.NewLabel("map-passage-error", "")
	map_passage_error.TextColor = theme.ColorValue{Token: "Error"}
	map_passage_error.SetVisible(false)
	map_passage_error.Wrap = true
	map_passage_body.AddChild(map_passage_error)
	map_passage_text := editors.NewEditor("map-passage-text", nil)
	catalog.ApplyVariant(map_passage_text, "Editor", "Markdown Document")
	map_passage_text.SetStyle(&render.Style{Padding: render.Box{Top: theme.Active().Tokens.Space(1), Bottom: theme.Active().Tokens.Space(1)}})
	map_passage_text.SetEditable(false)
	map_passage_text.SetStretch(1, 0)
	map_passage_body.AddChild(map_passage_text)
	map_passage_whole.AddChild(map_passage_body)
	map_passage.AddChild(map_passage_whole)
	map_passage_actions := inputs.NewContainer("map-passage-actions")
	catalog.ApplyVariant(map_passage_actions, "Container", "Plain")
	map_passage_actions.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitTight)))
	map_passage_actions.SetStretch(1, 0)
	map_passage_more := inputs.NewButton("map-passage-more", "Show more")
	catalog.ApplyVariant(map_passage_more, "Button", "Text")
	map_passage_actions.AddChild(map_passage_more)
	map_passage_less := inputs.NewButton("map-passage-less", "Show less")
	catalog.ApplyVariant(map_passage_less, "Button", "Text")
	map_passage_less.SetVisible(false)
	map_passage_actions.AddChild(map_passage_less)
	map_passage_open := inputs.NewButton("map-passage-open", "Open page")
	catalog.ApplyVariant(map_passage_open, "Button", "Text")
	map_passage_actions.AddChild(map_passage_open)
	map_passage.AddChild(map_passage_actions)
	map_row.AddChild(map_passage)
	map_list.AddChild(map_row)
	map_scroll.AddChild(map_list)
	map_side.AddChild(map_scroll)
	map_body.AddChild(map_side)
	searchMap.AddChild(map_body)

	// Wires
	map_back.SubscribeClicked(func() { searchMap.close() })
	map_rebuild.SubscribeClicked(func() { searchMap.build() })
	map_find.SubscribeClicked(func() { searchMap.place() })
	map_forget.SubscribeClicked(func() { searchMap.forget() })
	map_box.SubscribeClicked(func() { searchMap.box() })
	map_turn.SubscribeClicked(func() { searchMap.turn() })
	map_reset.SubscribeClicked(func() { searchMap.overview() })
	map_clear.SubscribeClicked(func() { searchMap.unselectAll() })
	map_passage_remove.SubscribeClicked(func() { searchMap.unselect() })
	map_passage_more.SubscribeClicked(func() { searchMap.more() })
	map_passage_less.SubscribeClicked(func() { searchMap.less() })
	map_passage_open.SubscribeClicked(func() { searchMap.open() })
	map_state.SubscribeActionClicked(func() { searchMap.build() })
	map_failed.SubscribeActionClicked(func() { searchMap.again() })
	map_query.SubscribeSubmitted(func() { searchMap.place() })
}

func (searchMap *SearchMap) close()       {}
func (searchMap *SearchMap) build()       {}
func (searchMap *SearchMap) place()       {}
func (searchMap *SearchMap) forget()      {}
func (searchMap *SearchMap) box()         {}
func (searchMap *SearchMap) turn()        {}
func (searchMap *SearchMap) overview()    {}
func (searchMap *SearchMap) unselectAll() {}
func (searchMap *SearchMap) unselect()    {}
func (searchMap *SearchMap) more()        {}
func (searchMap *SearchMap) less()        {}
func (searchMap *SearchMap) open()        {}
func (searchMap *SearchMap) again()       {}

// SearchMapBindings is the data half. The host says which part of the index the map is of
// with the parameters "path", a folder, and "repos", both of them all of it when they are not
// there, and may put a choice of parts into the slot "scope"; the page follows them. It has the
// commands "open" (href, the repository's base address and the path in it, and path alone) and "close".
//
// map-body says how the map is, and asks again while one is built; map-chart reads the points
// once there are others.
const SearchMapBindings = `{
  "Title": "Search map",
  "Stack": ["map-head", "map-tools", "map-body"],
  "Lists": [
    {
      "Target": "map-body",
      "Handler": "search.map.status",
      "Follow": true,
      "Args": [{"Name": "rows", "Value": true}, {"Name": "repos", "Param": "repos"}, {"Name": "path", "Param": "path"}]
    },
    {
      "Target": "map-chart",
      "Handler": "search.map.points",
      "Follow": true,
      "Needs": ["built_at"],
      "Args": [
        {"Name": "rows", "Value": true},
        {"Name": "built_at", "List": "map-body", "Column": "built_at"},
        {"Name": "repos", "Param": "repos"},
        {"Name": "path", "Param": "path"}
      ]
    },
    {"Target": "map-list", "Card": "map-passage", "Of": "map-chart", "First": 50},
    {
      "Target": "map-passage-read",
      "Handler": "search.get",
      "Lazy": true,
      "Args": [
        {"Name": "granularity", "Value": "chunk"},
        {"Name": "repo_id", "Column": "repo_id"},
        {"Name": "doc_id", "Column": "doc_id"},
        {"Name": "chunk_index", "Column": "chunk_index"}
      ]
    }
  ],
  "Slots": [{"Target": "map-scope", "Name": "scope"}],
  "Records": [
    {
      "Target": "map-head",
      "List": "map-body",
      "Fields": [
        {"Target": "map-about", "Column": "about"},
        {"Target": "map-rebuild", "Column": "offered", "Property": "Visible"},
        {"Target": "map-rebuild", "Column": "idle", "Property": "Enabled"},
        {"Target": "map-progress", "Column": "building", "Property": "Visible"},
        {"Target": "map-progress", "Column": "done", "Property": "Value"}
      ]
    },
    {
      "Target": "map-state",
      "List": "map-body",
      "Fields": [
        {"Target": "map-state", "Column": "icon", "Property": "Icon"},
        {"Target": "map-state", "Column": "title", "Property": "Title"},
        {"Target": "map-state", "Column": "hint", "Property": "Hint"},
        {"Target": "map-state", "Column": "action", "Property": "ActionText"},
        {"Target": "map-state", "Column": "none", "Property": "Visible"},
        {"Target": "map-failed", "Column": "error", "Property": "Hint"},
        {"Target": "map-failed", "Column": "error", "Property": "Visible"},
        {"Target": "map-tools", "Column": "has", "Property": "Visible"},
        {"Target": "map-body", "Column": "has", "Property": "Visible"}
      ]
    },
    {
      "Target": "map-side",
      "List": "map-chart",
      "Fields": [{"Target": "map-side", "Column": "selected", "Property": "Visible"}, {"Target": "map-count", "Column": "selected"}]
    },
    {"Target": "map-side", "List": "map-list", "Fields": [{"Target": "map-rest", "Column": "left", "Property": "Visible"}]},
    {
      "Target": "map-ask",
      "List": "place",
      "Fields": [{"Target": "map-find", "Column": "asking", "Property": "Loading"}, {"Target": "map-query", "Column": "error", "Property": "ErrorText"}]
    },
    {
      "Target": "map-passage",
      "List": "map-list",
      "Selected": true,
      "Fields": [
        {"Target": "map-passage-title", "Column": "label"},
        {"Target": "map-passage-path", "Column": "path"},
        {"Target": "map-passage-excerpt", "Column": "text"}
      ]
    },
    {
      "Target": "map-passage-read",
      "List": "map-passage-read",
      "Fields": [
        {"Target": "map-passage-wait", "Column": "asking", "Property": "Visible"},
        {"Target": "map-passage-error", "Column": "error"},
        {"Target": "map-passage-error", "Column": "error", "Property": "Visible"},
        {"Target": "map-passage-text", "Column": "content", "Property": "Source"},
        {"Target": "map-passage-text", "Column": "answered", "Property": "Visible"}
      ]
    }
  ],
  "Wires": [
    {"SenderID": "map-back", "Signal": "Clicked", "Command": "close"},
    {
      "SenderID": "map-rebuild",
      "Signal": "Clicked",
      "Command": "search.map.build",
      "Args": [{"Name": "repos", "Param": "repos"}, {"Name": "path", "Param": "path"}],
      "Then": [{"Command": "refresh", "Args": [{"Value": "map-body"}]}]
    },
    {
      "SenderID": "map-state",
      "Signal": "ActionClicked",
      "Command": "search.map.build",
      "Args": [{"Name": "repos", "Param": "repos"}, {"Name": "path", "Param": "path"}],
      "Then": [{"Command": "refresh", "Args": [{"Value": "map-body"}]}]
    },
    {"SenderID": "map-failed", "Signal": "ActionClicked", "Command": "refresh", "Args": [{"Value": "map-body"}]},
    {
      "SenderID": "map-query",
      "Signal": "Submitted",
      "Command": "search.map.place",
      "Args": [{"Name": "text", "Widget": "map-query", "Output": "value"}, {"Name": "repos", "Param": "repos"}, {"Name": "path", "Param": "path"}],
      "Answer": "place",
      "Then": [
        {
          "Command": "mark",
          "Args": [
            {"Name": "list", "Value": "map-chart"},
            {"Name": "x", "Answer": "x"},
            {"Name": "y", "Answer": "y"},
            {"Name": "z", "Answer": "z"},
            {"Name": "radius", "Answer": "radius"},
            {"Name": "label", "Answer": "label"}
          ]
        }
      ]
    },
    {
      "SenderID": "map-find",
      "Signal": "Clicked",
      "Command": "search.map.place",
      "Args": [{"Name": "text", "Widget": "map-query", "Output": "value"}, {"Name": "repos", "Param": "repos"}, {"Name": "path", "Param": "path"}],
      "Answer": "place",
      "Then": [
        {
          "Command": "mark",
          "Args": [
            {"Name": "list", "Value": "map-chart"},
            {"Name": "x", "Answer": "x"},
            {"Name": "y", "Answer": "y"},
            {"Name": "z", "Answer": "z"},
            {"Name": "radius", "Answer": "radius"},
            {"Name": "label", "Answer": "label"}
          ]
        }
      ]
    },
    {"SenderID": "map-forget", "Signal": "Clicked", "Command": "clear", "Args": [{"Value": "map-query"}]},
    {"SenderID": "map-forget", "Signal": "Clicked", "Command": "mark", "Args": [{"Name": "list", "Value": "map-chart"}]},
    {"SenderID": "map-forget", "Signal": "Clicked", "Command": "unselect", "Args": [{"Name": "list", "Value": "map-chart"}]},
    {
      "SenderID": "map-box",
      "Signal": "Clicked",
      "Command": "set",
      "Args": [{"Name": "widget", "Value": "map-chart"}, {"Name": "property", "Value": "Drag"}, {"Name": "value", "Value": "select"}]
    },
    {"SenderID": "map-box", "Signal": "Clicked", "Command": "toggle", "Args": [{"Value": "map-box"}, {"Value": "map-turn"}]},
    {
      "SenderID": "map-turn",
      "Signal": "Clicked",
      "Command": "set",
      "Args": [{"Name": "widget", "Value": "map-chart"}, {"Name": "property", "Value": "Drag"}, {"Name": "value", "Value": "rotate"}]
    },
    {"SenderID": "map-turn", "Signal": "Clicked", "Command": "toggle", "Args": [{"Value": "map-box"}, {"Value": "map-turn"}]},
    {"SenderID": "map-reset", "Signal": "Clicked", "Command": "overview", "Args": [{"Name": "list", "Value": "map-chart"}]},
    {"SenderID": "map-clear", "Signal": "Clicked", "Command": "unselect", "Args": [{"Name": "list", "Value": "map-chart"}]},
    {
      "SenderID": "map-passage-remove",
      "Signal": "Clicked",
      "Command": "unselect",
      "Args": [{"Name": "list", "Value": "map-chart"}, {"Name": "key", "FromKey": true}]
    },
    {
      "SenderID": "map-passage-more",
      "Signal": "Clicked",
      "Command": "toggle",
      "Args": [{"Value": "map-passage-more"}, {"Value": "map-passage-less"}, {"Value": "map-passage-excerpt"}, {"Value": "map-passage-whole"}]
    },
    {
      "SenderID": "map-passage-less",
      "Signal": "Clicked",
      "Command": "toggle",
      "Args": [{"Value": "map-passage-more"}, {"Value": "map-passage-less"}, {"Value": "map-passage-excerpt"}, {"Value": "map-passage-whole"}]
    },
    {
      "SenderID": "map-passage-open",
      "Signal": "Clicked",
      "Command": "open",
      "Args": [{"Name": "href", "Column": "href"}, {"Name": "path", "Column": "path"}]
    }
  ]
}`
