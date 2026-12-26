package plugin

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
)

// What a plugin ships beside its code (permissions.txt, roles.txt, and the views
// in cards/ and pages/) is built into its program with go:embed: a package installs
// the program alone, and a file that is not there would silently be an empty
// manifest, or no views.
//
// One rule says which copy counts, for all of them: the files of the plugin's own
// source, when the program runs from there, so that an edit needs no rebuild; else
// the copy built in. No other folder is looked at. What lies beside an installed
// program or in the directory a service works in (for the git plugin, its cache) is
// not the plugin's.

// AnnounceManifest sets the manifest p announces when it registers, from the
// permissions.txt and roles.txt built into the program (nil for a file the plugin
// does not have). The same files in the plugin's source come first, when the program
// runs from there. One of those that does not parse is logged, and the built-in copy
// is announced.
//
// **On error:** a built-in file does not parse, and p is unchanged. Do not run p
// then: to announce no manifest erases the one the server has recorded, and with it
// the grants that the next approval of the plugin's schema keeps.
func (p *Plugin) AnnounceManifest(permissions, roles []byte) error {
	grants, gerr := manifestFile(p.Name, "permissions.txt", permissions, ParsePermissions)
	templates, rerr := manifestFile(p.Name, "roles.txt", roles, ParseRoles)
	if err := errors.Join(gerr, rerr); err != nil {
		return err
	}
	p.Permissions = grants
	p.SetRoles(templates)
	return nil
}

// manifestFile parses the file of that name in the plugin's source, else builtIn. A
// file that is in the source and not built in is left out in both: it would be
// announced in development and never by an installed plugin.
func manifestFile[T any](plugin, name string, builtIn []byte, parse func([]byte) ([]T, error)) ([]T, error) {
	if builtIn == nil {
		return nil, nil
	}
	if dir := sourceDir(); dir != "" {
		path := filepath.Join(dir, name)
		raw, err := os.ReadFile(path)
		if err == nil {
			var out []T
			if out, err = parse(raw); err == nil {
				return out, nil
			}
		}
		log.Printf("%s plugin: ERROR: %s cannot be used, announcing the copy built into the program: %v", plugin, path, err)
	}
	out, err := parse(builtIn)
	if err != nil {
		return nil, fmt.Errorf("the built-in %s: %w", name, err)
	}
	return out, nil
}

// ServeShippedViews is the "<name>.views.describe" handler of the plugin called name:
// it answers the views in cards/ and pages/ of its source when the program runs from
// there, read on every call (edit the file, refresh the view), else those of builtIn,
// the embed.FS of the same folders. A file that is not a valid view is logged and
// left out.
func ServeShippedViews(name string, builtIn fs.FS) HandleFunc {
	return func(ctx context.Context, body []byte) ([]byte, error) {
		var views []View
		if dir := sourceDir(); dir != "" {
			views = validViews(name, os.DirFS(dir))
		}
		if len(views) == 0 {
			views = validViews(name, builtIn)
		}
		return ServeViewsDescribe(views)(ctx, body)
	}
}

func validViews(name string, files fs.FS) []View {
	views, rejected := loadViews(files)
	for kind, reasons := range rejected {
		log.Printf("%s plugin: view %s invalid: %s", name, kind, strings.Join(reasons, "; "))
	}
	return views
}

// sourceDir is the folder of the running plugin's source, "" when it does not run
// from there: the working directory or the program's own, if its go.mod is that of
// the module the program was built from.
func sourceDir() string {
	info, ok := debug.ReadBuildInfo()
	if !ok || info.Main.Path == "" {
		return ""
	}
	var dirs []string
	if wd, err := os.Getwd(); err == nil {
		dirs = append(dirs, wd)
	}
	if exe, err := os.Executable(); err == nil {
		dirs = append(dirs, filepath.Dir(exe))
	}
	for _, dir := range dirs {
		if raw, err := os.ReadFile(filepath.Join(dir, "go.mod")); err == nil && moduleOf(raw) == info.Main.Path {
			return dir
		}
	}
	return ""
}

// moduleOf is the module path a go.mod declares.
func moduleOf(gomod []byte) string {
	for line := range strings.Lines(string(gomod)) {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "module" {
			return strings.Trim(f[1], `"`)
		}
	}
	return ""
}
