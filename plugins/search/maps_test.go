package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"example.com/omni-plugin-search/internal/db"
	"example.com/omni-plugin-search/internal/dbtest"
	"example.com/omni-plugin-search/internal/projection"
	"example.com/omni-plugin-search/internal/search"
)

// mapTestServer indexes 4 invented matters of 15 passages each: three in the
// public repository orchard, two of them under de/, and one of those in a
// document for one group only; the fourth in the repository vault, which
// belongs to a group.
func mapTestServer(t *testing.T) (*server, [][]float32) {
	t.Helper()
	srv := toolTestServer(t, nil)
	ctx := context.Background()
	for _, r := range []db.Repo{
		{RepoID: "orchard", DisplayName: "Orchard", BaseURL: "https://wiki.example"},
		{RepoID: "vault", DisplayName: "Vault", AllowedGroups: []string{"g-vault"}},
	} {
		if err := srv.db.InsertRepo(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	vecs := dbtest.ClusteredVectors(11, 60, 4)
	for c, d := range []db.DocRecord{
		{RepoID: "orchard", DocID: "en/apples.md"},
		{RepoID: "orchard", DocID: "de/birnen.md"},
		{RepoID: "orchard", DocID: "de/geheim.md", DocPrincipals: []string{"group:g-secret"}},
		{RepoID: "vault", DocID: "keys.md"},
	} {
		putMapDoc(t, srv, d, vecs, c)
	}
	srv.queryEmbedder = fixedEmbedder{vec: vecs[0]} // the middle of the apples
	return srv, vecs
}

func putMapDoc(t *testing.T, srv *server, d db.DocRecord, vecs [][]float32, cluster int) {
	t.Helper()
	var chunks []search.IndexDoc
	for i := 0; i < 15; i++ {
		chunks = append(chunks, search.IndexDoc{
			RepoID: d.RepoID, DocID: d.DocID, Path: d.DocID, ChunkIndex: i,
			SectionTitle: fmt.Sprintf("Section %d", i), Content: fmt.Sprintf("Passage %d of %s. %s", i, d.DocID, strings.Repeat("long ", 100)),
			Embedding: vecs[cluster+4*i],
		})
	}
	d.SourceType, d.ContentHash, d.ChunkCount = "markdown", "h", len(chunks)
	if err := srv.pgSearch.ReplaceDocument(context.Background(), d, chunks, nil); err != nil {
		t.Fatal(err)
	}
}

type mapHandler func(context.Context, []byte) ([]byte, error)

func callMap[T any](t *testing.T, ctx context.Context, h mapHandler, body string) T {
	t.Helper()
	raw, err := h(ctx, []byte(body))
	if err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func waitMap(t *testing.T, srv *server, body string) mapStatus {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if st := callMap[mapStatus](t, context.Background(), srv.mapStatus, body); !st.Building {
			return st
		}
	}
	t.Fatal("the build does not end")
	return mapStatus{}
}

type mapAnswer struct {
	Total, Next int
	Repos       []mapRepo
	Points      []mapPoint
}

// TestMap follows one map: none, built, read, a text placed on it, out of date.
func TestMap(t *testing.T) {
	srv, vecs := mapTestServer(t)
	ctx := toolTestIdent()
	if st := callMap[mapStatus](t, ctx, srv.mapStatus, `{}`); st.Built || st.Building {
		t.Fatalf("before the first build: %+v", st)
	}
	if _, err := srv.mapPoints(ctx, []byte(`{}`)); err == nil {
		t.Error("points of a map that is not there")
	}
	if st := callMap[mapStatus](t, ctx, srv.mapBuild, `{}`); !st.Building || st.Built {
		t.Errorf("asked to build: %+v", st)
	}
	st := waitMap(t, srv, `{}`)
	if !st.Built || st.Chunks != 30 || st.Corpus != 30 || st.Changed != 0 || st.Error != "" {
		t.Fatalf("built: %+v", st)
	}

	got := callMap[mapAnswer](t, ctx, srv.mapPoints, `{}`)
	if got.Total != 30 || len(got.Points) != 30 || got.Next != 0 {
		t.Fatalf("%d of %d points, next %d; want the 30 that anybody may see", len(got.Points), got.Total, got.Next)
	}
	p := got.Points[0]
	if p.RepoID == "" || p.Path != p.DocID || !strings.HasPrefix(p.Title, "Section") || len(p.Excerpt) != mapExcerpt {
		t.Errorf("point %+v", p)
	}

	place := callMap[struct{ X, Y, Z, Radius float64 }](t, ctx, srv.mapPlace, `{"text": "about apples"}`)
	in := map[string]int{}
	for _, p := range got.Points {
		d := math.Sqrt(math.Pow(float64(p.X)-place.X, 2) + math.Pow(float64(p.Y)-place.Y, 2) + math.Pow(float64(p.Z)-place.Z, 2))
		if d <= place.Radius {
			in[p.DocID]++
		}
	}
	if in["en/apples.md"] < 7 || in["de/birnen.md"] > in["en/apples.md"] {
		t.Errorf("round the text about apples lie %v", in)
	}

	// A document written again is a change, and the map stays to be seen.
	putMapDoc(t, srv, db.DocRecord{RepoID: "orchard", DocID: "en/apples.md"}, vecs, 0)
	if st := callMap[mapStatus](t, ctx, srv.mapStatus, `{}`); st.Changed != 15 || !st.Built {
		t.Errorf("after a document changed: %+v", st)
	}
	if err := srv.db.DeleteDoc(context.Background(), "orchard", "en/apples.md"); err != nil {
		t.Fatal(err)
	}
	if got := callMap[mapAnswer](t, ctx, srv.mapPoints, `{}`); got.Total != 15 {
		t.Errorf("%d points after a document went, want 15", got.Total)
	}
}

// TestMap_ShowsWhatASearchWould covers db.MapPoints' invariant: nobody learns
// from a map of a passage no search would show them.
func TestMap_ShowsWhatASearchWould(t *testing.T) {
	srv, _ := mapTestServer(t)
	callMap[mapStatus](t, context.Background(), srv.mapBuild, `{}`)
	waitMap(t, srv, `{}`)
	for name, c := range map[string]struct {
		ctx   context.Context
		total int
		repos int
	}{
		"nobody":                {context.Background(), 30, 1},
		"a stranger":            {toolTestIdent(), 30, 1},
		"one of the document's": {toolTestIdent("g-secret"), 45, 1},
		"one of the vault's":    {toolTestIdent("g-vault"), 45, 2},
	} {
		got := callMap[mapAnswer](t, c.ctx, srv.mapPoints, `{}`)
		if got.Total != c.total || len(got.Points) != c.total || len(got.Repos) != c.repos {
			t.Errorf("%s: %d points, %d repositories; want %d and %d", name, got.Total, len(got.Repos), c.total, c.repos)
		}
		if st := callMap[mapStatus](t, c.ctx, srv.mapStatus, `{}`); st.Chunks != c.total || st.Corpus != c.total || st.Changed != 0 {
			t.Errorf("%s: the status counts %+v, want %d", name, st, c.total)
		}
	}
}

// TestMap_OfAFolder: a folder, as a language has, is a map of its own.
func TestMap_OfAFolder(t *testing.T) {
	srv, _ := mapTestServer(t)
	ctx := toolTestIdent("g-secret")
	callMap[mapStatus](t, ctx, srv.mapBuild, `{"path": "de"}`)
	waitMap(t, srv, `{"path": "/de/"}`)
	if st := callMap[mapStatus](t, ctx, srv.mapStatus, `{"path": "/de/"}`); st.Chunks != 30 {
		t.Fatalf("the map of de/: %+v", st)
	}
	for _, p := range callMap[mapAnswer](t, ctx, srv.mapPoints, `{"path": "de"}`).Points {
		if !strings.HasPrefix(p.Path, "de/") {
			t.Errorf("%s is on the map of de/", p.Path)
		}
	}
	for _, other := range []string{`{}`, `{"path": "d"}`, `{"repos": ["orchard"]}`} {
		if st := callMap[mapStatus](t, ctx, srv.mapStatus, other); st.Built {
			t.Errorf("%s has the map of de/", other)
		}
	}
	if _, err := srv.mapBuild(ctx, []byte(`{"path": "de\n\nx"}`)); err == nil {
		t.Error("a path that could be another scope's is taken")
	}
}

// TestMap_OneBuildAtATime covers mapBuilds' invariant, and that a build of one
// scope does not look like one of another.
func TestMap_OneBuildAtATime(t *testing.T) {
	srv, _ := mapTestServer(t)
	ctx := context.Background()
	srv.maps.running, srv.maps.key, srv.maps.done = true, db.MapScope{Path: "de"}.Key(), 0.4
	if st := callMap[mapStatus](t, ctx, srv.mapStatus, `{"path": "de"}`); !st.Building || st.Done != 0.4 || st.Busy {
		t.Errorf("its own status: %+v", st)
	}
	if st := callMap[mapStatus](t, ctx, srv.mapStatus, `{}`); st.Building || !st.Busy {
		t.Errorf("another's status: %+v", st)
	}
	if _, err := srv.mapBuild(ctx, []byte(`{}`)); err == nil {
		t.Error("a second build began")
	}
	if st := callMap[mapStatus](t, ctx, srv.mapBuild, `{"path": "de"}`); !st.Building || st.Done != 0.4 {
		t.Errorf("the same asked twice: %+v", st)
	}
}

func TestMap_SaysWhyABuildFailed(t *testing.T) {
	srv, _ := mapTestServer(t)
	callMap[mapStatus](t, context.Background(), srv.mapBuild, `{"path": "nowhere"}`)
	if st := waitMap(t, srv, `{"path": "nowhere"}`); st.Built || st.Error != projection.ErrTooFew.Error() {
		t.Errorf("a folder with nothing in it: %+v", st)
	}
}

// TestMapVectors_Samples: above the limit the same even share is taken each
// time.
func TestMapVectors_Samples(t *testing.T) {
	srv, _ := mapTestServer(t)
	a, v, total, err := srv.db.MapVectors(context.Background(), db.MapScope{}, 20)
	if err != nil || len(a) != 20 || len(v) != 20 || len(v[0]) != dbtest.Dim || total != 60 {
		t.Fatalf("%d of %d, %v", len(a), total, err)
	}
	b, _, _, _ := srv.db.MapVectors(context.Background(), db.MapScope{}, 20)
	docs := map[string]bool{}
	for i := range a {
		if a[i] != b[i] {
			t.Fatal("two samples differ")
		}
		docs[a[i].DocID] = true
	}
	if len(docs) != 4 {
		t.Errorf("the sample has %d of 4 documents", len(docs))
	}
	// A sampled map does not count what it left out as changed.
	points := make([]projection.Point, len(a))
	if err := srv.db.SaveMap(context.Background(), db.MapScope{}, a, points, total, time.Now()); err != nil {
		t.Fatal(err)
	}
	if info, err := srv.db.MapInfo(context.Background(), db.MapScope{}, db.MapViewer{Repos: []string{"orchard", "vault"}, Principals: []string{"group:g-secret"}}); err != nil || info.Changed != 0 || info.Corpus != 60 {
		t.Errorf("a sampled map: %+v, %v", info, err)
	}
}

// A repository whose readers another plugin's grant decides is on the map only for
// who holds the grant: its allowed_groups are empty, which without a grant means
// everybody.
func TestMapViewer_readGrant(t *testing.T) {
	srv := toolTestServer(t, nil)
	if err := srv.db.InsertRepo(context.Background(), db.Repo{RepoID: "ledger", DisplayName: "Ledger", ReadHandler: "wiki.page", ReadGroup: "g-ledger"}); err != nil {
		t.Fatal(err)
	}
	for _, may := range []bool{true, false} {
		srv.mayInvoke = func(context.Context, string, string) (bool, error) { return may, nil }
		who, repos, err := srv.mapViewer(toolTestIdent())
		if err != nil {
			t.Fatal(err)
		}
		if seen := len(repos) == 1 && len(who.Repos) == 1; seen != may {
			t.Errorf("may read %v: repositories %v", may, who.Repos)
		}
	}
}
