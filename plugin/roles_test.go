package plugin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestParseRoles_WorkedExample pins the accounting shape from the plan:
// section headers name tenant roles, grants are action+resource, and bare
// invoke names normalize to handler resources.
func TestParseRoles_WorkedExample(t *testing.T) {
	raw := []byte(`
[accounting_user]
read invoices
write invoices
invoke accounting.list
invoke accounting.post

[accounting_admin]
read invoices
write invoices
delete invoices
invoke accounting.*
`)
	roles, err := ParseRoles(raw)
	if err != nil {
		t.Fatalf("ParseRoles: %v", err)
	}
	if len(roles) != 2 || roles[0].Name != "accounting_user" || roles[1].Name != "accounting_admin" {
		t.Fatalf("roles = %+v", roles)
	}
	if len(roles[0].Grants) != 4 || len(roles[1].Grants) != 4 {
		t.Fatalf("grants = %+v", roles)
	}
	if roles[0].Grants[2] != (Grant{Action: "invoke", Resource: "handler:accounting.list"}) {
		t.Errorf("bare invoke not normalized: %+v", roles[0].Grants[2])
	}
	if roles[1].Grants[3] != (Grant{Action: "invoke", Resource: "handler:accounting.*"}) {
		t.Errorf("wildcard invoke not normalized: %+v", roles[1].Grants[3])
	}
}

func TestParseRoles_Errors(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want string
	}{
		{"grant before section", "read invoices\n", "before any"},
		{"bad header", "[oops\nread invoices\n", "[name]"},
		{"bad grant", "[a]\nread\n", "<action> <resource>"},
		{"empty section", "[a]\n[b]\nread invoices\n", "no grants"},
	} {
		if _, err := ParseRoles([]byte(tc.raw)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
	if _, err := ParseRoles([]byte("# only comments\n")); err != nil {
		t.Errorf("comment-only file refused: %v", err)
	}
}

// Every roles.txt omni ships must parse: a template that fails at load
// takes its plugin's module enable down with it.
func TestShippedRoleTemplatesParse(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("..", "plugins", "*", "roles.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) == 0 {
		t.Fatal("no shipped role templates found under ../plugins")
	}
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		roles, err := ParseRoles(raw)
		if err != nil {
			t.Errorf("%s: %v", p, err)
			continue
		}
		for _, r := range roles {
			if len(r.Grants) == 0 {
				t.Errorf("%s: [%s] has no grants", p, r.Name)
			}
		}
	}
}

// TestRolesFromDir_MissingIsNil pins the absent-file contract: no
// roles.txt means no templates, never an error.
func TestRolesFromDir_MissingIsNil(t *testing.T) {
	dir := t.TempDir()
	roles, err := RolesFromDir(dir)
	if err != nil || roles != nil {
		t.Errorf("RolesFromDir(empty) = %v, %v; want nil, nil", roles, err)
	}
	path := filepath.Join(dir, "roles.txt")
	if err := os.WriteFile(path, []byte("[member]\nread invoices\n"), 0644); err != nil {
		t.Fatal(err)
	}
	roles, err = RolesFromDir(dir)
	if err != nil || len(roles) != 1 || roles[0].Name != "member" {
		t.Errorf("RolesFromDir = %+v, %v", roles, err)
	}
}
