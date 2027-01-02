package backend

import (
	"testing"

	"example.com/omni/plugin"
)

// omniClient is the plugin's client to the server at url, holding key.
func omniClient(t *testing.T, url, key string) *plugin.Client {
	t.Helper()
	c, err := plugin.NewClient(plugin.Credentials{Endpoint: url + "/query", APIKey: key})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestStoresImplementWhatTheyDeclare proves As answers for every capability a
// store declares, and for no other.
func TestStoresImplementWhatTheyDeclare(t *testing.T) {
	git, err := NewGitContentSource(omniClient(t, "http://localhost:1", "key"), "")
	if err != nil {
		t.Fatal(err)
	}
	as := map[Capability]func(Store) bool{
		CapReader:     func(s Store) bool { _, ok := As[Reader](s, CapReader); return ok },
		CapVersions:   func(s Store) bool { _, ok := As[Versions](s, CapVersions); return ok },
		CapCommit:     func(s Store) bool { _, ok := As[Committer](s, CapCommit); return ok },
		CapDrafts:     func(s Store) bool { _, ok := As[Drafter](s, CapDrafts); return ok },
		CapPublish:    func(s Store) bool { _, ok := As[Publisher](s, CapPublish); return ok },
		CapDraftFiles: func(s Store) bool { _, ok := As[DraftFiles](s, CapDraftFiles); return ok },
		CapTimes:      func(s Store) bool { _, ok := As[Times](s, CapTimes); return ok },
		CapBlobs:      func(s Store) bool { _, ok := As[Blobs](s, CapBlobs); return ok },
	}
	for _, c := range []struct {
		store Store
		want  int
	}{{git, len(as)}, {InFolder(git, "docs"), len(as)}, {InFolder(NewServerContentSource(omniClient(t, "http://localhost:1", "key")), "docs"), 1}, {NewServerContentSource(omniClient(t, "http://localhost:1", "key")), 1}, {nil, 0}} {
		var declared []Capability
		if c.store != nil {
			declared = c.store.Capabilities()
		}
		if len(declared) != c.want {
			t.Errorf("%T declares %v, want %d", c.store, declared, c.want)
		}
		got := 0
		for _, ok := range as {
			if ok(c.store) {
				got++
			}
		}
		if got != c.want {
			t.Errorf("%T: As answers %d capabilities, want %d", c.store, got, c.want)
		}
	}
	// Declared is what counts, not what the type happens to implement.
	if _, ok := As[Versions](git, "none"); ok {
		t.Error("As answered an undeclared capability")
	}
}
