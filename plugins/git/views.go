package main

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"

	"example.com/omni/plugin"
)

// Card and page views: the git plugin owns its About view as a served
// glimmer file. The git.glimmer.go file lives in pages/ — the same
// compilable-Go configuration garnish designs (Build + data vars, parsed
// with go/ast, never executed) — read from disk on every describe (edit
// the file, refresh the tab - no rebuild). The views directory resolves
// ./cards and ./pages under the working directory,
// then cards and pages beside the plugin binary. A missing directory
// serves nothing - garnish renders its base view instead of rendering
// wrong.
//
// The About view is display-only by design: round 1 is fully static
// authored content, so it binds nothing and wires nothing. Live figures
// arrive in a later round once the pushed-row data story is decided.
//
// **invariant:** .glimmer.go files carry //go:build ignore so the plugin
// binary never compiles them — they are configuration garnish parses.
func gitViewsDir() string {
	for _, name := range []string{"cards", "pages"} {
		if isGitViewsDir(name) {
			if abs, err := filepath.Abs(name); err == nil {
				return abs
			}
			return name
		}
	}
	if exe, err := os.Executable(); err == nil {
		for _, name := range []string{"cards", "pages"} {
			if dir := filepath.Join(filepath.Dir(exe), name); isGitViewsDir(dir) {
				return dir
			}
		}
	}
	return ""
}

func isGitViewsDir(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

// loadGitViews reads the served view file and returns it. Invalid files
// are skipped with a log line rather than served broken.
func loadGitViews() []plugin.View {
	dir := gitViewsDir()
	if dir == "" {
		return nil
	}
	views, rejected := plugin.LoadViewsFromDir(dir)
	for kind, reasons := range rejected {
		log.Printf("git plugin: %s invalid: %s", kind, strings.Join(reasons, "; "))
	}
	return views
}

// serveGitViews answers "git.views.describe" with the valid served docs,
// loaded fresh per call.
func serveGitViews(ctx context.Context, body []byte) ([]byte, error) {
	return plugin.ServeViewsDescribe(loadGitViews())(ctx, body)
}
