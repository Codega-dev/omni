package migration

import (
	"fmt"
	"strings"
)

// Op is one DDL step in a migration plan. Implementations are pure
// data — SQL() builds the statement string deterministically and has
// no side effects. Apply wraps the whole []Op in a transaction and
// runs SQL() statements in order.
//
// **invariant:** SQL() never returns a trailing semicolon — the
// caller adds it (or driver-level statement framing does). The
// statement returned must be a single PG-parseable statement.
type Op interface {
	SQL() string
	// Description is a one-line human-readable summary, suitable for
	// dry-run plan output. Format is "<verb> <object> [<details>]"
	// e.g. "add column items.slug", "drop index orgs_name_idx",
	// "create table items".
	Description() string
	// Destructive reports whether the op could destroy data or fail
	// on a populated table. Plan refuses to emit any destructive op
	// unless PlanOptions.AllowDestructive is set.
	Destructive() bool
}

// ----------------------------------------------------------------------
// Table ops
// ----------------------------------------------------------------------

// CreateTable emits a single CREATE TABLE with all columns inline. PK,
// indexes, FKs, and checks are emitted as separate ops after the
// table itself exists — that keeps Diff symmetric (drop = reverse of
// add) and lets the FK topological sort work without special-casing.
type CreateTable struct {
	Table Table // Table.PrimaryKey/Indexes/ForeignKeys/Checks are ignored here
}

func (o CreateTable) SQL() string {
	var b strings.Builder
	fmt.Fprintf(&b, "CREATE TABLE %s (\n", quoteIdent(o.Table.Name))
	for i, c := range o.Table.Columns {
		if i > 0 {
			b.WriteString(",\n")
		}
		b.WriteString("  ")
		b.WriteString(columnSpec(c))
	}
	b.WriteString("\n)")
	return b.String()
}

func (o CreateTable) Description() string  { return "create table " + o.Table.Name }
func (o CreateTable) Destructive() bool    { return false }

// DropTable issues a CASCADE drop so dependent FKs/indexes vanish too.
// CASCADE matters: Diff drops FKs and indexes before tables in normal
// flow, but if a hand-introspected drift contains an FK Diff didn't
// see, CASCADE keeps the apply from wedging mid-transaction.
type DropTable struct {
	Name string
}

func (o DropTable) SQL() string         { return "DROP TABLE " + quoteIdent(o.Name) + " CASCADE" }
func (o DropTable) Description() string { return "drop table " + o.Name }
func (o DropTable) Destructive() bool   { return true }

// RenameTable renames a table in place: ALTER TABLE a RENAME TO b.
// The rename is declared by a `table <OldName>` line inside a
// `rename NewName { ... }` block (see tablerenames.go), never
// inferred — Diff stays purely structural and still reports an
// undeclared rename as drop+add. Postgres carries the rows, the
// constraints, the indexes, and the FKs pointing at the table along
// with it, and rewrites view definitions to the renamed relation, so
// the data survives; the constraint and index names that embed the
// old table name are moved onto the desired names by the
// RenameConstraint and RenameIndex ops TableRenameOps emits beside
// this one.
type RenameTable struct {
	From string
	To   string
}

func (o RenameTable) SQL() string {
	return "ALTER TABLE " + quoteIdent(o.From) + " RENAME TO " + quoteIdent(o.To)
}

func (o RenameTable) Description() string {
	return "rename table " + o.From + " → " + o.To
}

func (o RenameTable) Destructive() bool { return false }

// RenameConstraint renames a table constraint (primary key, foreign
// key, or check) in place. Emitted by TableRenameOps when a table
// rename moves the constraint off its desired name — constraint
// names embed the table name.
type RenameConstraint struct {
	Table string
	From  string
	To    string
}

func (o RenameConstraint) SQL() string {
	return "ALTER TABLE " + quoteIdent(o.Table) +
		" RENAME CONSTRAINT " + quoteIdent(o.From) +
		" TO " + quoteIdent(o.To)
}

func (o RenameConstraint) Description() string {
	return "rename constraint " + o.Table + "." + o.From + " → " + o.To
}

func (o RenameConstraint) Destructive() bool { return false }

// RenameIndex renames an index in place. Emitted by TableRenameOps
// when a table rename moves the index off its desired name — index
// names embed the table name. The index backing a constraint is
// renamed with the constraint (PG keeps one name for both), so
// TableRenameOps skips it here.
type RenameIndex struct {
	From string
	To   string
}

func (o RenameIndex) SQL() string {
	return "ALTER INDEX " + quoteIdent(o.From) + " RENAME TO " + quoteIdent(o.To)
}

func (o RenameIndex) Description() string {
	return "rename index " + o.From + " → " + o.To
}

func (o RenameIndex) Destructive() bool { return false }

// DropView drops a read view if present. TableRenameOps emits it for
// the old bare name of a renamed ticket kind: PG rebinds the old
// view to the renamed extension table automatically, so leaving it
// would keep a second view over the same data under the dead kind's
// name. Not destructive: a view holds no data, and the declared
// rename is the authorization — the view at the old name is obsolete
// by definition.
type DropView struct {
	Name string
}

func (o DropView) SQL() string         { return "DROP VIEW IF EXISTS " + quoteIdent(o.Name) }
func (o DropView) Description() string { return "drop view " + o.Name }
func (o DropView) Destructive() bool   { return false }

// ----------------------------------------------------------------------
// Column ops
// ----------------------------------------------------------------------

// AddColumn appends a column to an existing table.
//
// Destructive when the column is NOT NULL without a DEFAULT — PG will
// scan existing rows and fail if any exist. A NOT NULL column WITH a
// DEFAULT is safe: PG backfills.
type AddColumn struct {
	Table  string
	Column Column
}

func (o AddColumn) SQL() string {
	return "ALTER TABLE " + quoteIdent(o.Table) + " ADD COLUMN " + columnSpec(o.Column)
}

func (o AddColumn) Description() string {
	return "add column " + o.Table + "." + o.Column.Name
}

func (o AddColumn) Destructive() bool {
	return !o.Column.Nullable && o.Column.Default == ""
}

// DropColumn removes a column. Always destructive — PG drops with the
// data.
type DropColumn struct {
	Table  string
	Column string
}

func (o DropColumn) SQL() string {
	return "ALTER TABLE " + quoteIdent(o.Table) + " DROP COLUMN " + quoteIdent(o.Column)
}

func (o DropColumn) Description() string { return "drop column " + o.Table + "." + o.Column }
func (o DropColumn) Destructive() bool   { return true }

// RenameColumn renames a column in place: ALTER TABLE t RENAME COLUMN
// f TO t2. The rename is declared in a `rename T { column f t2 }`
// block (see renames.go), never inferred — Diff stays purely
// structural and still reports an undeclared rename as drop+add.
// Postgres carries constraints and indexes along with the column,
// so the data survives; only an index whose name embeds the old
// column name may follow as a drop+create (see ColumnRenameOps).
type RenameColumn struct {
	Table string
	From  string
	To    string
}

func (o RenameColumn) SQL() string {
	return "ALTER TABLE " + quoteIdent(o.Table) +
		" RENAME COLUMN " + quoteIdent(o.From) +
		" TO " + quoteIdent(o.To)
}

func (o RenameColumn) Description() string {
	return "rename column " + o.Table + "." + o.From + " → " + o.To
}

func (o RenameColumn) Destructive() bool { return false }

// AlterColumnType changes a column's type. Always destructive — PG
// may reject the cast at runtime if data doesn't fit. v1 doesn't
// emit a USING clause; the DSL author can drop+add if a lossy cast
// is really intended.
type AlterColumnType struct {
	Table  string
	Column string
	NewType string
}

func (o AlterColumnType) SQL() string {
	return "ALTER TABLE " + quoteIdent(o.Table) +
		" ALTER COLUMN " + quoteIdent(o.Column) +
		" TYPE " + o.NewType
}

func (o AlterColumnType) Description() string {
	return "alter type " + o.Table + "." + o.Column + " → " + o.NewType
}

func (o AlterColumnType) Destructive() bool { return true }

// AlterColumnNullable adds or drops a NOT NULL constraint. Adding NOT
// NULL is destructive (may fail on existing rows); dropping NOT NULL
// is safe.
type AlterColumnNullable struct {
	Table    string
	Column   string
	Nullable bool // target state
}

func (o AlterColumnNullable) SQL() string {
	verb := "SET NOT NULL"
	if o.Nullable {
		verb = "DROP NOT NULL"
	}
	return "ALTER TABLE " + quoteIdent(o.Table) +
		" ALTER COLUMN " + quoteIdent(o.Column) + " " + verb
}

func (o AlterColumnNullable) Description() string {
	if o.Nullable {
		return "drop NOT NULL on " + o.Table + "." + o.Column
	}
	return "add NOT NULL on " + o.Table + "." + o.Column
}

func (o AlterColumnNullable) Destructive() bool { return !o.Nullable }

// AlterColumnDefault sets or drops a column default. Non-destructive
// either way — PG just updates the catalog; existing rows are
// unaffected.
type AlterColumnDefault struct {
	Table   string
	Column  string
	Default string // empty = DROP DEFAULT
}

func (o AlterColumnDefault) SQL() string {
	if o.Default == "" {
		return "ALTER TABLE " + quoteIdent(o.Table) +
			" ALTER COLUMN " + quoteIdent(o.Column) + " DROP DEFAULT"
	}
	return "ALTER TABLE " + quoteIdent(o.Table) +
		" ALTER COLUMN " + quoteIdent(o.Column) +
		" SET DEFAULT " + o.Default
}

func (o AlterColumnDefault) Description() string {
	if o.Default == "" {
		return "drop default on " + o.Table + "." + o.Column
	}
	return "set default on " + o.Table + "." + o.Column + " = " + o.Default
}

func (o AlterColumnDefault) Destructive() bool { return false }

// ----------------------------------------------------------------------
// Primary key ops
// ----------------------------------------------------------------------

// AddPrimaryKey adds a PK constraint. Non-destructive — fails at
// runtime if duplicate values exist, but doesn't destroy anything.
type AddPrimaryKey struct {
	Table   string
	Name    string // constraint name; if empty, PG synthesises one
	Columns []string
}

func (o AddPrimaryKey) SQL() string {
	cons := ""
	if o.Name != "" {
		cons = "CONSTRAINT " + quoteIdent(o.Name) + " "
	}
	return "ALTER TABLE " + quoteIdent(o.Table) +
		" ADD " + cons + "PRIMARY KEY (" + quoteIdents(o.Columns) + ")"
}

func (o AddPrimaryKey) Description() string {
	return "add primary key on " + o.Table + " (" + strings.Join(o.Columns, ", ") + ")"
}

func (o AddPrimaryKey) Destructive() bool { return false }

// DropPrimaryKey drops a PK constraint by name.
type DropPrimaryKey struct {
	Table string
	Name  string
}

func (o DropPrimaryKey) SQL() string {
	return "ALTER TABLE " + quoteIdent(o.Table) +
		" DROP CONSTRAINT " + quoteIdent(o.Name)
}

func (o DropPrimaryKey) Description() string { return "drop primary key " + o.Name }
func (o DropPrimaryKey) Destructive() bool   { return true }

// ----------------------------------------------------------------------
// Index ops
// ----------------------------------------------------------------------

// CreateIndex creates a btree/gist/gin/hnsw index, unique or not. The
// emitter handles per-column opclasses (vector_cosine_ops) and
// expression columns (to_tsvector(body)) — the two non-trivial cases
// from the existing atlas.go.
type CreateIndex struct {
	Index Index
	Table string
}

func (o CreateIndex) SQL() string {
	var b strings.Builder
	b.WriteString("CREATE ")
	if o.Index.Unique {
		b.WriteString("UNIQUE ")
	}
	b.WriteString("INDEX ")
	b.WriteString(quoteIdent(o.Index.Name))
	b.WriteString(" ON ")
	b.WriteString(quoteIdent(o.Table))
	method := o.Index.Method
	if method == "" {
		method = "btree"
	}
	if method != "btree" {
		b.WriteString(" USING ")
		b.WriteString(strings.ToLower(method))
	}
	b.WriteString(" (")
	for i, c := range o.Index.Columns {
		if i > 0 {
			b.WriteString(", ")
		}
		if c.Expression != "" {
			b.WriteString("(")
			b.WriteString(c.Expression)
			b.WriteString(")")
		} else {
			b.WriteString(quoteIdent(c.Name))
		}
		if i < len(o.Index.Opclasses) && o.Index.Opclasses[i] != "" {
			b.WriteString(" ")
			b.WriteString(o.Index.Opclasses[i])
		}
	}
	b.WriteString(")")
	if o.Index.Where != "" {
		b.WriteString(" WHERE ")
		b.WriteString(o.Index.Where)
	}
	return b.String()
}

func (o CreateIndex) Description() string {
	kind := "index"
	if o.Index.Unique {
		kind = "unique index"
	}
	return "create " + kind + " " + o.Index.Name + " on " + o.Table
}

func (o CreateIndex) Destructive() bool { return false }

// DropIndex drops by name. Index names are unique per schema in PG.
type DropIndex struct {
	Name string
}

func (o DropIndex) SQL() string         { return "DROP INDEX " + quoteIdent(o.Name) }
func (o DropIndex) Description() string { return "drop index " + o.Name }
func (o DropIndex) Destructive() bool   { return true }

// ----------------------------------------------------------------------
// Foreign key ops
// ----------------------------------------------------------------------

// AddForeignKey adds an FK constraint. Non-destructive (fails at
// runtime if data violates the constraint, but doesn't destroy
// anything).
type AddForeignKey struct {
	Table string
	FK    ForeignKey
}

func (o AddForeignKey) SQL() string {
	onDelete := o.FK.OnDelete
	if onDelete == "" {
		onDelete = "NO ACTION"
	}
	onUpdate := o.FK.OnUpdate
	if onUpdate == "" {
		onUpdate = "NO ACTION"
	}
	return "ALTER TABLE " + quoteIdent(o.Table) +
		" ADD CONSTRAINT " + quoteIdent(o.FK.Name) +
		" FOREIGN KEY (" + quoteIdents(o.FK.Columns) + ")" +
		" REFERENCES " + quoteIdent(o.FK.RefTable) +
		" (" + quoteIdents(o.FK.RefColumns) + ")" +
		" ON UPDATE " + onUpdate +
		" ON DELETE " + onDelete
}

func (o AddForeignKey) Description() string {
	return "add foreign key " + o.FK.Name + " on " + o.Table
}

func (o AddForeignKey) Destructive() bool { return false }

// DropForeignKey drops by constraint name.
type DropForeignKey struct {
	Table string
	Name  string
}

func (o DropForeignKey) SQL() string {
	return "ALTER TABLE " + quoteIdent(o.Table) +
		" DROP CONSTRAINT " + quoteIdent(o.Name)
}

func (o DropForeignKey) Description() string { return "drop foreign key " + o.Name }
func (o DropForeignKey) Destructive() bool   { return true }

// ----------------------------------------------------------------------
// Check ops
// ----------------------------------------------------------------------

// AddCheck adds a CHECK constraint.
type AddCheck struct {
	Table string
	Check Check
}

func (o AddCheck) SQL() string {
	return "ALTER TABLE " + quoteIdent(o.Table) +
		" ADD CONSTRAINT " + quoteIdent(o.Check.Name) +
		" CHECK (" + o.Check.Expr + ")"
}

func (o AddCheck) Description() string {
	return "add check " + o.Check.Name + " on " + o.Table
}

func (o AddCheck) Destructive() bool { return false }

// DropCheck drops by constraint name.
type DropCheck struct {
	Table string
	Name  string
}

func (o DropCheck) SQL() string {
	return "ALTER TABLE " + quoteIdent(o.Table) +
		" DROP CONSTRAINT " + quoteIdent(o.Name)
}

func (o DropCheck) Description() string { return "drop check " + o.Name }
func (o DropCheck) Destructive() bool   { return true }

// ----------------------------------------------------------------------
// Helpers
// ----------------------------------------------------------------------

// columnSpec renders one column definition for CREATE TABLE / ADD COLUMN.
func columnSpec(c Column) string {
	var b strings.Builder
	b.WriteString(quoteIdent(c.Name))
	b.WriteString(" ")
	b.WriteString(c.Type)
	if !c.Nullable {
		b.WriteString(" NOT NULL")
	}
	if c.Default != "" {
		b.WriteString(" DEFAULT ")
		b.WriteString(c.Default)
	}
	return b.String()
}
