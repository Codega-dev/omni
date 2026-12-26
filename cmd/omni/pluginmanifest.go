package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The dev build manifest: how the supervisor builds and runs one plugin
// directory under `omni dev`. A directory with a go.mod needs no manifest
// — the Go convention below covers it. A directory with a plugin.json
// overrides the build command, the program to start, and the watched
// paths, which is what lets a non-Go plugin (a Rust binary, a script)
// run under the same build-then-run supervision.

// devPluginSpec resolves where one roster plugin's sources live: the
// source dir to build+run, the service-account email its key is issued
// to, and any extra env for the child. Empty fields fall back to the
// convention in devSpecFor.
type devPluginSpec struct {
	dir   string
	email string
	env   []string
}

// devSpecFor resolves how dev runs name: sources build from
// plugins/<name> (each official plugin is its own Go module there, with
// a replace directive to the repo root) and the key is issued to the
// same service-account email production uses, so dev reuses the same
// users rows. A new official plugin needs no supervisor change to run
// under `omni dev`: enabling it on the plugins page is enough.
func devSpecFor(name string) devPluginSpec {
	return devPluginSpec{
		dir:   "plugins/" + name,
		email: "plugin-" + name + "@localhost",
	}
}

// devRunnable reports whether spec names a buildable plugin directory:
// the directory must exist under the repo checkout and carry a go.mod
// (the Go convention) or a plugin.json (an explicit dev manifest). A
// name with neither here (an external plugin, a future name) is a
// standing manual-start, reported once via the "manual: no dev command"
// state — never a build failure on retry backoff.
func devRunnable(spec devPluginSpec) bool {
	srcDir := filepath.Join(supervisorRepoDir(), spec.dir)
	return checkoutPluginBuildable(srcDir)
}

// checkoutPluginBuildable reports whether dir holds dev-buildable
// plugin sources: a go.mod for the Go convention, or a plugin.json
// declaring an explicit build. The discovery scan and devRunnable
// share it so a directory is discovered exactly when it is runnable.
func checkoutPluginBuildable(dir string) bool {
	if st, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil && !st.IsDir() {
		return true
	}
	if st, err := os.Stat(filepath.Join(dir, "plugin.json")); err == nil && !st.IsDir() {
		return true
	}
	return false
}

// devSpec is how the supervisor builds and runs one plugin directory:
// the build argv (run in the plugin directory with OMNI_DEV_OUT set to
// the supervisor's temp binary path), the program to start (empty means
// $OMNI_DEV_OUT), and the watch list (paths relative to the plugin
// directory whose modification triggers a rebuild; empty means the
// whole directory). isGo marks the Go convention, whose build failures
// may carry the "go mod tidy" hint.
type devSpec struct {
	build []string
	run   string
	watch []string
	isGo  bool
}

// goDefaultWatch is what a manifest-less Go plugin rebuilds on: its
// sources, its module files, and the manifests built into it. Anything else in
// the directory (docs, fixtures) never triggers a rebuild.
var goDefaultWatch = []string{"**/*.go", "go.mod", "go.sum", "permissions.txt", "roles.txt"}

// pluginManifestFile is the optional plugins/<name>/plugin.json dev
// manifest: only the dev section matters to the supervisor; other keys
// are a plugin's own business and ignored here.
type pluginManifestFile struct {
	Name string            `json:"name"`
	Dev  *pluginDevSection `json:"dev"`
}

// pluginDevSection declares a non-Go dev build: the build argv (run in
// the plugin directory with OMNI_DEV_OUT set), the program to start
// (relative to the plugin directory, defaulting to $OMNI_DEV_OUT), and
// the watched paths (relative, defaulting to the whole directory).
type pluginDevSection struct {
	Build []string `json:"build"`
	Run   string   `json:"run"`
	Watch []string `json:"watch"`
}

// loadDevSpec reads how to build and run the plugin in dir: the
// manifest override when plugin.json declares a dev section, otherwise
// the Go convention when a go.mod is present. It reports whether the
// directory is runnable at all — neither file means a standing
// manual-start, not an error. A manifest whose dev section declares an
// empty build is an error naming the field.
func loadDevSpec(dir string) (devSpec, bool, error) {
	if raw, err := os.ReadFile(filepath.Join(dir, "plugin.json")); err == nil {
		var m pluginManifestFile
		if err := json.Unmarshal(raw, &m); err != nil {
			return devSpec{}, true, fmt.Errorf("plugin.json: %v", err)
		}
		if m.Dev == nil {
			return goDefaultOrNotRunnable(dir)
		}
		if len(m.Dev.Build) == 0 {
			return devSpec{}, true, fmt.Errorf("plugin.json: dev.build must not be empty")
		}
		run := strings.TrimSpace(m.Dev.Run)
		if run != "" && !filepath.IsAbs(run) {
			run = filepath.Join(dir, run)
			if abs, err := filepath.Abs(run); err == nil {
				run = abs
			}
		}
		return devSpec{build: m.Dev.Build, run: run, watch: m.Dev.Watch}, true, nil
	} else if !os.IsNotExist(err) {
		return devSpec{}, false, fmt.Errorf("plugin.json: %v", err)
	}
	return goDefaultOrNotRunnable(dir)
}

// goDefaultOrNotRunnable is the manifest-less path: the Go convention
// when a go.mod is present, otherwise not runnable.
func goDefaultOrNotRunnable(dir string) (devSpec, bool, error) {
	if st, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil && !st.IsDir() {
		return devSpec{
			build: []string{"go", "build", "-o", "$OMNI_DEV_OUT", "."},
			run:   "",
			watch: goDefaultWatch,
			isGo:  true,
		}, true, nil
	}
	return devSpec{}, false, nil
}

// expandDevOut renders a loaded build argv for one build: every
// $OMNI_DEV_OUT (or ${OMNI_DEV_OUT}) reference becomes the
// supervisor's temp binary path. The build also runs with OMNI_DEV_OUT
// set, so commands that read it from the environment agree.
func expandDevOut(build []string, out string) []string {
	expanded := make([]string, len(build))
	for i, arg := range build {
		arg = strings.ReplaceAll(arg, "${OMNI_DEV_OUT}", out)
		arg = strings.ReplaceAll(arg, "$OMNI_DEV_OUT", out)
		expanded[i] = arg
	}
	return expanded
}
