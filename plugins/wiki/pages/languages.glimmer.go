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

// Languages shows how the wiki's translations stand: the pages of the default language with
// a chip for each other one, what tells the translator how to write each language, and the
// translations that are being made. From here a page, a folder, a language or all of it is
// translated.
type Languages struct{}

// Build lays out this widget's initial child tree. Garnish reads and
// rewrites this method in place — anything else in the file (the struct
// definition, helpers, comments, imports you've added) is preserved.
func (languages *Languages) Build() {
	languages.SetLayout(layout.NewVerticalLayout(0))
	wiki_langs_state := inputs.NewEmptyState("wiki-langs-state")
	wiki_langs_state.SetIcon("translate")
	wiki_langs_state.SetTitle("Loading the translations…")
	wiki_langs_state.SetStretch(1, 1)
	languages.AddChild(wiki_langs_state)
	wiki_langs_error := inputs.NewLabel("wiki-langs-error", "")
	wiki_langs_error.SetVisible(false)
	wiki_langs_error.TextColor = theme.ColorValue{Token: "Error"}
	wiki_langs_error.Wrap = true
	wiki_langs_error.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg)}})
	languages.AddChild(wiki_langs_error)
	wiki_langs_body := inputs.NewContainer("wiki-langs-body")
	catalog.ApplyVariant(wiki_langs_body, "Container", "Plain")
	wiki_langs_body.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitLoose)))
	wiki_langs_body.SetVisible(false)
	wiki_langs_body.SetStyle(&render.Style{Padding: render.Box{Left: theme.Active().Tokens.Space(theme.InsetUnitLg), Top: theme.Active().Tokens.Space(theme.InsetUnitLg), Right: theme.Active().Tokens.Space(theme.InsetUnitLg), Bottom: theme.Active().Tokens.Space(theme.InsetUnitLg)}})
	wiki_langs_body.SetStretch(1, 1)
	wiki_langs_jobs := inputs.NewContainer("wiki-langs-jobs")
	catalog.ApplyVariant(wiki_langs_jobs, "Container", "Plain")
	wiki_langs_jobs.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_langs_jobs.SetVisible(false)
	wiki_langs_jobs.SetStretch(1, 0)
	wiki_langs_job := inputs.NewContainer("wiki-langs-job")
	catalog.ApplyVariant(wiki_langs_job, "Container", "Outlined")
	wiki_langs_job.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitTight)))
	wiki_langs_job.SetStretch(1, 0)
	wiki_langs_job_head := inputs.NewContainer("wiki-langs-job-head")
	catalog.ApplyVariant(wiki_langs_job_head, "Container", "Plain")
	wiki_langs_job_head.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_langs_job_head.SetLayoutCrossAlign(core.AlignCenter)
	wiki_langs_job_head.SetStretch(1, 0)
	wiki_langs_job_title := inputs.NewLabel("wiki-langs-job-title", "")
	wiki_langs_job_title.Typography = theme.UITextStyleSubtitle
	wiki_langs_job_title.Wrap = true
	wiki_langs_job_title.SetStretch(1, 0)
	wiki_langs_job_head.AddChild(wiki_langs_job_title)
	wiki_langs_job_end := inputs.NewButton("wiki-langs-job-end", "Cancel")
	catalog.ApplyVariant(wiki_langs_job_end, "Button", "Text")
	wiki_langs_job_head.AddChild(wiki_langs_job_end)
	wiki_langs_job.AddChild(wiki_langs_job_head)
	wiki_langs_job_bar := inputs.NewProgressBar("wiki-langs-job-bar")
	wiki_langs_job_bar.SetStretch(1, 0)
	wiki_langs_job.AddChild(wiki_langs_job_bar)
	wiki_langs_job_note := inputs.NewLabel("wiki-langs-job-note", "")
	wiki_langs_job_note.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	wiki_langs_job_note.Typography = theme.UITextStyleCaption
	wiki_langs_job_note.Wrap = true
	wiki_langs_job.AddChild(wiki_langs_job_note)
	wiki_langs_jobs.AddChild(wiki_langs_job)
	wiki_langs_body.AddChild(wiki_langs_jobs)
	wiki_langs_tools := inputs.NewContainer("wiki-langs-tools")
	catalog.ApplyVariant(wiki_langs_tools, "Container", "Plain")
	wiki_langs_tools.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_langs_tools.SetLayoutCrossAlign(core.AlignCenter)
	wiki_langs_tools.SetStretch(1, 0)
	wiki_langs_find := inputs.NewTextInput("wiki-langs-find")
	wiki_langs_find.SetPlaceholder("Filter files…")
	wiki_langs_find.SetSize(theme.TextInputSizeSmall)
	wiki_langs_find.SetStretch(1, 0)
	wiki_langs_find.SetMaxSize(theme.Active().Tokens.Space(60), 0)
	wiki_langs_tools.AddChild(wiki_langs_find)
	wiki_langs_spacer := inputs.NewSpacer("wiki-langs-spacer")
	wiki_langs_tools.AddChild(wiki_langs_spacer)
	wiki_langs_more := inputs.NewButton("wiki-langs-more", "Languages")
	catalog.ApplyVariant(wiki_langs_more, "Button", "Text")
	wiki_langs_tools.AddChild(wiki_langs_more)
	wiki_langs_translate := inputs.NewButton("wiki-langs-translate", "Translate…")
	catalog.ApplyVariant(wiki_langs_translate, "Button", "Outlined")
	wiki_langs_translate.SetVisible(false)
	wiki_langs_tools.AddChild(wiki_langs_translate)
	wiki_langs_body.AddChild(wiki_langs_tools)
	wiki_langs_panel := inputs.NewContainer("wiki-langs-panel")
	catalog.ApplyVariant(wiki_langs_panel, "Container", "Outlined")
	wiki_langs_panel.Fill = theme.ColorValue{Token: "SurfaceDim"}
	wiki_langs_panel.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitTight)))
	wiki_langs_panel.SetStretch(1, 0)
	wiki_langs_about := inputs.NewLabel("wiki-langs-about", "Translator guidance is what the translator follows for a language: its terms, its tone, what never to write.")
	wiki_langs_about.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	wiki_langs_about.Wrap = true
	wiki_langs_panel.AddChild(wiki_langs_about)
	wiki_langs_list := inputs.NewContainer("wiki-langs-list")
	catalog.ApplyVariant(wiki_langs_list, "Container", "Plain")
	wiki_langs_list.SetLayout(layout.NewVerticalLayout(0))
	wiki_langs_list.SetStretch(1, 0)
	wiki_langs_lang := inputs.NewContainer("wiki-langs-lang")
	catalog.ApplyVariant(wiki_langs_lang, "Container", "Plain")
	wiki_langs_lang.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_langs_lang.SetLayoutCrossAlign(core.AlignCenter)
	wiki_langs_lang.SetStretch(1, 0)
	wiki_langs_lang_about := inputs.NewContainer("wiki-langs-lang-about")
	catalog.ApplyVariant(wiki_langs_lang_about, "Container", "Plain")
	wiki_langs_lang_about.SetLayout(layout.NewVerticalLayout(0))
	wiki_langs_lang_about.SetStretch(1, 0)
	wiki_langs_lang_name := inputs.NewLabel("wiki-langs-lang-name", "")
	wiki_langs_lang_name.Typography = theme.UITextStyleSubtitle
	wiki_langs_lang_about.AddChild(wiki_langs_lang_name)
	wiki_langs_lang_counts := inputs.NewLabel("wiki-langs-lang-counts", "")
	wiki_langs_lang_counts.TextColor = theme.ColorValue{Token: "OnSurfaceVariant"}
	wiki_langs_lang_counts.Typography = theme.UITextStyleCaption
	wiki_langs_lang_counts.Wrap = true
	wiki_langs_lang_about.AddChild(wiki_langs_lang_counts)
	wiki_langs_lang.AddChild(wiki_langs_lang_about)
	wiki_langs_lang_guidance := inputs.NewButton("wiki-langs-lang-guidance", "Guidance")
	catalog.ApplyVariant(wiki_langs_lang_guidance, "Button", "Text")
	wiki_langs_lang.AddChild(wiki_langs_lang_guidance)
	wiki_langs_lang_translate := inputs.NewButton("wiki-langs-lang-translate", "Translate…")
	catalog.ApplyVariant(wiki_langs_lang_translate, "Button", "Text")
	wiki_langs_lang.AddChild(wiki_langs_lang_translate)
	wiki_langs_list.AddChild(wiki_langs_lang)
	wiki_langs_panel.AddChild(wiki_langs_list)
	wiki_langs_body.AddChild(wiki_langs_panel)
	wiki_langs_files := inputs.NewTree("wiki-langs-files")
	wiki_langs_files.SuppressHeader = true
	wiki_langs_files.HideRoot = true
	wiki_langs_files.OverflowY = inputs.OverflowAuto
	wiki_langs_files.SetStretch(1, 1)
	wiki_langs_body.AddChild(wiki_langs_files)
	languages.AddChild(wiki_langs_body)

	// Wires
	wiki_langs_job_end.SubscribeClicked(func() { languages.endJob() })
	wiki_langs_find.SubscribeChanged(func(_ string) { languages.refresh() })
	wiki_langs_more.SubscribeClicked(func() { languages.toggleLanguages() })
	wiki_langs_translate.SubscribeClicked(func() { languages.translateAll() })
	wiki_langs_lang_guidance.SubscribeClicked(func() { languages.openGuidance() })
	wiki_langs_lang_translate.SubscribeClicked(func() { languages.translateLanguage() })
	wiki_langs_files.SubscribeRowClicked(func(v inputs.RowActivated) { languages.openPage(v) })
	wiki_langs_files.SubscribeActivated(func(v inputs.RowActivated) { languages.openPage(v) })
	wiki_langs_files.SubscribeRowAction(func(v inputs.RowActionEvent) { languages.offer(v) })
}

func (languages *Languages) endJob()                        {}
func (languages *Languages) refresh()                       {}
func (languages *Languages) toggleLanguages()               {}
func (languages *Languages) translateAll()                  {}
func (languages *Languages) openGuidance()                  {}
func (languages *Languages) translateLanguage()             {}
func (languages *Languages) openPage(_ inputs.RowActivated) {}
func (languages *Languages) offer(_ inputs.RowActionEvent)  {}

// LanguagesBindings is the data half: wiki.translations has the files and the languages,
// wiki.translate.status the jobs. Which entries a menu has is in the columns of the row or
// the cell that it is opened on. draft is the host's, which also starts translating, since
// it says how that goes on every page.
const LanguagesBindings = `{
  "Title": "Languages",
  "Lists": [
    {"Target": "wiki-langs-jobs", "Card": "wiki-langs-job", "Handler": "wiki.translate.status", "Args": [{"Name": "rows", "Value": true}, {"Name": "draft", "Param": "draft"}]},
    {"Target": "wiki-langs-list", "Card": "wiki-langs-lang", "Handler": "wiki.translations", "Args": [{"Name": "rows", "Value": "languages"}, {"Name": "draft", "Param": "draft"}], "On": ["wiki.changed"]},
    {"Target": "wiki-langs-files", "Handler": "wiki.translations", "Args": [{"Name": "rows", "Value": "files"}, {"Name": "draft", "Param": "draft"}, {"Name": "find", "Widget": "wiki-langs-find"}], "On": ["wiki.changed"]}
  ],
  "Records": [
    {
      "Target": "languages-root",
      "List": "wiki-langs-files",
      "Fields": [
        {"Target": "wiki-langs-state", "Column": "title", "Property": "Title"},
        {"Target": "wiki-langs-state", "Column": "hint", "Property": "Hint"},
        {"Target": "wiki-langs-state", "Column": "empty", "Property": "Visible"},
        {"Target": "wiki-langs-error", "Column": "error"},
        {"Target": "wiki-langs-error", "Column": "error", "Property": "Visible"},
        {"Target": "wiki-langs-body", "Column": "listed", "Property": "Visible"},
        {"Target": "wiki-langs-translate", "Column": "all", "Property": "Visible"}
      ]
    },
    {"Target": "languages-root", "List": "wiki-langs-jobs", "Fields": [{"Target": "wiki-langs-jobs", "Column": "listed", "Property": "Visible"}]},
    {
      "Target": "wiki-langs-job",
      "List": "wiki-langs-jobs",
      "Selected": true,
      "Fields": [
        {"Target": "wiki-langs-job-title", "Column": "label"},
        {"Target": "wiki-langs-job-bar", "Column": "done", "Property": "Value"},
        {"Target": "wiki-langs-job-bar", "Column": "running", "Property": "Visible"},
        {"Target": "wiki-langs-job-note", "Column": "note"},
        {"Target": "wiki-langs-job-note", "Column": "note", "Property": "Visible"},
        {"Target": "wiki-langs-job-end", "Column": "act"}
      ]
    },
    {
      "Target": "wiki-langs-lang",
      "List": "wiki-langs-list",
      "Selected": true,
      "Fields": [
        {"Target": "wiki-langs-lang-name", "Column": "label"},
        {"Target": "wiki-langs-lang-counts", "Column": "counts"},
        {"Target": "wiki-langs-lang-guidance", "Column": "guidance"},
        {"Target": "wiki-langs-lang-translate", "Column": "all", "Property": "Visible"}
      ]
    }
  ],
  "Wires": [
    {"SenderID": "wiki-langs-job-end", "Signal": "Clicked", "Command": "wiki.translate.cancel", "Args": [{"Name": "job", "FromKey": true}]},
    {"SenderID": "wiki-langs-find", "Signal": "Changed", "Command": "refresh", "Wait": 300},
    {"SenderID": "wiki-langs-more", "Signal": "Clicked", "Command": "toggle", "Args": [{"Value": "wiki-langs-panel"}]},
    {
      "SenderID": "wiki-langs-translate",
      "Signal": "Clicked",
      "Menu": [
        {"Icon": "translate", "Text": {"List": "wiki-langs-files", "Column": "all"}, "Detail": {"List": "wiki-langs-files", "Column": "where"}, "Command": "translate", "Args": [{"Name": "draft", "Param": "draft"}, {"Name": "only", "Value": "stale"}]},
        {"Icon": "add", "Text": {"List": "wiki-langs-files", "Column": "some"}, "When": {"List": "wiki-langs-files", "Column": "some"}, "Command": "translate", "Args": [{"Name": "draft", "Param": "draft"}, {"Name": "only", "Value": "missing"}]}
      ]
    },
    {"SenderID": "wiki-langs-lang-guidance", "Signal": "Clicked", "Command": "wiki.translation.guidance", "Args": [{"Name": "lang", "FromKey": true}, {"Name": "draft", "Param": "draft"}], "Then": [{"Command": "open_page", "Args": [{"Name": "draft", "Answer": "draft"}, {"Name": "path", "Answer": "path"}]}, {"Command": "refresh"}]},
    {
      "SenderID": "wiki-langs-lang-translate",
      "Signal": "Clicked",
      "Menu": [
        {"Icon": "translate", "Text": {"Column": "all"}, "Detail": {"Column": "where"}, "Command": "translate", "Args": [{"Name": "draft", "Param": "draft"}, {"Name": "languages", "Column": "languages"}, {"Name": "only", "Value": "stale"}]},
        {"Icon": "add", "Text": {"Column": "some"}, "When": {"Column": "some"}, "Command": "translate", "Args": [{"Name": "draft", "Param": "draft"}, {"Name": "languages", "Column": "languages"}, {"Name": "only", "Value": "missing"}]}
      ]
    },
    {"SenderID": "wiki-langs-files", "Signal": "RowClicked", "Command": "expand"},
    {"SenderID": "wiki-langs-files", "Signal": "RowClicked", "Command": "open_page", "Args": [{"Name": "draft", "Column": "draft"}, {"Name": "path", "Column": "page"}]},
    {"SenderID": "wiki-langs-files", "Signal": "Activated", "Command": "open_page", "Args": [{"Name": "draft", "Column": "draft"}, {"Name": "path", "Column": "page"}]},
    {
      "SenderID": "wiki-langs-files",
      "Signal": "RowAction",
      "Menu": [
        {"Text": {"Column": "tip"}, "Detail": {"Column": "why"}},
        {"Label": "Open", "Icon": "description", "When": {"Column": "path"}, "Command": "open_page", "Args": [{"Name": "draft", "Column": "draft"}, {"Name": "path", "Column": "path"}]},
        {"Icon": "translate", "Text": {"Column": "act"}, "When": {"Column": "act"}, "Command": "translate", "Args": [{"Name": "draft", "Column": "draft"}, {"Name": "pages", "Column": "pages"}, {"Name": "languages", "Column": "languages"}]},
        {"Label": "It is up to date", "Icon": "check", "Detail": {"Value": "You have read both, and they say the same"}, "When": {"Column": "paths"}, "Command": "wiki.translation.confirm", "Args": [{"Name": "draft", "Column": "draft"}, {"Name": "paths", "Column": "paths"}]},
        {"Icon": "translate", "Text": {"Column": "all"}, "Detail": {"Column": "where"}, "When": {"Column": "all"}, "Command": "translate", "Args": [{"Name": "draft", "Column": "draft"}, {"Name": "folder", "Column": "folder"}, {"Name": "languages", "Column": "languages"}, {"Name": "only", "Value": "stale"}]},
        {"Icon": "add", "Text": {"Column": "some"}, "When": {"Column": "some"}, "Command": "translate", "Args": [{"Name": "draft", "Column": "draft"}, {"Name": "folder", "Column": "folder"}, {"Name": "languages", "Column": "languages"}, {"Name": "only", "Value": "missing"}]}
      ]
    }
  ]
}`
