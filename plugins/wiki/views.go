package main

import (
	"context"
	"embed"
	"io/fs"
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
// executed). In development files are read from disk on every describe (edit
// the file, refresh the view - no rebuild). The views directory resolves
// ./cards and ./pages under the working directory,
// then cards and pages beside the plugin binary. Without one, as in an
// installed package, the files built into the binary are served.

// shippedPages are the views this binary was built with: its package installs
// the binary and no files beside it.
//
//go:embed pages/*.glimmer.go
var shippedPages embed.FS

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

// loadViews reads every served kind's file and returns the valid ones: those of
// viewsDir, else the shipped ones. Invalid files are skipped with a log line
// rather than served broken.
func loadViews() []plugin.View {
	if dir := viewsDir(); dir != "" {
		views, rejected := plugin.LoadViewsFromDir(dir)
		for kind, reasons := range rejected {
			log.Printf("wiki plugin: %s invalid: %s", kind, strings.Join(reasons, "; "))
		}
		if len(views) > 0 {
			return views
		}
	}
	return shippedViews()
}

// shippedViews are the views in shippedPages, by kind. That all of them are
// valid is TestShippedViews_ServedWithNoFiles's to say.
func shippedViews() []plugin.View {
	entries, err := fs.ReadDir(shippedPages, "pages")
	if err != nil {
		log.Printf("wiki plugin: shipped views: %v", err)
	}
	var views []plugin.View
	for _, e := range entries {
		kind, ok := plugin.ViewFileKind(e.Name())
		raw, err := fs.ReadFile(shippedPages, "pages/"+e.Name())
		if !ok || err != nil {
			log.Printf("wiki plugin: shipped view %s: %v", e.Name(), err)
			continue
		}
		views = append(views, plugin.View{Kind: kind, Source: string(raw)})
	}
	return views
}

// viewsDescribe answers "wiki.views.describe" with the valid served
// sources, loaded fresh per call. View stays empty: the dialogs push rows
// and never fetch. It is never an error.
func viewsDescribe(ctx context.Context, body []byte) ([]byte, error) {
	return plugin.ServeViewsDescribe(loadViews())(ctx, body)
}
