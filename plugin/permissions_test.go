package plugin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A bare invoke name parses to a grant the engine never matches: the engine
// authorizes handler:<name>. The parser refuses it at load and names the fix
// (regression: plan 62 shipped "invoke git.read" in the wiki manifest).
func TestParsePermissions_InvokeNeedsHandlerResource(t *testing.T) {
	_, err := ParsePermissions([]byte("read tickets\ninvoke git.read\n"))
	if err == nil {
		t.Fatal("a bare invoke name was accepted")
	}
	if !strings.Contains(err.Error(), "line 2") || !strings.Contains(err.Error(), "invoke handler:git.read") {
		t.Errorf("error = %q, want the line and the corrected grant", err)
	}
	grants, err := ParsePermissions([]byte("invoke handler:git.read\n"))
	if err != nil {
		t.Fatalf("handler resource refused: %v", err)
	}
	if len(grants) != 1 || grants[0] != (Grant{Action: "invoke", Resource: "handler:git.read"}) {
		t.Errorf("grants = %+v", grants)
	}
}

// Every manifest omni ships must parse: a manifest that fails at load takes
// its plugin down at registration.
func TestShippedManifestsParse(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join("..", "plugins", "*", "permissions.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) == 0 {
		t.Fatal("no shipped manifests found under ../plugins")
	}
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ParsePermissions(raw); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
}
