package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/gen/ir"
)

// UniqueViolation is the typed error returned by Insert and Update
// when Postgres rejects a row with SQLSTATE 23505 (unique violation).
// Callers (typically the GraphQL layer) can errors.As it to render a
// structured client error instead of a generic database failure.
type UniqueViolation struct {
	// Table is the DSL table name (cased as in the IR).
	Table string
	// Columns are the columns that participate in the violated unique
	// index, in the order Postgres reports them. The slice may be
	// empty if pgx surfaced no detail.
	Columns []string
	// Constraint is the index/constraint name from Postgres.
	Constraint string
	// underlying retains the original pgconn.PgError for callers who
	// need the raw error chain.
	underlying error
}

func (e *UniqueViolation) Error() string {
	if len(e.Columns) > 0 {
		return fmt.Sprintf("unique violation on %s(%s)", e.Table, strings.Join(e.Columns, ", "))
	}
	if e.Constraint != "" {
		return fmt.Sprintf("unique violation on %s (constraint %s)", e.Table, e.Constraint)
	}
	return fmt.Sprintf("unique violation on %s", e.Table)
}

func (e *UniqueViolation) Unwrap() error { return e.underlying }

// classifyPgError converts a pg unique-violation into UniqueViolation;
// it returns err unchanged for any other class of error. The Postgres
// detail field looks like `Key (col_a, col_b)=(...) already exists.`
// when columns are present — we parse out the column list so callers
// see a structured field set rather than a free-text message.
func classifyPgError(table string, err error) error {
	if err == nil {
		return nil
	}
	var pg *pgconn.PgError
	if !errors.As(err, &pg) || pg.Code != "23505" {
		return err
	}
	return &UniqueViolation{
		Table:      table,
		Columns:    parseDetailColumns(pg.Detail),
		Constraint: pg.ConstraintName,
		underlying: err,
	}
}

// parseDetailColumns extracts the column list from Postgres's standard
// unique-violation detail message `Key (col_a, col_b)=(...) already
// exists.`. Returns nil for any other shape — better to surface an
// empty slice than a wrong one.
func parseDetailColumns(detail string) []string {
	const prefix = "Key ("
	i := strings.Index(detail, prefix)
	if i < 0 {
		return nil
	}
	rest := detail[i+len(prefix):]
	j := strings.Index(rest, ")")
	if j < 0 {
		return nil
	}
	raw := rest[:j]
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		c := strings.TrimSpace(p)
		if c != "" {
			out = append(out, c)
		}
	}
	return out
}

// pgxQuerier is the query surface PgxSource needs from its backend —
// satisfied by both *pgxpool.Pool (the autocommit default) and pgx.Tx
// (inside WithTx).
type pgxQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// PgxSource is the production DataSource. It wraps a pgxpool.Pool and
// dispatches every method to the SQL builders in sql.go. Each call is
// one round-trip; by default every statement autocommits. Mutations
// that need multi-statement atomicity use WithTx (the TxSource
// capability) — the callback's DataSource runs every call on one
// pgx.Tx that commits iff the callback returns nil.
//
// Every read and every RETURNING row carries uuid columns as
// lower-case canonical text (never [16]byte): scanRows normalizes
// them, so the DataSource contract is "uuid columns read back as
// canonical strings".
//
// **invariant:** the pool is unowned by PgxSource — Close is the
// caller's responsibility.
// **invariant:** q is the pool exactly when inTx is false; inside a
// WithTx callback q is the transaction and pool still points at the
// parent's pool (so Begin for a nested WithTx joins instead of forking).
type PgxSource struct {
	pool *pgxpool.Pool
	q    pgxQuerier
	inTx bool
}

// NewPgxSource returns a DataSource backed by pool.
func NewPgxSource(pool *pgxpool.Pool) *PgxSource {
	return &PgxSource{pool: pool, q: pool}
}

// WithTx runs fn against a DataSource whose every call shares one
// transaction, committed iff fn returns nil. Satisfies TxSource. A
// nested WithTx joins the ambient transaction rather than opening a
// second one — the outermost call owns commit/rollback.
func (s *PgxSource) WithTx(ctx context.Context, fn func(DataSource) error) error {
	if s.inTx {
		return fn(s)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("engine.PgxSource.WithTx begin: %w", err)
	}
	defer tx.Rollback(ctx) // no-op once committed
	if err := fn(&PgxSource{pool: s.pool, q: tx, inTx: true}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("engine.PgxSource.WithTx commit: %w", err)
	}
	return nil
}

func (s *PgxSource) List(ctx context.Context, t ir.TableDef, cols []string, opt ListOptions) ([]map[string]any, error) {
	sql, args := BuildSelect(t, cols, opt)
	rows, err := s.q.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("engine.PgxSource.List %s: %w", t.Name, err)
	}
	defer rows.Close()
	return scanRows(rows, cols)
}

func (s *PgxSource) GetByID(ctx context.Context, t ir.TableDef, cols []string, id any) (map[string]any, error) {
	sql, args, err := BuildSelectByID(t, cols, id)
	if err != nil {
		return nil, err
	}
	rows, err := s.q.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("engine.PgxSource.GetByID %s: %w", t.Name, err)
	}
	defer rows.Close()
	out, err := scanRows(rows, cols)
	if err != nil || len(out) == 0 {
		return nil, err
	}
	return out[0], nil
}

func (s *PgxSource) ListByForeignKey(ctx context.Context, t ir.TableDef, cols []string, fkCol string, fkValue any) ([]map[string]any, error) {
	sql := BuildSelectByForeignKey(t, cols, fkCol, fkValue)
	rows, err := s.q.Query(ctx, sql, fkValue)
	if err != nil {
		return nil, fmt.Errorf("engine.PgxSource.ListByForeignKey %s: %w", t.Name, err)
	}
	defer rows.Close()
	return scanRows(rows, cols)
}

func (s *PgxSource) LookupByIDs(ctx context.Context, t ir.TableDef, cols []string, ids []any) ([]map[string]any, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	sql, args, err := BuildSelectByIDs(t, cols, ids)
	if err != nil {
		return nil, err
	}
	rows, err := s.q.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("engine.PgxSource.LookupByIDs %s: %w", t.Name, err)
	}
	defer rows.Close()
	return scanRows(rows, cols)
}

func (s *PgxSource) Insert(ctx context.Context, t ir.TableDef, values map[string]any, returningCols []string) (map[string]any, error) {
	sql, args, err := BuildInsert(t, values, returningCols)
	if err != nil {
		return nil, err
	}
	rows, err := s.q.Query(ctx, sql, args...)
	if err != nil {
		if uv := classifyPgError(t.Name, err); uv != err {
			return nil, uv
		}
		return nil, fmt.Errorf("engine.PgxSource.Insert %s: %w", t.Name, err)
	}
	defer rows.Close()
	out, err := scanRows(rows, returningCols)
	if err != nil {
		if uv := classifyPgError(t.Name, err); uv != err {
			return nil, uv
		}
		return nil, err
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out[0], nil
}

func (s *PgxSource) Update(ctx context.Context, t ir.TableDef, id any, values map[string]any, returningCols []string) (map[string]any, error) {
	sql, args, err := BuildUpdate(t, id, values, returningCols)
	if err != nil {
		return nil, err
	}
	rows, err := s.q.Query(ctx, sql, args...)
	if err != nil {
		if uv := classifyPgError(t.Name, err); uv != err {
			return nil, uv
		}
		return nil, fmt.Errorf("engine.PgxSource.Update %s: %w", t.Name, err)
	}
	defer rows.Close()
	out, err := scanRows(rows, returningCols)
	if err != nil {
		if uv := classifyPgError(t.Name, err); uv != err {
			return nil, uv
		}
		return nil, err
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out[0], nil
}

// UpdateChecked is the compare-and-set UPDATE behind the ticket move
// hook: the write applies only when checkCol still holds checkVal. A
// nil row with a nil error means the predicate did not match — the
// ticket moved (or vanished) between the hook's read and this write.
func (s *PgxSource) UpdateChecked(ctx context.Context, t ir.TableDef, id any, values map[string]any, returningCols []string, checkCol string, checkVal any) (map[string]any, error) {
	sql, args, err := BuildUpdateChecked(t, id, values, returningCols, checkCol, checkVal)
	if err != nil {
		return nil, err
	}
	rows, err := s.q.Query(ctx, sql, args...)
	if err != nil {
		if uv := classifyPgError(t.Name, err); uv != err {
			return nil, uv
		}
		return nil, fmt.Errorf("engine.PgxSource.UpdateChecked %s: %w", t.Name, err)
	}
	defer rows.Close()
	out, err := scanRows(rows, returningCols)
	if err != nil {
		if uv := classifyPgError(t.Name, err); uv != err {
			return nil, uv
		}
		return nil, err
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out[0], nil
}

func (s *PgxSource) UpdateMatching(ctx context.Context, t ir.TableDef, id any, values map[string]any, returningCols []string, match map[string]any) (map[string]any, error) {
	sql, args, err := BuildUpdateMatching(t, id, values, returningCols, match)
	if err != nil {
		return nil, err
	}
	rows, err := s.q.Query(ctx, sql, args...)
	if err != nil {
		if uv := classifyPgError(t.Name, err); uv != err {
			return nil, uv
		}
		return nil, fmt.Errorf("engine.PgxSource.UpdateMatching %s: %w", t.Name, err)
	}
	defer rows.Close()
	out, err := scanRows(rows, returningCols)
	if err != nil {
		if uv := classifyPgError(t.Name, err); uv != err {
			return nil, uv
		}
		return nil, err
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out[0], nil
}

func (s *PgxSource) Delete(ctx context.Context, t ir.TableDef, id any) error {
	sql, args, err := BuildDelete(t, id)
	if err != nil {
		return err
	}
	if _, err := s.q.Exec(ctx, sql, args...); err != nil {
		return fmt.Errorf("engine.PgxSource.Delete %s: %w", t.Name, err)
	}
	return nil
}

func (s *PgxSource) Aggregate(ctx context.Context, t ir.TableDef, numericCols, orderableCols []string, opt ListOptions) (map[string]any, error) {
	sql, keys, args := BuildAggregate(t, numericCols, orderableCols, opt)
	rows, err := s.q.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("engine.PgxSource.Aggregate %s: %w", t.Name, err)
	}
	defer rows.Close()
	out, err := scanRows(rows, keys)
	if err != nil || len(out) == 0 {
		return nil, err
	}
	return out[0], nil
}

func (s *PgxSource) GroupBy(ctx context.Context, t ir.TableDef, byCols, numericCols, orderableCols []string, opt ListOptions) ([]map[string]any, error) {
	sql, keys, args := BuildGroupBy(t, byCols, numericCols, orderableCols, opt)
	rows, err := s.q.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("engine.PgxSource.GroupBy %s: %w", t.Name, err)
	}
	defer rows.Close()
	return scanRows(rows, keys)
}

// scanRows reads every row from rows into a slice of column-keyed
// maps. The keys come from the cols argument — pgx returns positional
// values, so the caller's projection order is authoritative. Every
// value passes through normalizeValue, so uuid columns come back as
// lower-case canonical text, never [16]byte.
func scanRows(rows pgxRows, cols []string) ([]map[string]any, error) {
	var out []map[string]any
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return nil, fmt.Errorf("scan row: %w", err)
		}
		if len(vals) != len(cols) {
			return nil, fmt.Errorf("scan row: got %d values, expected %d columns", len(vals), len(cols))
		}
		row := make(map[string]any, len(cols))
		for i, c := range cols {
			row[c] = normalizeValue(vals[i])
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// normalizeValue converts pgx wire types the row-map consumers cannot
// use into the Go values they expect. DSL `decimal` columns are Postgres
// numeric, which pgx returns as pgtype.Numeric — a type the GraphQL
// Float serializer, the validators and the aggregate switches all
// silently drop (null on the wire for every decimal read). An invalid
// numeric (SQL NULL arrives as nil before it gets here) reads as nil.
//
// pgx v5 returns uuid columns as [16]byte, which fmt.Sprint renders as
// "[123 22 …]" — text Postgres rejects as a uuid. normalizeValue
// converts both [16]byte and uuid.UUID to the lower-case canonical
// 36-char string, so uuid columns come back as canonical text. The
// [16]byte case is safe for every column type: pgx returns bytea as
// []byte, never [16]byte, so only uuid columns take this branch.
func normalizeValue(v any) any {
	switch n := v.(type) {
	case [16]byte:
		return uuid.UUID(n).String()
	case uuid.UUID:
		return n.String()
	case pgtype.Numeric:
		if !n.Valid {
			return nil
		}
		f, err := n.Float64Value()
		if err != nil || !f.Valid {
			return nil
		}
		return f.Float64
	case *pgtype.Numeric:
		if n == nil {
			return nil
		}
		return normalizeValue(*n)
	default:
		return v
	}
}

// MoveSubtree rewrites one subtree's ltree paths in a single UPDATE:
// every row at or below oldPath is re-rooted under newParentPath ("" =
// to root), preserving each row's suffix below the moving node. strip
// is nlevel(oldPath)-1, the subpath offset where the moving row's own
// label starts. Runs on s.q so a WithTx caller stays atomic.
// Descendants' updated_at is deliberately untouched.
//
// **invariant:** the caller has already cycle-checked (the new parent
// is neither the row nor a descendant) and computed the moving row's
// own new path; this method moves the stored paths only.
func (s *PgxSource) MoveSubtree(ctx context.Context, t ir.TableDef, oldPath, newParentPath string, strip int) (int64, error) {
	sql := `UPDATE ` + SQLTableName(t) + ` SET path = CASE WHEN $2 = '' THEN subpath(path, $3) ELSE $2::ltree || subpath(path, $3) END WHERE path <@ $1::ltree`
	tag, err := s.q.Exec(ctx, sql, oldPath, newParentPath, strip)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// pgxRows is the slice of pgx.Rows that scanRows uses. Declaring it as
// an interface here keeps PgxSource testable against any compatible
// mock without taking a hard dependency on pgx in the abstract.
type pgxRows interface {
	Next() bool
	Values() ([]any, error)
	Err() error
	Close()
}
