package search_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"example.com/omni-plugin-search/internal/dbtest"
	"example.com/omni-plugin-search/internal/search"
)

func keywordDocs(repo, doc, content string) []search.IndexDoc {
	return []search.IndexDoc{{RepoID: repo, DocID: doc, ChunkIndex: 0, Content: content}}
}

func TestBM25QueryPerRepo(t *testing.T) {
	d := dbtest.Open(t)
	ctx := context.Background()
	pg := search.NewPGClient(d.Pool())
	for _, r := range []string{"prose", "code", "misc"} {
		register(t, d, r)
	}
	put := func(repo, doc, content string, principals []string) {
		t.Helper()
		if err := pg.ReplaceDocument(ctx, record(repo, doc, "h-"+doc, 1, principals), keywordDocs(repo, doc, content), nil); err != nil {
			t.Fatal(err)
		}
	}
	// Distinct densities give distinct scores, so ordering is unambiguous.
	for i := 1; i <= 6; i++ {
		put("prose", "p"+string(rune('0'+i)), strings.Repeat("widget ", 7-i)+"plain words", nil)
	}
	put("prose", "secret", strings.Repeat("widget ", 20), []string{"user:boss"})
	put("code", "c1", "func widget() { filler filler filler filler filler filler }", nil)
	put("code", "c2", "widget widget filler filler filler filler filler filler filler filler", nil)
	put("misc", "m1", "a widget among many other words of no particular interest here at all", nil)

	repos := []string{"prose", "code", "misc"}
	callers := []string{"*"}
	const k = 3

	global, err := pg.BM25Query(ctx, repos, callers, "widget", k)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range global {
		if r.RepoID != "prose" {
			t.Fatalf("setup: prose should fill the global top %d, got %+v", k, global)
		}
	}

	got, err := pg.BM25QueryPerRepo(ctx, repos, callers, "widget", k)
	if err != nil {
		t.Fatal(err)
	}
	by := map[string][]search.KNNResult{}
	for i, r := range got {
		by[r.RepoID] = append(by[r.RepoID], r)
		if i > 0 && got[i-1].RepoID > r.RepoID {
			t.Fatalf("rows not ordered by repo: %v then %v", got[i-1].RepoID, r.RepoID)
		}
	}
	for _, r := range repos {
		if len(by[r]) == 0 {
			t.Fatalf("repo %s has no hit: %+v", r, got)
		}
		if len(by[r]) > k {
			t.Fatalf("repo %s has %d rows, want <= %d", r, len(by[r]), k)
		}
		for i := 1; i < len(by[r]); i++ {
			if by[r][i].Score > by[r][i-1].Score {
				t.Fatalf("repo %s not ordered by score: %+v", r, by[r])
			}
		}
		alone, err := pg.BM25Query(ctx, []string{r}, callers, "widget", k)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(by[r], alone) {
			t.Errorf("repo %s: per-repo rows %+v != BM25Query alone %+v", r, by[r], alone)
		}
	}
	if by["code"][0].DocID != "c2" || by["misc"][0].DocID != "m1" {
		t.Errorf("best hits wrong: code=%+v misc=%+v", by["code"], by["misc"])
	}

	// The principal predicate hides the restricted document, and shows it
	// to its holder.
	for _, r := range got {
		if r.DocID == "secret" {
			t.Fatalf("restricted document leaked: %+v", r)
		}
	}
	boss, err := pg.BM25QueryPerRepo(ctx, repos, []string{"*", "user:boss"}, "widget", k)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range boss {
		found = found || r.DocID == "secret"
	}
	if !found {
		t.Fatalf("holder of user:boss does not see the restricted document: %+v", boss)
	}
}

// A blank query returns nothing and never reaches the pool (nil here, so a
// query would panic).
func TestBM25QueryPerRepoBlank(t *testing.T) {
	pg := search.NewPGClient(nil)
	for _, q := range []string{"", "   ", "\t\n"} {
		res, err := pg.BM25QueryPerRepo(context.Background(), []string{"a"}, []string{"*"}, q, 5)
		if err != nil || res != nil {
			t.Fatalf("query %q: res=%v err=%v", q, res, err)
		}
	}
}
