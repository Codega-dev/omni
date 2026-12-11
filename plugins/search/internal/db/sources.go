package db

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"example.com/omni-plugin-search/internal/source"
)

// UpsertSpec stores a source declaration, replacing any previous one for the
// same id. Unset include/exclude/types are stored as SQL NULL rather than an
// empty array so that "the caller said nothing" stays distinguishable from
// "the caller said none" — the first takes the package defaults on read, the
// second does not.
func (d *DB) UpsertSpec(ctx context.Context, s source.Spec) error {
	location, err := json.Marshal(s.Location)
	if err != nil {
		return fmt.Errorf("db: encode source location: %w", err)
	}
	var types []byte
	if s.Types != nil {
		if types, err = json.Marshal(s.Types); err != nil {
			return fmt.Errorf("db: encode source types: %w", err)
		}
	}
	_, err = d.pool.Exec(ctx, `
		INSERT INTO search_sources
			(source_id, driver, location, include_globs, exclude_globs, types, interval_seconds, origin)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (source_id)
		DO UPDATE SET driver           = EXCLUDED.driver,
		              location         = EXCLUDED.location,
		              include_globs    = EXCLUDED.include_globs,
		              exclude_globs    = EXCLUDED.exclude_globs,
		              types            = EXCLUDED.types,
		              interval_seconds = EXCLUDED.interval_seconds,
		              origin           = EXCLUDED.origin`,
		s.ID, s.Driver, location, s.Include, s.Exclude, types, int(s.Interval/time.Second), s.Origin)
	return err
}

// ListSpecs returns every declared source with package defaults applied. It
// makes *DB satisfy source.Store.
func (d *DB) ListSpecs(ctx context.Context) ([]source.Spec, error) {
	rows, err := d.pool.Query(ctx, `
		SELECT source_id, driver, location, include_globs, exclude_globs, types, interval_seconds, origin
		  FROM search_sources ORDER BY source_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []source.Spec
	for rows.Next() {
		spec, err := scanSpec(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, spec)
	}
	return out, rows.Err()
}

// GetSpec returns one source with defaults applied.
func (d *DB) GetSpec(ctx context.Context, sourceID string) (source.Spec, error) {
	rows, err := d.pool.Query(ctx, `
		SELECT source_id, driver, location, include_globs, exclude_globs, types, interval_seconds, origin
		  FROM search_sources WHERE source_id = $1`, sourceID)
	if err != nil {
		return source.Spec{}, err
	}
	defer rows.Close()
	if !rows.Next() {
		return source.Spec{}, fmt.Errorf("db: source %q not found", sourceID)
	}
	return scanSpec(rows)
}

func scanSpec(rows pgx.Rows) (source.Spec, error) {
	var (
		s              source.Spec
		location       []byte
		types          []byte
		intervalSecond int
	)
	if err := rows.Scan(&s.ID, &s.Driver, &location, &s.Include, &s.Exclude, &types, &intervalSecond, &s.Origin); err != nil {
		return source.Spec{}, err
	}
	if len(location) > 0 {
		if err := json.Unmarshal(location, &s.Location); err != nil {
			return source.Spec{}, fmt.Errorf("db: decode source %q location: %w", s.ID, err)
		}
	}
	if len(types) > 0 {
		if err := json.Unmarshal(types, &s.Types); err != nil {
			return source.Spec{}, fmt.Errorf("db: decode source %q types: %w", s.ID, err)
		}
	}
	s.Interval = time.Duration(intervalSecond) * time.Second
	return s.WithDefaults(), nil
}

// DeleteSpec removes a source declaration. The indexed documents are left
// alone — dropping the corpus is search.repo.delete's job, and conflating the
// two would make "stop auto-syncing this" silently destructive.
func (d *DB) DeleteSpec(ctx context.Context, sourceID string) error {
	_, err := d.pool.Exec(ctx, `DELETE FROM search_sources WHERE source_id = $1`, sourceID)
	return err
}

// ListDocStates returns doc_id → source_version for every document indexed
// under a source. This is the listing a sync diffs against: absent keys are
// new, differing versions are stale, and keys the driver no longer lists are
// pruned.
func (d *DB) ListDocStates(ctx context.Context, sourceID string) (map[string]string, error) {
	rows, err := d.pool.Query(ctx,
		`SELECT doc_id, source_version FROM search_documents WHERE repo_id = $1`, sourceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var docID, version string
		if err := rows.Scan(&docID, &version); err != nil {
			return nil, err
		}
		out[docID] = version
	}
	return out, rows.Err()
}

// ListDocIDs returns the IDs of the documents recorded under a repo: the
// owner set the vector index is reconciled against. Separate from
// ListDocStates because that also materialises every source version, which
// reconciliation never reads.
func (d *DB) ListDocIDs(ctx context.Context, repoID string) (map[string]struct{}, error) {
	rows, err := d.pool.Query(ctx,
		`SELECT doc_id FROM search_documents WHERE repo_id = $1`, repoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]struct{}{}
	for rows.Next() {
		var docID string
		if err := rows.Scan(&docID); err != nil {
			return nil, err
		}
		out[docID] = struct{}{}
	}
	return out, rows.Err()
}

// CountDocs returns how many documents are indexed under a source. Separate
// from ListDocStates because status polling only wants the number, and
// materialising every doc id for a count gets expensive on a large corpus.
func (d *DB) CountDocs(ctx context.Context, sourceID string) (int, error) {
	var n int
	err := d.pool.QueryRow(ctx,
		`SELECT count(*) FROM search_documents WHERE repo_id = $1`, sourceID).Scan(&n)
	return n, err
}
