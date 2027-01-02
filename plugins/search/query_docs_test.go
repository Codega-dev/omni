package main

import (
	"slices"
	"testing"

	"example.com/omni-plugin-search/internal/dbtest"
	"example.com/omni-plugin-search/internal/search"
)

// Each kind of query answers its whole k from the documents a filter leaves.
func TestQueryWithinDocuments(t *testing.T) {
	s := toolTestServer(t, nil)
	vec := dbtest.ClusteredVectors(7, 1, 1)[0]
	for _, d := range []string{"a", "b", "c"} {
		dbtest.Seed(t, s.db, "r", d, nil, [][]float32{vec})
	}
	pg := s.pgSearch
	for name, c := range map[string]struct {
		f    search.DocFilter
		want []string
	}{
		"all":       {search.DocFilter{}, []string{"a", "b", "c"}},
		"only":      {search.DocFilter{Only: []string{"b", "z"}}, []string{"b"}},
		"none":      {search.DocFilter{Only: []string{}}, nil},
		"except":    {search.DocFilter{Except: []string{"a"}}, []string{"b", "c"}},
		"both ways": {search.DocFilter{Only: []string{"a", "b"}, Except: []string{"a"}}, []string{"b"}},
	} {
		in := pg.Within(c.f)
		repos, all := []string{"r"}, []string{"*"}
		for mode, run := range map[string]func() ([]search.KNNResult, error){
			"knn":      func() ([]search.KNNResult, error) { return in.KNNQuery(t.Context(), repos, all, vec, 9) },
			"text":     func() ([]search.KNNResult, error) { return in.BM25Query(t.Context(), repos, all, "chunk", 9) },
			"per repo": func() ([]search.KNNResult, error) { return in.BM25QueryPerRepo(t.Context(), repos, all, "chunk", 9) },
		} {
			res, err := run()
			if err != nil {
				t.Fatalf("%s %s: %v", name, mode, err)
			}
			var got []string
			for _, r := range res {
				got = append(got, r.DocID)
			}
			slices.Sort(got)
			if !slices.Equal(got, c.want) {
				t.Errorf("%s %s: %q, want %q", name, mode, got, c.want)
			}
		}
	}
}
