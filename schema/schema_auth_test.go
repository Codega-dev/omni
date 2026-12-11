// Package schema_test pins the account-kind vocabulary: Users.kind is the
// discriminator every auth decision reads (session verification, the API-key
// trust gate, group visibility, kind:human / kind:plugin workflow edges).
// See schema/core-auth.dsl and docs/kb/auth-and-identity.md.
package schema_test

import (
	"reflect"
	"testing"

	"example.com/omni/gen/parser"
)

// TestUsers_Kind pins the three account kinds and the default. A new value
// widens the CHECK (non-destructive, boot self-migrate applies it); dropping
// one would strand every account of that kind, and a default other than
// human would turn every sign-up into a robot.
func TestUsers_Kind(t *testing.T) {
	s, err := parser.ParseDir(".")
	if err != nil {
		t.Fatalf("schema does not parse: %v", err)
	}
	tbl, ok := s.Tables["Users"]
	if !ok {
		t.Fatal("no Users table in the schema — identity is engine core, see core-auth.dsl")
	}
	for i := range tbl.Fields {
		f := &tbl.Fields[i]
		if f.Name != "kind" {
			continue
		}
		if f.Type.Base != "enum" {
			t.Fatalf("Users.kind type = %q, want enum", f.Type.Base)
		}
		if want := []string{"human", "plugin", "service"}; !reflect.DeepEqual(f.Type.EnumValues, want) {
			t.Errorf("Users.kind values = %v, want %v", f.Type.EnumValues, want)
		}
		if f.Default != "'human'" {
			t.Errorf("Users.kind default = %q, want 'human'", f.Default)
		}
		if f.Nullable {
			t.Error("Users.kind must not be nullable")
		}
		return
	}
	t.Fatal("Users has no kind column")
}
