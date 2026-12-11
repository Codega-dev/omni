//go:build ignore

// Package views holds the search plugin's served glimmer files (cards/ — repeatable units).
//
// This is a real glimmer file — the same Build + Wires format garnish
// designs. Garnish opens it directly through the filesystem in development
// (goread.Parse) and parses the served bytes at runtime
// (goread.ParseSource). It is compilable Go configuration: parsed with
// go/ast, never executed. The //go:build ignore tag keeps the headless
// plugin binary from compiling it; only garnish (which links glimmer)
// materializes it.
package views

import (
	"github.com/ricochet2200/glimmer/inputs"
	"github.com/ricochet2200/glimmer/layout"
	"github.com/ricochet2200/glimmer/theme"
)

// Search is the search plugin's card view: display-only, one push-only
// record scope over the plugin's registration row. Every field binds 1:1
// to a registration column the host pushes.
type Search struct{}

// Build lays out this widget's initial child tree. Garnish reads and
// rewrites this method in place — anything else in the file (the struct
// definition, helpers, comments, imports you've added) is preserved.
func (search *Search) Build() {
	search.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(2)))
	root := inputs.NewContainer("root")
	name := inputs.NewLabel("name", "")
	root.AddChild(name)
	version := inputs.NewLabel("version", "")
	root.AddChild(version)
	connected := inputs.NewLabel("connected", "")
	root.AddChild(connected)
	status := inputs.NewLabel("status", "")
	root.AddChild(status)
	statusMessage := inputs.NewLabel("statusMessage", "")
	root.AddChild(statusMessage)
	lastSeenAt := inputs.NewLabel("lastSeenAt", "")
	root.AddChild(lastSeenAt)
	reload := inputs.NewButton("reload", "Refresh")
	root.AddChild(reload)
	search.AddChild(root)

	// Wires
	reload.SubscribeClicked(func() { search.refresh() })
}

// refresh handles the reload command: the card re-resolves its panel doc.
// A stub — the file is parsed, never executed; the runtime command mapping
// lives in SearchBindings below.
func (search *Search) refresh() {}

// SearchBindings is the data half goread does not cover yet: the push-only
// record scope (Table "" — the host pushes the registration row, the
// panel never fetches) and the controller command wires. JSON inside Go
// so the file stays compilable and parseable with stdlib go/ast + JSON
// only — no glimmer import needed to serve it. Garnish decodes this
// after parsing Build and validates the targets against the tree.
// Keep SenderIDs in sync with the Subscribe calls above.
const SearchBindings = `{
  "Records": [
    {
      "Target": "root",
      "Table": "",
      "Fields": [
        {"Target": "name", "Column": "name"},
        {"Target": "version", "Column": "version"},
        {"Target": "connected", "Column": "connected"},
        {"Target": "status", "Column": "status"},
        {"Target": "statusMessage", "Column": "statusMessage"},
        {"Target": "lastSeenAt", "Column": "lastSeenAt"}
      ]
    }
  ],
  "Wires": [
    {"SenderID": "reload", "Signal": "Clicked", "Command": "refresh"}
  ]
}`
