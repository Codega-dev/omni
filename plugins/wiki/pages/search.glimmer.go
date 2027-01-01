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

// Search looks for pages by meaning, by word and by title, one or several at once, with an
// answer above what is found where the server has a model for it. Each way to search is a
// card with the pages it found, and a page has the places in it.
type Search struct{}

// Build lays out this widget's initial child tree. Garnish reads and
// rewrites this method in place — anything else in the file (the struct
// definition, helpers, comments, imports you've added) is preserved.
func (search *Search) Build() {
	search.SetLayout(layout.NewVerticalLayout(0))
	wiki_search_served := inputs.NewContainer("wiki-search-served")
	catalog.ApplyVariant(wiki_search_served, "Container", "Plain")
	wiki_search_served.SetLayout(layout.NewVerticalLayout(0))
	wiki_search_served.SetVisible(false)
	wiki_search_served.SetStretch(1, 1)
	search.AddChild(wiki_search_served)
	wiki_search_head := inputs.NewContainer("wiki-search-head")
	catalog.ApplyVariant(wiki_search_head, "Container", "Plain")
	wiki_search_head.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_search_head.SetLayoutCrossAlign(core.AlignCenter)
	wiki_search_head.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitSm), Top: theme.Active().Tokens.Space(theme.InsetUnitMd), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitSm)}})
	wiki_search_head.SetStretch(1, 0)
	wiki_search_back := inputs.NewButton("wiki-search-back", "")
	catalog.ApplyVariant(wiki_search_back, "Button", "Icon")
	wiki_search_back.SetIconName("arrow_back")
	wiki_search_back.SetTooltip("Back to the pages")
	wiki_search_head.AddChild(wiki_search_back)
	wiki_search_query := inputs.NewTextInput("wiki-search-query")
	wiki_search_query.SetPlaceholder("Search the pages, or ask a question")
	wiki_search_query.SetLeadingIcon("search")
	wiki_search_query.SetStretch(1, 0)
	wiki_search_head.AddChild(wiki_search_query)
	wiki_search_go := inputs.NewButton("wiki-search-go", "Search")
	catalog.ApplyVariant(wiki_search_go, "Button", "Filled")
	wiki_search_head.AddChild(wiki_search_go)
	search.AddChild(wiki_search_head)
	wiki_search_how := inputs.NewContainer("wiki-search-how")
	catalog.ApplyVariant(wiki_search_how, "Container", "Plain")
	wiki_search_how.SetLayout(layout.NewWrapLayout(theme.Active().Tokens.Space(theme.GapUnitDefault), theme.Active().Tokens.Space(theme.GapUnitTight)))
	wiki_search_how.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitMd)}})
	wiki_search_how.SetStretch(1, 0)
	wiki_search_repos := inputs.NewContainer("wiki-search-repos")
	catalog.ApplyVariant(wiki_search_repos, "Container", "Plain")
	wiki_search_repos.SetVisible(false)
	wiki_search_repos.SetLayout(layout.NewVerticalLayout(0))
	wiki_search_how.AddChild(wiki_search_repos)
	wiki_search_smart := inputs.NewChip("wiki-search-smart", "By meaning")
	catalog.ApplyVariant(wiki_search_smart, "Chip", "Filter")
	wiki_search_smart.SetTooltip("Finds what you mean, in other words too")
	wiki_search_how.AddChild(wiki_search_smart)
	wiki_search_word := inputs.NewChip("wiki-search-word", "By word")
	catalog.ApplyVariant(wiki_search_word, "Chip", "Filter")
	wiki_search_word.SetTooltip("Finds exactly these words. *text* finds them inside longer words too")
	wiki_search_how.AddChild(wiki_search_word)
	wiki_search_title := inputs.NewChip("wiki-search-title", "By title")
	catalog.ApplyVariant(wiki_search_title, "Chip", "Filter")
	wiki_search_title.SetTooltip("Finds pages by a part of their title or address")
	wiki_search_how.AddChild(wiki_search_title)
	wiki_search_scope := inputs.NewComboBox("wiki-search-scope", []string{})
	wiki_search_scope.SetPlaceholder("In all pages")
	wiki_search_scope.Multiple = true
	wiki_search_scope.SortOptions = false
	wiki_search_scope.SetVisible(false)
	wiki_search_how.AddChild(wiki_search_scope)
	wiki_search_list := inputs.NewButton("wiki-search-list", "Answer a list…")
	catalog.ApplyVariant(wiki_search_list, "Button", "Text")
	wiki_search_list.SetIconName("checklist")
	wiki_search_list.SetTooltip("Have many questions answered at once, from a file or typed")
	wiki_search_list.SetVisible(false)
	wiki_search_how.AddChild(wiki_search_list)
	search.AddChild(wiki_search_how)
	wiki_search_rule := inputs.NewSeparator("wiki-search-rule")
	search.AddChild(wiki_search_rule)
	wiki_search_state := inputs.NewEmptyState("wiki-search-state")
	wiki_search_state.SetIcon("search")
	wiki_search_state.SetTitle("Search the pages")
	wiki_search_state.SetStretch(1, 1)
	search.AddChild(wiki_search_state)
	wiki_search_scroll := inputs.NewContainer("wiki-search-scroll")
	catalog.ApplyVariant(wiki_search_scroll, "Container", "Plain")
	wiki_search_scroll.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitLoose)))
	wiki_search_scroll.OverflowY = inputs.OverflowAuto
	wiki_search_scroll.SetVisible(false)
	wiki_search_scroll.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitLg)}})
	wiki_search_scroll.SetStretch(1, 1)
	wiki_search_writer := inputs.NewContainer("wiki-search-writer")
	catalog.ApplyVariant(wiki_search_writer, "Container", "Plain")
	wiki_search_writer.SetLayout(layout.NewVerticalLayout(0))
	wiki_search_writer.SetStretch(1, 0)
	wiki_search_writer.SetVisible(false)
	wiki_search_answer := inputs.NewContainer("wiki-search-answer")
	catalog.ApplyVariant(wiki_search_answer, "Container", "Plain")
	wiki_search_answer.Fill = theme.ColorValue{Token: "SurfaceDim"}
	wiki_search_answer.BorderColor = theme.ColorValue{Token: "OutlineVariant"}
	wiki_search_answer.BorderWidth = theme.DimValue{Literal: 1}
	wiki_search_answer.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitTight)))
	wiki_search_answer.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitLg)}})
	wiki_search_answer.SetStretch(1, 0)
	wiki_search_answer_title := inputs.NewLabel("wiki-search-answer-title", "")
	wiki_search_answer_title.Typography = theme.UITextStyleSubtitle
	wiki_search_answer.AddChild(wiki_search_answer_title)
	wiki_search_answer_writing := inputs.NewLabel("wiki-search-answer-writing", "Writing an answer…")
	wiki_search_answer_writing.SetVisible(false)
	wiki_search_answer_writing.Typography = theme.UITextStyleSubtitle
	wiki_search_answer.AddChild(wiki_search_answer_writing)
	wiki_search_answer_error := inputs.NewLabel("wiki-search-answer-error", "")
	wiki_search_answer_error.TextColor = theme.ColorValue{Token: "Error"}
	wiki_search_answer_error.SetVisible(false)
	wiki_search_answer_error.Wrap = true
	wiki_search_answer.AddChild(wiki_search_answer_error)
	wiki_search_answer_wait := inputs.NewProgressBar("wiki-search-answer-wait")
	wiki_search_answer_wait.Indeterminate = true
	wiki_search_answer_wait.SetStretch(1, 0)
	wiki_search_answer.AddChild(wiki_search_answer_wait)
	wiki_search_answer_text := inputs.NewLabel("wiki-search-answer-text", "")
	wiki_search_answer_text.Wrap = true
	wiki_search_answer_text.SetSelectable(true)
	wiki_search_answer.AddChild(wiki_search_answer_text)
	wiki_search_answer_note := inputs.NewLabel("wiki-search-answer-note", "")
	wiki_search_answer_note.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	wiki_search_answer_note.Typography = theme.UITextStyleCaption
	wiki_search_answer_note.Wrap = true
	wiki_search_answer.AddChild(wiki_search_answer_note)
	wiki_search_answer_sources := inputs.NewContainer("wiki-search-answer-sources")
	catalog.ApplyVariant(wiki_search_answer_sources, "Container", "Plain")
	wiki_search_answer_sources.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitTight)))
	wiki_search_answer_sources.SetStretch(1, 0)
	wiki_source := inputs.NewContainer("wiki-source")
	catalog.ApplyVariant(wiki_source, "Container", "Plain")
	wiki_source.SetLayout(layout.NewVerticalLayout(0))
	wiki_source.SetLayoutCrossAlign(core.AlignStart)
	wiki_source.SetStretch(1, 0)
	wiki_source_title := inputs.NewLink("wiki-source-title", "")
	wiki_source_title.Truncate = inputs.TruncateEllipsis
	wiki_source.AddChild(wiki_source_title)
	wiki_search_answer_sources.AddChild(wiki_source)
	wiki_search_answer.AddChild(wiki_search_answer_sources)
	wiki_search_writer.AddChild(wiki_search_answer)
	wiki_search_scroll.AddChild(wiki_search_writer)
	wiki_search_ways := inputs.NewContainer("wiki-search-ways")
	catalog.ApplyVariant(wiki_search_ways, "Container", "Plain")
	wiki_search_ways.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitLoose)))
	wiki_search_ways.SetStretch(1, 0)
	wiki_found := inputs.NewContainer("wiki-found")
	catalog.ApplyVariant(wiki_found, "Container", "Plain")
	wiki_found.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_found.SetStretch(1, 0)
	wiki_found_title := inputs.NewLabel("wiki-found-title", "")
	wiki_found_title.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	wiki_found_title.Typography = theme.UITextStyleLabel
	wiki_found_title.Wrap = true
	wiki_found.AddChild(wiki_found_title)
	wiki_found_wait := inputs.NewLabel("wiki-found-wait", "")
	wiki_found_wait.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	wiki_found_wait.Typography = theme.UITextStyleLabel
	wiki_found_wait.SetVisible(false)
	wiki_found.AddChild(wiki_found_wait)
	wiki_found_error := inputs.NewLabel("wiki-found-error", "")
	wiki_found_error.TextColor = theme.ColorValue{Token: "Error"}
	wiki_found_error.Typography = theme.UITextStyleLabel
	wiki_found_error.SetVisible(false)
	wiki_found_error.Wrap = true
	wiki_found.AddChild(wiki_found_error)
	wiki_found_list := inputs.NewContainer("wiki-found-list")
	catalog.ApplyVariant(wiki_found_list, "Container", "Plain")
	wiki_found_list.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitLoose)))
	wiki_found_list.SetStretch(1, 0)
	wiki_hit := inputs.NewContainer("wiki-hit")
	catalog.ApplyVariant(wiki_hit, "Container", "Plain")
	wiki_hit.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitTight)))
	wiki_hit.SetLayoutCrossAlign(core.AlignStart)
	wiki_hit.SetStretch(1, 0)
	wiki_hit_title := inputs.NewLink("wiki-hit-title", "")
	wiki_hit_title.Typography = theme.UITextStyleSubtitle
	wiki_hit_title.Wrap = true
	wiki_hit.AddChild(wiki_hit_title)
	wiki_hit_where := inputs.NewLabel("wiki-hit-where", "")
	wiki_hit_where.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	wiki_hit_where.Typography = theme.UITextStyleCaption
	wiki_hit_where.Truncate = inputs.TruncateEllipsis
	wiki_hit.AddChild(wiki_hit_where)
	wiki_hit_places := inputs.NewContainer("wiki-hit-places")
	catalog.ApplyVariant(wiki_hit_places, "Container", "Plain")
	wiki_hit_places.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_hit_places.SetStretch(1, 0)
	wiki_place := inputs.NewContainer("wiki-place")
	catalog.ApplyVariant(wiki_place, "Container", "Plain")
	wiki_place.SetLayout(layout.NewVerticalLayout(0))
	wiki_place.SetLayoutCrossAlign(core.AlignStart)
	wiki_place.SetStretch(1, 0)
	wiki_place_title := inputs.NewLink("wiki-place-title", "")
	wiki_place_title.Truncate = inputs.TruncateEllipsis
	wiki_place.AddChild(wiki_place_title)
	wiki_place_text := inputs.NewLabel("wiki-place-text", "")
	wiki_place_text.Wrap = true
	wiki_place.AddChild(wiki_place_text)
	wiki_hit_places.AddChild(wiki_place)
	wiki_hit.AddChild(wiki_hit_places)
	wiki_hit_more := inputs.NewButton("wiki-hit-more", "Show all places in this page")
	catalog.ApplyVariant(wiki_hit_more, "Button", "Text")
	wiki_hit_more.SetVisible(false)
	wiki_hit.AddChild(wiki_hit_more)
	wiki_found_list.AddChild(wiki_hit)
	wiki_found.AddChild(wiki_found_list)
	wiki_found_more := inputs.NewButton("wiki-found-more", "Show more")
	catalog.ApplyVariant(wiki_found_more, "Button", "Text")
	wiki_found_more.SetVisible(false)
	wiki_found.AddChild(wiki_found_more)
	wiki_search_ways.AddChild(wiki_found)
	wiki_search_scroll.AddChild(wiki_search_ways)
	wiki_search_report := inputs.NewButton("wiki-search-report", "Report these results…")
	catalog.ApplyVariant(wiki_search_report, "Button", "Text")
	wiki_search_report.SetIconName("flag")
	wiki_search_report.SetVisible(false)
	wiki_search_scroll.AddChild(wiki_search_report)
	wiki_search_say := inputs.NewContainer("wiki-search-say")
	catalog.ApplyVariant(wiki_search_say, "Container", "Plain")
	wiki_search_say.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_search_say.SetLayoutCrossAlign(core.AlignCenter)
	wiki_search_say.SetVisible(false)
	wiki_search_say.SetStretch(1, 0)
	wiki_search_comment := inputs.NewTextInput("wiki-search-comment")
	wiki_search_comment.SetLabel("What is wrong with these results?")
	wiki_search_comment.SetStretch(1, 0)
	wiki_search_say.AddChild(wiki_search_comment)
	wiki_search_send := inputs.NewButton("wiki-search-send", "Send")
	catalog.ApplyVariant(wiki_search_send, "Button", "Outlined")
	wiki_search_say.AddChild(wiki_search_send)
	wiki_search_scroll.AddChild(wiki_search_say)
	search.AddChild(wiki_search_scroll)

	// Wires
	wiki_search_back.SubscribeClicked(func() { search.back() })
	wiki_search_query.SubscribeSubmitted(func() { search.submit() })
	wiki_search_go.SubscribeClicked(func() { search.submit() })
	wiki_search_smart.SubscribeClicked(func() { search.choose() })
	wiki_search_word.SubscribeClicked(func() { search.choose() })
	wiki_search_title.SubscribeClicked(func() { search.choose() })
	wiki_search_scope.SubscribeMultiChanged(func(v []string) { search.within(v) })
	wiki_search_list.SubscribeClicked(func() { search.answerList() })
	wiki_search_report.SubscribeClicked(func() { search.report() })
	wiki_search_comment.SubscribeSubmitted(func() { search.send() })
	wiki_search_send.SubscribeClicked(func() { search.send() })
	wiki_source_title.SubscribeClicked(func() { search.open() })
	wiki_hit_title.SubscribeClicked(func() { search.open() })
	wiki_place_title.SubscribeClicked(func() { search.open() })
	wiki_hit_more.SubscribeClicked(func() { search.more() })
	wiki_found_more.SubscribeClicked(func() { search.more() })
}

func (search *Search) back()             {}
func (search *Search) submit()           {}
func (search *Search) choose()           {}
func (search *Search) within(_ []string) {}
func (search *Search) answerList()       {}
func (search *Search) report()           {}
func (search *Search) send()             {}
func (search *Search) open()             {}
func (search *Search) more()             {}

// SearchBindings is the data half. The host has the search that an address asks for, as a
// row with query, smart, word, title and in, and hears of each search that a person makes
// (searched), for the address and for next time. wiki.search.query makes a card for each
// way that is on, and the hits in it; the card with the answer is one of a list that is
// empty where no model writes. answers opens the host's list of questions. In a wiki of
// several repositories the host can put the choice of the one to search in the slot
// repositories, and says with repositories in its row that it does: without it the slot
// takes no room.
const SearchBindings = `{
  "Title": "Search",
  "Lists": [
    {"Target": "wiki-search-scope", "Handler": "wiki.search.options", "Args": [{"Name": "rows", "Value": true}, {"Name": "lang", "Param": "lang"}]},
    {
      "Target": "wiki-search-writer",
      "Card": "wiki-search-answer",
      "Handler": "wiki.search.query",
      "Needs": ["query", "smart"],
      "Args": [
        {"Name": "rows", "Value": "writer"},
        {"Name": "query", "Widget": "wiki-search-query", "Output": "value"},
        {"Name": "smart", "Widget": "wiki-search-smart", "Output": "Checked"}
      ]
    },
    {
      "Target": "wiki-search-answer-sources",
      "Card": "wiki-source",
      "Handler": "wiki.search.answer",
      "Args": [
        {"Name": "rows", "Value": true},
        {"Name": "question", "Widget": "wiki-search-query", "Output": "value"},
        {"Name": "in", "Widget": "wiki-search-scope", "Output": "Values"},
        {"Name": "lang", "Param": "lang"}
      ]
    },
    {
      "Target": "wiki-search-ways",
      "Card": "wiki-found",
      "Handler": "wiki.search.query",
      "Args": [
        {"Name": "rows", "Value": "ways"},
        {"Name": "query", "Widget": "wiki-search-query", "Output": "value"},
        {"Name": "smart", "Widget": "wiki-search-smart", "Output": "Checked"},
        {"Name": "word", "Widget": "wiki-search-word", "Output": "Checked"},
        {"Name": "title", "Widget": "wiki-search-title", "Output": "Checked"}
      ]
    },
    {
      "Target": "wiki-found-list",
      "Card": "wiki-hit",
      "Handler": "wiki.search.query",
      "First": 5,
      "More": 20,
      "Args": [
        {"Name": "rows", "Value": "hits"},
        {"Name": "mode", "FromKey": true},
        {"Name": "query", "Widget": "wiki-search-query", "Output": "value"},
        {"Name": "in", "Widget": "wiki-search-scope", "Output": "Values"},
        {"Name": "lang", "Param": "lang"}
      ]
    },
    {"Target": "wiki-hit-places", "Card": "wiki-place", "Column": "places", "First": 3, "More": 1000}
  ],
  "Slots": [{"Target": "wiki-search-repos", "Name": "repositories"}],
  "Records": [
    {
      "Target": "search-root",
      "Fields": [
        {"Target": "wiki-search-query", "Column": "query", "Property": "Text"},
        {"Target": "wiki-search-smart", "Column": "smart", "Property": "Checked"},
        {"Target": "wiki-search-word", "Column": "word", "Property": "Checked"},
        {"Target": "wiki-search-title", "Column": "title", "Property": "Checked"},
        {"Target": "wiki-search-scope", "Column": "in", "Property": "Values"},
        {"Target": "wiki-search-repos", "Column": "repositories", "Property": "Visible"}
      ]
    },
    {
      "Target": "wiki-search-how",
      "List": "wiki-search-scope",
      "Fields": [
        {"Target": "wiki-search-scope", "Column": "guided", "Property": "Visible"},
        {"Target": "wiki-search-smart", "Column": "smart", "Property": "Visible"},
        {"Target": "wiki-search-list", "Column": "list", "Property": "Visible"}
      ]
    },
    {
      "Target": "search-root",
      "List": "wiki-search-scope",
      "Fields": [{"Target": "wiki-search-report", "Column": "report", "Property": "Visible"}]
    },
    {
      "Target": "search-root",
      "List": "wiki-search-ways",
      "Fields": [
        {"Target": "wiki-search-state", "Column": "title", "Property": "Title"},
        {"Target": "wiki-search-state", "Column": "hint", "Property": "Hint"},
        {"Target": "wiki-search-state", "Column": "none", "Property": "Visible"},
        {"Target": "wiki-search-scroll", "Column": "searched", "Property": "Visible"}
      ]
    },
    {
      "Target": "wiki-search-writer",
      "List": "wiki-search-writer",
      "Fields": [{"Target": "wiki-search-writer", "Column": "searched", "Property": "Visible"}]
    },
    {
      "Target": "wiki-search-answer",
      "List": "wiki-search-answer-sources",
      "Fields": [
        {"Target": "wiki-search-answer-title", "Column": "title"},
        {"Target": "wiki-search-answer-title", "Column": "answered", "Property": "Visible"},
        {"Target": "wiki-search-answer-writing", "Column": "asking", "Property": "Visible"},
        {"Target": "wiki-search-answer-wait", "Column": "asking", "Property": "Visible"},
        {"Target": "wiki-search-answer-error", "Column": "error"},
        {"Target": "wiki-search-answer-error", "Column": "error", "Property": "Visible"},
        {"Target": "wiki-search-answer-text", "Column": "text"},
        {"Target": "wiki-search-answer-text", "Column": "answered", "Property": "Visible"},
        {"Target": "wiki-search-answer-text", "Column": "text", "Property": "Visible"},
        {"Target": "wiki-search-answer-note", "Column": "note"},
        {"Target": "wiki-search-answer-note", "Column": "answered", "Property": "Visible"},
        {"Target": "wiki-search-answer-note", "Column": "note", "Property": "Visible"},
        {"Target": "wiki-search-answer-sources", "Column": "answered", "Property": "Visible"},
        {"Target": "wiki-search-answer-sources", "Column": "sourced", "Property": "Visible"}
      ]
    },
    {
      "Target": "wiki-source",
      "List": "wiki-search-answer-sources",
      "Selected": true,
      "Fields": [{"Target": "wiki-source-title", "Column": "label", "Property": "Text"}]
    },
    {"Target": "wiki-found", "List": "wiki-search-ways", "Selected": true, "Fields": [{"Target": "wiki-found-wait", "Column": "waiting"}]},
    {
      "Target": "wiki-found",
      "List": "wiki-found-list",
      "Fields": [
        {"Target": "wiki-found-title", "Column": "title"},
        {"Target": "wiki-found-title", "Column": "answered", "Property": "Visible"},
        {"Target": "wiki-found-wait", "Column": "asking", "Property": "Visible"},
        {"Target": "wiki-found-error", "Column": "error"},
        {"Target": "wiki-found-error", "Column": "error", "Property": "Visible"},
        {"Target": "wiki-found-more", "Column": "left", "Property": "Visible"}
      ]
    },
    {
      "Target": "wiki-hit",
      "List": "wiki-found-list",
      "Selected": true,
      "Fields": [{"Target": "wiki-hit-title", "Column": "title", "Property": "Text"}, {"Target": "wiki-hit-where", "Column": "where"}]
    },
    {"Target": "wiki-hit", "List": "wiki-hit-places", "Fields": [{"Target": "wiki-hit-more", "Column": "left", "Property": "Visible"}]},
    {
      "Target": "wiki-place",
      "List": "wiki-hit-places",
      "Selected": true,
      "Fields": [
        {"Target": "wiki-place-title", "Column": "label", "Property": "Text"},
        {"Target": "wiki-place-title", "Column": "titled", "Property": "Visible"},
        {"Target": "wiki-place-text", "Column": "text"},
        {"Target": "wiki-place-text", "Column": "quoted", "Property": "Visible"}
      ]
    }
  ],
  "Wires": [
    {"SenderID": "wiki-search-back", "Signal": "Clicked", "Command": "close"},
    {
      "SenderID": "wiki-search-query",
      "Signal": "Submitted",
      "Command": "refresh",
      "Args": [{"Value": "wiki-search-writer"}, {"Value": "wiki-search-ways"}]
    },
    {
      "SenderID": "wiki-search-query",
      "Signal": "Submitted",
      "Command": "searched",
      "Args": [
        {"Name": "query", "Widget": "wiki-search-query", "Output": "value"},
        {"Name": "smart", "Widget": "wiki-search-smart", "Output": "Checked"},
        {"Name": "word", "Widget": "wiki-search-word", "Output": "Checked"},
        {"Name": "title", "Widget": "wiki-search-title", "Output": "Checked"},
        {"Name": "in", "Widget": "wiki-search-scope", "Output": "Values"}
      ]
    },
    {"SenderID": "wiki-search-go", "Signal": "Clicked", "Command": "refresh", "Args": [{"Value": "wiki-search-writer"}, {"Value": "wiki-search-ways"}]},
    {
      "SenderID": "wiki-search-go",
      "Signal": "Clicked",
      "Command": "searched",
      "Args": [
        {"Name": "query", "Widget": "wiki-search-query", "Output": "value"},
        {"Name": "smart", "Widget": "wiki-search-smart", "Output": "Checked"},
        {"Name": "word", "Widget": "wiki-search-word", "Output": "Checked"},
        {"Name": "title", "Widget": "wiki-search-title", "Output": "Checked"},
        {"Name": "in", "Widget": "wiki-search-scope", "Output": "Values"}
      ]
    },
    {
      "SenderID": "wiki-search-scope",
      "Signal": "Changed",
      "Command": "refresh",
      "Args": [{"Value": "wiki-search-writer"}, {"Value": "wiki-search-ways"}]
    },
    {
      "SenderID": "wiki-search-scope",
      "Signal": "Changed",
      "Command": "searched",
      "Args": [
        {"Name": "query", "Widget": "wiki-search-query", "Output": "value"},
        {"Name": "smart", "Widget": "wiki-search-smart", "Output": "Checked"},
        {"Name": "word", "Widget": "wiki-search-word", "Output": "Checked"},
        {"Name": "title", "Widget": "wiki-search-title", "Output": "Checked"},
        {"Name": "in", "Widget": "wiki-search-scope", "Output": "Values"}
      ]
    },
    {
      "SenderID": "wiki-search-smart",
      "Signal": "Clicked",
      "Command": "refresh",
      "Args": [{"Value": "wiki-search-writer"}, {"Value": "wiki-search-ways"}]
    },
    {
      "SenderID": "wiki-search-smart",
      "Signal": "Clicked",
      "Command": "searched",
      "Args": [
        {"Name": "query", "Widget": "wiki-search-query", "Output": "value"},
        {"Name": "smart", "Widget": "wiki-search-smart", "Output": "Checked"},
        {"Name": "word", "Widget": "wiki-search-word", "Output": "Checked"},
        {"Name": "title", "Widget": "wiki-search-title", "Output": "Checked"},
        {"Name": "in", "Widget": "wiki-search-scope", "Output": "Values"}
      ]
    },
    {"SenderID": "wiki-search-word", "Signal": "Clicked", "Command": "refresh", "Args": [{"Value": "wiki-search-ways"}]},
    {
      "SenderID": "wiki-search-word",
      "Signal": "Clicked",
      "Command": "searched",
      "Args": [
        {"Name": "query", "Widget": "wiki-search-query", "Output": "value"},
        {"Name": "smart", "Widget": "wiki-search-smart", "Output": "Checked"},
        {"Name": "word", "Widget": "wiki-search-word", "Output": "Checked"},
        {"Name": "title", "Widget": "wiki-search-title", "Output": "Checked"},
        {"Name": "in", "Widget": "wiki-search-scope", "Output": "Values"}
      ]
    },
    {"SenderID": "wiki-search-title", "Signal": "Clicked", "Command": "refresh", "Args": [{"Value": "wiki-search-ways"}]},
    {
      "SenderID": "wiki-search-title",
      "Signal": "Clicked",
      "Command": "searched",
      "Args": [
        {"Name": "query", "Widget": "wiki-search-query", "Output": "value"},
        {"Name": "smart", "Widget": "wiki-search-smart", "Output": "Checked"},
        {"Name": "word", "Widget": "wiki-search-word", "Output": "Checked"},
        {"Name": "title", "Widget": "wiki-search-title", "Output": "Checked"},
        {"Name": "in", "Widget": "wiki-search-scope", "Output": "Values"}
      ]
    },
    {"SenderID": "wiki-search-list", "Signal": "Clicked", "Command": "answers"},
    {"SenderID": "wiki-source-title", "Signal": "Clicked", "Command": "open", "Args": [{"Name": "href", "Column": "href"}]},
    {"SenderID": "wiki-hit-title", "Signal": "Clicked", "Command": "open", "Args": [{"Name": "href", "Column": "href"}]},
    {"SenderID": "wiki-place-title", "Signal": "Clicked", "Command": "open", "Args": [{"Name": "href", "Column": "href"}]},
    {"SenderID": "wiki-found-more", "Signal": "Clicked", "Command": "more", "Args": [{"Value": "wiki-found-list"}]},
    {"SenderID": "wiki-hit-more", "Signal": "Clicked", "Command": "more", "Args": [{"Value": "wiki-hit-places"}]},
    {"SenderID": "wiki-search-report", "Signal": "Clicked", "Command": "toggle", "Args": [{"Value": "wiki-search-report"}, {"Value": "wiki-search-say"}]},
    {
      "SenderID": "wiki-search-comment",
      "Signal": "Submitted",
      "Command": "wiki.search.feedback",
      "Args": [{"Name": "query", "List": "wiki-search-ways", "Column": "query"}, {"Name": "comment", "Widget": "wiki-search-comment", "Output": "value"}],
      "Then": [
        {"Command": "toggle", "Args": [{"Value": "wiki-search-report"}, {"Value": "wiki-search-say"}]},
        {"Command": "clear", "Args": [{"Value": "wiki-search-comment"}]}
      ]
    },
    {
      "SenderID": "wiki-search-send",
      "Signal": "Clicked",
      "Command": "wiki.search.feedback",
      "Args": [{"Name": "query", "List": "wiki-search-ways", "Column": "query"}, {"Name": "comment", "Widget": "wiki-search-comment", "Output": "value"}],
      "Then": [
        {"Command": "toggle", "Args": [{"Value": "wiki-search-report"}, {"Value": "wiki-search-say"}]},
        {"Command": "clear", "Args": [{"Value": "wiki-search-comment"}]}
      ]
    }
  ]
}`
