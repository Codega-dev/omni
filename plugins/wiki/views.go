package main

import (
	"embed"

	"example.com/omni/plugin"
)

// Card and page views: the wiki plugin owns its drafts UI as served
// glimmer files. Each kind is a <kind>.glimmer.go file in pages/ (cards/
// would hold repeatable units) — the same compilable-Go configuration
// garnish designs (Build + data vars, parsed with go/ast, never
// executed). They are built in, because the package installs the program
// alone; a plugin run from its source reads them on every describe (edit
// the file, refresh the view - no rebuild).
//
// **invariant:** .glimmer.go files carry //go:build ignore so the plugin
// binary never compiles them — they are configuration garnish parses,
// not code this process runs.
//
//go:embed pages/*.glimmer.go
var shippedViews embed.FS

// viewsDescribe answers "wiki.views.describe". View stays empty: the dialogs
// push rows and never fetch.
var viewsDescribe = plugin.ServeShippedViews("wiki", shippedViews)
