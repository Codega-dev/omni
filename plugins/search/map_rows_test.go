package main

import (
	"context"
	"strings"
	"testing"

	"example.com/omni-plugin-search/internal/db"
	"example.com/omni/plugin"
)

// TestMapRows is what the page of the map shows of one from none to built.
func TestMapRows(t *testing.T) {
	srv, _ := mapTestServer(t)
	ctx := toolTestIdent()
	state := func() mapState { return callMap[mapState](t, ctx, srv.mapStatus, `{"rows": true}`) }
	if st := state(); st.Has || !st.None || st.Action != "Build the map" || st.Offered || !st.Idle || st.About != "" || st.Again != 0 {
		t.Errorf("before the first build: %+v", st)
	}
	points := func(window string) plugin.Rows {
		return callMap[plugin.Rows](t, ctx, srv.mapPoints, `{"rows": true`+window+`}`)
	}
	if got := points(""); got.Total != 0 || got.Rows == nil {
		t.Errorf("points of a map that is not there: %+v", got)
	}
	callMap[mapStatus](t, ctx, srv.mapBuild, `{}`)
	waitMap(t, srv, `{}`)
	st := state()
	if !st.Has || st.None || st.Action != "" || !st.Offered || !strings.HasPrefix(st.About, "30 passages · built ") || st.BuiltAt == "" {
		t.Errorf("built: %+v", st)
	}

	first, rest := points(`, "limit": 20`), points(`, "offset": 20, "limit": 20`)
	if len(first.Rows) != 20 || len(rest.Rows) != 10 || first.Total != 30 || first.Version == "" || first.Version != rest.Version {
		t.Fatalf("%d and %d rows of %d, versions %q and %q", len(first.Rows), len(rest.Rows), first.Total, first.Version, rest.Version)
	}
	r := first.Rows[0]
	if !strings.HasPrefix(r.Label, "Section") || r.Key == first.Rows[1].Key || r.Record["group"] == "" || !strings.HasSuffix(r.Record["href"].(string), "/"+r.Record["path"].(string)) {
		t.Errorf("a row is %+v", r)
	}

	// Nobody sees more of it than a search would show them, and is told so.
	if got := callMap[mapState](t, context.Background(), srv.mapStatus, `{"rows": true, "path": "nowhere"}`); !got.None {
		t.Errorf("a part that has no map: %+v", got)
	}
}

func TestMapGroups(t *testing.T) {
	one := []db.MapPlace{{RepoID: "a", Folder: "docs/en/fruit"}, {RepoID: "a", Folder: "docs/en"}, {RepoID: "a", Folder: "docs/en/trees/old"}}
	repos := []db.Repo{{RepoID: "a", DisplayName: "Orchard"}, {RepoID: "b"}}
	for _, c := range []struct {
		places           []db.MapPlace
		repo, file, want string
	}{
		{one, "a", "docs/en/fruit/apple.md", "fruit"},
		{one, "a", "/docs/en/trees/old/oak.md", "trees"},
		{one, "a", "docs/en/start.md", "Top level"},
		{append(one, db.MapPlace{RepoID: "b"}), "a", "docs/en/fruit/apple.md", "Orchard"},
		{append(one, db.MapPlace{RepoID: "b"}), "b", "x.md", "b"},
	} {
		if got := mapGroups(c.places, repos)(c.repo, c.file); got != c.want {
			t.Errorf("%s of %s is in %q, want %q", c.file, c.repo, got, c.want)
		}
	}
}

func TestMapStatus_inWords(t *testing.T) {
	for want, st := range map[string]mapStatus{
		"5 of 9 passages, an even sample · built Mar 2, 11:30 · 1 new or changed since": {Built: true, BuiltAt: "2026-03-02T10:30:00Z", Chunks: 5, Corpus: 9, Changed: 1},
		"building, 40%":              {Building: true, Done: .4},
		"another map is being built": {Busy: true},
	} {
		if got := st.about(plugin.Window{Zone: "Europe/Paris"}); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
	if b := (mapStatus{Error: "no room"}).blank(); b.Hint != "no room" || b.Action == "" {
		t.Errorf("after a failure: %+v", b)
	}
}
