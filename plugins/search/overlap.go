package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"math/bits"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"example.com/omni-plugin-search/internal/embed"
	"example.com/omni/plugin"
)

const (
	// maxOverlapChunks bounds one comparison of everything with everything: it is
	// a second of work at 20,000 passages and grows with the square.
	maxOverlapChunks  = 40_000
	overlapSimilarity = 0.92
	maxOverlapGroups  = 200
	overlapExcerpt    = 400
)

// passage is one chunk as overlap compares it.
type passage struct {
	DocID   string `json:"doc_id"`
	Path    string `json:"path"`
	Title   string `json:"title"` // of its section
	Anchor  string `json:"anchor,omitempty"`
	Excerpt string `json:"excerpt"`

	text   string
	vector []float32 // of length 1
	bits   []uint64  // the signs of vector
}

// overlapGroup is passages that say nearly the same, each like at least one other.
type overlapGroup struct {
	Similarity float64 `json:"similarity"` // of the two that are most alike
	// FiguresDiffer: two passages alike do not have the same numbers in them, so
	// they may contradict each other.
	FiguresDiffer bool      `json:"figures_differ"`
	Passages      []passage `json:"passages"`
}

// overlap serves search.overlap { repo_id, min_similarity? }: what one repo says more
// than once. It compares the vectors the index has, so it asks no model anything and
// what is still waiting for a vector is not in it. Two passages of one document are not
// reported.
func (s *server) overlap(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		RepoID        string  `json:"repo_id"`
		MinSimilarity float64 `json:"min_similarity"`
		Rows          bool    `json:"rows"`  // ready to show, for the page overlap (upkeep_rows.go)
		Repos         bool    `json:"repos"` // which repositories the page can ask about
		plugin.Window
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if req.Repos {
		rows, err := s.repoRows(ctx)
		if err != nil {
			return nil, err
		}
		return jsonOK(rows)
	}
	if req.MinSimilarity == 0 {
		req.MinSimilarity = overlapSimilarity
	}
	if req.MinSimilarity < 0.5 || req.MinSimilarity > 1 {
		return nil, fmt.Errorf("search.overlap: min_similarity is from 0.5 to 1")
	}
	repo, err := s.db.GetRepo(ctx, req.RepoID)
	if err != nil || !s.seer(ctx)(repo) {
		return nil, plugin.Refusef(plugin.CodeNotFound, "no repo %q", req.RepoID)
	}
	var count, waiting int
	if err := s.db.Pool().QueryRow(ctx, `SELECT count(embedding), count(*) - count(embedding) FROM search_chunks WHERE repo_id = $1`,
		req.RepoID).Scan(&count, &waiting); err != nil {
		return nil, err
	}
	if count > maxOverlapChunks {
		return nil, fmt.Errorf("search.overlap: %d passages are too many to compare; %d is the most", count, maxOverlapChunks)
	}
	id, hasID := plugin.IdentityFromContext(ctx)
	rows, err := s.db.Pool().Query(ctx, `SELECT c.doc_id, c.path, c.section_title, c.section_anchor, c.content, c.embedding::real[]
		FROM search_chunks c JOIN search_documents d USING (repo_id, doc_id)
		WHERE c.repo_id = $1 AND c.embedding IS NOT NULL AND (d.doc_principals = '{}' OR d.doc_principals && $2)
		ORDER BY c.path, c.chunk_index`, req.RepoID, callerPrincipals(id, hasID))
	if err != nil {
		return nil, err
	}
	all, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (p passage, err error) {
		err = row.Scan(&p.DocID, &p.Path, &p.Title, &p.Anchor, &p.text, &p.vector)
		return p, err
	})
	if err != nil {
		return nil, fmt.Errorf("read the passages: %w", err)
	}
	groups, err := overlapping(ctx, all, req.MinSimilarity)
	if err != nil {
		return nil, err
	}
	total := len(groups)
	if req.Rows {
		return jsonOK(overlapRows(groups[:min(total, maxOverlapGroups)], total, len(all), waiting, req.Window))
	}
	return jsonOK(map[string]any{"groups": groups[:min(total, maxOverlapGroups)], "total": total, "passages": len(all), "waiting": waiting})
}

// overlapping groups the passages of different documents whose vectors are at least
// least alike (cosine), the largest groups first.
func overlapping(ctx context.Context, all []passage, least float64) ([]overlapGroup, error) {
	for i := range all {
		all[i].prepare()
	}
	most := mostBitsApart(least)
	root := make([]int, len(all)) // union-find
	for i := range root {
		root[i] = i
	}
	find := func(i int) int {
		for root[i] != i {
			root[i] = root[root[i]]
			i = root[i]
		}
		return i
	}
	type pair struct {
		a, b  int
		alike float64
	}
	var pairs []pair
	for a := range all {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		for b := a + 1; b < len(all); b++ {
			if all[a].DocID == all[b].DocID || bitsApart(all[a].bits, all[b].bits) > most {
				continue
			}
			if alike := dot(all[a].vector, all[b].vector); alike >= least {
				pairs = append(pairs, pair{a, b, alike})
				root[find(a)] = find(b)
			}
		}
	}
	members := map[int][]int{}
	for i := range all {
		members[find(i)] = append(members[find(i)], i)
	}
	groups := map[int]*overlapGroup{}
	for _, p := range pairs {
		r := find(p.a)
		g := groups[r]
		if g == nil {
			g = &overlapGroup{}
			for _, i := range members[r] {
				g.Passages = append(g.Passages, all[i])
			}
			groups[r] = g
		}
		g.Similarity = max(g.Similarity, math.Round(p.alike*1000)/1000)
		g.FiguresDiffer = g.FiguresDiffer || !slices.Equal(figures(all[p.a].text), figures(all[p.b].text))
	}
	out := []overlapGroup{}
	for g := range maps.Values(groups) {
		out = append(out, *g)
	}
	slices.SortFunc(out, func(a, b overlapGroup) int {
		return cmp.Or(cmp.Compare(len(b.Passages), len(a.Passages)), cmp.Compare(b.Similarity, a.Similarity), cmp.Compare(a.Passages[0].Path, b.Passages[0].Path))
	})
	return out, nil
}

// prepare sets what the comparison goes by, and the excerpt.
func (p *passage) prepare() {
	length := math.Sqrt(dot(p.vector, p.vector))
	p.bits = make([]uint64, (len(p.vector)+63)/64)
	for i, v := range p.vector {
		if length > 0 {
			p.vector[i] = float32(float64(v) / length)
		}
		if v > 0 {
			p.bits[i/64] |= 1 << (i % 64)
		}
	}
	p.Excerpt = strings.TrimSpace(p.text)
	if len(p.Excerpt) > overlapExcerpt {
		cut := overlapExcerpt
		for !utf8.RuneStart(p.Excerpt[cut]) {
			cut--
		}
		p.Excerpt = p.Excerpt[:cut] + "…"
	}
}

// mostBitsApart is how many signs of two vectors may differ when they are at least
// least alike. The share that differs is about their angle over half a turn; twice
// that lets the ones through that are further off than most. It only saves
// multiplications: what passes is compared exactly.
func mostBitsApart(least float64) int {
	return int(2 * math.Acos(least) / math.Pi * embed.Dims)
}

func bitsApart(a, b []uint64) int {
	if len(a) != len(b) {
		return math.MaxInt // of another model
	}
	n := 0
	for i := range a {
		n += bits.OnesCount64(a[i] ^ b[i])
	}
	return n
}

func dot(a, b []float32) float64 {
	var sum float64
	for i := range a {
		sum += float64(a[i]) * float64(b[i])
	}
	return sum
}

var figure = regexp.MustCompile(`\d+(?:[.,]\d+)*`)

// figures are the numbers in a text, each once, sorted.
func figures(text string) []string {
	found := figure.FindAllString(text, -1)
	slices.Sort(found)
	return slices.Compact(found)
}
