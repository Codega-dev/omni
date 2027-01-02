// Package db manages the search plugin's PostgreSQL schema. On startup it
// auto-creates the target database when it does not yet exist, then applies
// any pending migrations. No external script is required.
//
// **invariant:** after Open returns without error, the database exists and all
// migrations up to the current version have been applied.
package db

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// DB wraps a pgxpool and exposes the search plugin's data operations.
//
// **invariant:** pool is non-nil and connected after Open succeeds.
type DB struct {
	pool *pgxpool.Pool
}

// Open connects to the database at connURL, creating it if it does not exist,
// then ensures the pgvector extension (0.8.0 or later; failures wrap
// ErrVectorExtension) and applies all pending migrations. connURL must be a valid libpq-style
// postgres:// URL.
func Open(ctx context.Context, connURL string) (*DB, error) {
	if err := ensureDatabase(ctx, connURL); err != nil {
		return nil, err
	}
	pool, err := pgxpool.New(ctx, connURL)
	if err != nil {
		return nil, fmt.Errorf("db: connect: %w", err)
	}
	d := &DB{pool: pool}
	if err := d.ensureVector(ctx, strings.TrimPrefix(dbPath(connURL), "/")); err != nil {
		pool.Close()
		return nil, err
	}
	if err := d.migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return d, nil
}

// dbPath returns the path component of connURL, "" when it does not parse.
func dbPath(connURL string) string {
	u, err := url.Parse(connURL)
	if err != nil {
		return ""
	}
	return u.Path
}

// Close releases the connection pool.
func (d *DB) Close() { d.pool.Close() }

// Pool returns the underlying connection pool. Used by search.NewPGClient so
// both the metadata queries and the FTS queries share one pool.
func (d *DB) Pool() *pgxpool.Pool { return d.pool }

// ensureDatabase connects to the `postgres` maintenance database on the same
// host and creates the target database if it does not exist. Requires
// CREATEDB privilege on the configured user.
func ensureDatabase(ctx context.Context, connURL string) error {
	u, err := url.Parse(connURL)
	if err != nil {
		return fmt.Errorf("db: parse URL: %w", err)
	}
	targetDB := strings.TrimPrefix(u.Path, "/")
	if targetDB == "" {
		return fmt.Errorf("db: URL has no database path component")
	}

	// Attempt to connect to the target DB directly first.
	pool, err := pgxpool.New(ctx, connURL)
	if err == nil {
		// Ping to confirm it actually exists and is reachable.
		pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		perr := pool.Ping(pingCtx)
		cancel()
		pool.Close()
		if perr == nil {
			return nil
		}
	}

	// Connect to the maintenance database and attempt CREATE DATABASE.
	maintURL := *u
	maintURL.Path = "/postgres"
	maintConn, err := pgx.Connect(ctx, maintURL.String())
	if err != nil {
		return fmt.Errorf("db: connect to maintenance DB: %w", err)
	}
	defer maintConn.Close(ctx)

	_, err = maintConn.Exec(ctx,
		fmt.Sprintf("CREATE DATABASE %s", pgx.Identifier{targetDB}.Sanitize()))
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "42P04" {
			// duplicate_database — already exists, that's fine.
			return nil
		}
		return fmt.Errorf("db: create database %q: %w", targetDB, err)
	}
	return nil
}

// ---- Repo operations ---------------------------------------------------------

// Repo is one registered search corpus.
type Repo struct {
	RepoID        string
	DisplayName   string
	BaseURL       string
	IndexName     string
	AllowedGroups []string
	OwnerUserID   string
	// ReadHandler and ReadGroup, when set, say who sees the repo in place of
	// AllowedGroups: whoever may invoke that handler for that group.
	ReadHandler, ReadGroup string
}

// InsertRepo records a repo, refreshing the descriptive columns when it
// already exists. Registration is idempotent on purpose: every producer calls
// it on each run, and a duplicate-key error there is indistinguishable from a
// real failure at the call site.
//
// index_name and owner_user_id are deliberately not updated — the collection a
// repo's vectors live in must stay stable, and re-registration is not a
// transfer of ownership.
func (d *DB) InsertRepo(ctx context.Context, r Repo) error {
	r.AllowedGroups = nonNilStrings(r.AllowedGroups)
	_, err := d.pool.Exec(ctx, `
		INSERT INTO search_repos (repo_id, display_name, base_url, index_name, allowed_groups, owner_user_id, read_handler, read_group)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (repo_id)
		DO UPDATE SET display_name   = EXCLUDED.display_name,
		              base_url       = EXCLUDED.base_url,
		              allowed_groups = EXCLUDED.allowed_groups,
		              read_handler   = EXCLUDED.read_handler,
		              read_group     = EXCLUDED.read_group`,
		r.RepoID, r.DisplayName, r.BaseURL, r.IndexName, r.AllowedGroups, r.OwnerUserID, r.ReadHandler, r.ReadGroup)
	return err
}

// DeleteRepo removes the repo record. The caller is responsible for dropping
// the OpenSearch index first.
func (d *DB) DeleteRepo(ctx context.Context, repoID string) error {
	_, err := d.pool.Exec(ctx, `DELETE FROM search_repos WHERE repo_id = $1`, repoID)
	return err
}

// ListRepos returns all registered repos.
func (d *DB) ListRepos(ctx context.Context) ([]Repo, error) {
	rows, err := d.pool.Query(ctx,
		`SELECT repo_id, display_name, base_url, index_name, allowed_groups, owner_user_id, read_handler, read_group FROM search_repos ORDER BY repo_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Repo
	for rows.Next() {
		var r Repo
		if err := rows.Scan(&r.RepoID, &r.DisplayName, &r.BaseURL, &r.IndexName, &r.AllowedGroups, &r.OwnerUserID, &r.ReadHandler, &r.ReadGroup); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetRepo returns a single repo by ID.
func (d *DB) GetRepo(ctx context.Context, repoID string) (Repo, error) {
	var r Repo
	err := d.pool.QueryRow(ctx,
		`SELECT repo_id, display_name, base_url, index_name, allowed_groups, owner_user_id, read_handler, read_group
		   FROM search_repos WHERE repo_id = $1`, repoID).
		Scan(&r.RepoID, &r.DisplayName, &r.BaseURL, &r.IndexName, &r.AllowedGroups, &r.OwnerUserID, &r.ReadHandler, &r.ReadGroup)
	if errors.Is(err, pgx.ErrNoRows) {
		return Repo{}, fmt.Errorf("db: repo %q not found", repoID)
	}
	return r, err
}

// ---- Document operations -----------------------------------------------------

// DocRecord tracks a document's index state for deduplication and deletion.
type DocRecord struct {
	RepoID        string
	DocID         string
	SourceType    string
	ContentHash   string
	ChunkCount    int
	FolderID      string   // Folders.id of the containing folder; empty = root
	DocPrincipals []string // principals with ≥ view access; empty = inherits repo visibility
	SourceVersion string   // driver change token; empty for push-indexed docs

	// Content is the document's full sanitized text. It backs whole-file
	// and whole-declaration retrieval: chunks overlap and cap, so they
	// cannot be reassembled faithfully, and a push-indexed document has no
	// source to re-read. GetDoc does not populate it — use GetDocContent.
	Content string
}

// Execer is the Exec half of a pool or a transaction, so a write can run
// inside the caller's transaction or on its own.
type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Begin starts a transaction on the pool.
func (d *DB) Begin(ctx context.Context) (pgx.Tx, error) { return d.pool.Begin(ctx) }

// UpsertDoc inserts or replaces the document record.
func (d *DB) UpsertDoc(ctx context.Context, doc DocRecord) error {
	return UpsertDocOn(ctx, d.pool, doc)
}

// UpsertDocOn is UpsertDoc on a caller-supplied pool or transaction.
func UpsertDocOn(ctx context.Context, x Execer, doc DocRecord) error {
	doc.DocPrincipals = nonNilStrings(doc.DocPrincipals)
	var folderID *string
	if doc.FolderID != "" {
		folderID = &doc.FolderID
	}
	_, err := x.Exec(ctx, `
		INSERT INTO search_documents
			(repo_id, doc_id, source_type, content_hash, chunk_count, folder_id, doc_principals, source_version, content, indexed_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, now())
		ON CONFLICT (repo_id, doc_id)
		DO UPDATE SET source_type    = EXCLUDED.source_type,
		              content_hash   = EXCLUDED.content_hash,
		              chunk_count    = EXCLUDED.chunk_count,
		              folder_id      = EXCLUDED.folder_id,
		              doc_principals = EXCLUDED.doc_principals,
		              source_version = EXCLUDED.source_version,
		              content        = EXCLUDED.content,
		              indexed_at     = now()`,
		doc.RepoID, doc.DocID, doc.SourceType, doc.ContentHash, doc.ChunkCount,
		folderID, doc.DocPrincipals, doc.SourceVersion, doc.Content)
	return err
}

// UpdateDocSourceVersion records a new driver change token without
// touching anything else. It exists because DocRecord round-tripped
// through GetDoc carries no Content — re-upserting one to save a version
// would blank the stored document body.
func (d *DB) UpdateDocSourceVersion(ctx context.Context, repoID, docID, version string) error {
	_, err := d.pool.Exec(ctx,
		`UPDATE search_documents SET source_version = $3 WHERE repo_id = $1 AND doc_id = $2`,
		repoID, docID, version)
	return err
}

// GetDocContent returns a document's full stored text. Kept separate from
// GetDoc because the index path reads doc records on every sweep and has
// no use for the body.
func (d *DB) GetDocContent(ctx context.Context, repoID, docID string) (string, error) {
	var content string
	err := d.pool.QueryRow(ctx,
		`SELECT content FROM search_documents WHERE repo_id = $1 AND doc_id = $2`,
		repoID, docID).Scan(&content)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", pgx.ErrNoRows
	}
	return content, err
}

// GetMeta returns the value stored under key, or "" when absent.
func (d *DB) GetMeta(ctx context.Context, key string) (string, error) {
	var v string
	err := d.pool.QueryRow(ctx, `SELECT value FROM search_meta WHERE key = $1`, key).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// SetMeta writes key = value.
func (d *DB) SetMeta(ctx context.Context, key, value string) error {
	_, err := d.pool.Exec(ctx,
		`INSERT INTO search_meta (key, value) VALUES ($1, $2)
		 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, key, value)
	return err
}

// InvalidateAllDocs clears the two short-circuits that let a sweep skip a
// document — the content hash the chunker checks and the source version the
// driver checks — so the next sweep re-reads and re-chunks everything.
// Used when the index format or the embedding model changes.
func (d *DB) InvalidateAllDocs(ctx context.Context) (int64, error) {
	tag, err := d.pool.Exec(ctx,
		`UPDATE search_documents SET content_hash = '', source_version = ''`)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// InvalidateRepoDocs is InvalidateAllDocs for one repo, and lists its documents.
func (d *DB) InvalidateRepoDocs(ctx context.Context, repoID string) ([]string, error) {
	rows, err := d.pool.Query(ctx,
		`UPDATE search_documents SET content_hash = '', source_version = '' WHERE repo_id = $1 RETURNING doc_id`, repoID)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	return nonNilStrings(ids), err
}

// GetDoc returns the doc record, or an error if not found.
func (d *DB) GetDoc(ctx context.Context, repoID, docID string) (DocRecord, error) {
	var doc DocRecord
	var folderID *string
	err := d.pool.QueryRow(ctx,
		`SELECT repo_id, doc_id, source_type, content_hash, chunk_count, folder_id, doc_principals, source_version
		   FROM search_documents WHERE repo_id = $1 AND doc_id = $2`,
		repoID, docID).
		Scan(&doc.RepoID, &doc.DocID, &doc.SourceType, &doc.ContentHash, &doc.ChunkCount,
			&folderID, &doc.DocPrincipals, &doc.SourceVersion)
	if folderID != nil {
		doc.FolderID = *folderID
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return DocRecord{}, pgx.ErrNoRows
	}
	return doc, err
}

// ListDocsByDocID returns all docs with the given doc_id across all repos.
// For B2 files, doc_id equals the omni Files.id, so this finds the indexed
// entry for a specific file regardless of which repo it belongs to.
func (d *DB) ListDocsByDocID(ctx context.Context, docID string) ([]DocRecord, error) {
	rows, err := d.pool.Query(ctx,
		`SELECT repo_id, doc_id, folder_id, doc_principals FROM search_documents WHERE doc_id = $1`,
		docID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanDocRows(rows)
}

// ListDocsByFolderIDs returns all docs whose folder_id is in the given set.
// Use this after resolving descendant folder IDs from omni to find all docs
// affected by a folder-level ACL change.
func (d *DB) ListDocsByFolderIDs(ctx context.Context, folderIDs []string) ([]DocRecord, error) {
	if len(folderIDs) == 0 {
		return nil, nil
	}
	rows, err := d.pool.Query(ctx,
		`SELECT repo_id, doc_id, folder_id, doc_principals FROM search_documents
		  WHERE folder_id = ANY($1)`,
		folderIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanDocRows(rows)
}

func scanDocRows(rows pgx.Rows) ([]DocRecord, error) {
	defer rows.Close()
	var out []DocRecord
	for rows.Next() {
		var r DocRecord
		var folderID *string
		if err := rows.Scan(&r.RepoID, &r.DocID, &folderID, &r.DocPrincipals); err != nil {
			return nil, err
		}
		if folderID != nil {
			r.FolderID = *folderID
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UpdateDocPrincipals replaces the doc_principals list for one document.
func (d *DB) UpdateDocPrincipals(ctx context.Context, repoID, docID string, principals []string) error {
	_, err := d.pool.Exec(ctx,
		`UPDATE search_documents SET doc_principals = $3 WHERE repo_id = $1 AND doc_id = $2`,
		repoID, docID, nonNilStrings(principals))
	return err
}

// nonNilStrings turns a nil slice into an empty one.
//
// The TEXT[] columns here are NOT NULL DEFAULT '{}', but a column's default
// applies only when the statement OMITS it — pgx encodes a nil slice as an
// explicit SQL NULL, which the constraint then rejects. Normalising at the
// storage boundary means "the caller had nothing to say" cannot become a
// runtime error at any call site.
func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// UpsertAclShadow caches the file_id/folder_id association for a FileAcls row
// so that deletion events (which arrive after the row is gone from omni) can
// still identify the affected resource.
func (d *DB) UpsertAclShadow(ctx context.Context, aclID, fileID, folderID string) error {
	var fid, fol *string
	if fileID != "" {
		fid = &fileID
	}
	if folderID != "" {
		fol = &folderID
	}
	_, err := d.pool.Exec(ctx,
		`INSERT INTO file_acl_shadow (acl_id, file_id, folder_id) VALUES ($1, $2, $3)
		 ON CONFLICT (acl_id) DO UPDATE SET file_id = EXCLUDED.file_id, folder_id = EXCLUDED.folder_id`,
		aclID, fid, fol)
	return err
}

// PopAclShadow removes the shadow entry and returns the file_id and folder_id
// it held. Returns pgx.ErrNoRows when the acl_id was not cached.
func (d *DB) PopAclShadow(ctx context.Context, aclID string) (fileID, folderID string, err error) {
	err = d.pool.QueryRow(ctx,
		`DELETE FROM file_acl_shadow WHERE acl_id = $1 RETURNING COALESCE(file_id,''), COALESCE(folder_id,'')`,
		aclID).Scan(&fileID, &folderID)
	return
}

// DeleteDoc removes the document record.
func (d *DB) DeleteDoc(ctx context.Context, repoID, docID string) error {
	_, err := d.pool.Exec(ctx,
		`DELETE FROM search_documents WHERE repo_id = $1 AND doc_id = $2`, repoID, docID)
	return err
}
