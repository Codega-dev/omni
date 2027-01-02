package main

import (
	"embed"

	"example.com/omni/plugin"
)

// Card and page views: the search plugin owns its card view as a served
// glimmer file. The search.glimmer.go file lives in cards/ — the same
// compilable-Go configuration garnish designs (Build + data vars, parsed
// with go/ast, never executed). It is built in, because the package installs
// the program alone; a plugin run from its source reads the file on every
// describe (edit the file, refresh the card - no rebuild).
//
// The card view is display-only by design: every field binds 1:1 to a
// column of the plugin's registration row, which the host pushes (a
// push-only record scope - no fetch, no commands beyond the host's own
// refresh). What it shows is what the server already knows.
//
// **invariant:** .glimmer.go files carry //go:build ignore so the plugin
// binary never compiles them — they are configuration garnish parses.
//
//go:embed cards/*.glimmer.go
//go:embed pages/*.glimmer.go
var shippedViews embed.FS

// serveSearchViews answers "search.views.describe". The card pushes the
// registration row and never fetches; the pages (pages/) ask the handlers that
// their bindings name.
var serveSearchViews = plugin.ServeShippedViews("search", shippedViews)
