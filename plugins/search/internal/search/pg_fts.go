package search

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni-plugin-search/internal/db"
)

// PGClient executes BM25 keyword and filename searches against the
// search_chunks table. The tsvector column uses the 'simple' dictionary
// (no stemming, no stop-word removal) so technical identifiers like
// NullPointerException and UserService match exactly.
//
// **invariant:** pool is non-nil after construction via NewPGClient.
type PGClient struct {
	pool *pgxpool.Pool
	docs DocFilter
}

// DocFilter narrows a search to part of its repositories by document id. The zero
// value narrows nothing. An id names the document of that id in every repository the
// search covers.
type DocFilter struct {
	// Only, when not nil, keeps these documents and no others: an empty list keeps
	// none, so a scope that turned out empty never widens to everything.
	Only []string
	// Except leaves these documents out.
	Except []string
}

// Within returns a client whose BM25, k-NN and filename queries see only the documents
// f lets through. The filter is part of each statement, so a query still answers its
// whole k from the documents that remain.
func (p *PGClient) Within(f DocFilter) *PGClient {
	return &PGClient{pool: p.pool, docs: f}
}

// docPredicate is the filter as SQL to follow a WHERE clause over search_chunks sc,
// with args and the filter's own appended. Without a filter both are as they were.
func (p *PGClient) docPredicate(args ...any) (string, []any) {
	sql := ""
	if p.docs.Only != nil {
		args = append(args, p.docs.Only)
		sql += fmt.Sprintf(" AND sc.doc_id = ANY($%d)", len(args))
	}
	if len(p.docs.Except) > 0 {
		args = append(args, p.docs.Except)
		sql += fmt.Sprintf(" AND NOT sc.doc_id = ANY($%d)", len(args))
	}
	return sql, args
}

// NewPGClient returns a PGClient using the given connection pool.
func NewPGClient(pool *pgxpool.Pool) *PGClient {
	return &PGClient{pool: pool}
}

// halfvecLiteral formats v as a pgvector text literal ("[0.1,0.2]"), which
// Postgres casts to halfvec. It avoids a pgvector client dependency. A nil or
// empty vector yields nil, stored as SQL NULL.
func halfvecLiteral(v []float32) *string {
	if len(v) == 0 {
		return nil
	}
	b := make([]byte, 0, len(v)*10+2)
	b = append(b, '[')
	for i, f := range v {
		if i > 0 {
			b = append(b, ',')
		}
		b = strconv.AppendFloat(b, float64(f), 'g', -1, 32)
	}
	b = append(b, ']')
	s := string(b)
	return &s
}

const insertChunkSQL = `
	INSERT INTO search_chunks
		(repo_id, doc_id, chunk_index, section_title, section_anchor,
		 section_parents, path, content,
		 start_line, end_line, kind, symbol, receiver, keywords, embedding,
		 embed_input, embed_backfill)
	VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15::halfvec, $16, $17)
	ON CONFLICT (repo_id, doc_id, chunk_index) DO UPDATE SET
		section_title   = EXCLUDED.section_title,
		section_anchor  = EXCLUDED.section_anchor,
		section_parents = EXCLUDED.section_parents,
		path            = EXCLUDED.path,
		content         = EXCLUDED.content,
		start_line      = EXCLUDED.start_line,
		end_line        = EXCLUDED.end_line,
		kind            = EXCLUDED.kind,
		symbol          = EXCLUDED.symbol,
		receiver        = EXCLUDED.receiver,
		keywords        = EXCLUDED.keywords,
		embedding       = EXCLUDED.embedding,
		embed_input     = EXCLUDED.embed_input,
		embed_backfill  = EXCLUDED.embed_backfill,
		queued_at       = now(),
		embed_error     = NULL`

// batchSender is the SendBatch half of a pool or transaction.
type batchSender interface {
	SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults
}

// insertChunks writes every chunk, with its embedding (or, for a chunk
// without one, its embed_input so the embedding queue picks it up), in one batch round-trip
// on x (a pool or a transaction). The content_fts tsvector column is
// maintained automatically by Postgres (GENERATED ALWAYS).
func insertChunks(ctx context.Context, x batchSender, docs []IndexDoc) error {
	batch := &pgx.Batch{}
	for _, doc := range docs {
		batch.Queue(insertChunkSQL,
			doc.RepoID, doc.DocID, doc.ChunkIndex,
			doc.SectionTitle, doc.SectionAnchor, nonNilStrings(doc.SectionParents),
			doc.Path, doc.Content,
			doc.StartLine, doc.EndLine, doc.Kind, doc.Symbol, doc.Receiver, doc.Keywords,
			halfvecLiteral(doc.Embedding), pendingInput(doc), doc.Backfill)
	}
	br := x.SendBatch(ctx, batch)
	defer br.Close()
	for range docs {
		if _, err := br.Exec(); err != nil {
			return fmt.Errorf("pg_fts: upsert chunk: %w", err)
		}
	}
	return br.Close()
}

// pendingInput is the embed_input to store: the text a worker must embed when
// the chunk has no vector yet, NULL once it has one (an embedded chunk is not
// in the queue).
func pendingInput(doc IndexDoc) *string {
	if len(doc.Embedding) > 0 || doc.EmbedInput == "" {
		return nil
	}
	return &doc.EmbedInput
}

// UpsertChunks writes or replaces all supplied chunks.
func (p *PGClient) UpsertChunks(ctx context.Context, docs []IndexDoc) error {
	return insertChunks(ctx, p.pool, docs)
}

// ReplaceDocument records doc, replaces all of its chunks with chunks (text,
// keyword index and embedding together) and commits, in ONE transaction. A
// failure anywhere rolls everything back, so a document row never claims a
// version whose chunks or vectors are missing and the previous version stays
// intact. afterChunks, when non-nil, runs after the chunk insert and before
// commit; an error from it aborts the write (a test seam for exactly that).
func (p *PGClient) ReplaceDocument(ctx context.Context, doc db.DocRecord, chunks []IndexDoc, afterChunks func() error) error {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("pg_fts: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := db.UpsertDocOn(ctx, tx, doc); err != nil {
		return fmt.Errorf("record doc: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM search_chunks WHERE repo_id = $1 AND doc_id = $2`, doc.RepoID, doc.DocID); err != nil {
		return fmt.Errorf("purge old chunks: %w", err)
	}
	if err := insertChunks(ctx, tx, chunks); err != nil {
		return err
	}
	if afterChunks != nil {
		if err := afterChunks(); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("pg_fts: commit: %w", err)
	}
	return nil
}

// nonNilStrings turns a nil slice into an empty one.
//
// section_parents is NOT NULL DEFAULT '{}', but a column default applies only
// when the statement omits the column — pgx encodes a nil slice as an explicit
// SQL NULL, which the constraint rejects. Every top-level section has no
// parents, so without this the first chunk of the first document fails.
func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// DeleteByDocID removes all chunks for the given (repo_id, doc_id) pair.
// Used by the index handler before re-indexing and by the delete handler.
func (p *PGClient) DeleteByDocID(ctx context.Context, repoID, docID string) error {
	_, err := p.pool.Exec(ctx,
		`DELETE FROM search_chunks WHERE repo_id = $1 AND doc_id = $2`,
		repoID, docID)
	return err
}

// BM25Query searches search_chunks using Postgres full-text search.
// websearch_to_tsquery with the 'simple' dictionary handles raw error
// messages, class names, and other technical strings that stemming would
// mangle. Results are ranked by ts_rank_cd (cover-density ranking).
//
// repoIDs pre-filters to repos the caller can see. callerPrincipals is the
// set of principals the caller holds (["*", "user:<id>", ...]); documents
// whose doc_principals is empty (inherits repo visibility) or overlaps this
// set are included. Pass nil to skip the document-level ACL filter.
func (p *PGClient) BM25Query(ctx context.Context, repoIDs []string, callerPrincipals []string, query string, k int) ([]KNNResult, error) {
	if strings.TrimSpace(query) == "" {
		return nil, nil
	}
	within, args := p.docPredicate(query, repoIDs, callerPrincipals, k)
	rows, err := p.pool.Query(ctx, `
		SELECT sc.repo_id, sc.doc_id, sc.section_title, sc.section_anchor,
		       sc.section_parents, sc.path, sc.content,
		       sc.chunk_index, sc.start_line, sc.end_line,
		       sc.kind, sc.symbol, sc.receiver,
		       ts_rank_cd(sc.content_fts, websearch_to_tsquery('simple', $1))::float4 AS score
		FROM   search_chunks sc
		JOIN   search_documents sd ON sd.repo_id = sc.repo_id AND sd.doc_id = sc.doc_id
		WHERE  sc.content_fts @@ websearch_to_tsquery('simple', $1)
		  AND  sc.repo_id = ANY($2)
		  AND  (sd.doc_principals = '{}' OR sd.doc_principals && $3)`+within+`
		ORDER  BY score DESC
		LIMIT  $4`,
		args...)
	if err != nil {
		return nil, fmt.Errorf("pg_fts: bm25 query: %w", err)
	}
	defer rows.Close()
	return scanKNNRows(rows)
}

// BM25QueryPerRepo is BM25Query with the LIMIT applied per repo instead of
// globally: one statement returns at most k rows for each of repoIDs, ordered
// by repo and then score. The match, the ts_rank_cd ranking and the principal
// predicate are BM25Query's; row_number() over each repo's partition keeps one
// prose-heavy repo from filling every slot before the merge sees the others.
//
// For any one repo its rows equal BM25Query called with that repo alone.
func (p *PGClient) BM25QueryPerRepo(ctx context.Context, repoIDs []string, callerPrincipals []string, query string, k int) ([]KNNResult, error) {
	if strings.TrimSpace(query) == "" || len(repoIDs) == 0 || k <= 0 {
		return nil, nil
	}
	within, args := p.docPredicate(query, repoIDs, callerPrincipals, k)
	rows, err := p.pool.Query(ctx, `
		WITH ranked AS (
			SELECT sc.repo_id, sc.doc_id, sc.section_title, sc.section_anchor,
			       sc.section_parents, sc.path, sc.content,
			       sc.chunk_index, sc.start_line, sc.end_line,
			       sc.kind, sc.symbol, sc.receiver,
			       ts_rank_cd(sc.content_fts, websearch_to_tsquery('simple', $1))::float4 AS score
			FROM   search_chunks sc
			JOIN   search_documents sd ON sd.repo_id = sc.repo_id AND sd.doc_id = sc.doc_id
			WHERE  sc.content_fts @@ websearch_to_tsquery('simple', $1)
			  AND  sc.repo_id = ANY($2)
			  AND  (sd.doc_principals = '{}' OR sd.doc_principals && $3)`+within+`
		), numbered AS (
			SELECT ranked.*,
			       row_number() OVER (PARTITION BY repo_id ORDER BY score DESC) AS rn
			FROM   ranked
		)
		SELECT repo_id, doc_id, section_title, section_anchor, section_parents, path, content,
		       chunk_index, start_line, end_line, kind, symbol, receiver, score
		FROM   numbered
		WHERE  rn <= $4
		ORDER  BY repo_id, rn`,
		args...)
	if err != nil {
		return nil, fmt.Errorf("pg_fts: bm25 per-repo query: %w", err)
	}
	defer rows.Close()
	return scanKNNRows(rows)
}

// knnSQL is the vector query. The inner select orders by Hamming distance
// between binary quantizations — the only expression the HNSW index
// search_chunks_embedding_bq_idx serves — and keeps $4 candidates; the outer
// re-ranks them by exact cosine distance and keeps $5 per repo.
//
// The principal predicate is the same one BM25Query uses, written as the join
// to search_documents; TestKNNQueryUsesHNSWIndex proves the planner still
// picks the index with it.
const knnSQL = knnMatchSQL + knnRankSQL

// knnMatchSQL is knnSQL up to the end of the inner WHERE clause, where a DocFilter's
// predicate goes, and knnRankSQL is the rest.
const knnMatchSQL = `
WITH cand AS (
	SELECT sc.repo_id, sc.doc_id, sc.section_title, sc.section_anchor,
	       sc.section_parents, sc.path, sc.content,
	       sc.chunk_index, sc.start_line, sc.end_line,
	       sc.kind, sc.symbol, sc.receiver, sc.embedding
	FROM   search_chunks sc
	JOIN   search_documents sd ON sd.repo_id = sc.repo_id AND sd.doc_id = sc.doc_id
	WHERE  sc.repo_id = ANY($2)
	  AND  sc.embedding IS NOT NULL
	  AND  (sd.doc_principals = '{}' OR sd.doc_principals && $3)`

const knnRankSQL = `
	ORDER  BY binary_quantize(sc.embedding)::bit(768) <~> binary_quantize($1::halfvec)::bit(768)
	LIMIT  $4
), ranked AS (
	SELECT cand.*,
	       (cand.embedding <=> $1::halfvec) AS dist,
	       row_number() OVER (PARTITION BY cand.repo_id ORDER BY cand.embedding <=> $1::halfvec) AS rn
	FROM   cand
)
SELECT repo_id, doc_id, section_title, section_anchor, section_parents, path, content,
       chunk_index, start_line, end_line, kind, symbol, receiver,
       (1 - dist)::float4 AS score
FROM   ranked
WHERE  rn <= $5
ORDER  BY dist, repo_id, doc_id, chunk_index`

// knnCandidates is how many Hamming-nearest rows the inner select keeps for
// the exact re-rank: 20 per wanted result, at least 200, at most 1000 (the
// largest hnsw.ef_search pgvector accepts).
func knnCandidates(k int) int {
	n := 20 * k
	if n < 200 {
		n = 200
	}
	if n > 1000 {
		n = 1000
	}
	return n
}

// KNNQuery returns the nearest chunks to vec across all of repoIDs in one
// statement: up to k per repo, best first, Score = 1 - cosine distance.
// callerPrincipals filters exactly as in BM25Query.
//
// It runs in a transaction that sets hnsw.ef_search to the candidate count
// and enables iterative scans, so the repo and principal filters cannot
// starve the index scan of rows.
func (p *PGClient) KNNQuery(ctx context.Context, repoIDs []string, callerPrincipals []string, vec []float32, k int) ([]KNNResult, error) {
	lit := halfvecLiteral(vec)
	if lit == nil || len(repoIDs) == 0 || k <= 0 {
		return nil, nil
	}
	n := knnCandidates(k)
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("pg_fts: knn begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT set_config('hnsw.ef_search', $1, true), set_config('hnsw.iterative_scan', 'relaxed_order', true)`,
		strconv.Itoa(n)); err != nil {
		return nil, fmt.Errorf("pg_fts: knn settings: %w", err)
	}
	within, args := p.docPredicate(*lit, repoIDs, nonNilStrings(callerPrincipals), n, k)
	rows, err := tx.Query(ctx, knnMatchSQL+within+knnRankSQL, args...)
	if err != nil {
		return nil, fmt.Errorf("pg_fts: knn query: %w", err)
	}
	defer rows.Close()
	return scanKNNRows(rows)
}

// FilenameQuery returns the first chunk per document whose path contains
// pattern as a case-insensitive substring. Score is always 1.0 — results are
// not ranked by relevance, only deduplicated per document.
//
// callerPrincipals works the same as in BM25Query.
func (p *PGClient) FilenameQuery(ctx context.Context, repoIDs []string, callerPrincipals []string, pattern string, k int) ([]KNNResult, error) {
	within, args := p.docPredicate("%"+pattern+"%", repoIDs, callerPrincipals, k)
	rows, err := p.pool.Query(ctx, `
		SELECT DISTINCT ON (sc.repo_id, sc.doc_id)
		       sc.repo_id, sc.doc_id, sc.section_title, sc.section_anchor,
		       sc.section_parents, sc.path, sc.content,
		       sc.chunk_index, sc.start_line, sc.end_line,
		       sc.kind, sc.symbol, sc.receiver, 1.0::float4 AS score
		FROM   search_chunks sc
		JOIN   search_documents sd ON sd.repo_id = sc.repo_id AND sd.doc_id = sc.doc_id
		WHERE  sc.path ILIKE $1
		  AND  sc.repo_id = ANY($2)
		  AND  (sd.doc_principals = '{}' OR sd.doc_principals && $3)`+within+`
		ORDER  BY sc.repo_id, sc.doc_id, sc.chunk_index
		LIMIT  $4`,
		args...)
	if err != nil {
		return nil, fmt.Errorf("pg_fts: filename query: %w", err)
	}
	defer rows.Close()
	return scanKNNRows(rows)
}

func scanKNNRows(rows pgx.Rows) ([]KNNResult, error) {
	var out []KNNResult
	for rows.Next() {
		var r KNNResult
		if err := rows.Scan(
			&r.RepoID, &r.DocID, &r.SectionTitle, &r.SectionAnchor,
			&r.SectionParents, &r.Path, &r.Content,
			&r.ChunkIndex, &r.StartLine, &r.EndLine,
			&r.Kind, &r.Symbol, &r.Receiver, &r.Score,
		); err != nil {
			return nil, fmt.Errorf("pg_fts: scan row: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ChunkByIdentity returns one chunk addressed by (repo, doc, chunk_index),
// or pgx.ErrNoRows. The ACL predicate matches BM25Query's: a document with
// no principals inherits its repo's visibility.
func (p *PGClient) ChunkByIdentity(ctx context.Context, repoID, docID string, chunkIndex int, callerPrincipals []string) (KNNResult, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT sc.repo_id, sc.doc_id, sc.section_title, sc.section_anchor,
		       sc.section_parents, sc.path, sc.content,
		       sc.chunk_index, sc.start_line, sc.end_line,
		       sc.kind, sc.symbol, sc.receiver, 1.0::float4 AS score
		FROM   search_chunks sc
		JOIN   search_documents sd ON sd.repo_id = sc.repo_id AND sd.doc_id = sc.doc_id
		WHERE  sc.repo_id = $1 AND sc.doc_id = $2 AND sc.chunk_index = $3
		  AND  (sd.doc_principals = '{}' OR sd.doc_principals && $4)`,
		repoID, docID, chunkIndex, callerPrincipals)
	if err != nil {
		return KNNResult{}, fmt.Errorf("pg_fts: chunk by identity: %w", err)
	}
	defer rows.Close()
	out, err := scanKNNRows(rows)
	if err != nil {
		return KNNResult{}, err
	}
	if len(out) == 0 {
		return KNNResult{}, pgx.ErrNoRows
	}
	return out[0], nil
}

// SymbolQuery returns the chunks whose symbol matches exactly. repoIDs
// scopes the search to repos the caller can see; docID narrows further
// when non-empty. Ordered so the defining declaration (a type) precedes
// its methods.
func (p *PGClient) SymbolQuery(ctx context.Context, repoIDs []string, callerPrincipals []string, symbol, docID string, k int) ([]KNNResult, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT sc.repo_id, sc.doc_id, sc.section_title, sc.section_anchor,
		       sc.section_parents, sc.path, sc.content,
		       sc.chunk_index, sc.start_line, sc.end_line,
		       sc.kind, sc.symbol, sc.receiver, 1.0::float4 AS score
		FROM   search_chunks sc
		JOIN   search_documents sd ON sd.repo_id = sc.repo_id AND sd.doc_id = sc.doc_id
		WHERE  sc.symbol = $1
		  AND  sc.repo_id = ANY($2)
		  AND  ($3 = '' OR sc.doc_id = $3)
		  AND  (sd.doc_principals = '{}' OR sd.doc_principals && $4)
		ORDER  BY (sc.kind = 'type') DESC, sc.repo_id, sc.path, sc.chunk_index
		LIMIT  $5`,
		symbol, repoIDs, docID, callerPrincipals, k)
	if err != nil {
		return nil, fmt.Errorf("pg_fts: symbol query: %w", err)
	}
	defer rows.Close()
	return scanKNNRows(rows)
}

// ReceiverQuery returns every method chunk declared on the given receiver
// type, across all files in the visible repos — the cross-file gather that
// makes a type's full method set answerable without parsing a package.
func (p *PGClient) ReceiverQuery(ctx context.Context, repoIDs []string, callerPrincipals []string, receiver string, k int) ([]KNNResult, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT sc.repo_id, sc.doc_id, sc.section_title, sc.section_anchor,
		       sc.section_parents, sc.path, sc.content,
		       sc.chunk_index, sc.start_line, sc.end_line,
		       sc.kind, sc.symbol, sc.receiver, 1.0::float4 AS score
		FROM   search_chunks sc
		JOIN   search_documents sd ON sd.repo_id = sc.repo_id AND sd.doc_id = sc.doc_id
		WHERE  sc.receiver = $1
		  AND  sc.kind = 'method'
		  AND  sc.repo_id = ANY($2)
		  AND  (sd.doc_principals = '{}' OR sd.doc_principals && $3)
		ORDER  BY sc.symbol, sc.path, sc.chunk_index
		LIMIT  $4`,
		receiver, repoIDs, callerPrincipals, k)
	if err != nil {
		return nil, fmt.Errorf("pg_fts: receiver query: %w", err)
	}
	defer rows.Close()
	return scanKNNRows(rows)
}

// SymbolPrefixQuery returns chunks whose symbol starts with prefix — the
// "what is named like this" listing behind the symbol tool's list view.
func (p *PGClient) SymbolPrefixQuery(ctx context.Context, repoIDs []string, callerPrincipals []string, prefix string, k int) ([]KNNResult, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT sc.repo_id, sc.doc_id, sc.section_title, sc.section_anchor,
		       sc.section_parents, sc.path, sc.content,
		       sc.chunk_index, sc.start_line, sc.end_line,
		       sc.kind, sc.symbol, sc.receiver, 1.0::float4 AS score
		FROM   search_chunks sc
		JOIN   search_documents sd ON sd.repo_id = sc.repo_id AND sd.doc_id = sc.doc_id
		WHERE  sc.symbol <> '' AND sc.symbol ILIKE $1
		  AND  sc.repo_id = ANY($2)
		  AND  (sd.doc_principals = '{}' OR sd.doc_principals && $3)
		ORDER  BY length(sc.symbol), sc.symbol, sc.path
		LIMIT  $4`,
		prefix+"%", repoIDs, callerPrincipals, k)
	if err != nil {
		return nil, fmt.Errorf("pg_fts: symbol prefix query: %w", err)
	}
	defer rows.Close()
	return scanKNNRows(rows)
}
