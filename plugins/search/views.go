package main

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"

	"example.com/omni/plugin"
)

// Card and page views: the search plugin owns its card view as a served
// glimmer file. The search.glimmer.go file lives in cards/ — the same
// compilable-Go configuration garnish designs (Build + data vars, parsed
// with go/ast, never executed) — read from disk on every describe (edit
// the file, refresh the card - no rebuild). The views directory resolves
// ./cards and ./pages under the working
// directory, then cards and pages beside the plugin binary.
// A missing directory serves
// nothing - garnish renders its base view instead of rendering wrong.
//
// The card view is display-only by design: every field binds 1:1 to a
// column of the plugin's registration row, which the host pushes (a
// push-only record scope - no fetch, no commands beyond the host's own
// refresh). What it shows is what the server already knows.
//
// **invariant:** .glimmer.go files carry //go:build ignore so the plugin
// binary never compiles them — they are configuration garnish parses.
func searchViewsDir() string {
	for _, name := range []string{"cards", "pages"} {
		if isSearchViewsDir(name) {
			if abs, err := filepath.Abs(name); err == nil {
				return abs
			}
			return name
		}
	}
	if exe, err := os.Executable(); err == nil {
		for _, name := range []string{"cards", "pages"} {
			if dir := filepath.Join(filepath.Dir(exe), name); isSearchViewsDir(dir) {
				return dir
			}
		}
	}
	return ""
}

func isSearchViewsDir(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

// loadSearchViews reads the served card file and returns it. Invalid
// files are skipped with a log line rather than served broken.
func loadSearchViews() []plugin.View {
	dir := searchViewsDir()
	if dir == "" {
		return nil
	}
	views, rejected := plugin.LoadViewsFromDir(dir)
	for kind, reasons := range rejected {
		log.Printf("search plugin: %s invalid: %s", kind, strings.Join(reasons, "; "))
	}
	return views
}

// serveSearchViews answers "search.views.describe" with the valid served
// docs, loaded fresh per call. Views stay empty: the card pushes the
// registration row and never fetches.
func serveSearchViews(ctx context.Context, body []byte) ([]byte, error) {
	return plugin.ServeViewsDescribe(loadSearchViews())(ctx, body)
}
