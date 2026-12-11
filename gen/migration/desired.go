package migration

import (
	"fmt"
	"strings"

	"example.com/omni/gen/ir"
)

// BuildDesired converts an IR schema into the internal Schema used by
// Diff. It mirrors the structure that atlas.go emits as HCL — same
// tables, same column types, same index/FK/check names — so the diff
// against an introspected DB matches whether the DB was provisioned
// by atlas or by Apply.
//
// Naming conventions (must match what Postgres returns on introspect):
//
//   - PK:                 <table>_pkey            (PG default; we set it
//                                                  explicitly so Diff
//                                                  matches by name).
//   - Unique 1-col:       <table>_<col>_key
//   - Unique composite:   <table>_<col1>_<col2>_..._key
//   - Btree index:        <table>_<col>_idx
//   - GIST (ltree):       <table>_<col>_gist
//   - GIN (jsonb):        <table>_<col>_gin
//   - HNSW (vector):      <table>_<col>_hnsw
//   - GIN expr (search):  <table>_<col>_tsvector_gin
//   - FK:                 <table>_<col>_fkey
//   - Check constraint:   <table>_<col>_check
//   - Enum check:         <table>_<col>_enum
//
// Returned Schema satisfies sortSchema's invariant.
func BuildDesired(s ir.Schema) Schema {
	// physName maps a referenced table's DSL name to its physical SQL name.
	// It is behaviour-preserving for ordinary tables (SQLName == lower(name))
	// and maps a ticket kind to its extension table (e.g. Requirements →
	// requirements_data), so a typed cross-kind FK (bug.requirement_id →
	// Requirements.id) points its physical constraint at the real table whose
	// pk is the shared anchor id.
	physName := func(name string) string {
		if t, ok := s.Tables[name]; ok {
			return t.SQLName()
		}
		return strings.ToLower(name)
	}
	var out Schema
	for _, name := range s.TableNames() {
		out.Tables = append(out.Tables, buildTable(s.Tables[name], physName))
	}
	if hasAuditDesired(s) {
		out.Tables = append(out.Tables, auditLogTable())
	}
	sortSchema(&out)
	return out
}

// hasAuditDesired reports whether any DSL table carries @audit, which
// turns on the audit_log table.
func hasAuditDesired(s ir.Schema) bool {
	for _, name := range s.TableNames() {
		if s.Tables[name].Directives.Audit {
			return true
		}
	}
	return false
}

func buildTable(t ir.TableDef, physName func(string) string) Table {
	table := t.SQLName()
	out := Table{Name: table}

	// Columns, preserving DSL declaration order (sortSchema re-sorts
	// before returning, so order within out.Columns at this point
	// doesn't matter for Diff — but it does matter for CreateTable
	// SQL emission. We accept that CREATE TABLE column order tracks
	// sorted name order, since PG itself stores columns by attnum
	// and the introspector compares by name anyway).
	for i := range t.Fields {
		out.Columns = append(out.Columns, buildColumn(t.Fields[i]))
	}

	// Primary key — single-column for now (the DSL has no composite
	// PK syntax). PK columns are listed in DSL order, scanning Fields.
	var pkCols []string
	for i := range t.Fields {
		if t.Fields[i].PrimaryKey {
			pkCols = append(pkCols, t.Fields[i].Name)
		}
	}
	if len(pkCols) > 0 {
		out.PrimaryKey = &PrimaryKey{Name: table + "_pkey", Columns: pkCols}
	}

	// Indexes — unique single-col, unique composite, plain btree (for
	// FK/filter/sort), type-specific (GIST/GIN/HNSW), and searchable
	// expression index. Order of emission tracks atlas.go for parity.
	for i := range t.Fields {
		f := t.Fields[i]
		if f.Unique {
			out.Indexes = append(out.Indexes, Index{
				Name:    table + "_" + f.Name + "_key",
				Method:  "btree",
				Unique:  true,
				Columns: []IndexColumn{{Name: f.Name}},
			})
		}
	}
	for _, cols := range t.Directives.CompositeUniques {
		idxCols := make([]IndexColumn, len(cols))
		for i, c := range cols {
			idxCols[i] = IndexColumn{Name: c}
		}
		out.Indexes = append(out.Indexes, Index{
			Name:    table + "_" + strings.Join(cols, "_") + "_key",
			Method:  "btree",
			Unique:  true,
			Columns: idxCols,
		})
	}
	for i := range t.Fields {
		f := t.Fields[i]
		if needsBtreeDesired(f) && !f.Unique {
			out.Indexes = append(out.Indexes, Index{
				Name:    table + "_" + f.Name + "_idx",
				Method:  "btree",
				Columns: []IndexColumn{{Name: f.Name}},
			})
		}
	}
	for i := range t.Fields {
		f := t.Fields[i]
		switch f.Type.Base {
		case "ltree":
			out.Indexes = append(out.Indexes, Index{
				Name:    table + "_" + f.Name + "_gist",
				Method:  "gist",
				Columns: []IndexColumn{{Name: f.Name}},
			})
		case "jsonb":
			// No GIN on the compliance trail's snapshot columns —
			// see isAuditEventsJSONB in atlas.go (same rule, both
			// emitters, so plan/apply and the HCL agree).
			if t.SQLName() == "auditevents" && (f.Name == "before" || f.Name == "after") {
				continue
			}
			out.Indexes = append(out.Indexes, Index{
				Name:    table + "_" + f.Name + "_gin",
				Method:  "gin",
				Columns: []IndexColumn{{Name: f.Name}},
			})
		case "vector":
			out.Indexes = append(out.Indexes, Index{
				Name:      table + "_" + f.Name + "_hnsw",
				Method:    "hnsw",
				Columns:   []IndexColumn{{Name: f.Name}},
				Opclasses: []string{"vector_cosine_ops"},
			})
		}
		if f.Searchable {
			out.Indexes = append(out.Indexes, Index{
				Name:   table + "_" + f.Name + "_tsvector_gin",
				Method: "gin",
				Columns: []IndexColumn{
					{Expression: fmt.Sprintf("to_tsvector('english', %s)", f.Name)},
				},
			})
		}
	}

	// Foreign keys.
	for i := range t.Fields {
		f := t.Fields[i]
		if f.References == nil {
			continue
		}
		// A ticket extension's pk=fk anchor column cascades: deleting the
		// anchor row is THE delete of the whole logical ticket, and the
		// extension row must never outlive it.
		onDelete := "NO ACTION"
		if t.Ticket != nil && f.PrimaryKey {
			onDelete = "CASCADE"
		}
		out.ForeignKeys = append(out.ForeignKeys, ForeignKey{
			Name:       table + "_" + f.Name + "_fkey",
			Columns:    []string{f.Name},
			RefTable:   physName(f.References.Table),
			RefColumns: []string{f.References.Field},
			OnDelete:   onDelete,
			OnUpdate:   "NO ACTION",
		})
	}

	// Check constraints — explicit check(...) and enum bounds.
	for i := range t.Fields {
		f := t.Fields[i]
		if f.Check != "" {
			out.Checks = append(out.Checks, Check{
				Name: table + "_" + f.Name + "_check",
				Expr: f.Check,
			})
		}
		if f.Type.Base == "enum" {
			out.Checks = append(out.Checks, Check{
				Name: table + "_" + f.Name + "_enum",
				Expr: enumCheckExprDesired(f),
			})
		}
	}

	return out
}

// buildColumn maps one IR field to a Column. Type strings mirror
// the canonical forms `format_type(atttypid, atttypmod)` returns so
// the introspector and BuildDesired land on byte-equal Type values.
func buildColumn(f ir.FieldDef) Column {
	return Column{
		Name:     f.Name,
		Type:     columnType(f),
		Nullable: f.Nullable,
		Default:  f.Default,
	}
}

// columnType maps a DSL field type to its canonical Postgres
// `format_type` string. This is the parallel of atlas.go's
// atlasType(), but in SQL form rather than HCL.
func columnType(f ir.FieldDef) string {
	switch f.Type.Base {
	case "uuid":
		return "uuid"
	case "text", "enum":
		return "text"
	case "int":
		return "bigint"
	case "decimal":
		return "numeric"
	case "bool":
		return "boolean"
	case "date":
		return "date"
	case "time":
		return "time without time zone"
	case "timestamptz":
		return "timestamp with time zone"
	case "jsonb":
		return "jsonb"
	case "ltree":
		return "ltree"
	case "vector":
		return fmt.Sprintf("vector(%d)", f.Type.VectorDim)
	default:
		return "text"
	}
}

// needsBtreeDesired matches atlas.go's needsBtree: FK/filter/sort
// columns get a plain btree index unless a unique already covers them.
func needsBtreeDesired(f ir.FieldDef) bool {
	return f.References != nil || f.Filterable || f.Sortable
}

// enumCheckExprDesired matches atlas.go's enumCheckExpr.
func enumCheckExprDesired(f ir.FieldDef) string {
	quoted := make([]string, len(f.Type.EnumValues))
	for i, v := range f.Type.EnumValues {
		quoted[i] = "'" + v + "'"
	}
	return f.Name + " IN (" + strings.Join(quoted, ", ") + ")"
}

// auditLogTable returns the audit_log table as a Schema-level Table.
// Mirrors the auditLogHCL constant in atlas.go: a plain table with the
// same columns, PK, and two indexes. The HCL constant stays as the
// source of parity assertions in atlas_test.go; this is the structured
// twin.
func auditLogTable() Table {
	t := Table{Name: "audit_log"}
	t.Columns = []Column{
		{Name: "id", Type: "uuid", Nullable: false, Default: "gen_random_uuid()"},
		{Name: "user_id", Type: "uuid", Nullable: true},
		{Name: "action", Type: "text", Nullable: false},
		{Name: "resource_type", Type: "text", Nullable: false},
		{Name: "resource_id", Type: "uuid", Nullable: true},
		{Name: "before_state", Type: "jsonb", Nullable: true},
		{Name: "after_state", Type: "jsonb", Nullable: true},
		{Name: "ip_address", Type: "inet", Nullable: true},
		{Name: "user_agent", Type: "text", Nullable: true},
		{Name: "occurred_at", Type: "timestamp with time zone", Nullable: false, Default: "now()"},
	}
	t.PrimaryKey = &PrimaryKey{Name: "audit_log_pkey", Columns: []string{"id"}}
	t.Indexes = []Index{
		{
			Name:    "audit_log_occurred_at_idx",
			Method:  "btree",
			Columns: []IndexColumn{{Name: "occurred_at"}},
		},
		{
			Name:    "audit_log_resource_idx",
			Method:  "btree",
			Columns: []IndexColumn{{Name: "resource_type"}, {Name: "resource_id"}},
		},
	}
	return t
}
