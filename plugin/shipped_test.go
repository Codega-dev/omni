package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
)

// inFolder makes a new working directory of files, being the source of this test's
// program when own, and returns what is logged.
func inFolder(t *testing.T, own bool, files map[string]string) *bytes.Buffer {
	t.Helper()
	dir := t.TempDir()
	module := "example.com/some-other-program"
	if own {
		module = "example.com/omni"
	}
	all := map[string]string{"go.mod": "// a comment\nmodule " + module + " // another\n\ngo 1.26\n"}
	for name, text := range files {
		all[name] = text
	}
	for name, text := range all {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &logged
}

// TestAnnounceManifest: an edit in the plugin's own source is announced without a
// rebuild, a file anywhere else is not the plugin's, and nothing that cannot be read
// makes the manifest empty.
func TestAnnounceManifest(t *testing.T) {
	const perms, roles = "read built\n", "[built]\nread built\n"
	for name, c := range map[string]struct {
		own    bool
		files  map[string]string
		grant  string
		role   string
		logged string
	}{
		"installed":             {grant: "built", role: "built"},
		"files of another":      {files: map[string]string{"permissions.txt": "write everything\n", "roles.txt": "[x]\nread x\n"}, grant: "built", role: "built"},
		"edited in the source":  {own: true, files: map[string]string{"permissions.txt": "read edited\n", "roles.txt": "[edited]\nread x\n"}, grant: "edited", role: "edited"},
		"nothing left of it":    {own: true, files: map[string]string{"permissions.txt": "# nothing\n", "roles.txt": roles}, role: "built"},
		"a grant does not read": {own: true, files: map[string]string{"permissions.txt": "read\n", "roles.txt": "[edited]\nread x\n"}, grant: "built", role: "edited", logged: "ERROR"},
		"a role does not read":  {own: true, files: map[string]string{"permissions.txt": "read edited\n", "roles.txt": "[x]\n"}, grant: "edited", role: "built", logged: "ERROR"},
		"no file in the source": {own: true, grant: "built", role: "built", logged: "ERROR"},
	} {
		t.Run(name, func(t *testing.T) {
			logged := inFolder(t, c.own, c.files)
			p := &Plugin{Name: "some"}
			if err := p.AnnounceManifest([]byte(perms), []byte(roles)); err != nil {
				t.Fatal(err)
			}
			var grant, role string
			for _, g := range p.Permissions {
				grant += g.Resource
			}
			for _, r := range p.Roles {
				role += r.Name
			}
			if grant != c.grant || role != c.role {
				t.Errorf("announces %q and %q, want %q and %q", grant, role, c.grant, c.role)
			}
			if got := logged.String(); (got == "") != (c.logged == "") || !strings.Contains(got, c.logged) {
				t.Errorf("logged %q, want %q", got, c.logged)
			}
		})
	}
}

// TestAnnounceManifest_Refuses: a program built with a file that does not parse says
// so, and does not go on with half a manifest or none.
func TestAnnounceManifest_Refuses(t *testing.T) {
	inFolder(t, false, nil)
	for _, c := range []struct{ perms, roles, want string }{
		{"read\n", "[a]\nread x\n", "permissions.txt"},
		{"read x\n", "read x\n", "roles.txt"},
	} {
		p := &Plugin{Permissions: []Grant{{Action: "read", Resource: "before"}}}
		err := p.AnnounceManifest([]byte(c.perms), []byte(c.roles))
		if err == nil || !strings.Contains(err.Error(), "the built-in "+c.want) {
			t.Errorf("%v, want one about %s", err, c.want)
		}
		if len(p.Permissions) != 1 || p.Roles != nil {
			t.Errorf("changed to %v, %v", p.Permissions, p.Roles)
		}
	}
}

// TestAnnounceManifest_NotBuiltIn: a file the program was not built with is not
// announced from the source either, where only the author would see it.
func TestAnnounceManifest_NotBuiltIn(t *testing.T) {
	inFolder(t, true, map[string]string{"permissions.txt": "read x\n", "roles.txt": "[a]\nread x\n"})
	p := &Plugin{}
	if err := p.AnnounceManifest([]byte("read x\n"), nil); err != nil || len(p.Permissions) != 1 || p.Roles != nil {
		t.Errorf("%v, %v, %v", p.Permissions, p.Roles, err)
	}
}

// TestServeShippedViews: the views of the plugin's own source, read on every call,
// else the built-in ones; never those of another folder, nor an invalid one.
func TestServeShippedViews(t *testing.T) {
	const view = "package views\n\nfunc (s *Status) Build() {}\n"
	const edited = view + "// edited\n"
	describe := ServeShippedViews("some", fstest.MapFS{
		"cards/row.glimmer.go": {Data: []byte(view)}, "pages/main.glimmer.go": {Data: []byte(view)}, "pages/broken.glimmer.go": {Data: []byte("package views\n")},
	})
	served := func() string {
		t.Helper()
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
		var got []string
		for _, v := range out.Views {
			if v.Source == edited {
				v.Kind += " edited"
			}
			got = append(got, v.Kind)
		}
		return strings.Join(got, ", ")
	}

	logged := inFolder(t, false, map[string]string{"pages/main.glimmer.go": edited})
	if got := served(); got != "main, row" || !strings.Contains(logged.String(), "view broken invalid") {
		t.Errorf("installed: %s\n%s", got, logged)
	}
	logged = inFolder(t, true, map[string]string{"pages/main.glimmer.go": view, "cards/bad.glimmer.go": "package views\n"})
	if got := served(); got != "main" || !strings.Contains(logged.String(), "view bad invalid") {
		t.Errorf("from the source: %s\n%s", got, logged)
	}
	if err := os.WriteFile("pages/main.glimmer.go", []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := served(); got != "main edited" {
		t.Errorf("after an edit: %s", got)
	}
	inFolder(t, true, nil)
	if got := served(); got != "main, row" {
		t.Errorf("a source without views: %s", got)
	}
}

// TestShippedFilesAreBuiltIn proves every plugin of this repo is built with the
// manifest and view files it has, and announces them by the one rule: its package
// installs the program alone, and a file left out would be missed without an error.
func TestShippedFilesAreBuiltIn(t *testing.T) {
	mods, err := filepath.Glob(filepath.Join("..", "plugins", "*", "go.mod"))
	if err != nil || len(mods) == 0 {
		t.Fatalf("%d plugins, %v", len(mods), err)
	}
	fromDir := regexp.MustCompile(`plugin\.(PermissionsFromDir|RolesFromDir|LoadViewsFromDir)\(`)
	for _, mod := range mods {
		dir := filepath.Dir(mod)
		var code strings.Builder
		sources, _ := filepath.Glob(filepath.Join(dir, "*.go"))
		for _, f := range sources {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			raw, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			code.Write(raw)
		}
		for file, uses := range map[string]string{
			"permissions.txt": "p.AnnounceManifest(permissionsTxt, ", "roles.txt": "p.AnnounceManifest(permissionsTxt, rolesTxt)",
			"cards/*.glimmer.go": "plugin.ServeShippedViews(", "pages/*.glimmer.go": "plugin.ServeShippedViews(",
		} {
			if found, _ := filepath.Glob(filepath.Join(dir, file)); len(found) == 0 {
				continue
			}
			if !strings.Contains(code.String(), "//go:embed "+file+"\n") || !strings.Contains(code.String(), uses) {
				t.Errorf("%s: %s is not built in with go:embed and given to %s", dir, file, uses)
			}
		}
		if m := fromDir.FindString(code.String()); m != "" {
			t.Errorf("%s: %s) reads files an installed plugin does not have", dir, m)
		}
	}
}
