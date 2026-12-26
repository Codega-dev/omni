package main

import (
	"embed"

	"example.com/omni/plugin"
)

// Card and page views: the git plugin owns its About view as a served
// glimmer file. The git.glimmer.go file lives in pages/ — the same
// compilable-Go configuration garnish designs (Build + data vars, parsed
// with go/ast, never executed). It is built in, because the package installs
// the program alone; a plugin run from its source reads the file on every
// describe (edit the file, refresh the tab - no rebuild).
//
// The About view is display-only by design: round 1 is fully static
// authored content, so it binds nothing and wires nothing. Live figures
// arrive in a later round once the pushed-row data story is decided.
//
// **invariant:** .glimmer.go files carry //go:build ignore so the plugin
// binary never compiles them — they are configuration garnish parses.
//
//go:embed pages/*.glimmer.go
var shippedViews embed.FS

// serveGitViews answers "git.views.describe".
var serveGitViews = plugin.ServeShippedViews("git", shippedViews)
