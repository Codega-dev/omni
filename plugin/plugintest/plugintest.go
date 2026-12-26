// Package plugintest has the tests every plugin that ships files has in common.
package plugintest

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"example.com/omni/plugin"
)

// Manifest proves that a plugin installed as its program alone announces the whole
// permissions.txt and roles.txt of its source. It is given what the program was
// built with, nil for a file it does not have, and is called from the folder of the
// plugin's main package.
func Manifest(t *testing.T, permissions, roles []byte) {
	t.Helper()
	if _, err := os.Stat("permissions.txt"); err != nil {
		t.Fatal(err)
	}
	grants, err := plugin.LoadPermissions("permissions.txt")
	if err != nil {
		t.Fatal(err)
	}
	templates, err := plugin.LoadRoles("roles.txt")
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	var p plugin.Plugin
	if err := p.AnnounceManifest(permissions, roles); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(p.Permissions, grants) {
		t.Errorf("announces the grants %v, want %v", p.Permissions, grants)
	}
	if !reflect.DeepEqual(p.Roles, templates) {
		t.Errorf("announces the roles %v, want %v", p.Roles, templates)
	}
}

// Views proves that describe, the views handler of a plugin installed as its program
// alone, serves every view in cards/ and pages/ of its source, and that each is
// valid. It is called from the folder of the plugin's main package.
func Views(t *testing.T, describe plugin.HandleFunc) {
	t.Helper()
	want := map[string]string{}
	for _, dir := range []string{"cards", "pages"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.glimmer.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			raw, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			if reasons := plugin.ValidateGoSource(f, raw); len(reasons) > 0 {
				t.Errorf("%s: %s", f, strings.Join(reasons, "; "))
			}
			kind, _ := plugin.ViewFileKind(filepath.Base(f))
			want[kind] = string(raw)
		}
	}
	if len(want) == 0 {
		t.Fatal("no views in cards or pages")
	}
	t.Chdir(t.TempDir())
	raw, err := describe(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Views []struct{ Kind, Source string }
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, v := range out.Views {
		got[v.Kind] = v.Source
	}
	if !maps.Equal(got, want) {
		t.Errorf("serves %v, want the files of %v", slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
	}
}
