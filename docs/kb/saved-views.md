# Saved views

A saved view is a screen written as text. An AI client writes it, stores it in
the `SavedViews` table, and garnish opens it (Data, then the **Views** tab).
Omni stores the text and never runs it; garnish parses it without executing it,
so a view can only describe a layout, which lists to show and which button
refreshes. Read this page before writing one.

## The file

A saved view is one `.glimmer.go` file, the same format garnish designs pages in:

- It starts with `//go:build ignore` so it is never compiled, then `package views`.
- It declares a type (`type Notes struct{}`) and a `Build` method on it that lays
  out the widgets: `SetLayout`, `inputs.NewLabel`, `inputs.NewTree`,
  `inputs.NewButton`, `AddChild`. Every widget gets a unique id, and the ids are
  how the bindings below name them.
- It ends with a `<Name>Bindings` const (any name ending in `Bindings`) whose
  value is a string of JSON: the data half that `Build` cannot express.

The file may be up to 256 KiB. A file garnish cannot parse is shown with the
reasons it was rejected, so the author can fix it; it never half-renders.

## The Bindings JSON

| Key | What it holds |
| --- | --- |
| `Datasets` | Lists: `{"Name", "Target", "Table", "Columns"}`. `Target` is the id of a `Tree` in `Build`; `Table` is the table to list (a group table is `<handle>_<Table>`); `Columns` are the camelCase column names, one tree column each. |
| `Records` | Scopes that bind a container's labels and inputs to columns: `{"Target", "Table", "Fields": [{"Target", "Column"}]}`. A scope with `"Table": ""` is push-only, and a saved view has no host pushing rows, so prefer `Datasets`. |
| `Series` | Charts over a series query: `{"Target", "QueryField", "FilterColumn", "FilterValue", "SpanDays", "BucketHours", "Aggregate", "GoalValue"}`. `Target` is a chart id. |
| `Wires` | Buttons to commands: `{"SenderID", "Signal", "Command"}`. |

## What renders live, and what does not

A view renders as designed. The live half is limited, and anything outside the
limits still draws but does nothing:

- Lists bind to `Tree` widgets only, with no filters, and are **read-only**: the
  viewer cannot edit, add or delete a row from a saved view.
- Record fields fill `Label`, `TextInput`, `Editor` and `ComboBox` widgets.
- Series bind to charts.
- Wires install on `Button` and `Card` (`Clicked`) and on `Tree` (`RowClicked`,
  `Activated`). Any other sender or signal is ignored.
- `refresh` is the **only** command. It reloads the view. Every other command
  id, including any dotted plugin id such as `mci.decide`, does nothing. A button
  labelled "Save" saves nothing.
- A constructor garnish does not know is rejected with a reason. The staging
  widgets that ticket pages use are not available to a saved view.

## What opening a view can and cannot do

A view runs with the **viewer's** token, as every garnish binding does, so it
shows only what the viewer could already read; omni enforces permissions. It
cannot write, and it cannot call a plugin.

## Worked example

This file lists the `acme_Notes` table (a table in the `acme` group's fragment)
with a heading and a refresh button. It is tested: garnish parses it with no
rejection reasons.

```go
//go:build ignore

package views

import (
	"github.com/ricochet2200/glimmer/inputs"
	"github.com/ricochet2200/glimmer/layout"
	"github.com/ricochet2200/glimmer/theme"
)

// Notes lists the acme_Notes table with a heading and a refresh button.
type Notes struct{}

func (notes *Notes) Build() {
	notes.SetLayout(layout.NewVerticalLayout(theme.Active().Tokens.Space(2)))
	heading := inputs.NewLabel("heading", "Recent notes")
	notes.AddChild(heading)
	list := inputs.NewTree("list")
	notes.AddChild(list)
	reload := inputs.NewButton("reload", "Refresh")
	notes.AddChild(reload)

	// Wires
	reload.SubscribeClicked(func() { notes.refresh() })
}

func (notes *Notes) refresh() {}

const NotesBindings = `{
  "Datasets": [
    {"Name": "notes", "Target": "list", "Table": "acme_Notes", "Columns": ["title", "status"]}
  ],
  "Wires": [
    {"SenderID": "reload", "Signal": "Clicked", "Command": "refresh"}
  ]
}`
```

## Publishing

Publish with `mutate`, the same tool that writes any row. The view belongs to a
group you are in, so give its `groupId`; `name` is how the view is addressed and
is unique within the group, and `title` is what the list shows. Put the file in
`source`:

```graphql
mutation {
  createSavedViews(input: {
    groupId: "1f3e…"
    name: "recent-notes"
    title: "Recent notes"
    source: "//go:build ignore\n\npackage views\n…"
  }) { id name }
}
```

Pass the source as a GraphQL variable when it is long, so the newlines and
quotes need no escaping. To change a view, `updateSavedViews` with its `id`;
to remove one, `deleteSavedViews`. Read views back with `query`:
`savedViews { id name title updatedAt }`.

## Writing views that behave

- Write for the person who will open it, and reference only tables they can read.
- Never put an API key or a session token in a view. A view needs neither: it
  runs as whoever opens it.
- A program you generate that talks to omni must sign the user in and use their
  token. It must never embed an API key or this session's token.
