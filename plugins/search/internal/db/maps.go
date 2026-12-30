package db

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"example.com/omni-plugin-search/internal/projection"
)

// MapScope is the part of the corpus a map shows.
type MapScope struct {
	// Repos limits it to these repositories. Empty means all.
	Repos []string
	// Path limits it to the documents in this folder, "" to none. A corpus with
	// a folder per language has a map per language this way.
	Path string
}

// Key names the scope in the store. Two scopes have one key only when they are
// the same: a repository's id or a path cannot hold the characters between them.
func (s MapScope) Key() string {
	repos := slices.Clone(s.Repos)
	slices.Sort(repos)
	return strings.Join(slices.Compact(repos), "\n") + "\n\n" + s.folder()
}

// Check refuses a scope whose key would be another's.
func (s MapScope) Check() error {
	for _, v := range append(slices.Clone(s.Repos), s.Path) {
		if strings.ContainsAny(v, "\n\x00") {
			return fmt.Errorf("a repository or path with a line break in it")
		}
	}
	return nil
}

func (s MapScope) folder() string { return strings.Trim(s.Path, "/") }

// where is the scope's condition on a row c of search_chunks, with its
// arguments numbered from n.
func (s MapScope) where(n int) (string, []any) {
	repos := s.Repos
	if repos == nil {
		repos = []string{}
	}
	return fmt.Sprintf(`(cardinality($%d::text[]) = 0 OR c.repo_id = ANY($%d))
		AND ($%d = '' OR starts_with(ltrim(c.path, '/'), $%d || '/'))`, n, n, n+1, n+1),
		[]any{repos, s.folder()}
}

// ChunkID names one chunk.
type ChunkID struct {
	RepoID, DocID string
	Index         int
}

// MapInfo describes a stored map as one viewer may know it.
type MapInfo struct {
	// Chunks is how many passages it places of the Corpus the scope has, and
	// BuiltAt when it was made.
	Chunks, Corpus int
	BuiltAt        time.Time
	// Changed is how many chunks of the scope are new or different since.
	Changed int
}

// ErrNoMap is what a scope without a map answers.
var ErrNoMap = errors.New("there is no map yet")

// MapVectors reads the embedded chunks of a scope, at most limit of them, and
// how many there are in all. Above the limit it takes an even, repeatable
// sample.
//
// **Ensures:** the order does not depend on when the chunks were written, so
// one corpus gives one map.
func (d *DB) MapVectors(ctx context.Context, scope MapScope, limit int) (ids []ChunkID, vectors [][]float32, total int, err error) {
	cond, args := scope.where(1)
	if err := d.pool.QueryRow(ctx, `SELECT count(*) FROM search_chunks c WHERE c.embedding IS NOT NULL AND `+cond, args...).Scan(&total); err != nil {
		return nil, nil, 0, fmt.Errorf("count passages: %w", err)
	}
	rows, err := d.pool.Query(ctx, `
		SELECT c.repo_id, c.doc_id, c.chunk_index, c.embedding::real[]
		FROM   search_chunks c
		WHERE  c.embedding IS NOT NULL AND `+cond+`
		ORDER  BY md5(c.repo_id || chr(10) || c.doc_id || chr(10) || c.chunk_index), c.repo_id, c.doc_id, c.chunk_index
		LIMIT  $3`, append(args, limit)...)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("read passages: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id ChunkID
		var v []float32
		if err := rows.Scan(&id.RepoID, &id.DocID, &id.Index, &v); err != nil {
			return nil, nil, 0, fmt.Errorf("read passages: %w", err)
		}
		ids, vectors = append(ids, id), append(vectors, v)
	}
	return ids, vectors, total, rows.Err()
}

// SaveMap stores a scope's map in place of the one it had. corpus is how many
// chunks the scope had, and at when they were read.
func (d *DB) SaveMap(ctx context.Context, scope MapScope, ids []ChunkID, points []projection.Point, corpus int, at time.Time) error {
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("save map: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	key := scope.Key()
	if _, err := tx.Exec(ctx, `DELETE FROM search_maps WHERE scope = $1`, key); err != nil {
		return fmt.Errorf("save map: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO search_maps (scope, chunks, corpus, built_at) VALUES ($1, $2, $3, $4)`, key, len(ids), corpus, at); err != nil {
		return fmt.Errorf("save map: %w", err)
	}
	_, err = tx.CopyFrom(ctx, pgx.Identifier{"search_map_points"},
		[]string{"scope", "repo_id", "doc_id", "chunk_index", "x", "y", "z"},
		pgx.CopyFromSlice(len(ids), func(i int) ([]any, error) {
			id, p := ids[i], points[i]
			return []any{key, id.RepoID, id.DocID, id.Index, p[0], p[1], p[2]}, nil
		}))
	if err != nil {
		return fmt.Errorf("save map: %w", err)
	}
	return tx.Commit(ctx)
}

// MapInfo describes a scope's map, or returns ErrNoMap.
//
// **invariant:** it counts only passages a search would show the viewer.
func (d *DB) MapInfo(ctx context.Context, scope MapScope, who MapViewer) (MapInfo, error) {
	var info MapInfo
	var whole bool
	err := d.pool.QueryRow(ctx, `SELECT chunks = corpus, built_at FROM search_maps WHERE scope = $1`, scope.Key()).Scan(&whole, &info.BuiltAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return info, ErrNoMap
	}
	if err != nil {
		return info, fmt.Errorf("read map: %w", err)
	}
	// A chunk written before the build and embedded after it is new as well: it
	// has no point, which says so only on a map that left nothing out.
	cond, args := scope.where(1)
	if err := d.pool.QueryRow(ctx, `
		SELECT count(*), count(*) FILTER (WHERE c.queued_at > $3 OR $4 AND NOT EXISTS (
		       SELECT 1 FROM search_map_points p
		       WHERE  p.scope = $5 AND p.repo_id = c.repo_id AND p.doc_id = c.doc_id AND p.chunk_index = c.chunk_index))
		FROM   search_chunks c
		JOIN   search_documents sd ON sd.repo_id = c.repo_id AND sd.doc_id = c.doc_id
		WHERE  c.embedding IS NOT NULL AND `+cond+` AND c.repo_id = ANY($6) AND (sd.doc_principals = '{}' OR sd.doc_principals && $7)`,
		append(args, info.BuiltAt, whole, scope.Key(), nonNilStrings(who.Repos), nonNilStrings(who.Principals))...).Scan(&info.Corpus, &info.Changed); err != nil {
		return info, fmt.Errorf("read map: %w", err)
	}
	if err := d.pool.QueryRow(ctx, `SELECT count(*) `+visibleMap, scope.Key(), nonNilStrings(who.Repos), nonNilStrings(who.Principals)).Scan(&info.Chunks); err != nil {
		return info, fmt.Errorf("read map: %w", err)
	}
	return info, nil
}

// MapViewer is who a map is read for: the repositories they may see and their
// principals, as the searches take them.
type MapViewer struct {
	Repos      []string
	Principals []string
}

// MapPoint is one chunk on a map as its page shows it.
type MapPoint struct {
	ChunkID
	At      projection.Point
	Path    string
	Title   string
	Excerpt string
}

// visibleMap joins a map's points with their chunks, those the viewer may find
// by searching only. $1 is the scope, $2 the repositories, $3 the principals.
const visibleMap = `
	FROM  search_map_points p
	JOIN  search_chunks c    ON c.repo_id = p.repo_id AND c.doc_id = p.doc_id AND c.chunk_index = p.chunk_index
	JOIN  search_documents sd ON sd.repo_id = p.repo_id AND sd.doc_id = p.doc_id
	WHERE p.scope = $1 AND p.repo_id = ANY($2) AND (sd.doc_principals = '{}' OR sd.doc_principals && $3)`

// MapPoints reads part of a scope's map: limit points from offset on, and how
// many the viewer can see in all. excerpt is how many characters of the text
// come with each.
//
// **invariant:** a viewer gets no point, and no count of points, for a chunk
// that no search would show them.
func (d *DB) MapPoints(ctx context.Context, scope MapScope, who MapViewer, offset, limit, excerpt int) (points []MapPoint, total int, err error) {
	args := []any{scope.Key(), nonNilStrings(who.Repos), nonNilStrings(who.Principals)}
	if err := d.pool.QueryRow(ctx, `SELECT count(*) `+visibleMap, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("read map: %w", err)
	}
	rows, err := d.pool.Query(ctx, `
		SELECT p.repo_id, p.doc_id, p.chunk_index, p.x, p.y, p.z, c.path, c.section_title, left(c.content, $4) `+visibleMap+`
		ORDER BY p.repo_id, p.doc_id, p.chunk_index OFFSET $5 LIMIT $6`, append(args, excerpt, offset, limit)...)
	if err != nil {
		return nil, 0, fmt.Errorf("read map: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var m MapPoint
		if err := rows.Scan(&m.RepoID, &m.DocID, &m.Index, &m.At[0], &m.At[1], &m.At[2], &m.Path, &m.Title, &m.Excerpt); err != nil {
			return nil, 0, fmt.Errorf("read map: %w", err)
		}
		points = append(points, m)
	}
	return points, total, rows.Err()
}

// MapPlace is a folder that a map has passages from.
type MapPlace struct{ RepoID, Folder string }

// MapPlaces are the folders of the passages on a scope's map that the viewer can see.
func (d *DB) MapPlaces(ctx context.Context, scope MapScope, who MapViewer) ([]MapPlace, error) {
	rows, err := d.pool.Query(ctx, `SELECT DISTINCT p.repo_id, regexp_replace(ltrim(c.path, '/'), '/?[^/]*$', '') `+visibleMap+` ORDER BY 1, 2`,
		scope.Key(), nonNilStrings(who.Repos), nonNilStrings(who.Principals))
	if err != nil {
		return nil, fmt.Errorf("read map: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[MapPlace])
}

// MapNeighbors returns the k chunks on a scope's map that are nearest to a
// vector in meaning, nearest first, of those the viewer can see.
func (d *DB) MapNeighbors(ctx context.Context, scope MapScope, who MapViewer, vector []float32, k int) ([]projection.Neighbor, error) {
	rows, err := d.pool.Query(ctx, `
		SELECT p.x, p.y, p.z, (c.embedding <=> $4::real[]::halfvec) AS dist `+visibleMap+` AND c.embedding IS NOT NULL
		ORDER BY dist, p.repo_id, p.doc_id, p.chunk_index LIMIT $5`, scope.Key(), nonNilStrings(who.Repos), nonNilStrings(who.Principals), vector, k)
	if err != nil {
		return nil, fmt.Errorf("nearest passages: %w", err)
	}
	defer rows.Close()
	var out []projection.Neighbor
	for rows.Next() {
		var n projection.Neighbor
		if err := rows.Scan(&n.At[0], &n.At[1], &n.At[2], &n.Distance); err != nil {
			return nil, fmt.Errorf("nearest passages: %w", err)
		}
		out = append(out, n)
	}
	return out, rows.Err()
}
