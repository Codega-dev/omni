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

// AnswerSheet has a model answer a list of questions from the pages, a card for each: the
// question, the answer, which can be corrected, and the pages that it rests on.
type AnswerSheet struct{}

// Build lays out this widget's initial child tree. Garnish reads and
// rewrites this method in place — anything else in the file (the struct
// definition, helpers, comments, imports you've added) is preserved.
func (answerSheet *AnswerSheet) Build() {
	answerSheet.SetLayout(layout.NewVerticalLayout(0))
	answerSheet.SetStretch(1, 1)
	wiki_sheet_head := inputs.NewContainer("wiki-sheet-head")
	catalog.ApplyVariant(wiki_sheet_head, "Container", "Plain")
	wiki_sheet_head.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_sheet_head.SetLayoutCrossAlign(core.AlignCenter)
	wiki_sheet_head.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitSm), Top: theme.Active().Tokens.Space(theme.InsetUnitSm), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.GapUnitTight)}})
	wiki_sheet_head.SetStretch(1, 0)
	wiki_sheet_back := inputs.NewButton("wiki-sheet-back", "")
	catalog.ApplyVariant(wiki_sheet_back, "Button", "Icon")
	wiki_sheet_back.SetIconName("arrow_back")
	wiki_sheet_back.SetTooltip("Back to the search")
	wiki_sheet_head.AddChild(wiki_sheet_back)
	wiki_sheet_title := inputs.NewLabel("wiki-sheet-title", "Answer a list of questions")
	wiki_sheet_title.Typography = theme.UITextStyleHeadline
	wiki_sheet_title.Wrap = true
	wiki_sheet_title.SetStretch(1, 0)
	wiki_sheet_head.AddChild(wiki_sheet_title)
	answerSheet.AddChild(wiki_sheet_head)
	wiki_sheet_tools := inputs.NewContainer("wiki-sheet-tools")
	catalog.ApplyVariant(wiki_sheet_tools, "Container", "Plain")
	wiki_sheet_tools.SetLayout(layout.NewWrapLayout(theme.Active().Tokens.Space(theme.GapUnitDefault), theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_sheet_tools.SetVisible(false)
	wiki_sheet_tools.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitMd)}})
	wiki_sheet_tools.SetStretch(1, 0)
	wiki_sheet_upload := inputs.NewButton("wiki-sheet-upload", "Open a CSV…")
	catalog.ApplyVariant(wiki_sheet_upload, "Button", "Outlined")
	wiki_sheet_upload.SetIconName("upload_file")
	wiki_sheet_tools.AddChild(wiki_sheet_upload)
	wiki_sheet_download := inputs.NewButton("wiki-sheet-download", "Save as CSV")
	catalog.ApplyVariant(wiki_sheet_download, "Button", "Text")
	wiki_sheet_download.SetIconName("download")
	wiki_sheet_tools.AddChild(wiki_sheet_download)
	wiki_sheet_how := inputs.NewButton("wiki-sheet-how", "How to answer")
	catalog.ApplyVariant(wiki_sheet_how, "Button", "Text")
	wiki_sheet_how.SetIconName("tune")
	wiki_sheet_tools.AddChild(wiki_sheet_how)
	wiki_sheet_clear := inputs.NewButton("wiki-sheet-clear", "Clear")
	catalog.ApplyVariant(wiki_sheet_clear, "Button", "Text")
	wiki_sheet_clear.SetIconName("delete")
	wiki_sheet_tools.AddChild(wiki_sheet_clear)
	wiki_sheet_scope := inputs.NewComboBox("wiki-sheet-scope", []string{})
	wiki_sheet_scope.SetVisible(false)
	wiki_sheet_scope.Multiple = true
	wiki_sheet_scope.SortOptions = false
	wiki_sheet_scope.SetPlaceholder("From all pages")
	wiki_sheet_tools.AddChild(wiki_sheet_scope)
	answerSheet.AddChild(wiki_sheet_tools)
	wiki_sheet_style := inputs.NewContainer("wiki-sheet-style")
	catalog.ApplyVariant(wiki_sheet_style, "Container", "Plain")
	wiki_sheet_style.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_sheet_style.SetVisible(false)
	wiki_sheet_style.Fill = theme.ColorValue{Token: "SurfaceDim"}
	wiki_sheet_style.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitMd)}})
	wiki_sheet_style.SetStretch(1, 0)
	wiki_sheet_style_text := inputs.NewTextInput("wiki-sheet-style-text")
	wiki_sheet_style_text.Multiline = true
	wiki_sheet_style_text.MinRows = 3
	wiki_sheet_style_text.MaxRows = 8
	wiki_sheet_style_text.SetLabel("Instructions for all rows")
	wiki_sheet_style_text.SetStretch(1, 0)
	wiki_sheet_style.AddChild(wiki_sheet_style_text)
	wiki_sheet_style_rules := inputs.NewLabel("wiki-sheet-style-rules", "")
	wiki_sheet_style_rules.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	wiki_sheet_style_rules.Typography = theme.UITextStyleCaption
	wiki_sheet_style_rules.Wrap = true
	wiki_sheet_style.AddChild(wiki_sheet_style_rules)
	wiki_sheet_style_actions := inputs.NewContainer("wiki-sheet-style-actions")
	catalog.ApplyVariant(wiki_sheet_style_actions, "Container", "Plain")
	wiki_sheet_style_actions.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_sheet_style_apply := inputs.NewButton("wiki-sheet-style-apply", "Apply")
	catalog.ApplyVariant(wiki_sheet_style_apply, "Button", "Filled")
	wiki_sheet_style_actions.AddChild(wiki_sheet_style_apply)
	wiki_sheet_style_reset := inputs.NewButton("wiki-sheet-style-reset", "Back to the usual")
	catalog.ApplyVariant(wiki_sheet_style_reset, "Button", "Text")
	wiki_sheet_style_actions.AddChild(wiki_sheet_style_reset)
	wiki_sheet_style.AddChild(wiki_sheet_style_actions)
	answerSheet.AddChild(wiki_sheet_style)
	wiki_sheet_state := inputs.NewContainer("wiki-sheet-state")
	catalog.ApplyVariant(wiki_sheet_state, "Container", "Plain")
	wiki_sheet_state.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_sheet_state.SetLayoutCrossAlign(core.AlignCenter)
	wiki_sheet_state.SetVisible(false)
	wiki_sheet_state.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.GapUnitTight)}})
	wiki_sheet_state.SetStretch(1, 0)
	wiki_sheet_progress := inputs.NewLabel("wiki-sheet-progress", "")
	wiki_sheet_progress.Wrap = true
	wiki_sheet_progress.SetStretch(1, 0)
	wiki_sheet_state.AddChild(wiki_sheet_progress)
	wiki_sheet_stop := inputs.NewButton("wiki-sheet-stop", "Stop")
	catalog.ApplyVariant(wiki_sheet_stop, "Button", "Text")
	wiki_sheet_stop.SetVisible(false)
	wiki_sheet_state.AddChild(wiki_sheet_stop)
	wiki_sheet_again := inputs.NewButton("wiki-sheet-again", "Answer them again")
	catalog.ApplyVariant(wiki_sheet_again, "Button", "Text")
	wiki_sheet_again.SetVisible(false)
	wiki_sheet_state.AddChild(wiki_sheet_again)
	answerSheet.AddChild(wiki_sheet_state)
	wiki_sheet_error := inputs.NewLabel("wiki-sheet-error", "")
	wiki_sheet_error.SetVisible(false)
	wiki_sheet_error.TextColor = theme.ColorValue{Token: "Error"}
	wiki_sheet_error.Wrap = true
	answerSheet.AddChild(wiki_sheet_error)
	wiki_sheet_rule := inputs.NewSeparator("wiki-sheet-rule")
	answerSheet.AddChild(wiki_sheet_rule)
	wiki_sheet_scroll := inputs.NewContainer("wiki-sheet-scroll")
	catalog.ApplyVariant(wiki_sheet_scroll, "Container", "Plain")
	wiki_sheet_scroll.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitLoose)))
	wiki_sheet_scroll.SetVisible(false)
	wiki_sheet_scroll.OverflowY = inputs.OverflowAuto
	wiki_sheet_scroll.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitLg)}})
	wiki_sheet_scroll.SetStretch(1, 1)
	wiki_sheet_rows := inputs.NewContainer("wiki-sheet-rows")
	catalog.ApplyVariant(wiki_sheet_rows, "Container", "Plain")
	wiki_sheet_rows.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitLoose)))
	wiki_sheet_rows.SetStretch(1, 0)
	wiki_row := inputs.NewContainer("wiki-row")
	catalog.ApplyVariant(wiki_row, "Container", "Plain")
	wiki_row.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitLoose)))
	wiki_row.BorderColor = theme.ColorValue{Token: "OutlineVariant"}
	wiki_row.BorderWidth = theme.DimValue{Literal: 1}
	wiki_row.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitMd), Top: theme.Active().Tokens.Space(theme.InsetUnitMd), Right: theme.Active().Tokens.Space(theme.InsetUnitMd), Bottom: theme.Active().Tokens.Space(theme.InsetUnitMd)}})
	wiki_row.SetStretch(1, 0)
	wiki_row_asks := inputs.NewContainer("wiki-row-asks")
	catalog.ApplyVariant(wiki_row_asks, "Container", "Plain")
	wiki_row_asks.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_row_asks.SetStretch(2, 0)
	wiki_row_question := inputs.NewTextInput("wiki-row-question")
	wiki_row_question.Multiline = true
	wiki_row_question.SubmitOnEnter = true
	wiki_row_question.SetLabel("Question")
	wiki_row_question.SetStretch(1, 0)
	wiki_row_asks.AddChild(wiki_row_question)
	wiki_row_how := inputs.NewTextInput("wiki-row-how")
	wiki_row_how.Multiline = true
	wiki_row_how.SubmitOnEnter = true
	wiki_row_how.SetLabel("Instructions for this row")
	wiki_row_how.SetStretch(1, 0)
	wiki_row_asks.AddChild(wiki_row_how)
	wiki_row_tools := inputs.NewContainer("wiki-row-tools")
	catalog.ApplyVariant(wiki_row_tools, "Container", "Plain")
	wiki_row_tools.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitTight)))
	wiki_row_tools.SetLayoutCrossAlign(core.AlignCenter)
	wiki_row_tools.SetStretch(1, 0)
	wiki_row_run := inputs.NewButton("wiki-row-run", "Answer")
	catalog.ApplyVariant(wiki_row_run, "Button", "Outlined")
	wiki_row_tools.AddChild(wiki_row_run)
	wiki_row_space := inputs.NewSpacer("wiki-row-space")
	wiki_row_tools.AddChild(wiki_row_space)
	wiki_row_insert := inputs.NewButton("wiki-row-insert", "")
	catalog.ApplyVariant(wiki_row_insert, "Button", "Icon")
	wiki_row_insert.SetIconName("add")
	wiki_row_insert.SetTooltip("Add a question below")
	wiki_row_tools.AddChild(wiki_row_insert)
	wiki_row_delete := inputs.NewButton("wiki-row-delete", "")
	catalog.ApplyVariant(wiki_row_delete, "Button", "Icon")
	wiki_row_delete.SetIconName("delete")
	wiki_row_delete.SetTooltip("Remove this question")
	wiki_row_tools.AddChild(wiki_row_delete)
	wiki_row_asks.AddChild(wiki_row_tools)
	wiki_row.AddChild(wiki_row_asks)
	wiki_row_says := inputs.NewContainer("wiki-row-says")
	catalog.ApplyVariant(wiki_row_says, "Container", "Plain")
	wiki_row_says.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_row_says.SetStretch(3, 0)
	wiki_row_answer := inputs.NewTextInput("wiki-row-answer")
	wiki_row_answer.Multiline = true
	wiki_row_answer.MinRows = 3
	wiki_row_answer.SetLabel("Answer")
	wiki_row_answer.SetStretch(1, 0)
	wiki_row_says.AddChild(wiki_row_answer)
	wiki_row_state := inputs.NewLabel("wiki-row-state", "")
	wiki_row_state.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	wiki_row_state.Typography = theme.UITextStyleCaption
	wiki_row_state.Wrap = true
	wiki_row_says.AddChild(wiki_row_state)
	wiki_row_parts := inputs.NewLabel("wiki-row-parts", "")
	wiki_row_parts.Typography = theme.UITextStyleCaption
	wiki_row_parts.Wrap = true
	wiki_row_says.AddChild(wiki_row_parts)
	wiki_row.AddChild(wiki_row_says)
	wiki_row_from := inputs.NewContainer("wiki-row-from")
	catalog.ApplyVariant(wiki_row_from, "Container", "Plain")
	wiki_row_from.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitTight)))
	wiki_row_from.SetStretch(2, 0)
	wiki_row_from_title := inputs.NewLabel("wiki-row-from-title", "Sources. Untick one to leave it out.")
	wiki_row_from_title.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	wiki_row_from_title.Typography = theme.UITextStyleCaption
	wiki_row_from_title.Wrap = true
	wiki_row_from.AddChild(wiki_row_from_title)
	wiki_row_sources := inputs.NewContainer("wiki-row-sources")
	catalog.ApplyVariant(wiki_row_sources, "Container", "Plain")
	wiki_row_sources.SetLayout(layout.NewVerticalLayout(0))
	wiki_row_sources.SetStretch(1, 0)
	wiki_source := inputs.NewContainer("wiki-source")
	catalog.ApplyVariant(wiki_source, "Container", "Plain")
	wiki_source.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitTight)))
	wiki_source.SetLayoutCrossAlign(core.AlignCenter)
	wiki_source.SetStretch(1, 0)
	wiki_source_box := inputs.NewContainer("wiki-source-box")
	catalog.ApplyVariant(wiki_source_box, "Container", "Plain")
	wiki_source_box.SetLayout(layout.NewHorizontalLayout(0))
	wiki_source_use := inputs.NewCheckbox("wiki-source-use", []string{""})
	wiki_source_box.AddChild(wiki_source_use)
	wiki_source.AddChild(wiki_source_box)
	wiki_source_title := inputs.NewLink("wiki-source-title", "")
	wiki_source_title.Wrap = true
	wiki_source_title.SetStretch(1, 0)
	wiki_source.AddChild(wiki_source_title)
	wiki_source_cited := inputs.NewLabel("wiki-source-cited", "")
	wiki_source_cited.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	wiki_source_cited.Typography = theme.UITextStyleCaption
	wiki_source.AddChild(wiki_source_cited)
	wiki_row_sources.AddChild(wiki_source)
	wiki_row_from.AddChild(wiki_row_sources)
	wiki_row.AddChild(wiki_row_from)
	wiki_sheet_rows.AddChild(wiki_row)
	wiki_sheet_scroll.AddChild(wiki_sheet_rows)
	wiki_sheet_more := inputs.NewButton("wiki-sheet-more", "Show more")
	catalog.ApplyVariant(wiki_sheet_more, "Button", "Text")
	wiki_sheet_more.SetVisible(false)
	wiki_sheet_more.SetIconName("expand_more")
	wiki_sheet_scroll.AddChild(wiki_sheet_more)
	wiki_sheet_add := inputs.NewButton("wiki-sheet-add", "Add a question")
	catalog.ApplyVariant(wiki_sheet_add, "Button", "Text")
	wiki_sheet_add.SetIconName("add")
	wiki_sheet_scroll.AddChild(wiki_sheet_add)
	answerSheet.AddChild(wiki_sheet_scroll)

	// Wires
	wiki_sheet_back.SubscribeClicked(func() { answerSheet.back() })
	wiki_sheet_upload.SubscribeClicked(func() { answerSheet.load() })
	wiki_sheet_download.SubscribeClicked(func() { answerSheet.save() })
	wiki_sheet_how.SubscribeClicked(func() { answerSheet.how() })
	wiki_sheet_clear.SubscribeClicked(func() { answerSheet.clear() })
	wiki_sheet_scope.SubscribeMultiChanged(func(v []string) { answerSheet.within(v) })
	wiki_sheet_style_apply.SubscribeClicked(func() { answerSheet.apply() })
	wiki_sheet_style_reset.SubscribeClicked(func() { answerSheet.reset() })
	wiki_sheet_stop.SubscribeClicked(func() { answerSheet.stop() })
	wiki_sheet_again.SubscribeClicked(func() { answerSheet.again() })
	wiki_row_question.SubscribeChanged(func(v string) { answerSheet.typed(v) })
	wiki_row_question.SubscribeSubmitted(func() { answerSheet.run() })
	wiki_row_how.SubscribeChanged(func(v string) { answerSheet.instructed(v) })
	wiki_row_how.SubscribeSubmitted(func() { answerSheet.run() })
	wiki_row_run.SubscribeClicked(func() { answerSheet.run() })
	wiki_row_insert.SubscribeClicked(func() { answerSheet.insert() })
	wiki_row_delete.SubscribeClicked(func() { answerSheet.remove() })
	wiki_row_answer.SubscribeChanged(func(v string) { answerSheet.rewritten(v) })
	wiki_source_use.SubscribeChanged(func(_ []int) { answerSheet.use() })
	wiki_source_title.SubscribeClicked(func() { answerSheet.open() })
	wiki_sheet_more.SubscribeClicked(func() { answerSheet.more() })
	wiki_sheet_add.SubscribeClicked(func() { answerSheet.add() })
}

func (answerSheet *AnswerSheet) back()               {}
func (answerSheet *AnswerSheet) load()               {}
func (answerSheet *AnswerSheet) save()               {}
func (answerSheet *AnswerSheet) how()                {}
func (answerSheet *AnswerSheet) clear()              {}
func (answerSheet *AnswerSheet) within(_ []string)   {}
func (answerSheet *AnswerSheet) apply()              {}
func (answerSheet *AnswerSheet) reset()              {}
func (answerSheet *AnswerSheet) stop()               {}
func (answerSheet *AnswerSheet) again()              {}
func (answerSheet *AnswerSheet) typed(_ string)      {}
func (answerSheet *AnswerSheet) run()                {}
func (answerSheet *AnswerSheet) instructed(_ string) {}
func (answerSheet *AnswerSheet) insert()             {}
func (answerSheet *AnswerSheet) remove()             {}
func (answerSheet *AnswerSheet) rewritten(_ string)  {}
func (answerSheet *AnswerSheet) use()                {}
func (answerSheet *AnswerSheet) open()               {}
func (answerSheet *AnswerSheet) more()               {}
func (answerSheet *AnswerSheet) add()                {}

// AnswerSheetBindings is the data half. The list is on the server (sheet.go), which gets
// every change and has the questions answered, while wiki.sheet.rows is asked again. Its
// file comes with wiki.sheet.load and goes with wiki.sheet.file.
const AnswerSheetBindings = `{
  "Title": "Answer a list of questions",
  "Stack": ["wiki-row"],
  "Lists": [
    {"Target": "wiki-sheet-scope", "Handler": "wiki.search.options", "Args": [{"Name": "rows", "Value": true}, {"Name": "lang", "Param": "lang"}]},
    {"Target": "wiki-sheet-rows", "Card": "wiki-row", "Handler": "wiki.sheet.rows", "First": 20, "Args": [{"Name": "lang", "Param": "lang"}]},
    {"Target": "wiki-row-sources", "Card": "wiki-source", "Column": "sources"}
  ],
  "Records": [
    {"Target": "wiki-sheet-tools", "List": "wiki-sheet-scope", "Fields": [{"Target": "wiki-sheet-scope", "Column": "guided", "Property": "Visible"}]},
    {
      "Target": "answer_sheet-root",
      "List": "wiki-sheet-rows",
      "Fields": [
        {"Target": "wiki-sheet-tools", "Column": "may", "Property": "Visible"},
        {"Target": "wiki-sheet-scroll", "Column": "may", "Property": "Visible"},
        {"Target": "wiki-sheet-download", "Column": "filled", "Property": "Enabled"},
        {"Target": "wiki-sheet-more", "Column": "left", "Property": "Visible"},
        {"Target": "wiki-sheet-add", "Column": "whole", "Property": "Visible"},
        {"Target": "wiki-sheet-clear", "Column": "filled", "Property": "Enabled"},
        {"Target": "wiki-sheet-scope", "Column": "in", "Property": "Values"},
        {"Target": "wiki-sheet-style-text", "Column": "style", "Property": "Text"},
        {"Target": "wiki-sheet-style-rules", "Column": "rules"},
        {"Target": "wiki-sheet-style-rules", "Column": "rules", "Property": "Visible"},
        {"Target": "wiki-sheet-style-reset", "Column": "own", "Property": "Enabled"},
        {"Target": "wiki-sheet-progress", "Column": "progress"},
        {"Target": "wiki-sheet-state", "Column": "progress", "Property": "Visible"},
        {"Target": "wiki-sheet-stop", "Column": "waiting", "Property": "Visible"},
        {"Target": "wiki-sheet-again", "Column": "others", "Property": "Visible"},
        {"Target": "wiki-sheet-error", "Column": "error"},
        {"Target": "wiki-sheet-error", "Column": "error", "Property": "Visible"}
      ]
    },
    {
      "Target": "wiki-row",
      "List": "wiki-sheet-rows",
      "Selected": true,
      "Fields": [
        {"Target": "wiki-row-question", "Column": "question", "Property": "Text"},
        {"Target": "wiki-row-how", "Column": "instructions", "Property": "Text"},
        {"Target": "wiki-row-answer", "Column": "answer", "Property": "Text"},
        {"Target": "wiki-row-run", "Column": "run", "Property": "Text"},
        {"Target": "wiki-row-run", "Column": "ready", "Property": "Enabled"},
        {"Target": "wiki-row-state", "Column": "state"},
        {"Target": "wiki-row-state", "Column": "state", "Property": "Visible"},
        {"Target": "wiki-row-parts", "Column": "parts"},
        {"Target": "wiki-row-parts", "Column": "parts", "Property": "Visible"},
        {"Target": "wiki-row-from-title", "Column": "sourced", "Property": "Visible"}
      ]
    },
    {
      "Target": "wiki-source",
      "List": "wiki-row-sources",
      "Selected": true,
      "Fields": [
        {"Target": "wiki-source-use", "Column": "use", "Property": "Checked"},
        {"Target": "wiki-source-box", "Column": "path", "Property": "Visible"},
        {"Target": "wiki-source-title", "Column": "label", "Property": "Text"},
        {"Target": "wiki-source-cited", "Column": "note"},
        {"Target": "wiki-source-cited", "Column": "note", "Property": "Visible"}
      ]
    }
  ],
  "Wires": [
    {"SenderID": "wiki-sheet-back", "Signal": "Clicked", "Command": "close"},
    {
      "SenderID": "wiki-sheet-upload",
      "Signal": "Clicked",
      "Command": "wiki.sheet.load",
      "Args": [{"Name": "file", "File": ".csv"}],
      "Then": [{"Command": "refresh", "Args": [{"Value": "wiki-sheet-rows"}]}]
    },
    {
      "SenderID": "wiki-sheet-download",
      "Signal": "Clicked",
      "Command": "wiki.sheet.file",
      "Then": [{"Command": "save", "Args": [{"Name": "name", "Answer": "name"}, {"Name": "text", "Answer": "text"}]}]
    },
    {"SenderID": "wiki-sheet-how", "Signal": "Clicked", "Command": "toggle", "Args": [{"Value": "wiki-sheet-style"}]},
    {
      "SenderID": "wiki-sheet-clear",
      "Signal": "Clicked",
      "Command": "wiki.sheet.remove",
      "Args": [{"Name": "all", "Value": true}],
      "Confirm": {"Title": "Clear the list?", "Body": {"Value": "All questions and answers go, also those that are not in a file yet."}, "OK": "Clear"},
      "Then": [{"Command": "refresh", "Args": [{"Value": "wiki-sheet-rows"}]}]
    },
    {
      "SenderID": "wiki-sheet-scope",
      "Signal": "Changed",
      "Command": "wiki.sheet.how",
      "Args": [{"Name": "in", "Widget": "wiki-sheet-scope", "Output": "Values"}],
      "Then": []
    },
    {
      "SenderID": "wiki-sheet-style-apply",
      "Signal": "Clicked",
      "Command": "wiki.sheet.how",
      "Args": [{"Name": "style", "Widget": "wiki-sheet-style-text", "Output": "value"}],
      "Then": [{"Command": "refresh", "Args": [{"Value": "wiki-sheet-rows"}]}]
    },
    {
      "SenderID": "wiki-sheet-style-reset",
      "Signal": "Clicked",
      "Command": "wiki.sheet.how",
      "Args": [{"Name": "style", "Value": ""}],
      "Then": [
        {"Command": "set", "Args": [{"Name": "widget", "Value": "wiki-sheet-style-text"}, {"Name": "property", "Value": "Text"}, {"Name": "value", "Answer": "style"}]},
        {"Command": "refresh", "Args": [{"Value": "wiki-sheet-rows"}]}
      ]
    },
    {"SenderID": "wiki-sheet-stop", "Signal": "Clicked", "Command": "wiki.sheet.stop", "Then": [{"Command": "refresh", "Args": [{"Value": "wiki-sheet-rows"}]}]},
    {
      "SenderID": "wiki-sheet-again",
      "Signal": "Clicked",
      "Command": "wiki.sheet.ask",
      "Args": [{"Name": "others", "Value": true}],
      "Then": [{"Command": "refresh", "Args": [{"Value": "wiki-sheet-rows"}]}]
    },
    {
      "SenderID": "wiki-row-question",
      "Signal": "Changed",
      "Wait": 400,
      "Command": "wiki.sheet.edit",
      "Args": [{"Name": "row", "FromKey": true}, {"Name": "question", "Widget": "wiki-row-question", "Output": "value"}],
      "Then": [{"Command": "refresh", "Args": [{"Value": "wiki-sheet-rows"}]}]
    },
    {
      "SenderID": "wiki-row-how",
      "Signal": "Changed",
      "Wait": 400,
      "Command": "wiki.sheet.edit",
      "Args": [{"Name": "row", "FromKey": true}, {"Name": "instructions", "Widget": "wiki-row-how", "Output": "value"}],
      "Then": [{"Command": "refresh", "Args": [{"Value": "wiki-sheet-rows"}]}]
    },
    {
      "SenderID": "wiki-row-answer",
      "Signal": "Changed",
      "Wait": 400,
      "Command": "wiki.sheet.edit",
      "Args": [{"Name": "row", "FromKey": true}, {"Name": "answer", "Widget": "wiki-row-answer", "Output": "value"}],
      "Then": [{"Command": "refresh", "Args": [{"Value": "wiki-sheet-rows"}]}]
    },
    {
      "SenderID": "wiki-row-question",
      "Signal": "Submitted",
      "Command": "wiki.sheet.ask",
      "Args": [{"Name": "row", "FromKey": true}],
      "Then": [{"Command": "refresh", "Args": [{"Value": "wiki-sheet-rows"}]}]
    },
    {
      "SenderID": "wiki-row-how",
      "Signal": "Submitted",
      "Command": "wiki.sheet.ask",
      "Args": [{"Name": "row", "FromKey": true}],
      "Then": [{"Command": "refresh", "Args": [{"Value": "wiki-sheet-rows"}]}]
    },
    {
      "SenderID": "wiki-row-run",
      "Signal": "Clicked",
      "Command": "wiki.sheet.ask",
      "Args": [{"Name": "row", "FromKey": true}],
      "Then": [{"Command": "refresh", "Args": [{"Value": "wiki-sheet-rows"}]}]
    },
    {
      "SenderID": "wiki-row-insert",
      "Signal": "Clicked",
      "Command": "wiki.sheet.add",
      "Args": [{"Name": "row", "FromKey": true}],
      "Then": [{"Command": "more", "Args": [{"Value": "wiki-sheet-rows"}]}]
    },
    {
      "SenderID": "wiki-row-delete",
      "Signal": "Clicked",
      "Command": "wiki.sheet.remove",
      "Args": [{"Name": "row", "FromKey": true}],
      "Then": [{"Command": "refresh", "Args": [{"Value": "wiki-sheet-rows"}]}]
    },
    {
      "SenderID": "wiki-source-use",
      "Signal": "Changed",
      "Command": "wiki.sheet.edit",
      "Args": [{"Name": "row", "Column": "question"}, {"Name": "source", "Column": "path"}, {"Name": "use", "Widget": "wiki-source-use", "Output": "Checked"}],
      "Then": [{"Command": "refresh", "Args": [{"Value": "wiki-sheet-rows"}]}]
    },
    {"SenderID": "wiki-source-title", "Signal": "Clicked", "Command": "open", "Args": [{"Name": "href", "Column": "href"}]},
    {"SenderID": "wiki-sheet-more", "Signal": "Clicked", "Command": "more", "Args": [{"Value": "wiki-sheet-rows"}]},
    {"SenderID": "wiki-sheet-add", "Signal": "Clicked", "Command": "wiki.sheet.add", "Then": [{"Command": "more", "Args": [{"Value": "wiki-sheet-rows"}]}]}
  ]
}`
