//go:build ignore

// Package views holds the wiki plugin's served glimmer files (pages/ — full views). See
// drafts.glimmer.go for the format contract: real glimmer file, parsed
// with go/ast, never executed, //go:build ignore keeps it out of the
// headless plugin binary.
package views

import (
	"github.com/ricochet2200/glimmer/catalog"
	"github.com/ricochet2200/glimmer/datetime"
	"github.com/ricochet2200/glimmer/inputs"
	"github.com/ricochet2200/glimmer/layout"
	"github.com/ricochet2200/glimmer/render"
	"github.com/ricochet2200/glimmer/theme"
)

// DraftPublish asks before a draft is published: what stands in the way, what goes with
// it, and whether it is published now or at a set time.
type DraftPublish struct{}

// Build lays out this widget's initial child tree. Garnish reads and
// rewrites this method in place — anything else in the file (the struct
// definition, helpers, comments, imports you've added) is preserved.
func (draftPublish *DraftPublish) Build() {
	draftPublish.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_send_about := inputs.NewLabel("wiki-send-about", "Looking at what the draft changes…")
	wiki_send_about.Wrap = true
	draftPublish.AddChild(wiki_send_about)
	wiki_send_error := inputs.NewLabel("wiki-send-error", "")
	wiki_send_error.SetVisible(false)
	wiki_send_error.TextColor = theme.ColorValue{Token: "Error"}
	wiki_send_error.Wrap = true
	draftPublish.AddChild(wiki_send_error)
	wiki_send_stop := inputs.NewNotice("wiki-send-stop", "")
	wiki_send_stop.SetVisible(false)
	wiki_send_stop.SetSeverity(inputs.NoticeError)
	wiki_send_stop.SetStretch(1, 0)
	draftPublish.AddChild(wiki_send_stop)
	wiki_send_warn := inputs.NewNotice("wiki-send-warn", "")
	wiki_send_warn.SetVisible(false)
	wiki_send_warn.SetSeverity(inputs.NoticeWarning)
	wiki_send_warn.SetStretch(1, 0)
	draftPublish.AddChild(wiki_send_warn)
	wiki_send_info := inputs.NewNotice("wiki-send-info", "")
	wiki_send_info.SetVisible(false)
	wiki_send_info.SetSeverity(inputs.NoticeInfo)
	wiki_send_info.SetStretch(1, 0)
	draftPublish.AddChild(wiki_send_info)
	wiki_send_list := inputs.NewTree("wiki-send-list")
	wiki_send_list.SetVisible(false)
	wiki_send_list.SuppressHeader = true
	wiki_send_list.HideRoot = true
	wiki_send_list.MinimalChrome = true
	wiki_send_list.SetStretch(1, 0)
	draftPublish.AddChild(wiki_send_list)
	wiki_send_minor := inputs.NewCheckbox("wiki-send-minor", []string{"Minor correction, keeps the signatures"})
	wiki_send_minor.SetVisible(false)
	draftPublish.AddChild(wiki_send_minor)
	wiki_send_unlogged := inputs.NewCheckbox("wiki-send-unlogged", []string{"Publish without a change log entry"})
	wiki_send_unlogged.SetVisible(false)
	draftPublish.AddChild(wiki_send_unlogged)
	wiki_send_later := inputs.NewCheckbox("wiki-send-later", []string{"At a set time; a change to the draft cancels it"})
	wiki_send_later.SetVisible(false)
	draftPublish.AddChild(wiki_send_later)
	wiki_send_at := datetime.NewDateTimePicker("wiki-send-at")
	wiki_send_at.SetVisible(false)
	wiki_send_at.SetStretch(1, 0)
	draftPublish.AddChild(wiki_send_at)
	wiki_send_more := inputs.NewContainer("wiki-send-more")
	catalog.ApplyVariant(wiki_send_more, "Container", "Plain")
	wiki_send_more.SetLayout(layout.NewWrapLayout(theme.Active().Tokens.Space(theme.GapUnitDefault), theme.Active().Tokens.Space(theme.GapUnitTight)))
	wiki_send_more.SetStretch(1, 0)
	wiki_send_translate := inputs.NewButton("wiki-send-translate", "Translate first")
	catalog.ApplyVariant(wiki_send_translate, "Button", "Text")
	wiki_send_translate.SetVisible(false)
	wiki_send_more.AddChild(wiki_send_translate)
	wiki_send_unschedule := inputs.NewButton("wiki-send-unschedule", "Cancel schedule")
	catalog.ApplyVariant(wiki_send_unschedule, "Button", "Text")
	wiki_send_unschedule.SetVisible(false)
	wiki_send_more.AddChild(wiki_send_unschedule)
	wiki_send_signatures := inputs.NewButton("wiki-send-signatures", "Signatures…")
	catalog.ApplyVariant(wiki_send_signatures, "Button", "Text")
	wiki_send_signatures.SetVisible(false)
	wiki_send_more.AddChild(wiki_send_signatures)
	draftPublish.AddChild(wiki_send_more)
	wiki_send_actions := inputs.NewContainer("wiki-send-actions")
	catalog.ApplyVariant(wiki_send_actions, "Container", "Plain")
	wiki_send_actions.SetLayout(layout.NewHorizontalLayout(theme.Active().Tokens.Space(theme.GapUnitDefault)))
	wiki_send_actions.SetStyle(&render.Style{Padding: render.Box{Bottom: theme.Active().Tokens.Space(theme.InsetUnitMd)}})
	wiki_send_actions.SetStretch(1, 0)
	wiki_send_spacer := inputs.NewSpacer("wiki-send-spacer")
	wiki_send_actions.AddChild(wiki_send_spacer)
	wiki_send_close := inputs.NewButton("wiki-send-close", "Close")
	catalog.ApplyVariant(wiki_send_close, "Button", "Text")
	wiki_send_actions.AddChild(wiki_send_close)
	wiki_send_ok := inputs.NewButton("wiki-send-ok", "Publish")
	catalog.ApplyVariant(wiki_send_ok, "Button", "Filled")
	wiki_send_ok.SetEnabled(false)
	wiki_send_actions.AddChild(wiki_send_ok)
	draftPublish.AddChild(wiki_send_actions)

	// Wires
	wiki_send_minor.SubscribeChanged(func(_ []int) { draftPublish.refresh() })
	wiki_send_unlogged.SubscribeChanged(func(_ []int) { draftPublish.refresh() })
	wiki_send_later.SubscribeChanged(func(_ []int) { draftPublish.refresh() })
	wiki_send_list.SubscribeRowClicked(func(v inputs.RowActivated) { draftPublish.openPage(v) })
	wiki_send_list.SubscribeActivated(func(v inputs.RowActivated) { draftPublish.openPage(v) })
	wiki_send_translate.SubscribeClicked(func() { draftPublish.translate() })
	wiki_send_unschedule.SubscribeClicked(func() { draftPublish.unschedule() })
	wiki_send_signatures.SubscribeClicked(func() { draftPublish.signatures() })
	wiki_send_close.SubscribeClicked(func() { draftPublish.close() })
	wiki_send_ok.SubscribeClicked(func() { draftPublish.send() })
}

func (draftPublish *DraftPublish) refresh()                       {}
func (draftPublish *DraftPublish) openPage(_ inputs.RowActivated) {}
func (draftPublish *DraftPublish) translate()                     {}
func (draftPublish *DraftPublish) unschedule()                    {}
func (draftPublish *DraftPublish) signatures()                    {}
func (draftPublish *DraftPublish) close()                         {}
func (draftPublish *DraftPublish) send()                          {}

// DraftPublishBindings is the data half: wiki.draft.publish_check says everything, for the
// choices the person has made. draft and name are the host's, which also publishes and says
// how that went.
const DraftPublishBindings = `{
  "Title": "Publish “{name}”",
  "Width": "sm",
  "Lists": [
    {
      "Target": "wiki-send-list",
      "Handler": "wiki.draft.publish_check",
      "Args": [
        {"Name": "rows", "Value": true},
        {"Name": "draft", "Param": "draft"},
        {"Name": "minor", "Widget": "wiki-send-minor"},
        {"Name": "unlogged", "Widget": "wiki-send-unlogged"},
        {"Name": "later", "Widget": "wiki-send-later"},
        {"Name": "at", "Widget": "wiki-send-at", "Output": "Value"}
      ]
    }
  ],
  "Records": [
    {
      "Target": "publish-root",
      "List": "wiki-send-list",
      "Fields": [
        {"Target": "wiki-send-about", "Column": "about"},
        {"Target": "wiki-send-about", "Column": "about", "Property": "Visible"},
        {"Target": "wiki-send-error", "Column": "error"},
        {"Target": "wiki-send-error", "Column": "error", "Property": "Visible"},
        {"Target": "wiki-send-stop", "Column": "stop", "Property": "Body"},
        {"Target": "wiki-send-stop", "Column": "stop", "Property": "Visible"},
        {"Target": "wiki-send-warn", "Column": "warn", "Property": "Body"},
        {"Target": "wiki-send-warn", "Column": "warn", "Property": "Visible"},
        {"Target": "wiki-send-info", "Column": "info", "Property": "Body"},
        {"Target": "wiki-send-info", "Column": "info", "Property": "Visible"},
        {"Target": "wiki-send-list", "Column": "listed", "Property": "Visible"},
        {"Target": "wiki-send-minor", "Column": "ask_minor", "Property": "Visible"},
        {"Target": "wiki-send-unlogged", "Column": "ask_unlogged", "Property": "Visible"},
        {"Target": "wiki-send-later", "Column": "ask_later", "Property": "Visible"},
        {"Target": "wiki-send-later", "Column": "later", "Property": "Checked", "Once": true},
        {"Target": "wiki-send-at", "Column": "at", "Property": "Value", "Once": true},
        {"Target": "wiki-send-at", "Column": "show_at", "Property": "Visible"},
        {"Target": "wiki-send-translate", "Column": "can_translate", "Property": "Visible"},
        {"Target": "wiki-send-unschedule", "Column": "scheduled", "Property": "Visible"},
        {"Target": "wiki-send-signatures", "Column": "unsigned", "Property": "Visible"},
        {"Target": "wiki-send-ok", "Column": "ok", "Property": "Text"},
        {"Target": "wiki-send-ok", "Column": "ready", "Property": "Enabled"}
      ]
    }
  ],
  "Wires": [
    {"SenderID": "wiki-send-minor", "Signal": "Changed", "Command": "refresh"},
    {"SenderID": "wiki-send-unlogged", "Signal": "Changed", "Command": "refresh"},
    {"SenderID": "wiki-send-later", "Signal": "Changed", "Command": "refresh"},
    {"SenderID": "wiki-send-list", "Signal": "RowClicked", "Command": "open_page", "Args": [{"Name": "draft", "Column": "draft"}, {"Name": "path", "Column": "path"}, {"Name": "at", "Column": "at"}]},
    {"SenderID": "wiki-send-list", "Signal": "Activated", "Command": "open_page", "Args": [{"Name": "draft", "Column": "draft"}, {"Name": "path", "Column": "path"}, {"Name": "at", "Column": "at"}]},
    {"SenderID": "wiki-send-translate", "Signal": "Clicked", "Command": "translate", "Args": [{"Name": "draft", "Param": "draft"}, {"Name": "changed", "Value": true}, {"Name": "only", "Value": "stale"}]},
    {"SenderID": "wiki-send-unschedule", "Signal": "Clicked", "Command": "wiki.draft.unschedule", "Args": [{"Name": "draft", "Param": "draft"}]},
    {"SenderID": "wiki-send-signatures", "Signal": "Clicked", "Command": "signatures", "Args": [{"Name": "draft", "Param": "draft"}]},
    {"SenderID": "wiki-send-close", "Signal": "Clicked", "Command": "close"},
    {
      "SenderID": "wiki-send-ok",
      "Signal": "Clicked",
      "Command": "send",
      "Args": [
        {"Name": "draft", "Param": "draft"},
        {"Name": "head", "List": "wiki-send-list", "Column": "head"},
        {"Name": "minor", "Widget": "wiki-send-minor"},
        {"Name": "unlogged", "Widget": "wiki-send-unlogged"},
        {"Name": "later", "Widget": "wiki-send-later"},
        {"Name": "at", "Widget": "wiki-send-at", "Output": "Value"}
      ]
    }
  ]
}`
