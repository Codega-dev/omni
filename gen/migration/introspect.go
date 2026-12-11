package migration

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// PGConn is the slice of pgx that Introspect / Plan / Apply need.
// *pgx.Conn, *pgxpool.Pool, *pgxpool.Conn, and pgx.Tx all satisfy it.
// Introspect only uses Query / QueryRow; Apply uses Exec — bundling
// them keeps the public API one interface instead of two.
type PGConn interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Introspect reads the public namespace's schema from conn and returns
// it as a Schema. The result satisfies sortSchema's invariant so it
// can be diffed directly against a BuildDesired result.
//
// Introspect looks at ordinary tables (relkind 'r') and partitioned
// parents (relkind 'p') in the `public` schema. Views, sequences,
// materialized views, and foreign tables are ignored — none of them
// appear in the IR. Partitions (relispartition) are ignored too, but
// for a different reason and with a different effect: a partition is
// a physical artifact of its parent's partitioning, not a table the
// DSL owns. Introspecting one as an ordinary table diffs its inherited
// check constraints against nothing and plans ALTER TABLE <partition>
// DROP CONSTRAINT — which Postgres refuses with 42P16 (inherited
// constraints can only be dropped on the parent). The parent itself
// IS introspected (its local constraints cascade correctly), with the
// partition key normalised out of its primary key below.
//
// Round-tripping nuance: Postgres normalises check / default
// expressions on STORE (wraps in parens, adds explicit type casts).
// normaliseExpr converts PG's canonical form back to the form
// BuildDesired emits so Diff sees them as equal. The set of
// normalisations is small and intentional; if a new check pattern is
// introduced it must be added there or Diff will see phantom changes.
func Introspect(ctx context.Context, conn PGConn) (Schema, error) {
	tables, err := listTables(ctx, conn)
	if err != nil {
		return Schema{}, fmt.Errorf("list tables: %w", err)
	}
	out := Schema{}
	for _, ref := range tables {
		t, err := introspectTable(ctx, conn, ref)
		if err != nil {
			return Schema{}, fmt.Errorf("introspect %q: %w", ref.name, err)
		}
		out.Tables = append(out.Tables, t)
	}
	sortSchema(&out)
	return out, nil
}

// tableRef pairs a table's name with its pg_class.oid; the oid drives
// every subsequent catalog query. partitioned marks a RANGE/LIST/HASH
// parent (relkind 'p') whose primary key carries the partition key.
type tableRef struct {
	oid         uint32
	name        string
	partitioned bool
}

// ControlPlaneTables are the server-owned tables cmd/omni creates directly and
// the DSL never describes: the schema history, the record of which owner
// supplies which fragment of the schema, and the process secrets.
//
// They must be exempt from introspection or every plan against a live database
// proposes dropping them, and applying would destroy the JWT signing key
// and the ownership record. Adding a server-owned table without adding
// it here is silent until someone applies the resulting plan — see
// TestControlPlaneTablesAreExempt in cmd/omni, which fails if the two drift.
//
// NOTE: "plugins" was once on this list, when it named the server-owned
// desired-plugin roster and the DSL table was PluginRegistrations. The
// roster has since merged into the DSL-owned Plugins table, so exempting
// the name blinds introspection to a DSL table: every plan proposes
// CREATE TABLE plugins and boot fails with 42P01/42P07. Do not re-add it
// unless server code creates a non-DSL table of that name again.
var ControlPlaneTables = []string{
	"schema_versions",
	"schema_fragments",
	"server_secrets",
}

func listTables(ctx context.Context, conn PGConn) ([]tableRef, error) {
	quoted := make([]string, len(ControlPlaneTables))
	for i, name := range ControlPlaneTables {
		quoted[i] = "'" + name + "'"
	}
	q := `
		SELECT c.oid, c.relname, c.relkind = 'p'
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public'
		  AND c.relkind IN ('r', 'p')
		  AND NOT c.relispartition
		  AND c.relname NOT IN (` + strings.Join(quoted, ", ") + `)
		ORDER BY c.relname`
	rows, err := conn.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []tableRef
	for rows.Next() {
		var ref tableRef
		if err := rows.Scan(&ref.oid, &ref.name, &ref.partitioned); err != nil {
			return nil, err
		}
		out = append(out, ref)
	}
	return out, rows.Err()
}

func introspectTable(ctx context.Context, conn PGConn, ref tableRef) (Table, error) {
	t := Table{Name: ref.name}
	var err error
	if t.Columns, err = introspectColumns(ctx, conn, ref.oid); err != nil {
		return t, fmt.Errorf("columns: %w", err)
	}
	if t.PrimaryKey, err = introspectPrimaryKey(ctx, conn, ref.oid); err != nil {
		return t, fmt.Errorf("primary key: %w", err)
	}
	if ref.partitioned {
		// A partitioned parent's PK always carries the partition key
		// (Postgres requires every partition key column in the PK),
		// while the DSL — which has no partition syntax — declares
		// the logical key. Normalise the introspected side so the
		// two compare equal; see stripPartitionKey.
		partKey, err := introspectPartitionKey(ctx, conn, ref.oid)
		if err != nil {
			return t, fmt.Errorf("partition key: %w", err)
		}
		t.PrimaryKey = stripPartitionKey(t.PrimaryKey, partKey)
	}
	// PK introspection drives index filtering: PG auto-creates an
	// index with the same name as the PK constraint, and BuildDesired
	// never emits that index separately. Filter it here so the two
	// Schemas round-trip byte-equal.
	skip := ""
	if t.PrimaryKey != nil {
		skip = t.PrimaryKey.Name
	}
	if t.Indexes, err = introspectIndexes(ctx, conn, ref.oid, skip); err != nil {
		return t, fmt.Errorf("indexes: %w", err)
	}
	if t.ForeignKeys, err = introspectForeignKeys(ctx, conn, ref.oid); err != nil {
		return t, fmt.Errorf("foreign keys: %w", err)
	}
	if t.Checks, err = introspectChecks(ctx, conn, ref.oid); err != nil {
		return t, fmt.Errorf("checks: %w", err)
	}
	return t, nil
}

func introspectColumns(ctx context.Context, conn PGConn, oid uint32) ([]Column, error) {
	const q = `
		SELECT
		  a.attname,
		  format_type(a.atttypid, a.atttypmod),
		  a.attnotnull,
		  pg_get_expr(d.adbin, d.adrelid)
		FROM pg_attribute a
		LEFT JOIN pg_attrdef d
		  ON d.adrelid = a.attrelid AND d.adnum = a.attnum
		WHERE a.attrelid = $1
		  AND a.attnum > 0
		  AND NOT a.attisdropped
		ORDER BY a.attname`
	rows, err := conn.Query(ctx, q, oid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Column
	for rows.Next() {
		var (
			name     string
			typ      string
			notnull  bool
			defaultV *string
		)
		if err := rows.Scan(&name, &typ, &notnull, &defaultV); err != nil {
			return nil, err
		}
		col := Column{
			Name:     name,
			Type:     typ,
			Nullable: !notnull,
		}
		if defaultV != nil {
			col.Default = normaliseDefault(*defaultV)
		}
		out = append(out, col)
	}
	return out, rows.Err()
}

func introspectPrimaryKey(ctx context.Context, conn PGConn, oid uint32) (*PrimaryKey, error) {
	const q = `
		SELECT
		  con.conname,
		  (SELECT array_agg(att.attname ORDER BY array_position(con.conkey, att.attnum))
		   FROM pg_attribute att
		   WHERE att.attrelid = con.conrelid AND att.attnum = ANY(con.conkey))
		FROM pg_constraint con
		WHERE con.conrelid = $1 AND con.contype = 'p'`
	var name string
	var cols []string
	err := conn.QueryRow(ctx, q, oid).Scan(&name, &cols)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &PrimaryKey{Name: name, Columns: cols}, nil
}

// introspectPartitionKey returns the partition key column names of a
// partitioned parent, in order. Expression partitions (partattrs 0)
// contribute nothing — the only partitioned family (audit trail) keys
// on a plain column, and an incomplete key merely under-strips below.
func introspectPartitionKey(ctx context.Context, conn PGConn, oid uint32) ([]string, error) {
	const q = `
		SELECT array_agg(a.attname ORDER BY u.ord)
		FROM pg_partitioned_table p
		JOIN LATERAL unnest(p.partattrs) WITH ORDINALITY AS u(attnum, ord) ON true
		JOIN pg_attribute a ON a.attrelid = p.partrelid AND a.attnum = u.attnum
		WHERE p.partrelid = $1`
	var key []string
	if err := conn.QueryRow(ctx, q, oid).Scan(&key); err != nil {
		return nil, err
	}
	return key, nil
}

// stripPartitionKey removes partition-key columns from an introspected
// primary key so a partitioned parent compares equal to its DSL shape.
// Postgres forces every partition key column into the PK while the DSL
// cannot declare partitioning at all — without this, every plan
// against a partitioned table carries a phantom DropPrimaryKey (and,
// worse, applying it fails: a partitioned PK cannot drop the key).
//
// The strip is one-directional by contract: the DSL never contains the
// partition key in a pk. If it ever does, the stripped introspection
// diffs loudly (perpetual drop+add) instead of silently corrupting —
// the safe direction for an assumption breach.
func stripPartitionKey(pk *PrimaryKey, partKey []string) *PrimaryKey {
	if pk == nil || len(partKey) == 0 {
		return pk
	}
	inKey := map[string]bool{}
	for _, c := range partKey {
		inKey[c] = true
	}
	// Copy, never filter in place: the caller's Columns still describes
	// the physical key elsewhere.
	kept := make([]string, 0, len(pk.Columns))
	for _, c := range pk.Columns {
		if !inKey[c] {
			kept = append(kept, c)
		}
	}
	if len(kept) == 0 {
		return nil
	}
	out := *pk
	out.Columns = kept
	return &out
}

func introspectIndexes(ctx context.Context, conn PGConn, oid uint32, skipName string) ([]Index, error) {
	// indkey is an int2vector of attribute numbers; 0 means the
	// column at that position is an expression (look it up via
	// pg_get_indexdef). indclass is an oidvector of opclass oids,
	// one per indexed column.
	const q = `
		SELECT
		  c.relname,
		  am.amname,
		  i.indisunique,
		  i.indexrelid,
		  i.indkey::int[],
		  i.indclass::oid[],
		  pg_get_expr(i.indpred, i.indrelid)
		FROM pg_index i
		JOIN pg_class c ON c.oid = i.indexrelid
		JOIN pg_am am ON am.oid = c.relam
		WHERE i.indrelid = $1
		ORDER BY c.relname`
	rows, err := conn.Query(ctx, q, oid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type rawIdx struct {
		idx         Index
		indexrelid  uint32
		attnums     []int32
		opclassOids []uint32
	}
	var raws []rawIdx
	for rows.Next() {
		var (
			name        string
			method      string
			unique      bool
			indexrelid  uint32
			attnums     []int32
			opclassOids []uint32
			where       *string
		)
		if err := rows.Scan(&name, &method, &unique, &indexrelid, &attnums, &opclassOids, &where); err != nil {
			return nil, err
		}
		if name == skipName {
			continue
		}
		idx := Index{
			Name:   name,
			Method: method,
			Unique: unique,
		}
		if where != nil {
			idx.Where = normaliseExpr(*where)
		}
		raws = append(raws, rawIdx{
			idx:         idx,
			indexrelid:  indexrelid,
			attnums:     attnums,
			opclassOids: opclassOids,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Resolve columns and opclasses per index — separate query
	// rounds, since each needs the parent index oid.
	if len(raws) == 0 {
		return nil, nil // nil (not empty slice) to round-trip equal with BuildDesired
	}
	out := make([]Index, 0, len(raws))
	for _, r := range raws {
		cols, err := resolveIndexColumns(ctx, conn, oid, r.indexrelid, r.attnums)
		if err != nil {
			return nil, fmt.Errorf("index %q columns: %w", r.idx.Name, err)
		}
		r.idx.Columns = cols
		opclasses, err := resolveIndexOpclasses(ctx, conn, r.opclassOids)
		if err != nil {
			return nil, fmt.Errorf("index %q opclasses: %w", r.idx.Name, err)
		}
		r.idx.Opclasses = opclasses
		out = append(out, r.idx)
	}
	return out, nil
}

// resolveIndexColumns turns an indkey int[] into IndexColumn entries.
// Zero attnums are expressions — pg_get_indexdef(indexoid, k, false)
// returns the kth expression text (1-indexed).
func resolveIndexColumns(ctx context.Context, conn PGConn, tableOid, indexOid uint32, attnums []int32) ([]IndexColumn, error) {
	out := make([]IndexColumn, len(attnums))
	for i, attnum := range attnums {
		if attnum == 0 {
			var expr string
			err := conn.QueryRow(ctx,
				`SELECT pg_get_indexdef($1, $2, false)`,
				indexOid, i+1,
			).Scan(&expr)
			if err != nil {
				return nil, err
			}
			out[i] = IndexColumn{Expression: normaliseExpr(expr)}
		} else {
			var name string
			err := conn.QueryRow(ctx,
				`SELECT attname FROM pg_attribute WHERE attrelid = $1 AND attnum = $2`,
				tableOid, attnum,
			).Scan(&name)
			if err != nil {
				return nil, err
			}
			out[i] = IndexColumn{Name: name}
		}
	}
	return out, nil
}

// resolveIndexOpclasses returns one entry per oid; the empty string
// means "default opclass for this column type" so it round-trips
// against the empty slice BuildDesired emits for vanilla indexes.
func resolveIndexOpclasses(ctx context.Context, conn PGConn, oids []uint32) ([]string, error) {
	out := make([]string, len(oids))
	for i, opc := range oids {
		var name string
		var isDefault bool
		err := conn.QueryRow(ctx,
			`SELECT opcname, opcdefault FROM pg_opclass WHERE oid = $1`,
			opc,
		).Scan(&name, &isDefault)
		if err != nil {
			return nil, err
		}
		if !isDefault {
			out[i] = name
		}
	}
	// If every entry is empty, collapse to nil so reflect.DeepEqual
	// against a freshly-built desired Schema matches.
	allEmpty := true
	for _, s := range out {
		if s != "" {
			allEmpty = false
			break
		}
	}
	if allEmpty {
		return nil, nil
	}
	return out, nil
}

func introspectForeignKeys(ctx context.Context, conn PGConn, oid uint32) ([]ForeignKey, error) {
	const q = `
		SELECT
		  con.conname,
		  (SELECT array_agg(att.attname ORDER BY array_position(con.conkey, att.attnum))
		   FROM pg_attribute att
		   WHERE att.attrelid = con.conrelid AND att.attnum = ANY(con.conkey)),
		  ref.relname,
		  (SELECT array_agg(refatt.attname ORDER BY array_position(con.confkey, refatt.attnum))
		   FROM pg_attribute refatt
		   WHERE refatt.attrelid = con.confrelid AND refatt.attnum = ANY(con.confkey)),
		  con.confupdtype::text,
		  con.confdeltype::text
		FROM pg_constraint con
		JOIN pg_class ref ON ref.oid = con.confrelid
		WHERE con.conrelid = $1 AND con.contype = 'f'
		ORDER BY con.conname`
	rows, err := conn.Query(ctx, q, oid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ForeignKey
	for rows.Next() {
		var fk ForeignKey
		var updCh, delCh string
		if err := rows.Scan(&fk.Name, &fk.Columns, &fk.RefTable, &fk.RefColumns, &updCh, &delCh); err != nil {
			return nil, err
		}
		fk.OnUpdate = fkActionFromChar(updCh)
		fk.OnDelete = fkActionFromChar(delCh)
		out = append(out, fk)
	}
	return out, rows.Err()
}

func introspectChecks(ctx context.Context, conn PGConn, oid uint32) ([]Check, error) {
	const q = `
		SELECT con.conname, pg_get_constraintdef(con.oid)
		FROM pg_constraint con
		WHERE con.conrelid = $1 AND con.contype = 'c'
		ORDER BY con.conname`
	rows, err := conn.Query(ctx, q, oid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Check
	for rows.Next() {
		var name, def string
		if err := rows.Scan(&name, &def); err != nil {
			return nil, err
		}
		// pg_get_constraintdef returns "CHECK (expr)" — strip the
		// "CHECK " prefix and the outer parens so Expr matches the
		// raw form BuildDesired emits.
		expr := strings.TrimPrefix(def, "CHECK ")
		expr = strings.TrimSpace(expr)
		expr = normaliseExpr(expr)
		out = append(out, Check{Name: name, Expr: expr})
	}
	return out, rows.Err()
}

// fkActionFromChar maps pg_constraint.confupdtype / confdeltype
// single-char codes to the canonical action name BuildDesired uses.
// 'a' = NO ACTION, 'r' = RESTRICT, 'c' = CASCADE, 'n' = SET NULL,
// 'd' = SET DEFAULT.
func fkActionFromChar(c string) string {
	switch c {
	case "a":
		return "NO ACTION"
	case "r":
		return "RESTRICT"
	case "c":
		return "CASCADE"
	case "n":
		return "SET NULL"
	case "d":
		return "SET DEFAULT"
	default:
		return c // surface unknown so a real bug isn't silently masked
	}
}

// normaliseExpr converts a PG-canonical expression text back to the
// raw form BuildDesired emits, so Diff treats them as equal.
//
// The set of normalisations is small and intentional. Postgres rewrites
// expressions on store in ways that don't round-trip byte-equal to the
// user's input; each rewrite below is one we've seen in practice for
// this codebase's DSL surface. Extend cautiously and add a unit test
// for each new pattern.
//
// Patterns handled:
//   - Outer parentheses are stripped one level.
//   - `::text`, `::regconfig`, `::"text"` casts on string literals are
//     dropped (whole-substring replace; the casts have no semantic effect
//     when comparing).
//   - `(N)::numeric` casts on integer literals are dropped.
//   - `x = ANY (ARRAY[a, b, ...])` rewritten by PG from `x IN (a, b)`
//     is converted back to the IN form (matching the enum check
//     expression BuildDesired emits).
func normaliseExpr(s string) string {
	s = strings.TrimSpace(s)
	// Strip casts FIRST, then loop stripOuterParens — cast stripping
	// can reveal a fresh outer-paren layer that wasn't visible before
	// (e.g. PG returns `((price > (0)::numeric))` which only collapses
	// to `price > 0` after both casts and outer-paren passes).
	s = strings.ReplaceAll(s, "::text", "")
	s = strings.ReplaceAll(s, "::regconfig", "")
	s = stripNumericLiteralCasts(s)
	s = anyArrayToIn(s)
	for {
		next := stripOuterParens(strings.TrimSpace(s))
		if next == s {
			break
		}
		s = next
	}
	return strings.TrimSpace(s)
}

// normaliseDefault is the column-default counterpart. PG canonicalises
// some defaults (adds parens, explicit casts); BuildDesired emits raw
// DSL text. The intersection of what we need to support is small —
// `gen_random_uuid()`, `now()`, `0`, `”` — and PG round-trips them
// untouched. The known rewrites are explicit-cast forms PG appends to
// literal defaults, which we strip: `'value'::text` and `'{}'::jsonb`.
// Without the jsonb strip, a `jsonb default('{}')` column diffs forever
// ('{}' desired vs '{}'::jsonb introspected → a perpetual "set default").
// A negative numeric default is stored as a quoted literal with a cast
// (`default(-1)` on a bigint reads back `'-1'::integer`); that form is
// turned into the bare number, so a numeric default compares by value.
func normaliseDefault(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "::text", "")
	s = strings.ReplaceAll(s, "::jsonb", "")
	if m := quotedNumericCast.FindStringSubmatch(s); m != nil {
		s = m[1]
	}
	return s
}

// quotedNumericCast matches a whole default that is a quoted numeric
// literal cast to a numeric type: `'-1'::integer`, `'-2.5'::numeric`,
// `'3'::double precision`. The first group is the bare number.
var quotedNumericCast = regexp.MustCompile(`^'(-?[0-9]+(?:\.[0-9]+)?)'::(?:integer|bigint|smallint|numeric|real|double precision)$`)

// stripOuterParens removes one level of balanced outer parens, if
// present. Used to undo PG's habit of wrapping whole check / default
// expressions in parens.
func stripOuterParens(s string) string {
	if len(s) < 2 || s[0] != '(' || s[len(s)-1] != ')' {
		return s
	}
	// Must be a *single* balanced pair around the entire string, not
	// two separate paren groups like "(a) AND (b)" which would be
	// wrongly stripped.
	depth := 0
	for i, r := range s {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 && i != len(s)-1 {
				return s // closes before the end → not outermost
			}
		}
	}
	return strings.TrimSpace(s[1 : len(s)-1])
}

// stripNumericLiteralCasts strips `::numeric` casts from integer
// literals: "(0)::numeric" → "0", "(1.5)::numeric" → "1.5". Only
// touches the simple parenthesised-literal form PG produces for
// `price > 0` style checks.
func stripNumericLiteralCasts(s string) string {
	// Repeated until stable to handle multiple occurrences.
	for {
		next := strings.ReplaceAll(s, ")::numeric", ")")
		if next == s {
			break
		}
		s = next
	}
	// Strip the parens added by the cast: "(0)" → "0" only when the
	// content is a numeric literal. To avoid breaking "(a + b)" style
	// grouping, only touch (digits[.digits]).
	return stripParensAroundNumericLiterals(s)
}

func stripParensAroundNumericLiterals(s string) string {
	var b strings.Builder
	i := 0
	for i < len(s) {
		if s[i] == '(' {
			// look ahead for a numeric literal followed by ')'
			j := i + 1
			for j < len(s) && (isDigit(s[j]) || s[j] == '.' || s[j] == '-') {
				j++
			}
			if j > i+1 && j < len(s) && s[j] == ')' {
				b.WriteString(s[i+1 : j])
				i = j + 1
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// anyArrayToIn rewrites `<expr> = ANY (ARRAY[a, b, ...])` to
// `<expr> IN (a, b, ...)`. PG canonicalises `x IN (...)` to the ANY
// form on store, so the round-trip needs the inverse rewrite to keep
// enum checks equal across Diff.
//
// Limited to one occurrence per string for now — our enum checks are
// single-clause. If a future check combines multiple IN predicates
// the regex would need to be applied repeatedly with care to nesting.
func anyArrayToIn(s string) string {
	const marker = "= ANY (ARRAY["
	i := strings.Index(s, marker)
	if i < 0 {
		return s
	}
	// Scan from i+len(marker) to find the matching `])`.
	start := i + len(marker)
	depth := 1
	end := -1
	for j := start; j < len(s); j++ {
		switch s[j] {
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				// expect ')' immediately after
				if j+1 < len(s) && s[j+1] == ')' {
					end = j
				}
				break
			}
		}
		if end >= 0 {
			break
		}
	}
	if end < 0 {
		return s
	}
	inner := s[start:end]
	// Find the `=` before the marker — everything up to that point
	// (trimmed) is the left-hand-side expression.
	lhsEnd := i
	for lhsEnd > 0 && s[lhsEnd-1] == ' ' {
		lhsEnd--
	}
	// Drop trailing '=' on lhs
	if lhsEnd > 0 && s[lhsEnd-1] == '=' {
		lhsEnd--
	}
	lhs := strings.TrimSpace(s[:lhsEnd])
	tail := ""
	if end+2 < len(s) {
		tail = s[end+2:]
	}
	return lhs + " IN (" + inner + ")" + tail
}
