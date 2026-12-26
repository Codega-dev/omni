package main

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestLoadDevSpec_GoDefault: a directory with only a go.mod builds with
// the Go convention — no manifest needed.
func TestLoadDevSpec_GoDefault(t *testing.T) {
	spec, ok, err := loadDevSpec(filepath.Join("testdata", "plugins", "goonly"))
	if err != nil {
		t.Fatalf("loadDevSpec: %v", err)
	}
	if !ok {
		t.Fatal("loadDevSpec = not runnable, want the Go default spec")
	}
	if want := []string{"go", "build", "-o", "$OMNI_DEV_OUT", "."}; !reflect.DeepEqual(spec.build, want) {
		t.Errorf("build = %v, want %v", spec.build, want)
	}
	if spec.run != "" {
		t.Errorf("run = %q, want empty (default $OMNI_DEV_OUT)", spec.run)
	}
	if want := []string{"**/*.go", "go.mod", "go.sum", "permissions.txt", "roles.txt"}; !reflect.DeepEqual(spec.watch, want) {
		t.Errorf("watch = %v, want %v", spec.watch, want)
	}
	if !spec.isGo {
		t.Error("isGo = false, want true for the Go convention (the tidy hint)")
	}
}

// TestLoadDevSpec_Manifest: a plugin.json dev section overrides the
// build, the program to start (resolved relative to the plugin
// directory), and the watched paths.
func TestLoadDevSpec_Manifest(t *testing.T) {
	dir := filepath.Join("testdata", "plugins", "cargoish")
	spec, ok, err := loadDevSpec(dir)
	if err != nil {
		t.Fatalf("loadDevSpec: %v", err)
	}
	if !ok {
		t.Fatal("loadDevSpec = not runnable, want the manifest spec")
	}
	if want := []string{"cargo", "build", "--release"}; !reflect.DeepEqual(spec.build, want) {
		t.Errorf("build = %v, want %v", spec.build, want)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(abs, "target", "release", "omni-ears-plugin"); spec.run != want {
		t.Errorf("run = %q, want %q (resolved relative to the plugin dir)", spec.run, want)
	}
	if want := []string{"src", "Cargo.toml"}; !reflect.DeepEqual(spec.watch, want) {
		t.Errorf("watch = %v, want %v", spec.watch, want)
	}
	if spec.isGo {
		t.Error("isGo = true, want false for a manifest build")
	}
}

// TestLoadDevSpec_Neither: a directory with neither file is not
// runnable — the standing manual-start, not an error.
func TestLoadDevSpec_Neither(t *testing.T) {
	_, ok, err := loadDevSpec(filepath.Join("testdata", "plugins", "empty"))
	if err != nil {
		t.Fatalf("loadDevSpec: %v", err)
	}
	if ok {
		t.Error("loadDevSpec = runnable, want not runnable (neither go.mod nor plugin.json)")
	}
}

// TestLoadDevSpec_EmptyBuild: a manifest with an empty build names the
// field in the error instead of failing obscurely at exec time.
func TestLoadDevSpec_EmptyBuild(t *testing.T) {
	_, _, err := loadDevSpec(filepath.Join("testdata", "plugins", "badbuild"))
	if err == nil {
		t.Fatal("loadDevSpec = nil error, want the dev.build error")
	}
	if !strings.Contains(err.Error(), "dev.build") {
		t.Errorf("error = %q, want it to name dev.build", err)
	}
}

// TestDevRunnable: a go.mod or a plugin.json is buildable; neither is
// a manual-start.
func TestDevRunnable(t *testing.T) {
	// devRunnable resolves under the repo checkout; these fixtures are
	// the same shape, exercised through the shared predicate instead.
	for dir, want := range map[string]bool{
		filepath.Join("testdata", "plugins", "goonly"):   true,
		filepath.Join("testdata", "plugins", "cargoish"): true,
		filepath.Join("testdata", "plugins", "empty"):    false,
	} {
		if got := checkoutPluginBuildable(dir); got != want {
			t.Errorf("checkoutPluginBuildable(%q) = %v, want %v", dir, got, want)
		}
	}
}

// TestExpandDevOut: the build template's output placeholder renders to
// the supervisor's temp binary path in both spellings.
func TestExpandDevOut(t *testing.T) {
	got := expandDevOut([]string{"go", "build", "-o", "$OMNI_DEV_OUT", "."}, "/tmp/omni-dev-git")
	if want := []string{"go", "build", "-o", "/tmp/omni-dev-git", "."}; !reflect.DeepEqual(got, want) {
		t.Errorf("expanded = %v, want %v", got, want)
	}
	got = expandDevOut([]string{"sh", "-c", "build --out=${OMNI_DEV_OUT}"}, "/tmp/x")
	if want := []string{"sh", "-c", "build --out=/tmp/x"}; !reflect.DeepEqual(got, want) {
		t.Errorf("expanded = %v, want %v", got, want)
	}
}
