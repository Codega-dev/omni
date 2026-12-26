package engine

import (
	"fmt"
	"strings"

	"example.com/omni/gen/ir"
)

// sql.go: pure-function SQL builders that turn (table, columns, args)
// into a parameterized statement plus the args slice. They never touch
// a database — the pgxSource (or any other DataSource) is what wires
// the builder's output into pgx.

// SQLTableName returns the Postgres table name for a DSL table. The
// codegen pipeline lowercases DSL names; this matches that convention
// so the engine and the migrator agree on the schema's names.
func SQLTableName(t ir.TableDef) string { return t.SQLName() }

// PrimaryKeyColumn returns the DSL/SQL column name of t's primary key.
// Returns "" if the table has no @primaryKey field — every framework
// table is expected to have one, so callers can treat "" as a parser
// invariant violation.
func PrimaryKeyColumn(t ir.TableDef) string {
	for i := range t.Fields {
		if t.Fields[i].PrimaryKey {
			return t.Fields[i].Name
		}
	}
	return ""
}

// ListOptions controls filtering, sorting, and paging of a list query.
// A zero value lists every row in natural order.
type ListOptions struct {
	// Filter is a column-name-to-value map. All non-nil entries are
	// AND'd with equality predicates. Map keys must be DSL column
	// names; the schema layer is responsible for rejecting columns
	// not declared @filterable on the table.
	//
	// New code should prefer Predicate, which supports the full
	// operator vocabulary. Filter remains as a convenience for
	// simple equality lists and for tests.
	Filter map[string]any

	// Predicate, when non-nil, is the parsed WHERE-clause tree. It
	// supersedes Filter — both populated is a coding error and the
	// SQL builder treats Predicate as authoritative.
	Predicate *Predicate

	// PathFilters carry non-equality predicates the engine emits for
	// `ltree` columns. The GraphQL filter input adds `pathDescendantOf:
	// String` and `pathAncestorOf: String` arguments for each ltree
	// column; each populated value yields one Postgres `@>` or `<@`
	// predicate at SQL build time.
	PathFilters []PathFilter

	// VectorNear, when non-nil, drives a similarity-search query on a
	// `vector(N)` column. The SQL builder emits `ORDER BY <col> <=>
	// $N` and applies LIMIT k (overriding any caller-set Limit). The
	// filter input form is `filter: { <col>: { _near: { vector: [...],
	// k: N } } }`; predicateFromFilterArgs extracts it here rather than
	// leaving it in the Predicate tree because it changes the row
	// ordering / cardinality rather than acting as a WHERE clause.
	VectorNear *VectorNearOpt

	// GroupScope, when non-nil, restricts the result set to rows
	// whose `group_id` column is contained in the slice. It is
	// populated by the engine's default-deny scoping hook on
	// @scoped tables; callers don't set it directly. A non-nil but
	// empty slice on a @scoped table means "the caller has no group
	// membership" and the resolver short-circuits to no rows.
	GroupScope []string

	// OwnerScope, when non-nil, restricts the result set to rows
	// whose owner column equals UserID. It is populated by the
	// engine's personal hook on @personal tables; callers don't set
	// it directly. A nil scope means "unscoped"; a non-nil scope
	// with an empty UserID means "no user in context" and matches
	// no rows (never an error that leaks the table's existence).
	OwnerScope *OwnerScope

	// OrderBy clauses are applied in order. An empty slice yields
	// natural (primary-key ascending) order.
	OrderBy []OrderClause

	// Limit, when positive, caps the row count. Zero or negative
	// means no limit.
	Limit int

	// Offset, when positive, skips that many rows. Combine with
	// Limit + OrderBy for stable pagination.
	Offset int

	// PartitionBy names the column to partition by for a per-parent
	// limit (the inverse-list batch fetch). When PartitionLimit is
	// positive, BuildSelect emits the window form: an inner select
	// adding row_number() OVER (PARTITION BY <col> ORDER BY <order,
	// or the primary key when OrderBy is empty>) and an outer select
	// keeping rows whose number is at most the limit. The existing
	// whole-query LIMIT/OFFSET is not emitted in that form.
	PartitionBy string

	// PartitionLimit caps the rows per PartitionBy value. Zero or
	// negative means no per-partition cap (PartitionBy alone does
	// nothing). Omitted per-parent limit returns every matching
	// child, as a top-level list does.
	PartitionLimit int
}

// OwnerScope is one recipient-column equality constraint. Column is
// the DSL column name (e.g. recipient_id); UserID is the caller's id
// ("": matches no rows).
//
// **invariant:** a nil *OwnerScope means unscoped; a non-nil scope
// always adds its predicate, even with an empty UserID.
type OwnerScope struct {
	Column string
	UserID string
}

// VectorNearOpt is one similarity-search ORDER BY + LIMIT request.
//
// **invariant:** when ListOptions.VectorNear is non-nil, the SQL
// builder uses K as the effective limit (replacing ListOptions.Limit)
// and emits an `ORDER BY <Column> <=> $N` clause that takes precedence
// over ListOptions.OrderBy.
type VectorNearOpt struct {
	Column string
	Vector []float64
	K      int
}

// PredicateOp identifies one node in a predicate tree.
type PredicateOp int

const (
	OpEq PredicateOp = iota
	OpNeq
	OpIn
	OpNin
	OpGt
	OpGte
	OpLt
	OpLte
	OpLike
	OpILike
	// OpSearchILIKE is the default _search backing: substring match
	// with no index requirement. Falls back when a column has no
	// `searchable` modifier on the DSL.
	OpSearchILIKE
	// OpSearchTSQuery emits a `to_tsvector(col) @@ websearch_to_tsquery(...)`
	// predicate, requiring the GIN expression index the Atlas
	// emitter creates for `searchable` columns.
	OpSearchTSQuery
	OpIsNull
	// OpDescendantOf is the ltree `<@` containment operator: "is t a
	// descendant of (or equal to) path p?" Uses the GIST index.
	OpDescendantOf
	// OpAncestorOf is the ltree `@>` containment operator: "is t an
	// ancestor of (or equal to) path p?" Uses the GIST index.
	OpAncestorOf
	// OpLtreeMatch is the ltree `~` lquery pattern operator
	// ("campaign.*.product.*"). GIST-indexed.
	OpLtreeMatch
	OpAnd
	OpOr
	OpNot
)

// Predicate is one node in a filter tree. Column-level nodes carry
// Column, Op, and Value (or IsNull bool). Combinator nodes carry Op
// (And/Or/Not) and Sub.
//
// **invariant:** for column ops, Sub is empty and Column is non-empty;
// for combinator ops, Column is empty and Sub is non-empty. The
// schema layer constructs predicates that meet this contract; the SQL
// builder relies on it without re-checking at every node.
type Predicate struct {
	Op     PredicateOp
	Column string
	Value  any
	Sub    []Predicate
	// CastText compares the column through a ::text cast. The schema layer
	// sets it for substring operators (_ilike / _search) on a uuid column,
	// which has no ILIKE of its own — filtering an id column by a pasted
	// fragment is a first-class table affordance.
	CastText bool
}

// sqlColumn renders the predicate's column reference for the WHERE clause,
// applying the ::text cast when the schema layer marked one.
func (p *Predicate) sqlColumn() string {
	if p.CastText {
		return p.Column + "::text"
	}
	return p.Column
}

// PathFilter is one ltree predicate against a column.
type PathFilter struct {
	Column string // DSL column name (snake_case)
	Op     PathOp // DescendantOf or AncestorOf
	Path   string // ltree path the row is compared against
}

// PathOp selects the Postgres ltree operator to emit.
type PathOp int

const (
	// PathDescendantOf: row's column path is contained by (a descendant
	// of) the supplied path. Emits `column <@ $N`.
	PathDescendantOf PathOp = iota
	// PathAncestorOf: row's column path contains (is an ancestor of)
	// the supplied path. Emits `column @> $N`.
	PathAncestorOf
)

// OrderClause is one column + direction.
type OrderClause struct {
	Column string
	Desc   bool
}

// BuildSelectAll returns "SELECT cols FROM t" with no args. Kept as a
// convenience for callers that don't need filtering; equivalent to
// BuildSelect(t, cols, ListOptions{}).
func BuildSelectAll(t ir.TableDef, cols []string) string {
	sql, _ := BuildSelect(t, cols, ListOptions{})
	return sql
}

// BuildSelect is the full list-query builder. Returns the SQL string
// and its args slice. The arg order matches the placeholders ($1, $2…)
// in the WHERE clause; LIMIT/OFFSET are inlined as literals since
// pgx's prepared-statement cache benefits from a stable plan and the
// values are integers not user-influenced data.
//
// When PartitionBy is set with a positive PartitionLimit, the window
// form is emitted instead (see buildSelectPartition): one statement
// returning at most PartitionLimit rows per PartitionBy value.
func BuildSelect(t ir.TableDef, cols []string, opt ListOptions) (string, []any) {
	if opt.PartitionLimit > 0 && opt.PartitionBy != "" {
		return buildSelectPartition(t, cols, opt)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "SELECT %s FROM %s", joinColumns(cols), SQLTableName(t))
	args := make([]any, 0, len(opt.Filter)+len(opt.PathFilters))
	wroteWhere := false
	if opt.Predicate != nil {
		b.WriteString(" WHERE ")
		wroteWhere = true
		emitPredicate(&b, &args, opt.Predicate)
	} else if len(opt.Filter) > 0 {
		filterCols := sortedKeys(opt.Filter)
		b.WriteString(" WHERE ")
		wroteWhere = true
		for i, c := range filterCols {
			if i > 0 {
				b.WriteString(" AND ")
			}
			fmt.Fprintf(&b, "%s = $%d", c, len(args)+1)
			args = append(args, opt.Filter[c])
		}
	}
	for _, pf := range opt.PathFilters {
		if wroteWhere {
			b.WriteString(" AND ")
		} else {
			b.WriteString(" WHERE ")
			wroteWhere = true
		}
		op := "<@"
		if pf.Op == PathAncestorOf {
			op = "@>"
		}
		fmt.Fprintf(&b, "%s %s $%d::ltree", pf.Column, op, len(args)+1)
		args = append(args, pf.Path)
	}
	if opt.GroupScope != nil {
		if wroteWhere {
			b.WriteString(" AND ")
		} else {
			b.WriteString(" WHERE ")
			wroteWhere = true
		}
		fmt.Fprintf(&b, "group_id = ANY($%d)", len(args)+1)
		args = append(args, opt.GroupScope)
	}
	if opt.OwnerScope != nil {
		if wroteWhere {
			b.WriteString(" AND ")
		} else {
			b.WriteString(" WHERE ")
			wroteWhere = true
		}
		fmt.Fprintf(&b, "%s = $%d", opt.OwnerScope.Column, len(args)+1)
		args = append(args, opt.OwnerScope.UserID)
	}
	if opt.VectorNear != nil {
		// Similarity search takes over ORDER BY + LIMIT. Any caller-
		// supplied OrderBy / Limit is dropped — the query shape is
		// "find the K nearest neighbours by cosine distance," not
		// "filter, then page."
		fmt.Fprintf(&b, " ORDER BY %s <=> $%d", opt.VectorNear.Column, len(args)+1)
		args = append(args, vectorLiteral(opt.VectorNear.Vector))
		fmt.Fprintf(&b, " LIMIT %d", opt.VectorNear.K)
	} else {
		if len(opt.OrderBy) > 0 {
			b.WriteString(" ORDER BY ")
			for i, c := range opt.OrderBy {
				if i > 0 {
					b.WriteString(", ")
				}
				b.WriteString(c.Column)
				if c.Desc {
					b.WriteString(" DESC")
				} else {
					b.WriteString(" ASC")
				}
			}
		}
		if opt.Limit > 0 {
			fmt.Fprintf(&b, " LIMIT %d", opt.Limit)
		}
		if opt.Offset > 0 {
			fmt.Fprintf(&b, " OFFSET %d", opt.Offset)
		}
	}
	return b.String(), args
}

// buildSelectPartition emits the per-parent window form: an inner select
// adding row_number() OVER (PARTITION BY <col> ORDER BY <order, or the
// primary key when none>) and an outer select keeping rows whose number
// is at most the limit, returning only the requested columns ordered so
// each parent's rows stay in order. The whole-query LIMIT/OFFSET is not
// emitted in this form.
func buildSelectPartition(t ir.TableDef, cols []string, opt ListOptions) (string, []any) {
	var where strings.Builder
	args := make([]any, 0, len(opt.Filter)+len(opt.PathFilters)+1)
	wroteWhere := false
	if opt.Predicate != nil {
		where.WriteString(" WHERE ")
		wroteWhere = true
		emitPredicate(&where, &args, opt.Predicate)
	} else if len(opt.Filter) > 0 {
		filterCols := sortedKeys(opt.Filter)
		where.WriteString(" WHERE ")
		wroteWhere = true
		for i, c := range filterCols {
			if i > 0 {
				where.WriteString(" AND ")
			}
			fmt.Fprintf(&where, "%s = $%d", c, len(args)+1)
			args = append(args, opt.Filter[c])
		}
	}
	for _, pf := range opt.PathFilters {
		if wroteWhere {
			where.WriteString(" AND ")
		} else {
			where.WriteString(" WHERE ")
			wroteWhere = true
		}
		op := "<@"
		if pf.Op == PathAncestorOf {
			op = "@>"
		}
		fmt.Fprintf(&where, "%s %s $%d::ltree", pf.Column, op, len(args)+1)
		args = append(args, pf.Path)
	}
	if opt.GroupScope != nil {
		if wroteWhere {
			where.WriteString(" AND ")
		} else {
			where.WriteString(" WHERE ")
			wroteWhere = true
		}
		fmt.Fprintf(&where, "group_id = ANY($%d)", len(args)+1)
		args = append(args, opt.GroupScope)
	}
	if opt.OwnerScope != nil {
		if wroteWhere {
			where.WriteString(" AND ")
		} else {
			where.WriteString(" WHERE ")
			wroteWhere = true
		}
		fmt.Fprintf(&where, "%s = $%d", opt.OwnerScope.Column, len(args)+1)
		args = append(args, opt.OwnerScope.UserID)
	}
	// Window ordering: the order clauses, the vector distance when set,
	// or the primary key when no order is given.
	windowOrder := ""
	if opt.VectorNear != nil {
		windowOrder = fmt.Sprintf("%s <=> $%d", opt.VectorNear.Column, len(args)+1)
		args = append(args, vectorLiteral(opt.VectorNear.Vector))
	} else if len(opt.OrderBy) > 0 {
		parts := make([]string, len(opt.OrderBy))
		for i, c := range opt.OrderBy {
			if c.Desc {
				parts[i] = c.Column + " DESC"
			} else {
				parts[i] = c.Column + " ASC"
			}
		}
		windowOrder = strings.Join(parts, ", ")
	} else {
		pk := PrimaryKeyColumn(t)
		if pk == "" {
			pk = opt.PartitionBy
		}
		windowOrder = pk + " ASC"
	}
	// Inner projection: requested columns plus the partition column when
	// it is not already selected, so the outer ORDER BY can reference it.
	innerCols := append([]string{}, cols...)
	hasPart := false
	for _, c := range innerCols {
		if c == opt.PartitionBy {
			hasPart = true
			break
		}
	}
	if !hasPart && len(innerCols) > 0 {
		innerCols = append(innerCols, opt.PartitionBy)
	}
	var inner strings.Builder
	fmt.Fprintf(&inner, "SELECT %s, row_number() OVER (PARTITION BY %s ORDER BY %s) AS __rn FROM %s%s",
		joinColumns(innerCols), opt.PartitionBy, windowOrder, SQLTableName(t), where.String())
	var outer strings.Builder
	fmt.Fprintf(&outer, "SELECT %s FROM (%s) AS __part WHERE __rn <= %d ORDER BY %s ASC, __rn ASC",
		joinColumns(cols), inner.String(), opt.PartitionLimit, opt.PartitionBy)
	return outer.String(), args
}

// vectorLiteral formats a []float64 as pgvector's wire literal
// "[v1,v2,v3,…]" (text form; pgx's default codec accepts it for
// vector columns).
func vectorLiteral(v []float64) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, x := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%g", x)
	}
	b.WriteByte(']')
	return b.String()
}

// BuildSelectByID returns "SELECT cols FROM t WHERE pk = $1" and [id].
// Errors if t has no primary key.
func BuildSelectByID(t ir.TableDef, cols []string, id any) (string, []any, error) {
	pk := PrimaryKeyColumn(t)
	if pk == "" {
		return "", nil, fmt.Errorf("engine: table %q has no primary key", t.Name)
	}
	return fmt.Sprintf("SELECT %s FROM %s WHERE %s = $1",
		joinColumns(cols), SQLTableName(t), pk), []any{id}, nil
}

// BuildSelectByForeignKey returns "SELECT cols FROM t WHERE fkCol = $1"
// and [fkValue]. fkCol is the column on t, not on the referenced table.
func BuildSelectByForeignKey(t ir.TableDef, cols []string, fkCol string, fkValue any) string {
	return fmt.Sprintf("SELECT %s FROM %s WHERE %s = $1",
		joinColumns(cols), SQLTableName(t), fkCol)
}

// BuildSelectByIDs returns "SELECT cols FROM t WHERE pk = ANY($1)"
// for a batched lookup. Empty ids yields no SQL — callers should
// skip the call entirely. Errors if t has no primary key.
func BuildSelectByIDs(t ir.TableDef, cols []string, ids []any) (string, []any, error) {
	pk := PrimaryKeyColumn(t)
	if pk == "" {
		return "", nil, fmt.Errorf("engine: table %q has no primary key", t.Name)
	}
	return fmt.Sprintf("SELECT %s FROM %s WHERE %s = ANY($1)",
		joinColumns(cols), SQLTableName(t), pk), []any{ids}, nil
}

// BuildInsert returns an INSERT statement plus its args. The RETURNING
// clause includes everything in returningCols; the engine always wants
// at least the primary key back so it can rebuild the row map. values
// iteration order varies across runs, so the builder sorts columns
// before emitting the SQL — keeps test goldens stable.
//
// An empty values map produces `INSERT INTO t DEFAULT VALUES RETURNING …`
// — valid SQL when every column has a default or is nullable. Postgres
// rejects the statement at execution time if a non-null column has no
// default, which is the right place for that error to surface.
func BuildInsert(t ir.TableDef, values map[string]any, returningCols []string) (string, []any, error) {
	if len(values) == 0 {
		return fmt.Sprintf("INSERT INTO %s DEFAULT VALUES RETURNING %s",
			SQLTableName(t), joinColumns(returningCols)), nil, nil
	}
	cols := sortedKeys(values)
	placeholders := make([]string, len(cols))
	args := make([]any, len(cols))
	for i, c := range cols {
		placeholders[i] = fmt.Sprintf("$%d", i+1)
		args[i] = values[c]
	}
	sql := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s) RETURNING %s",
		SQLTableName(t),
		joinColumns(cols),
		strings.Join(placeholders, ", "),
		joinColumns(returningCols))
	return sql, args, nil
}

// bumpsUpdatedAt reports whether an update of t that writes values also sets
// updated_at to the database's now(). It does on every @timestamps table,
// with two exceptions: a patch that names updated_at itself keeps its value,
// and a comment moves only when its body is written, because
// updated_at > created_at is how a reader tells that a comment was edited —
// resolving one is not an edit.
func bumpsUpdatedAt(t ir.TableDef, values map[string]any) bool {
	if !t.Directives.Timestamps || t.FieldsByName["updated_at"] == nil {
		return false
	}
	if _, given := values["updated_at"]; given {
		return false
	}
	if t.Name == commentsTable {
		_, edited := values["body"]
		return edited
	}
	return true
}

// BuildUpdate returns "UPDATE t SET col = $n, … WHERE pk = $last
// RETURNING …" plus args. Empty values is an error — an update with no
// SET clause is a SQL syntax error and almost certainly a caller bug.
//
// **invariant:** all three update builders move updated_at the same way
// (bumpsUpdatedAt), so no write path can leave a changed row looking
// untouched.
func BuildUpdate(t ir.TableDef, id any, values map[string]any, returningCols []string) (string, []any, error) {
	pk := PrimaryKeyColumn(t)
	if pk == "" {
		return "", nil, fmt.Errorf("engine: table %q has no primary key", t.Name)
	}
	if len(values) == 0 {
		return "", nil, fmt.Errorf("engine: update of %s has no values", t.Name)
	}
	cols := sortedKeys(values)
	setClauses := make([]string, len(cols))
	args := make([]any, 0, len(cols)+1)
	for i, c := range cols {
		setClauses[i] = fmt.Sprintf("%s = $%d", c, i+1)
		args = append(args, values[c])
	}
	if bumpsUpdatedAt(t, values) {
		setClauses = append(setClauses, "updated_at = now()")
	}
	args = append(args, id)
	sql := fmt.Sprintf("UPDATE %s SET %s WHERE %s = $%d RETURNING %s",
		SQLTableName(t),
		strings.Join(setClauses, ", "),
		pk, len(args),
		joinColumns(returningCols))
	return sql, args, nil
}

// BuildUpdateChecked returns "UPDATE t SET col = $n, … WHERE pk = $n
// AND checkCol = $n+1 RETURNING …" plus args. It is the compare-and-set
// behind the ticket move hook: the anchor UPDATE carries the state the
// hook checked, so a mover that lost the race updates zero rows instead
// of overwriting the winner.
func BuildUpdateChecked(t ir.TableDef, id any, values map[string]any, returningCols []string, checkCol string, checkVal any) (string, []any, error) {
	pk := PrimaryKeyColumn(t)
	if pk == "" {
		return "", nil, fmt.Errorf("engine: table %q has no primary key", t.Name)
	}
	if len(values) == 0 {
		return "", nil, fmt.Errorf("engine: update of %s has no values", t.Name)
	}
	if checkCol == "" {
		return "", nil, fmt.Errorf("engine: checked update of %s needs a check column", t.Name)
	}
	cols := sortedKeys(values)
	setClauses := make([]string, len(cols))
	args := make([]any, 0, len(cols)+2)
	for i, c := range cols {
		setClauses[i] = fmt.Sprintf("%s = $%d", c, i+1)
		args = append(args, values[c])
	}
	if bumpsUpdatedAt(t, values) {
		setClauses = append(setClauses, "updated_at = now()")
	}
	args = append(args, id, checkVal)
	sql := fmt.Sprintf("UPDATE %s SET %s WHERE %s = $%d AND %s = $%d RETURNING %s",
		SQLTableName(t),
		strings.Join(setClauses, ", "),
		pk, len(args)-1,
		checkCol, len(args),
		joinColumns(returningCols))
	return sql, args, nil
}

// BuildUpdateMatching returns "UPDATE t SET col = $n, … WHERE pk = $n
// AND col = $m … RETURNING …" plus args, with match columns in sorted
// order. A nil match value emits "<col> IS NULL" and takes no argument,
// so the predicate stays null-safe where BuildUpdateChecked's "=" never
// matches NULL. Empty values or an empty match is an error.
func BuildUpdateMatching(t ir.TableDef, id any, values map[string]any, returningCols []string, match map[string]any) (string, []any, error) {
	pk := PrimaryKeyColumn(t)
	if pk == "" {
		return "", nil, fmt.Errorf("engine: table %q has no primary key", t.Name)
	}
	if len(values) == 0 {
		return "", nil, fmt.Errorf("engine: update of %s has no values", t.Name)
	}
	if len(match) == 0 {
		return "", nil, fmt.Errorf("engine: matching update of %s needs a match column", t.Name)
	}
	cols := sortedKeys(values)
	setClauses := make([]string, len(cols))
	args := make([]any, 0, len(cols)+len(match)+1)
	for i, c := range cols {
		setClauses[i] = fmt.Sprintf("%s = $%d", c, i+1)
		args = append(args, values[c])
	}
	if bumpsUpdatedAt(t, values) {
		setClauses = append(setClauses, "updated_at = now()")
	}
	args = append(args, id)
	pkPlace := len(args)
	where := fmt.Sprintf("%s = $%d", pk, pkPlace)
	for _, c := range sortedKeys(match) {
		v := match[c]
		if v == nil {
			where += fmt.Sprintf(" AND %s IS NULL", c)
			continue
		}
		args = append(args, v)
		where += fmt.Sprintf(" AND %s = $%d", c, len(args))
	}
	sql := fmt.Sprintf("UPDATE %s SET %s WHERE %s RETURNING %s",
		SQLTableName(t),
		strings.Join(setClauses, ", "),
		where,
		joinColumns(returningCols))
	return sql, args, nil
}

// BuildDelete returns "DELETE FROM t WHERE pk = $1" and [id].
func BuildDelete(t ir.TableDef, id any) (string, []any, error) {
	pk := PrimaryKeyColumn(t)
	if pk == "" {
		return "", nil, fmt.Errorf("engine: table %q has no primary key", t.Name)
	}
	return fmt.Sprintf("DELETE FROM %s WHERE %s = $1", SQLTableName(t), pk), []any{id}, nil
}

// BuildAggregate emits an aggregate query plus its args. The column
// list in the SELECT is: COUNT(*) AS count, then SUM/AVG/MIN/MAX
// expressions in the order they appear in numericCols / orderableCols.
// The output map keys mirror what the resolver expects:
//
//	"count"        → COUNT(*)
//	"sum_<col>"    → SUM(<col>)         (only for numericCols)
//	"avg_<col>"    → AVG(<col>)         (only for numericCols)
//	"min_<col>"    → MIN(<col>)         (orderableCols)
//	"max_<col>"    → MAX(<col>)         (orderableCols)
func BuildAggregate(t ir.TableDef, numericCols, orderableCols []string, opt ListOptions) (string, []string, []any) {
	exprs := []string{"COUNT(*)"}
	outKeys := []string{"count"}
	for _, c := range numericCols {
		exprs = append(exprs, "SUM("+c+")")
		outKeys = append(outKeys, "sum_"+c)
	}
	for _, c := range numericCols {
		exprs = append(exprs, "AVG("+c+")")
		outKeys = append(outKeys, "avg_"+c)
	}
	for _, c := range orderableCols {
		exprs = append(exprs, "MIN("+c+")")
		outKeys = append(outKeys, "min_"+c)
	}
	for _, c := range orderableCols {
		exprs = append(exprs, "MAX("+c+")")
		outKeys = append(outKeys, "max_"+c)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "SELECT %s FROM %s", strings.Join(exprs, ", "), SQLTableName(t))
	args := emitWhere(&b, opt)
	return b.String(), outKeys, args
}

// BuildGroupBy emits a grouped aggregate query. byCols become the
// leading SELECT columns plus the GROUP BY clause. Aggregate columns
// follow in the same order BuildAggregate uses, so the resolver can
// reuse the same key→column-name reshape logic.
func BuildGroupBy(t ir.TableDef, byCols, numericCols, orderableCols []string, opt ListOptions) (string, []string, []any) {
	cols := append([]string{}, byCols...)
	outKeys := append([]string{}, byCols...)
	exprs := append([]string{}, byCols...)
	exprs = append(exprs, "COUNT(*)")
	outKeys = append(outKeys, "count")
	_ = cols
	for _, c := range numericCols {
		exprs = append(exprs, "SUM("+c+")")
		outKeys = append(outKeys, "sum_"+c)
	}
	for _, c := range numericCols {
		exprs = append(exprs, "AVG("+c+")")
		outKeys = append(outKeys, "avg_"+c)
	}
	for _, c := range orderableCols {
		exprs = append(exprs, "MIN("+c+")")
		outKeys = append(outKeys, "min_"+c)
	}
	for _, c := range orderableCols {
		exprs = append(exprs, "MAX("+c+")")
		outKeys = append(outKeys, "max_"+c)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "SELECT %s FROM %s", strings.Join(exprs, ", "), SQLTableName(t))
	args := emitWhere(&b, opt)
	fmt.Fprintf(&b, " GROUP BY %s", strings.Join(byCols, ", "))
	if opt.Limit > 0 {
		// Caps the number of groups returned — a column-filter funnel
		// fetches distinct values by grouping on one column and uses
		// LIMIT cap+1 to detect "too many to list, switch to search".
		fmt.Fprintf(&b, " LIMIT %d", opt.Limit)
	}
	return b.String(), outKeys, args
}

// emitWhere shares the WHERE-clause logic between BuildSelect,
// BuildAggregate, and BuildGroupBy. It writes directly into b, and
// returns the args slice the caller appends to the final statement.
func emitWhere(b *strings.Builder, opt ListOptions) []any {
	args := make([]any, 0, len(opt.Filter)+len(opt.PathFilters))
	wroteWhere := false
	if opt.Predicate != nil {
		b.WriteString(" WHERE ")
		wroteWhere = true
		emitPredicate(b, &args, opt.Predicate)
	} else if len(opt.Filter) > 0 {
		filterCols := sortedKeys(opt.Filter)
		b.WriteString(" WHERE ")
		wroteWhere = true
		for i, c := range filterCols {
			if i > 0 {
				b.WriteString(" AND ")
			}
			fmt.Fprintf(b, "%s = $%d", c, len(args)+1)
			args = append(args, opt.Filter[c])
		}
	}
	for _, pf := range opt.PathFilters {
		if wroteWhere {
			b.WriteString(" AND ")
		} else {
			b.WriteString(" WHERE ")
			wroteWhere = true
		}
		op := "<@"
		if pf.Op == PathAncestorOf {
			op = "@>"
		}
		fmt.Fprintf(b, "%s %s $%d::ltree", pf.Column, op, len(args)+1)
		args = append(args, pf.Path)
	}
	if opt.GroupScope != nil {
		if wroteWhere {
			b.WriteString(" AND ")
		} else {
			b.WriteString(" WHERE ")
		}
		fmt.Fprintf(b, "group_id = ANY($%d)", len(args)+1)
		args = append(args, opt.GroupScope)
	}
	if opt.OwnerScope != nil {
		if wroteWhere {
			b.WriteString(" AND ")
		} else {
			b.WriteString(" WHERE ")
			wroteWhere = true
		}
		fmt.Fprintf(b, "%s = $%d", opt.OwnerScope.Column, len(args)+1)
		args = append(args, opt.OwnerScope.UserID)
	}
	return args
}

// AllColumns returns every column name on t in DSL declaration order.
// Used when the caller wants "give me the whole row" without computing
// a projection from the GraphQL selection set.
func AllColumns(t ir.TableDef) []string {
	out := make([]string, len(t.Fields))
	for i := range t.Fields {
		out[i] = t.Fields[i].Name
	}
	return out
}

// isWideBase reports whether a column of the given base type is wide:
// wide columns are fetched in a multi-row read only when needed.
func isWideBase(base string) bool {
	return base == "text" || base == "jsonb" || base == "vector"
}

// projectedColumns returns, in DSL declaration order, the names of the
// columns of t that a multi-row read should fetch. A field is included
// when it is the primary key, is not wide (see isWideBase), is a
// foreign key (References != nil), or is named in selected. Callers
// put two kinds of column into selected: the columns the query
// selects, and the columns another table's foreign key references. A
// nil selected is valid.
//
// Only the multi-row reads use it: listField, the LookupByIDs in
// prefetchRelations, the List in runInverseBatch, and the LookupByIDs
// in prefetchChildLevel. By-id reads (byIDField, the fkOutField
// GetByID fallback) and every write path keep AllColumns, because they
// read one row.
//
// Every column engine code reads from a row of a multi-row read is
// narrow, or is a foreign key and so is always fetched. Who reads
// what:
//   - the audit read hook (auditIDs) reads id and group_id;
//   - the scoped AfterRead reads group_id, which the parser requires
//     to be a foreign key;
//   - commentRowVisible reads audience (an enum), author_id and
//     audience_group_id (uuids);
//   - the personal AfterRead reads its @personal column, which the
//     parser requires to be a uuid referencing Users.id;
//   - savedFilterRowVisible reads owner_user_id and shared_group_id
//     (uuids);
//   - relation prefetch and inverse grouping read id, foreign keys
//     and referenced columns, which are always fetched.
//
// Engine code does read some wide columns: kind in byIDField,
// storage_key and kind in the file download URL, scope in the personal
// fan-out, and body in comment_mentions.go. It reads them only on
// by-id reads or write paths. None of the columns the hooks above
// read is wide, so no AfterReadNeeds mechanism exists; a future
// AfterRead hook that reads a wide column from a listed row must add
// one.
//
// The selection walk ignores @skip and @include. That can only fetch
// more columns than needed, so replies are unchanged.
func projectedColumns(t ir.TableDef, selected map[string]bool) []string {
	cols := make([]string, 0, len(t.Fields))
	for _, f := range t.Fields {
		if f.PrimaryKey || f.References != nil || !isWideBase(f.Type.Base) || selected[f.Name] {
			cols = append(cols, f.Name)
		}
	}
	return cols
}

// joinColumns turns a column slice into "a, b, c" with no quoting. The
// codegen DSL forbids identifiers that need quoting, so this is safe
// without escaping.
func joinColumns(cols []string) string {
	if len(cols) == 0 {
		return "*"
	}
	return strings.Join(cols, ", ")
}

// emitPredicate walks the tree and writes parameterized SQL to b. The
// emitter never interpolates user values into the SQL string — every
// leaf value goes through args and a $N placeholder, including the
// LIKE/ILIKE pattern strings.
func emitPredicate(b *strings.Builder, args *[]any, p *Predicate) {
	switch p.Op {
	case OpAnd, OpOr:
		if len(p.Sub) == 0 {
			// graphql-go can't easily enforce "non-empty array"; an
			// empty combinator collapses to TRUE/FALSE rather than
			// producing invalid SQL.
			if p.Op == OpAnd {
				b.WriteString("TRUE")
			} else {
				b.WriteString("FALSE")
			}
			return
		}
		sep := " AND "
		if p.Op == OpOr {
			sep = " OR "
		}
		b.WriteByte('(')
		for i := range p.Sub {
			if i > 0 {
				b.WriteString(sep)
			}
			emitPredicate(b, args, &p.Sub[i])
		}
		b.WriteByte(')')
	case OpNot:
		if len(p.Sub) == 0 {
			b.WriteString("TRUE") // NOT() collapses to TRUE so a no-op filter doesn't hide rows
			return
		}
		b.WriteString("NOT (")
		emitPredicate(b, args, &p.Sub[0])
		b.WriteByte(')')
	case OpIsNull:
		want, _ := p.Value.(bool)
		if want {
			fmt.Fprintf(b, "%s IS NULL", p.Column)
		} else {
			fmt.Fprintf(b, "%s IS NOT NULL", p.Column)
		}
	case OpIn, OpNin:
		op := "="
		if p.Op == OpNin {
			op = "<>"
		}
		fmt.Fprintf(b, "%s %s ANY($%d)", p.Column, op, len(*args)+1)
		*args = append(*args, p.Value)
	case OpSearchILIKE:
		// Wrap the user term in % markers so callers don't have to.
		fmt.Fprintf(b, "%s ILIKE $%d", p.sqlColumn(), len(*args)+1)
		*args = append(*args, "%"+fmt.Sprint(p.Value)+"%")
	case OpSearchTSQuery:
		// websearch_to_tsquery accepts Google-style search syntax and
		// is the safe input function for user-supplied text. The GIN
		// index on to_tsvector(col) makes this an indexed scan.
		fmt.Fprintf(b, "to_tsvector('english', %s) @@ websearch_to_tsquery('english', $%d)", p.Column, len(*args)+1)
		*args = append(*args, p.Value)
	case OpDescendantOf:
		// `<@ $n::ltree` — pg uses the explicit cast because the prepared
		// param arrives as text and the operator is strongly typed.
		fmt.Fprintf(b, "%s <@ $%d::ltree", p.Column, len(*args)+1)
		*args = append(*args, p.Value)
	case OpAncestorOf:
		fmt.Fprintf(b, "%s @> $%d::ltree", p.Column, len(*args)+1)
		*args = append(*args, p.Value)
	case OpLtreeMatch:
		fmt.Fprintf(b, "%s ~ $%d::lquery", p.Column, len(*args)+1)
		*args = append(*args, p.Value)
	default:
		sqlOp := map[PredicateOp]string{
			OpEq:    "=",
			OpNeq:   "<>",
			OpGt:    ">",
			OpGte:   ">=",
			OpLt:    "<",
			OpLte:   "<=",
			OpLike:  "LIKE",
			OpILike: "ILIKE",
		}[p.Op]
		fmt.Fprintf(b, "%s %s $%d", p.sqlColumn(), sqlOp, len(*args)+1)
		*args = append(*args, p.Value)
	}
}

func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}
