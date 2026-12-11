package main

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"

	"example.com/omni/plugin"
)

// Card and page views: the wiki plugin owns its drafts UI as served
// glimmer files. Each kind is a <kind>.glimmer.go file in pages/ (cards/
// holds future repeatable units) — the same compilable-Go configuration
// garnish designs (Build + data vars, parsed with go/ast, never
// executed). Files are read from disk on every describe (edit the file,
// refresh the view - no rebuild). The views directory resolves
// ./cards and ./pages under the working directory,
// then cards and pages beside the plugin binary. A missing directory
// serves nothing - garnish renders its base view instead of rendering
// wrong.

// **invariant:** .glimmer.go files carry //go:build ignore so the plugin
// binary never compiles them — they are configuration garnish parses,
// not code this process runs.
func viewsDir() string {
	for _, name := range []string{"cards", "pages"} {
		if isDir(name) {
			if abs, err := filepath.Abs(name); err == nil {
				return abs
			}
			return name
		}
	}
	if exe, err := os.Executable(); err == nil {
		for _, name := range []string{"cards", "pages"} {
			if dir := filepath.Join(filepath.Dir(exe), name); isDir(dir) {
				return dir
			}
		}
	}
	return ""
}

func isDir(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

// loadViews reads every served kind's file and returns the valid ones.
// Invalid files are skipped with a log line rather than served broken.
func loadViews() []plugin.View {
	dir := viewsDir()
	if dir == "" {
		return nil
	}
	views, rejected := plugin.LoadViewsFromDir(dir)
	for kind, reasons := range rejected {
		log.Printf("wiki plugin: %s invalid: %s", kind, strings.Join(reasons, "; "))
	}
	return views
}

// viewsDescribe answers "wiki.views.describe" with the valid served
// sources, loaded fresh per call. View stays empty: the dialogs push rows
// and never fetch. A missing directory serves an empty envelope, never
// an error — garnish renders its base view instead of failing.
func viewsDescribe(ctx context.Context, body []byte) ([]byte, error) {
	return plugin.ServeViewsDescribe(loadViews())(ctx, body)
}
