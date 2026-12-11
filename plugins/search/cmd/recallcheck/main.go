// Command recallcheck measures how much of the exact top 10 the search
// plugin's pgvector query finds.
//
// It samples N stored embeddings as queries and, for each, compares the top 10
// of search.PGClient.KNNQuery (binary-quantized HNSW candidates, exact cosine
// re-rank) with the top 10 of an exact scan (ORDER BY embedding <=> $1 with
// index scans off). It prints mean recall@10 and the worst query. It reads the
// database only: it files nothing and changes nothing.
//
// The database URL comes from the plugin's ini the way the plugin finds it
// (SEARCH_DATABASE_URL, per-dev overlay over the dev file over the shipped
// file), so it checks the same database the plugin serves.
//
// Usage, from plugins/search or the omni root:
//
//	go run ./cmd/recallcheck [-n 200] [-repo-dir DIR] [-project NAME]
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni-plugin-search/internal/search"
	"example.com/omni/plugin"
)

// topK is the cut recall is measured at.
const topK = 10

func main() {
	n := flag.Int("n", 200, "number of stored embeddings to sample as queries")
	repoDir := flag.String("repo-dir", "", "omni checkout to read configs/ from (default: search from the working directory)")
	project := flag.String("project", "", "dev project name (selects the per-project default database)")
	flag.Parse()

	dsn := databaseURL(*repoDir, *project)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		log.Fatalf("recallcheck: connect: %v", err)
	}
	defer pool.Close()

	rep, err := measure(ctx, pool, *n)
	if err != nil {
		log.Fatalf("recallcheck: %v", err)
	}
	rep.print(os.Stdout)
}

// databaseURL resolves SEARCH_DATABASE_URL from the plugin's ini layers, with
// the plugin's own default when none sets it.
func databaseURL(repoDir, project string) string {
	prod := "/etc/omni/search-plugin.ini"
	overlays := append(plugin.RepoConfigBase(repoDir, "search-plugin.local.ini"),
		"configs/search-plugin.local.ini", "../../configs/search-plugin.local.ini")
	devs := append(plugin.RepoConfigBase(repoDir, "search-plugin.dev.ini"),
		"configs/search-plugin.dev.ini", "../../configs/search-plugin.dev.ini")
	bases := append(plugin.RepoConfigBase(repoDir, "search-plugin.ini"),
		"configs/search-plugin.ini", "../../configs/search-plugin.ini")
	files := plugin.ResolveIniFiles(prod, overlays, devs, bases)
	values := plugin.ReadConfigMerged(files.Read...)
	if v := strings.TrimSpace(values["SEARCH_DATABASE_URL"]); v != "" {
		return v
	}
	return plugin.ProjectDatabaseURL("postgres://postgres:postgres@localhost/omni_search?sslmode=disable", project, "search")
}

// report is the outcome of one measurement.
type report struct {
	Queries   int
	Mean      float64
	Worst     float64
	WorstRepo string
	WorstDoc  string
	WorstIdx  int
}

func (r report) print(w *os.File) {
	fmt.Fprintf(w, "queries sampled: %d\n", r.Queries)
	if r.Queries == 0 {
		fmt.Fprintln(w, "no stored embeddings to sample")
		return
	}
	fmt.Fprintf(w, "mean recall@%d: %.4f\n", topK, r.Mean)
	fmt.Fprintf(w, "worst query: recall@%d %.2f (repo %s, doc %s, chunk %d)\n",
		topK, r.Worst, r.WorstRepo, r.WorstDoc, r.WorstIdx)
}

type chunkID struct {
	repo, doc string
	idx       int
}

// measure samples up to n stored embeddings from pool's database and compares
// KNNQuery against an exact scan for each. It only reads.
func measure(ctx context.Context, pool *pgxpool.Pool, n int) (report, error) {
	type sample struct {
		id  chunkID
		vec []float32
	}
	rows, err := pool.Query(ctx, `
		SELECT repo_id, doc_id, chunk_index, embedding::text
		FROM   search_chunks WHERE embedding IS NOT NULL
		ORDER  BY random() LIMIT $1`, n)
	if err != nil {
		return report{}, fmt.Errorf("sample embeddings: %w", err)
	}
	var samples []sample
	for rows.Next() {
		var s sample
		var lit string
		if err := rows.Scan(&s.id.repo, &s.id.doc, &s.id.idx, &lit); err != nil {
			rows.Close()
			return report{}, err
		}
		if s.vec, err = parseVec(lit); err != nil {
			rows.Close()
			return report{}, err
		}
		samples = append(samples, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return report{}, err
	}

	var repoIDs []string
	repoRows, err := pool.Query(ctx, `SELECT DISTINCT repo_id FROM search_chunks WHERE embedding IS NOT NULL ORDER BY 1`)
	if err != nil {
		return report{}, err
	}
	for repoRows.Next() {
		var id string
		if err := repoRows.Scan(&id); err != nil {
			repoRows.Close()
			return report{}, err
		}
		repoIDs = append(repoIDs, id)
	}
	repoRows.Close()

	pg := search.NewPGClient(pool)
	rep := report{Queries: len(samples), Worst: 2}
	var sum float64
	for _, s := range samples {
		got, err := pg.KNNQuery(ctx, repoIDs, nil, s.vec, topK)
		if err != nil {
			return report{}, err
		}
		// KNNQuery keeps up to k per repo; the overall top k is the best k
		// of those, by score.
		sort.SliceStable(got, func(i, j int) bool { return got[i].Score > got[j].Score })
		if len(got) > topK {
			got = got[:topK]
		}
		want, err := exactTop(ctx, pool, repoIDs, s.vec)
		if err != nil {
			return report{}, err
		}
		recall := 1.0
		if len(want) > 0 {
			in := make(map[chunkID]bool, len(want))
			for _, w := range want {
				in[w] = true
			}
			hit := 0
			for _, g := range got {
				if in[chunkID{g.RepoID, g.DocID, g.ChunkIndex}] {
					hit++
				}
			}
			recall = float64(hit) / float64(len(want))
		}
		sum += recall
		if recall < rep.Worst {
			rep.Worst, rep.WorstRepo, rep.WorstDoc, rep.WorstIdx = recall, s.id.repo, s.id.doc, s.id.idx
		}
	}
	if len(samples) > 0 {
		rep.Mean = sum / float64(len(samples))
	} else {
		rep.Worst = 0
	}
	return rep, nil
}

// exactTop is the exact top-k by cosine distance, with index scans off so the
// planner scans every row. It applies the same visibility predicate KNNQuery
// does for a caller holding no principals.
func exactTop(ctx context.Context, pool *pgxpool.Pool, repoIDs []string, vec []float32) ([]chunkID, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL enable_indexscan = off; SET LOCAL enable_bitmapscan = off`); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `
		SELECT sc.repo_id, sc.doc_id, sc.chunk_index
		FROM   search_chunks sc
		JOIN   search_documents sd ON sd.repo_id = sc.repo_id AND sd.doc_id = sc.doc_id
		WHERE  sc.repo_id = ANY($2) AND sc.embedding IS NOT NULL
		  AND  (sd.doc_principals = '{}' OR sd.doc_principals && '{}')
		ORDER  BY sc.embedding <=> $1::halfvec
		LIMIT  $3`, formatVec(vec), repoIDs, topK)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []chunkID
	for rows.Next() {
		var c chunkID
		if err := rows.Scan(&c.repo, &c.doc, &c.idx); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func formatVec(v []float32) string {
	parts := make([]string, len(v))
	for i, f := range v {
		parts[i] = strconv.FormatFloat(float64(f), 'g', -1, 32)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func parseVec(lit string) ([]float32, error) {
	lit = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(lit), "["), "]")
	parts := strings.Split(lit, ",")
	out := make([]float32, len(parts))
	for i, p := range parts {
		f, err := strconv.ParseFloat(strings.TrimSpace(p), 32)
		if err != nil {
			return nil, fmt.Errorf("parse embedding: %w", err)
		}
		out[i] = float32(f)
	}
	return out, nil
}
