package schema_test

import (
	"os"
	"path/filepath"
	"testing"

	"example.com/omni/gen/ir"
	"example.com/omni/gen/parser"
)

// TestNoShippedChannelIsOpen: an open channel admits every signed-in account,
// whatever its roles, as a listener and as a publisher. No channel omni or one of
// its plugins ships carries anything meant for all of them.
func TestNoShippedChannelIsOpen(t *testing.T) {
	core, err := filepath.Glob("*.dsl")
	if err != nil {
		t.Fatal(err)
	}
	fragments, err := filepath.Glob("../plugins/*/*.dsl")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, file := range append(core, fragments...) {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range parser.SplitBlocks(raw) {
			if b.Kind != "channel" {
				continue
			}
			s, err := parser.Parse(file, []byte(b.Text))
			if err != nil || len(s.Channels) != 1 {
				t.Fatalf("%s: channel %s: %+v, %v", file, b.Name, s.Channels, err)
			}
			seen[s.Channels[0].Name] = true
			if s.Channels[0].Access == ir.ChannelOpen {
				t.Errorf("%s: channel %s is open", file, b.Name)
			}
		}
	}
	for _, name := range []string{"doc.*", "doc.wiki.*", "wiki.changed", "chat.*"} {
		if !seen[name] {
			t.Errorf("channel %s was not found among %v", name, seen)
		}
	}
}
