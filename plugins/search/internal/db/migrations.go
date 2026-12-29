package db

import (
	"context"
	"fmt"
)

// migration is one forward-only schema change.
type migration struct {
	version int
	sql     string
}

var migrations = []migration{
	{1, `
CREATE TABLE IF NOT EXISTS search_schema_versions (
    version    INTEGER PRIMARY KEY,
    applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS search_repos (
    repo_id        TEXT PRIMARY KEY,
    display_name   TEXT NOT NULL,
    base_url       TEXT NOT NULL,
    index_name     TEXT NOT NULL,
    allowed_groups TEXT[] NOT NULL DEFAULT '{}',
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS search_documents (
    repo_id       TEXT NOT NULL REFERENCES search_repos(repo_id) ON DELETE CASCADE,
    doc_id        TEXT NOT NULL,
    source_type   TEXT NOT NULL,
    content_hash  TEXT NOT NULL,
    chunk_count   INTEGER NOT NULL DEFAULT 0,
    indexed_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (repo_id, doc_id)
);
`},
	{2, `
CREATE TABLE IF NOT EXISTS search_chunks (
    repo_id         TEXT     NOT NULL,
    doc_id          TEXT     NOT NULL,
    chunk_index     INTEGER  NOT NULL,
    section_title   TEXT     NOT NULL DEFAULT '',
    section_anchor  TEXT     NOT NULL DEFAULT '',
    section_parents TEXT[]   NOT NULL DEFAULT '{}',
    path            TEXT     NOT NULL DEFAULT '',
    content         TEXT     NOT NULL,
    content_fts     tsvector GENERATED ALWAYS AS
                        (to_tsvector('simple', content)) STORED,
    PRIMARY KEY (repo_id, doc_id, chunk_index),
    FOREIGN KEY (repo_id, doc_id)
        REFERENCES search_documents (repo_id, doc_id)
        ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS search_chunks_fts_idx  ON search_chunks USING GIN (content_fts);
CREATE INDEX IF NOT EXISTS search_chunks_repo_idx ON search_chunks (repo_id);
CREATE INDEX IF NOT EXISTS search_chunks_path_idx ON search_chunks (path);
`},
	{3, `
ALTER TABLE search_repos
    ADD COLUMN IF NOT EXISTS owner_user_id TEXT NOT NULL DEFAULT '';
`},
	{4, `
ALTER TABLE search_documents
    ADD COLUMN IF NOT EXISTS doc_principals TEXT[] NOT NULL DEFAULT '{}',
    ADD COLUMN IF NOT EXISTS folder_id      TEXT;

CREATE INDEX IF NOT EXISTS search_documents_principals_idx
    ON search_documents USING GIN (doc_principals);
CREATE INDEX IF NOT EXISTS search_documents_folder_idx
    ON search_documents (folder_id);

CREATE TABLE IF NOT EXISTS file_acl_shadow (
    acl_id    TEXT PRIMARY KEY,
    file_id   TEXT,
    folder_id TEXT
);
`},
	{5, `
-- A source is a repo that knows where its content comes from. Nullable
-- include/exclude/types distinguish "unset" (take the defaults) from an
-- explicit empty list.
CREATE TABLE IF NOT EXISTS search_sources (
    source_id        TEXT PRIMARY KEY REFERENCES search_repos(repo_id) ON DELETE CASCADE,
    driver           TEXT NOT NULL,
    location         JSONB,
    include_globs    TEXT[],
    exclude_globs    TEXT[],
    types            JSONB,
    interval_seconds INTEGER NOT NULL DEFAULT 0,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- The driver-supplied change token for the indexed revision. Empty means the
-- document arrived through the push handler (or predates this column), which
-- forces the next sweep to re-read it.
ALTER TABLE search_documents
    ADD COLUMN IF NOT EXISTS source_version TEXT NOT NULL DEFAULT '';
`},
	{6, `
-- How the source was declared. 'config' sources are owned by SEARCH_SOURCES
-- and converge deletes the ones whose line disappeared; 'api' sources were
-- declared at runtime and converge never touches them. Existing rows predate
-- SEARCH_SOURCES, so 'api' is the correct default for them.
ALTER TABLE search_sources
    ADD COLUMN IF NOT EXISTS origin TEXT NOT NULL DEFAULT 'api';
`},
	{7, `
-- Source location and code structure per chunk. 0 lines mean "unknown"
-- (a prose parser that cannot attribute lines), never line zero.
ALTER TABLE search_chunks
    ADD COLUMN IF NOT EXISTS start_line INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS end_line   INTEGER NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS kind       TEXT    NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS symbol     TEXT    NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS receiver   TEXT    NOT NULL DEFAULT '';

-- Symbol lookup ("what is type Editor") and cross-file method gathering
-- ("every method on Editor, wherever it is declared").
CREATE INDEX IF NOT EXISTS search_chunks_symbol_idx   ON search_chunks (repo_id, symbol);
CREATE INDEX IF NOT EXISTS search_chunks_receiver_idx ON search_chunks (repo_id, receiver);

-- The full document text, so a whole file or a whole declaration can be
-- served without re-reading the source. Reassembling from chunks is lossy
-- (they overlap and cap), and a driver re-read is unavailable for
-- push-indexed documents.
ALTER TABLE search_documents
    ADD COLUMN IF NOT EXISTS content TEXT NOT NULL DEFAULT '';

-- Chunk content no longer carries the breadcrumb prefix, so the section
-- title has to enter the tsvector on its own or heading terms stop
-- matching. A generated column cannot be altered in place: drop and re-add,
-- which takes the dependent GIN index with it.
ALTER TABLE search_chunks DROP COLUMN IF EXISTS content_fts;
ALTER TABLE search_chunks ADD COLUMN content_fts tsvector
    GENERATED ALWAYS AS (to_tsvector('simple', section_title || ' ' || content)) STORED;
CREATE INDEX IF NOT EXISTS search_chunks_fts_idx ON search_chunks USING GIN (content_fts);

-- Index-format bookkeeping. server.indexFormatVersion is compared against
-- this at startup; a mismatch invalidates every document so the next sweep
-- re-reads and re-chunks it.
CREATE TABLE IF NOT EXISTS search_meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

-- This migration changes both the chunk shape and the embedding model, so
-- every document must be rebuilt. Clearing content_hash alone is not
-- enough: a source sync skips the driver read entirely when source_version
-- still matches, so the document would never reach the chunker.
UPDATE search_documents SET content_hash = '', source_version = '';
`},
	{8, `
-- Split identifier keywords for BM25 ("sizingRows" -> "sizing rows").
-- The 'simple' dictionary never splits camel humps, so split-word queries
-- could never match camelCase symbols even though titles carry them.
-- Keywords are computed at index time (pipeline.CodeKeywords) from the
-- section title, symbol and receiver; display text and embeddings are
-- untouched. A generated column cannot be altered in place: drop and
-- re-add, which takes the dependent GIN index with it.
ALTER TABLE search_chunks
    ADD COLUMN IF NOT EXISTS keywords TEXT NOT NULL DEFAULT '';
ALTER TABLE search_chunks DROP COLUMN IF EXISTS content_fts;
ALTER TABLE search_chunks ADD COLUMN content_fts tsvector
    GENERATED ALWAYS AS (to_tsvector('simple', section_title || ' ' || content || ' ' || keywords)) STORED;
CREATE INDEX IF NOT EXISTS search_chunks_fts_idx ON search_chunks USING GIN (content_fts);

-- Backfill the keyword text for already-indexed rows requires the
-- chunker, so invalidate every document and let the next sweep rebuild.
UPDATE search_documents SET content_hash = '', source_version = '';
`},
	{9, `
-- Vectors live in the chunk row, in Postgres, instead of an in-process store.
-- halfvec halves the storage of float32; the HNSW index is over the binary
-- quantization so it stays small, and queries re-rank its candidates by exact
-- cosine distance (see search.PGClient.KNNQuery). Needs pgvector 0.8.0+,
-- which db.Open has already verified.
ALTER TABLE search_chunks ADD COLUMN IF NOT EXISTS embedding halfvec(768);

CREATE INDEX IF NOT EXISTS search_chunks_embedding_bq_idx
    ON search_chunks USING hnsw ((binary_quantize(embedding)::bit(768)) bit_hamming_ops);

-- No chunk has an embedding yet and the old .vec files are not imported:
-- invalidate every document so the next sweep re-embeds the corpus.
UPDATE search_documents SET content_hash = '', source_version = '';
`},
	{10, `
-- The embedding queue. A chunk whose embedding is NULL is waiting for a
-- worker; its text is already searchable by keyword, symbol and filename.
--   embed_input    what the embedder must be given (the chunk with its
--                  retrieval scaffolding); NULL once embedded.
--   embed_backfill true for chunks of a document that a source sweep found
--                  new to the index; workers take every other chunk first.
--   queued_at      when the chunk was written, the tiebreak within a class.
--   embed_error    why a chunk alone failed to embed; it leaves the queue
--                  until its document is re-indexed (which replaces the row).
-- Rows the previous migration left with a NULL embedding and a NULL
-- embed_input are not pending: their documents are already invalidated and
-- the next sweep rewrites them.
ALTER TABLE search_chunks
    ADD COLUMN IF NOT EXISTS embed_input    TEXT,
    ADD COLUMN IF NOT EXISTS embed_backfill BOOLEAN     NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS queued_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    ADD COLUMN IF NOT EXISTS embed_error    TEXT;

CREATE INDEX IF NOT EXISTS search_chunks_pending_idx
    ON search_chunks (embed_backfill, queued_at)
    WHERE embedding IS NULL AND embed_input IS NOT NULL AND embed_error IS NULL;
`},
	{11, `
-- Maps of the corpus: the chunks of a scope placed in three dimensions by what
-- they mean (search.map.build). A chunk's text is not copied, so what a map
-- shows of it is always today's and always subject to who may see it.
CREATE TABLE IF NOT EXISTS search_maps (
    scope    TEXT PRIMARY KEY,
    chunks   INTEGER     NOT NULL,
    corpus   INTEGER     NOT NULL,
    built_at TIMESTAMPTZ NOT NULL
);

CREATE TABLE IF NOT EXISTS search_map_points (
    scope       TEXT    NOT NULL REFERENCES search_maps(scope) ON DELETE CASCADE,
    repo_id     TEXT    NOT NULL,
    doc_id      TEXT    NOT NULL,
    chunk_index INTEGER NOT NULL,
    x REAL NOT NULL,
    y REAL NOT NULL,
    z REAL NOT NULL,
    PRIMARY KEY (scope, repo_id, doc_id, chunk_index)
);
`},
	{12, `
-- Who sees a repo whose readers another plugin decides: whoever may invoke
-- read_handler for the group read_group. Empty means allowed_groups decides.
ALTER TABLE search_repos
    ADD COLUMN IF NOT EXISTS read_handler TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS read_group   TEXT NOT NULL DEFAULT '';
`},
}

func (d *DB) migrate(ctx context.Context) error {
	// Ensure the versions table exists before querying it.
	if _, err := d.pool.Exec(ctx, `
		CREATE TABLE IF NOT EXISTS search_schema_versions (
		    version    INTEGER PRIMARY KEY,
		    applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`); err != nil {
		return fmt.Errorf("db: bootstrap versions table: %w", err)
	}

	var current int
	_ = d.pool.QueryRow(ctx,
		`SELECT COALESCE(MAX(version), 0) FROM search_schema_versions`).Scan(&current)

	for _, m := range migrations {
		if m.version <= current {
			continue
		}
		if _, err := d.pool.Exec(ctx, m.sql); err != nil {
			return fmt.Errorf("db: migration %d: %w", m.version, err)
		}
		if _, err := d.pool.Exec(ctx,
			`INSERT INTO search_schema_versions (version) VALUES ($1)`, m.version); err != nil {
			return fmt.Errorf("db: record migration %d: %w", m.version, err)
		}
	}
	return nil
}
