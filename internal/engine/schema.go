package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/graphql-go/graphql"
	"github.com/graphql-go/graphql/language/ast"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/eventbus"
	"example.com/omni/internal/permissions"
)

// schemaBuilder is the per-build state shared across object/query/
// mutation construction. It owns the IR, the DataSource, the event
// source, and the object-type map so FK fields can refer to the type
// they reference without an init-order problem.
//
// **invariant:** every table named in s.Tables has a corresponding
// *graphql.Object in objectTypes by the time buildSchema returns.
type schemaBuilder struct {
	s     ir.Schema
	ds    DataSource
	es    EventSource
	hooks *Hooks
	// groups resolves a subscriber's group set for event delivery on
	// @scoped tables and scoped channels (see eventGate). Nil leaves
	// scoping inert on events, exactly as RegisterScopedHooks leaves it
	// inert on rows without a resolver.
	groups         GroupResolver
	perms          *permissions.Engine
	rowAccessDeps  *RowAccessDeps
	roleHolders    RoleHolderFunc
	storages       FileStorages
	extraQueries   graphql.Fields
	extraMutations graphql.Fields
	// ticketKinds maps each expanded ticket-kind name to its defs; the
	// builder's s already carries the flattened def under that name.
	// Nil when the schema has no ticket blocks.
	ticketKinds map[string]TicketKind

	objectTypes  map[string]*graphql.Object
	createInputs map[string]*graphql.InputObject
	updateInputs map[string]*graphql.InputObject
	filterInputs map[string]*graphql.InputObject
	orderEnums   map[string]*graphql.Enum
	// orderClauseInputs caches per-table OrderClause input objects so
	// nested calls return the same type instance. Per-builder (not
	// package-global) so each schema build gets its own — required
	// since each test or each /admin/reload constructs a fresh
	// schema with its own enum types.
	orderClauseInputs map[string]*graphql.InputObject
	// scalarEnums caches per-(table,field) enum types so an enum
	// column referenced by multiple fields (object type, input,
	// filter) builds the graphql.NewEnum exactly once per schema.
	scalarEnums map[string]*graphql.Enum
	// dwellColumnEnums caches the per-table dwell column selector
	// (<T>DwellColumn) so the Dwell/Flows fields of one table share
	// one enum instance. Per-builder for the same freshness reason
	// as orderClauseInputs.
	dwellColumnEnums map[string]*graphql.Enum
	// boundRootFields collects the GraphQL root field names generated
	// for bound-safe tables, during build, so the bound-caller gate is
	// derived from the schema rather than reconstructed.
	boundRootFields map[string]bool
}

// BuildGraphQLSchema converts an ir.Schema into a graphql-go schema.
// For each table T it emits:
//
//	type T { … }                      object type with FK relation fields
//	input TInput { … }                input object for create/update mutations
//	query <plural> : [T!]!            list query
//	query <singular>ByID(id) : T      single-row query
//	query <plural>Dwell : [DwellGroup!]!   time-in-value per value (audit replay)
//	query <plural>Flows : [DwellFlow!]!    value→value moves (audit replay)
//	mutation create<T>(input) : T!    insert
//	mutation update<T>(id, input) : T update
//	mutation delete<T>(id) : Boolean! delete
//	subscription <plural>Events : Event (when es is non-nil)
//
// hooks, when non-nil, runs phase-specific extension callbacks at
// each resolver. See hooks.go for the registry semantics.
func BuildGraphQLSchema(s ir.Schema, ds DataSource, es EventSource, hooks *Hooks) (graphql.Schema, error) {
	sch, _, err := newSchemaBuilder(s, ds, es, hooks).build()
	return sch, err
}

func (b *schemaBuilder) build() (graphql.Schema, map[string]bool, error) {
	if err := b.checkEnumValues(); err != nil {
		return graphql.Schema{}, nil, err
	}
	// Pass 1: declare every object and input type without fields, so
	// FK references resolve regardless of declaration order in the IR.
	// graphql-go's NewObject with a Fields *thunk* defers field
	// construction until first use — exactly what we need.
	for _, name := range b.s.TableNames() {
		t := b.s.Tables[name]
		tName := t.Name
		b.objectTypes[name] = graphql.NewObject(graphql.ObjectConfig{
			Name:   tName,
			Fields: graphql.FieldsThunk(func() graphql.Fields { return b.objectFields(b.s.Tables[tName]) }),
		})
		b.createInputs[name] = graphql.NewInputObject(graphql.InputObjectConfig{
			Name:   tName + "CreateInput",
			Fields: graphql.InputObjectConfigFieldMapThunk(func() graphql.InputObjectConfigFieldMap { return b.inputFields(b.s.Tables[tName], true) }),
		})
		b.updateInputs[name] = graphql.NewInputObject(graphql.InputObjectConfig{
			Name:   tName + "UpdateInput",
			Fields: graphql.InputObjectConfigFieldMapThunk(func() graphql.InputObjectConfigFieldMap { return b.inputFields(b.s.Tables[tName], false) }),
		})
		b.filterInputs[name] = graphql.NewInputObject(graphql.InputObjectConfig{
			Name:   tName + "Filter",
			Fields: graphql.InputObjectConfigFieldMapThunk(func() graphql.InputObjectConfigFieldMap { return b.filterFields(b.s.Tables[tName]) }),
		})
		b.orderEnums[name] = b.buildOrderEnum(t)
	}

	qf := b.queryFields()
	for name, field := range b.extraQueries {
		qf[name] = field
	}
	mf := b.mutationFields()
	for name, field := range b.extraMutations {
		if _, exists := mf[name]; exists {
			return graphql.Schema{}, nil, fmt.Errorf("extra mutation %q collides with generated mutation", name)
		}
		mf[name] = field
	}
	cfg := graphql.SchemaConfig{
		Query:    graphql.NewObject(graphql.ObjectConfig{Name: "Query", Fields: qf}),
		Mutation: graphql.NewObject(graphql.ObjectConfig{Name: "Mutation", Fields: mf}),
	}
	if b.es != nil {
		cfg.Subscription = graphql.NewObject(graphql.ObjectConfig{
			Name:   "Subscription",
			Fields: b.subscriptionFields(),
		})
	}
	sch, err := graphql.NewSchema(cfg)
	if err != nil {
		return graphql.Schema{}, nil, err
	}
	return sch, b.boundRootFields, nil
}

// objectFields builds the fields of one table's output type: the
// scalar columns, plus one resolver per FK that returns the
// referenced row, plus one list field per declared inverse (a foreign
// key elsewhere pointing here with inverse(<name>)).
func (b *schemaBuilder) objectFields(t ir.TableDef) graphql.Fields {
	fields := graphql.Fields{}
	for i := range t.Fields {
		f := &t.Fields[i]
		if f.Hidden {
			continue
		}
		fields[fieldGQLName(f.Name)] = b.scalarField(t.Name, *f)
		if f.References != nil {
			fields[relationFieldName(*f)] = b.fkOutField(*f)
		}
	}
	for _, inv := range b.inversesForTarget(t.Name) {
		if _, exists := fields[inv.name]; exists {
			continue
		}
		fields[inv.name] = b.inverseField(t, inv)
	}
	fields["_access"] = b.rowAccessField(t)
	return fields
}

// scalarField wires one DSL field to its column in the row map. The
// p.Source is whatever the parent resolver returned — for queries it's
// map[string]any with column-name keys. table is the DSL table name
// for enum-type scoping.
func (b *schemaBuilder) scalarField(table string, f ir.FieldDef) *graphql.Field {
	gt := b.outputTypeFor(table, f)
	if !f.Nullable {
		gt = graphql.NewNonNull(gt)
	}
	colName := f.Name
	return &graphql.Field{
		Type: gt,
		Resolve: func(p graphql.ResolveParams) (any, error) {
			row, ok := p.Source.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("engine: field %q: source is %T, not row map", colName, p.Source)
			}
			return row[colName], nil
		},
	}
}

// fkOutField resolves a relation: given a row with the FK column
// populated, look up the referenced row in the target table. Inverse
// list fields (from the target side, listing rows that point here) are
// opt-in through inverse(<name>) on the foreign-key column; each
// declared name adds a filtered, ordered, per-parent-limited list field
// on the target type that batches to one statement per relation per level.
func (b *schemaBuilder) fkOutField(f ir.FieldDef) *graphql.Field {
	target := f.References.Table
	targetObj := b.objectTypes[target]
	srcCol := f.Name
	relKey := "__rel_" + relationFieldName(f)
	return &graphql.Field{
		Type: targetObj,
		Resolve: func(p graphql.ResolveParams) (any, error) {
			row, ok := p.Source.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("engine: relation %q: source is %T", srcCol, p.Source)
			}
			t := b.s.Tables[target]
			fkVal := row[srcCol]
			// Pre-fetched? Use the cached row to avoid the N+1 trip.
			if prefetched, ok := row[relKey]; ok {
				if prefetched == nil {
					return nil, nil
				}
				if joined, ok := prefetched.(map[string]any); ok {
					if err := b.hooks.RunBeforeRead(p.Context, t, fkVal); err != nil {
						return nil, err
					}
					if err := b.hooks.RunAfterRead(p.Context, t, joined); err != nil {
						if errors.Is(err, errRowHidden) {
							return nil, nil
						}
						return nil, err
					}
					return joined, nil
				}
			}
			if fkVal == nil {
				return nil, nil
			}
			if err := b.hooks.RunBeforeRead(p.Context, t, fkVal); err != nil {
				return nil, err
			}
			cols := AllColumns(t)
			fetched, err := b.ds.GetByID(p.Context, t, cols, fkVal)
			if err != nil || fetched == nil {
				return fetched, err
			}
			if err := b.hooks.RunAfterRead(p.Context, t, fetched); err != nil {
				if errors.Is(err, errRowHidden) {
					return nil, nil
				}
				return nil, err
			}
			return fetched, nil
		},
	}
}

// isServerStampedOnCreate reports whether the server stamps f on
// create, so the create input keeps it writable but optional: the
// caller may send it, and the hooks already respect an explicit
// value, but GraphQL validation must not demand it. True for
// `owner_user_id` when the owner auto-fill stamps it, and for
// `group_id` on a @scoped table when the scoped hook fills it for a
// single-membership caller. Also true for the @personal column of a
// table without the broadcast fan-out shape (SavedTreeFilterDefaults):
// the personal hook stamps it with the caller, and no caller ever
// addresses another recipient there. A fan-out table (Notifications)
// keeps the column required, since a privileged creator names the
// recipient.
func isServerStampedOnCreate(t ir.TableDef, f ir.FieldDef) bool {
	if f.Name == "owner_user_id" && hasOwnerColumn(t) {
		return true
	}
	if f.Name == "group_id" && t.Directives.Scoped {
		return true
	}
	if col := t.Directives.Personal; col != "" && f.Name == col && !hasPersonalFanout(t) {
		return true
	}
	return false
}

// inputFields builds the field map of TInput — every column except
// the primary key and hidden columns. When forCreate is true,
// non-nullable fields without defaults are wrapped in NewNonNull (the
// client must supply them), except server-stamped columns which stay
// optional; for updates, every field is optional so
// callers can patch any subset.
func (b *schemaBuilder) inputFields(t ir.TableDef, forCreate bool) graphql.InputObjectConfigFieldMap {
	fields := graphql.InputObjectConfigFieldMap{}
	for i := range t.Fields {
		f := &t.Fields[i]
		// Skip PKs and hidden columns from the input — except a
		// series time anchor, which is the PK *and* the value the
		// caller is timestamping. Without this carve-out a series
		// insert has no way to supply the time the point was recorded.
		// Also skip an auto-managed ltree `path`: the engine computes it
		// from parent_id, so exposing it as a (required) input would force
		// callers to send a value the hook overrides.
		if (f.PrimaryKey && !f.IsTimeAnchor) || f.Hidden || isAutoManagedLtreePath(t, *f) ||
			isEngineStampedTicketColumn(t, *f) {
			continue
		}
		gt := b.outputTypeFor(t.Name, *f)
		if forCreate && !f.Nullable && f.Default == "" && !isServerStampedOnCreate(t, *f) {
			gt = graphql.NewNonNull(gt)
		}
		fields[fieldGQLName(f.Name)] = &graphql.InputObjectFieldConfig{Type: gt}
	}
	// graphql-go rejects an input object with zero fields. Tables
	// that consist of only a primary key (rare but legal — pure ID
	// sets do come up) get a dummy `_` field so the schema validates;
	// clients pass `input: {}` and the engine ignores `_`.
	if len(fields) == 0 {
		fields["_"] = &graphql.InputObjectFieldConfig{
			Type:        graphql.Boolean,
			Description: "ignored placeholder; this table has no writable columns",
		}
	}
	return fields
}

func (b *schemaBuilder) queryFields() graphql.Fields {
	out := graphql.Fields{}
	// Series result types are shared across every series field — build
	// once and reuse so graphql-go doesn't reject duplicate type names.
	_, _, seriesResult := b.buildSeriesObjects()
	seriesRange := b.seriesRangeInput()
	seriesAgg := b.seriesAggregateEnum()
	seriesFill := b.seriesFillEnum()
	seriesGroupBy := b.seriesGroupByInput()
	// Dwell result types are shared the same way; the range input is
	// the series one (one vocabulary for every windowed query).
	dwellGroup, dwellFlow := b.buildDwellObjects()
	for _, name := range b.s.TableNames() {
		t := b.s.Tables[name]
		obj := b.objectTypes[name]
		safe := t.Directives.Scoped && t.Directives.Personal == ""
		add := func(key string, field *graphql.Field) {
			out[key] = field
			if safe {
				b.boundRootFields[key] = true
			}
		}
		add(lowerFirst(name), b.listField(t, obj))
		add(lowerFirst(name)+"ByID", b.byIDField(t, obj))
		bundle := b.buildAggregates(t)
		add(lowerFirst(name)+"Aggregate", b.aggregateField(t, bundle))
		add(lowerFirst(name)+"GroupedBy", b.groupedByField(t, bundle))
		if len(DwellableColumns(t)) > 0 {
			add(lowerFirst(name)+"Dwell", b.dwellField(t, dwellGroup, seriesRange))
			add(lowerFirst(name)+"Flows", b.flowsField(t, dwellFlow, seriesRange))
		}
		if t.Series != nil {
			add(lowerFirst(name)+"Series", b.seriesField(t, seriesResult, seriesRange, seriesGroupBy, seriesAgg, seriesFill))
		}
		if t.File != nil {
			add(lowerFirst(name)+"DownloadURL", b.downloadURLField(t))
		}
	}
	return out
}

func (b *schemaBuilder) aggregateField(t ir.TableDef, bundle aggregateBundle) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(bundle.aggregateOuter),
		Args: graphql.FieldConfigArgument{
			"filter": &graphql.ArgumentConfig{Type: b.filterInputs[t.Name]},
		},
		Resolve: func(p graphql.ResolveParams) (any, error) {
			opt := listOptionsFromArgs(t, p.Args)
			if err := b.hooks.RunBeforeList(p.Context, t, &opt); err != nil {
				return nil, err
			}
			return b.ds.Aggregate(p.Context, t, bundle.numericCols, bundle.orderableCols, opt)
		},
	}
}

func (b *schemaBuilder) groupedByField(t ir.TableDef, bundle aggregateBundle) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(bundle.groupedOuter))),
		Args: graphql.FieldConfigArgument{
			"by":     &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(bundle.groupByEnum)))},
			"filter": &graphql.ArgumentConfig{Type: b.filterInputs[t.Name]},
			"limit":  &graphql.ArgumentConfig{Type: graphql.Int},
		},
		Resolve: func(p graphql.ResolveParams) (any, error) {
			opt := listOptionsFromArgs(t, p.Args)
			if err := b.hooks.RunBeforeList(p.Context, t, &opt); err != nil {
				return nil, err
			}
			var byCols []string
			for _, v := range p.Args["by"].([]any) {
				if s, ok := v.(string); ok {
					byCols = append(byCols, s)
				}
			}
			return b.ds.GroupBy(p.Context, t, byCols, bundle.numericCols, bundle.orderableCols, opt)
		},
	}
}

// sortDirectionEnum is shared across tables; it has just ASC and DESC.
var sortDirectionEnum = graphql.NewEnum(graphql.EnumConfig{
	Name: "SortDirection",
	Values: graphql.EnumValueConfigMap{
		"ASC":  &graphql.EnumValueConfig{Value: "asc"},
		"DESC": &graphql.EnumValueConfig{Value: "desc"},
	},
})

func (b *schemaBuilder) orderClauseInput(t ir.TableDef) *graphql.InputObject {
	if existing, ok := b.orderClauseInputs[t.Name]; ok {
		return existing
	}
	enum := b.orderEnums[t.Name]
	clause := graphql.NewInputObject(graphql.InputObjectConfig{
		Name: t.Name + "OrderClause",
		Fields: graphql.InputObjectConfigFieldMap{
			"field":     &graphql.InputObjectFieldConfig{Type: graphql.NewNonNull(enum)},
			"direction": &graphql.InputObjectFieldConfig{Type: sortDirectionEnum},
		},
	})
	b.orderClauseInputs[t.Name] = clause
	return clause
}

// buildOrderEnum produces an enum of column names for ORDER BY targets.
// Columns are exposed in their snake_case DSL names so the resulting
// GraphQL enum is stable against any future camelCase renaming.
func (b *schemaBuilder) buildOrderEnum(t ir.TableDef) *graphql.Enum {
	values := graphql.EnumValueConfigMap{}
	for i := range t.Fields {
		f := &t.Fields[i]
		if f.Hidden {
			continue
		}
		values[strings.ToUpper(f.Name)] = &graphql.EnumValueConfig{Value: f.Name}
	}
	return graphql.NewEnum(graphql.EnumConfig{
		Name:   t.Name + "OrderField",
		Values: values,
	})
}

// filterFields builds one input field per column. Each column gets a
// typed filter input (`TextFilter`, `IntFilter`, etc.) carrying the
// operator vocabulary (`_eq`, `_neq`, `_in`, `_nin`, `_gt`, `_gte`,
// `_lt`, `_lte`, `_is_null`, and string-only `_like` / `_ilike`).
//
// In addition, three top-level combinators are exposed: `_and`,
// `_or`, `_not`. Both forms accept the same per-column shape.
//
// For columns whose Base type is `ltree`, two additional inputs
// surface alongside the column filter: `<name>DescendantOf` and
// `<name>AncestorOf` (both `String`). They map to Postgres `<@` and
// `@>` operators in BuildSelect.
func (b *schemaBuilder) filterFields(t ir.TableDef) graphql.InputObjectConfigFieldMap {
	fields := graphql.InputObjectConfigFieldMap{}
	for i := range t.Fields {
		f := &t.Fields[i]
		if f.Hidden {
			continue
		}
		fields[fieldGQLName(f.Name)] = &graphql.InputObjectFieldConfig{Type: b.columnFilter(t.Name, *f)}
		if f.Type.Base == "ltree" {
			fields[fieldGQLName(f.Name)+"DescendantOf"] = &graphql.InputObjectFieldConfig{Type: graphql.String}
			fields[fieldGQLName(f.Name)+"AncestorOf"] = &graphql.InputObjectFieldConfig{Type: graphql.String}
		}
	}
	// Combinators reference the same TableFilter type by name (set up
	// in Pass 1 via a thunked field map). Using FieldsThunk lets the
	// combinator refer to its parent input.
	fields["_and"] = &graphql.InputObjectFieldConfig{Type: graphql.NewList(graphql.NewNonNull(b.filterInputs[t.Name]))}
	fields["_or"] = &graphql.InputObjectFieldConfig{Type: graphql.NewList(graphql.NewNonNull(b.filterInputs[t.Name]))}
	fields["_not"] = &graphql.InputObjectFieldConfig{Type: b.filterInputs[t.Name]}
	return fields
}

// columnFilter returns the per-column filter input type for f. Scalar
// types share a single input (e.g., every text column points at one
// TextFilter); enums need a per-(table, column) input because the
// `_eq`/`_in` value type is the enum type itself.
func (b *schemaBuilder) columnFilter(table string, f ir.FieldDef) *graphql.InputObject {
	if f.Type.Base == "enum" {
		return b.enumColumnFilter(table, f)
	}
	scalar := b.outputTypeFor(table, f)
	return columnFilterFor(f.Type.Base, scalar)
}

// columnFilterFor returns a cached scalar column filter input.
// graphql-go disallows two input types sharing a name, so a single
// global TextFilter / IntFilter / etc. is reused across every schema
// build — these are fully constant.
func columnFilterFor(base string, scalar graphql.Output) *graphql.InputObject {
	scalarFilterOnce.Do(func() {
		scalarFilterCache = map[string]*graphql.InputObject{}
	})
	if existing, ok := scalarFilterCache[base]; ok {
		return existing
	}
	input := graphql.NewInputObject(graphql.InputObjectConfig{
		Name:   scalarFilterTypeName(base),
		Fields: scalarFilterFields(base, scalar),
	})
	scalarFilterCache[base] = input
	return input
}

// enumColumnFilter constructs a per-(table, field) enum filter — the
// _eq and _in fields are typed to the column's enum type, which is
// unique per (table, field) in the schema.
func (b *schemaBuilder) enumColumnFilter(table string, f ir.FieldDef) *graphql.InputObject {
	enumType := b.enumType(table, f)
	name := table + "_" + fieldGQLName(f.Name) + "EnumFilter"
	return graphql.NewInputObject(graphql.InputObjectConfig{
		Name: name,
		Fields: graphql.InputObjectConfigFieldMap{
			"_eq":      &graphql.InputObjectFieldConfig{Type: enumType},
			"_neq":     &graphql.InputObjectFieldConfig{Type: enumType},
			"_in":      &graphql.InputObjectFieldConfig{Type: graphql.NewList(graphql.NewNonNull(enumType))},
			"_nin":     &graphql.InputObjectFieldConfig{Type: graphql.NewList(graphql.NewNonNull(enumType))},
			"_is_null": &graphql.InputObjectFieldConfig{Type: graphql.Boolean},
		},
	})
}

func scalarFilterTypeName(base string) string {
	switch base {
	case "uuid":
		return "UUIDFilter"
	case "text":
		return "TextFilter"
	case "int":
		return "IntFilter"
	case "decimal":
		return "FloatFilter"
	case "bool":
		return "BoolFilter"
	case "date":
		return "DateFilter"
	case "time":
		return "TimeFilter"
	case "timestamptz":
		return "TimestamptzFilter"
	case "jsonb":
		return "JSONFilter"
	case "ltree":
		return "LtreeFilter"
	}
	return "StringFilter"
}

func scalarFilterFields(base string, scalar graphql.Output) graphql.InputObjectConfigFieldMap {
	fields := graphql.InputObjectConfigFieldMap{
		"_eq":      &graphql.InputObjectFieldConfig{Type: scalar},
		"_neq":     &graphql.InputObjectFieldConfig{Type: scalar},
		"_in":      &graphql.InputObjectFieldConfig{Type: graphql.NewList(graphql.NewNonNull(scalar))},
		"_nin":     &graphql.InputObjectFieldConfig{Type: graphql.NewList(graphql.NewNonNull(scalar))},
		"_is_null": &graphql.InputObjectFieldConfig{Type: graphql.Boolean},
	}
	// Ordering operators only on numeric/temporal types (and uuid /
	// text via lexicographic comparison, which Postgres supports —
	// keep them for symmetry with Hasura).
	switch base {
	case "int", "decimal", "date", "time", "timestamptz", "text", "uuid":
		fields["_gt"] = &graphql.InputObjectFieldConfig{Type: scalar}
		fields["_gte"] = &graphql.InputObjectFieldConfig{Type: scalar}
		fields["_lt"] = &graphql.InputObjectFieldConfig{Type: scalar}
		fields["_lte"] = &graphql.InputObjectFieldConfig{Type: scalar}
	}
	if base == "text" {
		fields["_like"] = &graphql.InputObjectFieldConfig{Type: graphql.String}
		fields["_ilike"] = &graphql.InputObjectFieldConfig{Type: graphql.String}
		fields["_search"] = &graphql.InputObjectFieldConfig{Type: graphql.String}
	}
	// A uuid column offers the substring operators too — filtering an id
	// column by a pasted fragment is a first-class table affordance. The
	// SQL builder compares through a ::text cast (Predicate.CastText).
	// _like is omitted: case-sensitivity is meaningless for hex ids.
	if base == "uuid" {
		fields["_ilike"] = &graphql.InputObjectFieldConfig{Type: graphql.String}
		fields["_search"] = &graphql.InputObjectFieldConfig{Type: graphql.String}
	}
	if base == "ltree" {
		// Hierarchical path operators. _descendant_of and _ancestor_of
		// take an ltree literal; _match takes an lquery pattern
		// ("campaign.*.product.*"). All three translate to GIST-indexed
		// operators (`<@`, `@>`, `~`) in sql.go.
		fields["_descendant_of"] = &graphql.InputObjectFieldConfig{Type: scalar}
		fields["_ancestor_of"] = &graphql.InputObjectFieldConfig{Type: scalar}
		fields["_match"] = &graphql.InputObjectFieldConfig{Type: graphql.String}
	}
	if base == "vector" {
		// Similarity search. _near is structural — it carries a vector
		// + an optional k — and changes the SQL builder's ORDER BY +
		// LIMIT rather than acting as a WHERE clause.
		fields["_near"] = &graphql.InputObjectFieldConfig{Type: vectorNearInputType()}
	}
	return fields
}

// extractVectorNear pulls a `_near` payload out of a top-level filter
// input map, returning the per-column VectorNearOpt it represents.
// Only one column may carry _near per query — the SQL builder emits
// one ORDER BY clause, not several — so the first found wins.
//
// **invariant:** _near payloads inside _and / _or / _not combinators
// are ignored. There's no sensible "AND vector-similarity" semantic,
// and the SQL builder would have to fight with multiple ORDER BYs.
// Mention this in the input doc and call it a day.
func extractVectorNear(t ir.TableDef, raw map[string]any) *VectorNearOpt {
	for i := range t.Fields {
		f := &t.Fields[i]
		if f.Type.Base != "vector" {
			continue
		}
		colFilter, ok := raw[fieldGQLName(f.Name)].(map[string]any)
		if !ok {
			continue
		}
		nearRaw, ok := colFilter["_near"].(map[string]any)
		if !ok {
			continue
		}
		vec := toFloat64Slice(nearRaw["vector"])
		if vec == nil {
			continue
		}
		opt := &VectorNearOpt{Column: f.Name, Vector: vec, K: 20}
		switch k := nearRaw["k"].(type) {
		case int:
			if k > 0 {
				opt.K = k
			}
		case float64:
			if k > 0 {
				opt.K = int(k)
			}
		}
		return opt
	}
	return nil
}

// toFloat64Slice coerces a graphql.NewList(graphql.Float) value into
// the []float64 the SQL builder hands to pgx.
func toFloat64Slice(v any) []float64 {
	raw, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]float64, len(raw))
	for i, x := range raw {
		switch n := x.(type) {
		case float64:
			out[i] = n
		case float32:
			out[i] = float64(n)
		case int:
			out[i] = float64(n)
		case int64:
			out[i] = float64(n)
		}
	}
	return out
}

// vectorNearInputType is the shared input object for `_near` filter
// args. Built once per process (graphql-go rejects duplicate type
// names, so caching the *graphql.InputObject is mandatory).
var vectorNearInputObj *graphql.InputObject

func vectorNearInputType() *graphql.InputObject {
	if vectorNearInputObj == nil {
		vectorNearInputObj = graphql.NewInputObject(graphql.InputObjectConfig{
			Name: "VectorNearInput",
			Fields: graphql.InputObjectConfigFieldMap{
				"vector": &graphql.InputObjectFieldConfig{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(graphql.Float)))},
				"k":      &graphql.InputObjectFieldConfig{Type: graphql.Int},
			},
		})
	}
	return vectorNearInputObj
}

var (
	scalarFilterOnce  sync.Once
	scalarFilterCache map[string]*graphql.InputObject
)

// predicateFromFilterArgs converts the per-field GraphQL filter input
// into a Predicate tree. Per-column ops AND together; combinators
// (`_and`, `_or`, `_not`) join into their respective Predicate nodes.
// The returned predicate is nil when raw contributes nothing
// filterable — empty filter inputs match every row.
//
// Side effect: ltree path shortcuts populate pathFilters; they don't
// go through Predicate because the SQL builder still emits them
// separately.
func predicateFromFilterArgs(t ir.TableDef, raw map[string]any, pathFilters *[]PathFilter) *Predicate {
	var nodes []Predicate
	for i := range t.Fields {
		f := &t.Fields[i]
		key := fieldGQLName(f.Name)
		if f.Type.Base == "ltree" {
			if v, ok := raw[key+"DescendantOf"].(string); ok && v != "" {
				*pathFilters = append(*pathFilters, PathFilter{Column: f.Name, Op: PathDescendantOf, Path: v})
			}
			if v, ok := raw[key+"AncestorOf"].(string); ok && v != "" {
				*pathFilters = append(*pathFilters, PathFilter{Column: f.Name, Op: PathAncestorOf, Path: v})
			}
		}
		v, present := raw[key]
		if !present || v == nil {
			continue
		}
		colFilter, ok := v.(map[string]any)
		if !ok {
			// Legacy shape (bare equality value) — accept it so
			// pre-M7 clients don't break.
			nodes = append(nodes, Predicate{Op: OpEq, Column: f.Name, Value: v})
			continue
		}
		nodes = append(nodes, columnPredicates(*f, colFilter)...)
	}
	// Combinators.
	if v, ok := raw["_and"].([]any); ok {
		sub := combinatorSubs(t, v, pathFilters)
		if len(sub) > 0 {
			nodes = append(nodes, Predicate{Op: OpAnd, Sub: sub})
		}
	}
	if v, ok := raw["_or"].([]any); ok {
		sub := combinatorSubs(t, v, pathFilters)
		if len(sub) > 0 {
			nodes = append(nodes, Predicate{Op: OpOr, Sub: sub})
		}
	}
	if v, ok := raw["_not"].(map[string]any); ok {
		if inner := predicateFromFilterArgs(t, v, pathFilters); inner != nil {
			nodes = append(nodes, Predicate{Op: OpNot, Sub: []Predicate{*inner}})
		}
	}
	if len(nodes) == 0 {
		return nil
	}
	if len(nodes) == 1 {
		n := nodes[0]
		return &n
	}
	return &Predicate{Op: OpAnd, Sub: nodes}
}

func combinatorSubs(t ir.TableDef, raws []any, pathFilters *[]PathFilter) []Predicate {
	var out []Predicate
	for _, r := range raws {
		m, ok := r.(map[string]any)
		if !ok {
			continue
		}
		if p := predicateFromFilterArgs(t, m, pathFilters); p != nil {
			out = append(out, *p)
		}
	}
	return out
}

// columnPredicates expands one column's operator map into Predicate
// nodes. Multiple operators on the same column AND together, e.g.
// `{ age: { _gt: 18, _lt: 65 } }` yields two nodes the caller wraps
// in AND. The field carries the Searchable flag — `_search` picks
// tsvector or ILIKE based on it.
func columnPredicates(f ir.FieldDef, m map[string]any) []Predicate {
	col := f.Name
	var out []Predicate
	if v, ok := m["_eq"]; ok && v != nil {
		out = append(out, Predicate{Op: OpEq, Column: col, Value: v})
	}
	if v, ok := m["_neq"]; ok && v != nil {
		out = append(out, Predicate{Op: OpNeq, Column: col, Value: v})
	}
	if v, ok := m["_gt"]; ok && v != nil {
		out = append(out, Predicate{Op: OpGt, Column: col, Value: v})
	}
	if v, ok := m["_gte"]; ok && v != nil {
		out = append(out, Predicate{Op: OpGte, Column: col, Value: v})
	}
	if v, ok := m["_lt"]; ok && v != nil {
		out = append(out, Predicate{Op: OpLt, Column: col, Value: v})
	}
	if v, ok := m["_lte"]; ok && v != nil {
		out = append(out, Predicate{Op: OpLte, Column: col, Value: v})
	}
	if v, ok := m["_in"].([]any); ok {
		out = append(out, Predicate{Op: OpIn, Column: col, Value: v})
	}
	if v, ok := m["_nin"].([]any); ok {
		out = append(out, Predicate{Op: OpNin, Column: col, Value: v})
	}
	if v, ok := m["_like"]; ok && v != nil {
		out = append(out, Predicate{Op: OpLike, Column: col, Value: v})
	}
	if v, ok := m["_ilike"]; ok && v != nil {
		out = append(out, Predicate{Op: OpILike, Column: col, Value: v, CastText: f.Type.Base == "uuid"})
	}
	if v, ok := m["_search"]; ok && v != nil {
		op := OpSearchILIKE
		if f.Searchable {
			op = OpSearchTSQuery
		}
		out = append(out, Predicate{Op: op, Column: col, Value: v, CastText: f.Type.Base == "uuid"})
	}
	if v, ok := m["_descendant_of"]; ok && v != nil {
		out = append(out, Predicate{Op: OpDescendantOf, Column: col, Value: v})
	}
	if v, ok := m["_ancestor_of"]; ok && v != nil {
		out = append(out, Predicate{Op: OpAncestorOf, Column: col, Value: v})
	}
	if v, ok := m["_match"]; ok && v != nil {
		out = append(out, Predicate{Op: OpLtreeMatch, Column: col, Value: v})
	}
	if v, ok := m["_is_null"].(bool); ok {
		out = append(out, Predicate{Op: OpIsNull, Column: col, Value: v})
	}
	return out
}

func (b *schemaBuilder) listField(t ir.TableDef, obj *graphql.Object) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(obj))),
		Args: graphql.FieldConfigArgument{
			"filter":  &graphql.ArgumentConfig{Type: b.filterInputs[t.Name]},
			"orderBy": &graphql.ArgumentConfig{Type: graphql.NewList(graphql.NewNonNull(b.orderClauseInput(t)))},
			"limit":   &graphql.ArgumentConfig{Type: graphql.Int},
			"offset":  &graphql.ArgumentConfig{Type: graphql.Int},
		},
		Resolve: func(p graphql.ResolveParams) (any, error) {
			if err := b.checkInverseDepth(p, t, 0); err != nil {
				return nil, err
			}
			opt := listOptionsFromArgs(t, p.Args)
			if err := b.hooks.RunBeforeList(p.Context, t, &opt); err != nil {
				return nil, err
			}
			rows, err := b.ds.List(p.Context, t, projectionFor(b.s, t, selectionSetsOf(p.Info.FieldASTs), p.Info.Fragments), opt)
			if err != nil {
				return nil, err
			}
			if err := b.prefetchRelations(p, t, rows); err != nil {
				return nil, err
			}
			if err := b.prefetchInverses(p, t, rows); err != nil {
				return nil, err
			}
			kept := rows[:0:0]
			for _, row := range rows {
				if err := b.hooks.RunAfterRead(p.Context, t, row); err != nil {
					if errors.Is(err, errRowHidden) {
						continue
					}
					return nil, err
				}
				kept = append(kept, row)
			}
			return kept, nil
		},
	}
}

// prefetchRelations inspects p.Info to figure out which FK relations
// the caller selected, then issues one LookupByIDs per selected
// relation. The fetched rows are stashed into each parent row at the
// special key "__rel_<relName>" so the per-row fkOutField resolver
// can read them with no further DataSource trip.
//
// On selection-set miss the per-row resolver falls back to GetByID —
// behavior is correct either way, but the test suite includes a
// fixture that asserts the round-trip count to guard against silent
// N+1 regressions.
func (b *schemaBuilder) prefetchRelations(p graphql.ResolveParams, t ir.TableDef, rows []map[string]any) error {
	if len(rows) == 0 {
		return nil
	}
	selected := selectedRelations(p.Info.FieldASTs, p.Info.Fragments)
	parentSets := selectionSetsOf(p.Info.FieldASTs)
	for i := range t.Fields {
		f := &t.Fields[i]
		if f.References == nil {
			continue
		}
		relName := relationFieldName(*f)
		if !selected[relName] {
			continue
		}
		ids := distinctFKValues(rows, f.Name)
		if len(ids) == 0 {
			continue
		}
		target := b.s.Tables[f.References.Table]
		fetched, err := b.ds.LookupByIDs(p.Context, target, projectionFor(b.s, target, childSelectionSets(parentSets, p.Info.Fragments, relName), p.Info.Fragments), ids)
		if err != nil {
			return err
		}
		byID := make(map[string]map[string]any, len(fetched))
		for _, r := range fetched {
			byID[fmt.Sprint(r["id"])] = r
		}
		key := "__rel_" + relName
		for _, parent := range rows {
			// Store an untyped nil when there's no match (a null FK, or a
			// dangling reference) — NOT the typed nil map that
			// byID[missing] returns. A typed (map[string]any)(nil) boxed in
			// `any` is a non-nil interface, which fkOutField would treat as a
			// present-but-empty related row and then fail to resolve its
			// non-null columns ("cannot return null for non-nullable field").
			if rel, ok := byID[fmt.Sprint(parent[f.Name])]; ok {
				parent[key] = rel
			} else {
				parent[key] = nil
			}
		}
	}
	return nil
}

// selectedRelations returns the set of immediate sub-field names a
// selection set asks for, walking inline + named fragments so a
// nested relation hidden inside a fragment still gets pre-fetched.
func selectedRelations(asts []*ast.Field, fragments map[string]ast.Definition) map[string]bool {
	out := map[string]bool{}
	for _, a := range asts {
		if a.SelectionSet == nil {
			continue
		}
		collectSelections(a.SelectionSet.Selections, fragments, out)
	}
	return out
}

func collectSelections(selections []ast.Selection, fragments map[string]ast.Definition, out map[string]bool) {
	for _, sel := range selections {
		switch s := sel.(type) {
		case *ast.Field:
			out[s.Name.Value] = true
		case *ast.InlineFragment:
			if s.SelectionSet != nil {
				collectSelections(s.SelectionSet.Selections, fragments, out)
			}
		case *ast.FragmentSpread:
			if def, ok := fragments[s.Name.Value].(*ast.FragmentDefinition); ok && def.SelectionSet != nil {
				collectSelections(def.SelectionSet.Selections, fragments, out)
			}
		}
	}
}

func distinctFKValues(rows []map[string]any, col string) []any {
	seen := map[string]bool{}
	var out []any
	for _, r := range rows {
		v := r[col]
		if v == nil {
			continue
		}
		k := fmt.Sprint(v)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, v)
	}
	return out
}

// listOptionsFromArgs converts the GraphQL args map into a
// ListOptions the DataSource consumes. Filter args become a
// Predicate tree; ltree pathDescendantOf / pathAncestorOf shortcuts
// still flow through the separate PathFilters slice.
func listOptionsFromArgs(t ir.TableDef, args map[string]any) ListOptions {
	opt := ListOptions{}
	if raw, ok := args["filter"].(map[string]any); ok {
		opt.Predicate = predicateFromFilterArgs(t, raw, &opt.PathFilters)
		opt.VectorNear = extractVectorNear(t, raw)
	}
	if raw, ok := args["orderBy"].([]any); ok {
		for _, c := range raw {
			clause, ok := c.(map[string]any)
			if !ok {
				continue
			}
			column, _ := clause["field"].(string)
			direction, _ := clause["direction"].(string)
			opt.OrderBy = append(opt.OrderBy, OrderClause{Column: column, Desc: direction == "desc"})
		}
	}
	if v, ok := args["limit"].(int); ok {
		opt.Limit = v
	}
	if v, ok := args["offset"].(int); ok {
		opt.Offset = v
	}
	return opt
}

func (b *schemaBuilder) byIDField(t ir.TableDef, obj *graphql.Object) *graphql.Field {
	return &graphql.Field{
		Type: obj,
		Args: graphql.FieldConfigArgument{
			"id": &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.ID)},
		},
		Resolve: func(p graphql.ResolveParams) (any, error) {
			if err := b.checkInverseDepth(p, t, 0); err != nil {
				return nil, err
			}
			id := p.Args["id"]
			if err := b.hooks.RunBeforeRead(p.Context, t, id); err != nil {
				return nil, err
			}
			row, err := b.ds.GetByID(p.Context, t, AllColumns(t), id)
			if err != nil {
				return nil, err
			}
			// A miss must return an untyped nil: a nil map[string]any in the
			// interface is non-nil to graphql-go, which then resolves an
			// object with a null id and errors "Cannot return null for
			// non-nullable field" instead of answering null.
			if row == nil {
				return nil, nil
			}
			// A typed ticket-kind view LEFT-joins its extension onto the shared
			// ticket anchor and does not filter by kind, so <kind>ByID for an id
			// belonging to a *different* kind returns a row with null extension
			// (and sometimes anchor) columns, tripping the non-nullable field
			// checks. The `kind` discriminator is authoritative: when it isn't
			// this view's kind, the id isn't of this kind — return nil (a miss)
			// so the field resolves to null instead of erroring.
			if k, ok := b.ticketKinds[t.Name]; ok {
				if kv, _ := row["kind"].(string); !strings.EqualFold(kv, k.Value) {
					return nil, nil
				}
			}
			if err := b.hooks.RunAfterRead(p.Context, t, row); err != nil {
				if errors.Is(err, errRowHidden) {
					return nil, nil
				}
				return nil, err
			}
			return row, nil
		},
	}
}

func (b *schemaBuilder) mutationFields() graphql.Fields {
	out := graphql.Fields{}
	// Upload response is shared across every file block.
	var uploadResp *graphql.Object
	for _, name := range b.s.TableNames() {
		t := b.s.Tables[name]
		obj := b.objectTypes[name]
		safe := t.Directives.Scoped && t.Directives.Personal == ""
		add := func(key string, field *graphql.Field) {
			out[key] = field
			if safe {
				b.boundRootFields[key] = true
			}
		}
		if t.File != nil {
			if uploadResp == nil {
				uploadResp = b.uploadResponseObject()
			}
			reqInput := b.requestUploadInput(t)
			add("requestUpload"+name, b.requestUploadField(t, uploadResp, reqInput))
			add("requestUpdate"+name, b.requestUpdateField(t, uploadResp, reqInput))
			add("confirmUpload"+name, b.confirmUploadField(t, obj))
			add("delete"+name, b.deleteField(t))
			continue
		}
		// Ticket kinds replace the generic mutations with anchor-aware
		// resolvers (split writes across anchor + extension in one tx).
		// No Bulk variant — bulk ticket creation has no caller yet.
		if k, ok := b.ticketKinds[name]; ok {
			add("create"+name, b.createTicketField(k, obj, b.createInputs[name]))
			add("update"+name, b.updateTicketField(k, obj, b.updateInputs[name]))
			add("delete"+name, b.deleteTicketField(k))
			continue
		}
		add("create"+name, b.createField(t, obj, b.createInputs[name]))
		add("create"+name+"Bulk", b.createBulkField(t, obj, b.createInputs[name]))
		add("update"+name, b.updateField(t, obj, b.updateInputs[name]))
		add("delete"+name, b.deleteField(t))
	}
	// The ephemeral pub/sub trigger. Gated on an event system being wired,
	// the same condition that adds the Subscription type.
	if b.es != nil {
		out["publish"] = b.publishField()
	}
	return out
}

// publishField builds `publish(type, payload, groupID, recipientID): Boolean!` — the
// ephemeral pub/sub trigger. It emits an event straight onto the in-process
// bus with no table, no row, and no persistence; subscribers receive it via
// events(types:[type]) with the data in `payload`. Fire-and-forget: it
// returns true once delivered to live subscribers (none is not an error).
// recipientID is optional: when set, the event carries it as OwnerID and
// reaches only that user's live subscriptions (see personalEventVisible);
// when empty, delivery behaves exactly as before.
func (b *schemaBuilder) publishField() *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(graphql.Boolean),
		Args: graphql.FieldConfigArgument{
			"type":        &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.String)},
			"payload":     &graphql.ArgumentConfig{Type: JSONScalar},
			"groupID":     &graphql.ArgumentConfig{Type: graphql.ID},
			"recipientID": &graphql.ArgumentConfig{Type: graphql.ID},
		},
		Resolve: func(p graphql.ResolveParams) (any, error) {
			typ, _ := p.Args["type"].(string)
			if typ == "" {
				return nil, fmt.Errorf("publish: type is required")
			}
			e := eventbus.Event{EventType: typ, ResourceType: typ}
			if gid, ok := p.Args["groupID"].(string); ok {
				e.GroupID = gid
			}
			// The recipient is stamped server-side from the publish
			// argument into OwnerID — never trusted as an actor, and no
			// actor/UserID argument is accepted from the client. The
			// actor is still stamped from the verified identity in
			// PublishLocal.
			if rid, ok := p.Args["recipientID"].(string); ok && strings.TrimSpace(rid) != "" {
				e.OwnerID = strings.TrimSpace(rid)
			}
			// The channel's declaration says who may publish: undeclared
			// is refused, open needs a caller, granted needs a write grant,
			// scoped needs the grant in the named group, and membership of it.
			ch, err := b.authorizeChannel(p.Context, typ, "write")
			if err != nil {
				return nil, fmt.Errorf("publish: %w", err)
			}
			if ch.Access == ir.ChannelScoped {
				if err := b.requireCallerInGroup(p.Context, ch, typ, e.GroupID); err != nil {
					return nil, fmt.Errorf("publish: %w", err)
				}
			}
			if raw, ok := p.Args["payload"]; ok && raw != nil {
				pb, err := json.Marshal(raw)
				if err != nil {
					return nil, fmt.Errorf("publish: payload: %w", err)
				}
				e.Payload = pb
			}
			// Direct in-process delivery (no pg_notify); the actor is
			// stamped from the verified identity in PublishLocal.
			eventbus.PublishLocal(p.Context, b.es, e)
			return true, nil
		},
	}
}

// createBulkField builds the create<Table>Bulk mutation. v1 loops the
// single-row Insert and runs hooks per row; the eventbus fires one
// event per inserted row. A future PgxSource bulk-insert path can land
// underneath without changing this resolver shape.
func (b *schemaBuilder) createBulkField(t ir.TableDef, obj *graphql.Object, input *graphql.InputObject) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(obj))),
		Args: graphql.FieldConfigArgument{
			"input": &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(input)))},
		},
		Resolve: func(p graphql.ResolveParams) (any, error) {
			rawList, _ := p.Args["input"].([]any)
			out := make([]map[string]any, 0, len(rawList))
			for _, raw := range rawList {
				rawMap, _ := raw.(map[string]any)
				values := mapFromGraphQLInput(t, rawMap)
				if err := b.hooks.RunBeforeCreate(p.Context, t, values); err != nil {
					return nil, err
				}
				row, err := b.ds.Insert(p.Context, t, values, AllColumns(t))
				if err != nil {
					return nil, err
				}
				if err := b.hooks.RunAfterCreate(p.Context, t, row); err != nil {
					return nil, err
				}
				b.publishTableEvent(p.Context, t, "inserted", row)
				out = append(out, row)
			}
			return out, nil
		},
	}
}

func (b *schemaBuilder) createField(t ir.TableDef, obj *graphql.Object, input *graphql.InputObject) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(obj),
		Args: graphql.FieldConfigArgument{
			"input": &graphql.ArgumentConfig{Type: graphql.NewNonNull(input)},
		},
		Resolve: func(p graphql.ResolveParams) (any, error) {
			if err := b.checkInverseDepth(p, t, 0); err != nil {
				return nil, err
			}
			raw, _ := p.Args["input"].(map[string]any)
			values := mapFromGraphQLInput(t, raw)
			if err := b.hooks.RunBeforeCreate(p.Context, t, values); err != nil {
				return nil, err
			}
			// Get-or-create for a named hierarchy: creating a folder that already
			// exists (same name, same parent, same group) returns the existing row
			// instead of a second sibling. The server therefore can't hold the
			// invalid "two folders with one name in one place" state even if a
			// client asks it to. Runs after the before-create hooks so group_id is
			// scoped and parent_id is final.
			if existing, err := b.existingNamedSibling(p.Context, t, values); err != nil {
				return nil, err
			} else if existing != nil {
				return existing, nil
			}
			// Idempotency replay runs after the before-hooks (permissions
			// included) and the named-sibling check: a replay returns the
			// original result without re-applying.
			if hit, ok := b.checkIdempotencyKey(p.Context, "create"+t.Name); ok {
				return hit, nil
			}
			row, err := b.ds.Insert(p.Context, t, values, AllColumns(t))
			if err != nil {
				return nil, err
			}
			if err := b.hooks.RunAfterCreate(p.Context, t, row); err != nil {
				return nil, err
			}
			b.publishTableEvent(p.Context, t, "inserted", row)
			b.recordIdempotencyKey(p.Context, "create"+t.Name, row)
			return row, nil
		},
	}
}

// existingNamedSibling implements get-or-create for named hierarchies (see
// isNamedHierarchy). It looks for a row with the same name under the same parent
// — scoped to the same group on @scoped tables — and returns it if found, so a
// duplicate create reuses the existing folder rather than adding a sibling.
// Returns (nil, nil) when t isn't a named hierarchy, when the natural key can't
// be fully determined, or when no sibling exists; the caller then inserts as
// usual.
func (b *schemaBuilder) existingNamedSibling(ctx context.Context, t ir.TableDef, values map[string]any) (map[string]any, error) {
	if !isNamedHierarchy(t) {
		return nil, nil
	}
	name, ok := values["name"].(string)
	if !ok || name == "" {
		return nil, nil
	}
	preds := []Predicate{{Op: OpEq, Column: "name", Value: name}}
	if pv, has := values["parent_id"]; has && pv != nil && fmt.Sprint(pv) != "" {
		preds = append(preds, Predicate{Op: OpEq, Column: "parent_id", Value: pv})
	} else {
		preds = append(preds, Predicate{Op: OpIsNull, Column: "parent_id", Value: true})
	}
	// Scope to the caller's group so two tenants can each own a root "omni".
	// Without a determined group we can't match safely across tenants, so defer
	// to the normal insert path (which enforces the group requirement).
	if _, scoped := t.FieldsByName["group_id"]; scoped {
		gv, has := values["group_id"]
		if !has || gv == nil || fmt.Sprint(gv) == "" {
			return nil, nil
		}
		preds = append(preds, Predicate{Op: OpEq, Column: "group_id", Value: gv})
	}
	rows, err := b.ds.List(ctx, t, AllColumns(t), ListOptions{Predicate: &Predicate{Op: OpAnd, Sub: preds}})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return rows[0], nil
}

// scopeHidden reports whether a stored @scoped row's group_id is outside
// the caller's Visible set. Callers must run the permission hooks as for
// a missing id before answering as one, so a hidden row and a missing id
// get the same authorization answer. A missing row is not hidden: the
// write then proceeds to the ordinary missing-id answer. With no group
// resolver scoping is inert, and a row without a group_id is never
// hidden.
//
// **invariant:** a lookup or group-resolution error fails closed — the
// write is refused with that error, never treated as "not hidden".
func (b *schemaBuilder) scopeHidden(ctx context.Context, t ir.TableDef, id any) (bool, error) {
	if b.groups == nil || !t.Directives.Scoped {
		return false, nil
	}
	if _, ok := t.FieldsByName["group_id"]; !ok {
		return false, nil
	}
	row, err := b.ds.GetByID(ctx, t, []string{"group_id"}, id)
	if err != nil {
		return false, err
	}
	if row == nil {
		return false, nil
	}
	set, err := b.groups(ctx)
	if err != nil {
		return false, err
	}
	return !contains(set.Visible, groupIDString(row["group_id"])), nil
}

// hiddenWrite runs the before-update/before-delete hooks as for a
// missing id — with a sentinel id that matches no stored row, so the
// write-scope anchor resolves to the table-level check and any hook
// that fetches the row sees it as missing — and reports whether the
// row is hidden. A hook error is returned before the hidden answer, so
// a caller with only an A grant gets the same permission error for a
// hidden B row as for a missing id.
func (b *schemaBuilder) hiddenWriteUpdate(ctx context.Context, lookup, hook ir.TableDef, id any, values map[string]any) (bool, error) {
	hidden, err := b.scopeHidden(ctx, lookup, id)
	if err != nil {
		return false, err
	}
	if !hidden {
		return false, nil
	}
	if err := b.hooks.RunBeforeUpdate(ctx, hook, uuid.NewString(), values); err != nil {
		return true, err
	}
	return true, nil
}

func (b *schemaBuilder) hiddenWriteDelete(ctx context.Context, lookup, hook ir.TableDef, id any) (bool, error) {
	hidden, err := b.scopeHidden(ctx, lookup, id)
	if err != nil {
		return false, err
	}
	if !hidden {
		return false, nil
	}
	if err := b.hooks.RunBeforeDelete(ctx, hook, uuid.NewString()); err != nil {
		return true, err
	}
	return true, nil
}

func (b *schemaBuilder) updateField(t ir.TableDef, obj *graphql.Object, input *graphql.InputObject) *graphql.Field {
	args := graphql.FieldConfigArgument{
		"id":    &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.ID)},
		"input": &graphql.ArgumentConfig{Type: graphql.NewNonNull(input)},
	}
	if isTicketUpdateTable(t) {
		args["ifUnassigned"] = &graphql.ArgumentConfig{Type: graphql.Boolean}
	}
	return &graphql.Field{
		Type: obj,
		Args: args,
		Resolve: func(p graphql.ResolveParams) (any, error) {
			if err := b.checkInverseDepth(p, t, 0); err != nil {
				return nil, err
			}
			id := p.Args["id"]
			raw, _ := p.Args["input"].(map[string]any)
			values := mapFromGraphQLInput(t, raw)
			ifUnassigned, _ := p.Args["ifUnassigned"].(bool)
			if ifUnassigned {
				if err := requireTicketTakeAssignee(values); err != nil {
					return nil, err
				}
			}
			hidden, herr := b.hiddenWriteUpdate(p.Context, t, t, id, values)
			if herr != nil {
				return nil, herr
			}
			if hidden {
				// A typed nil row, like the nil row a missing id
				// produces below: the same answer, not a clean null.
				var hiddenRow map[string]any
				return hiddenRow, nil
			}
			if err := b.hooks.RunBeforeUpdate(p.Context, t, id, values); err != nil {
				return nil, err
			}
			if hit, ok := b.checkIdempotencyKey(p.Context, "update"+t.Name); ok {
				return hit, nil
			}
			move, _ := popSubtreeMove(values)
			// A checked ticket-move state rides the same handoff: the
			// resolver pops it and the anchor UPDATE carries
			// AND state_id = <checked id>.
			checked, hasChecked := popTicketCheckedState(values)
			edge, hasEdge := popTicketTransition(values)
			// A judged saved-row check rides the same handoff: the
			// resolver pops it and the UPDATE carries the judged
			// owner and shared group. Saved-row tables are never
			// hierarchies or ticket anchors.
			savedCheck, hasSaved := popSavedRowCheck(values)
			var row map[string]any
			var err error
			var won savedRowCheck
			if hasSaved {
				row, won, err = updateSavedRow(p.Context, b.ds, t, id, values, AllColumns(t), savedCheck)
			} else if move.Table.Name != "" {
				// A reparent was planned: run the subtree rewrite and
				// the row UPDATE atomically when the source supports
				// transactions.
				exec := func(ds DataSource) error {
					mover, ok := ds.(SubtreeMover)
					if !ok {
						return fmt.Errorf("%s: changing parent_id post-create is not supported (reparenting requires descendant path rewrite)", t.Name)
					}
					if _, err := mover.MoveSubtree(p.Context, move.Table, move.OldPath, move.NewParentPath, move.Strip); err != nil {
						return err
					}
					delete(values, "path")
					var err error
					row, err = updateTicketAnchorRowIfUnassigned(p.Context, b.s, ds, t, id, values, AllColumns(t), checked, edge, hasChecked, ifUnassigned)
					return err
				}
				if tx, ok := b.ds.(TxSource); ok {
					err = tx.WithTx(p.Context, exec)
				} else {
					err = exec(b.ds)
				}
			} else {
				row, err = updateTicketAnchorRowIfUnassigned(p.Context, b.s, b.ds, t, id, values, AllColumns(t), checked, edge, hasChecked, ifUnassigned)
			}
			if err != nil || row == nil {
				return row, err
			}
			if hasEdge {
				recordTicketMoveAllowed(p.Context, b.s, b.ds, id, ticketGroupID(row), checked, canonicalTicketValue(row["state_id"]), edge)
			}
			if err := b.hooks.RunAfterUpdate(p.Context, t, row); err != nil {
				return nil, err
			}
			if hasSaved {
				maybePublishSavedRowEvent(p.Context, b.ds, t, "updated", row, won)
			} else {
				b.publishTableEvent(p.Context, t, "updated", row)
			}
			b.recordIdempotencyKey(p.Context, "update"+t.Name, row)
			return row, nil
		},
	}
}

func (b *schemaBuilder) deleteField(t ir.TableDef) *graphql.Field {
	args := graphql.FieldConfigArgument{
		"id": &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.ID)},
	}
	if t.File != nil {
		args["purge"] = &graphql.ArgumentConfig{Type: graphql.Boolean,
			Description: "Delete the stored bytes too. Without it only the row goes and the bytes stay in the storage backend."}
	}
	return &graphql.Field{
		Type: graphql.NewNonNull(graphql.Boolean),
		Args: args,
		Resolve: func(p graphql.ResolveParams) (any, error) {
			id := p.Args["id"]
			hidden, herr := b.hiddenWriteDelete(p.Context, t, t, id)
			if herr != nil {
				return false, herr
			}
			if hidden {
				// Like a missing id: Delete is a no-op and the
				// resolver answers true, writing nothing.
				return true, nil
			}
			if err := b.hooks.RunBeforeDelete(p.Context, t, id); err != nil {
				return false, err
			}
			// Capture the row before it vanishes so the delete event can
			// carry its group and (for @personal) its recipient; a
			// post-delete refetch would find nothing, and a scoped or
			// personal subscriber then could not tell whether the delete
			// was theirs to see. The id alone is the fallback.
			deleted := map[string]any{"id": id}
			if r, _ := b.ds.GetByID(p.Context, t, AllColumns(t), id); r != nil {
				deleted = r
			}
			// The bytes go first: while they are there the row must be too, so
			// that a failed purge can be tried again.
			if purge, _ := p.Args["purge"].(bool); purge && t.File != nil {
				if err := b.purgeObject(p.Context, t, deleted); err != nil {
					return false, err
				}
			}
			if err := b.ds.Delete(p.Context, t, id); err != nil {
				return false, err
			}
			if err := b.hooks.RunAfterDelete(p.Context, t, id); err != nil {
				return false, err
			}
			b.publishTableEvent(p.Context, t, "deleted", deleted)
			return true, nil
		},
	}
}

// publishTableEvent is the one place a generic create / update / delete
// resolver announces its row: <table>.<action> with the row's own id,
// group and (for @personal) owner. Every table kind goes through it —
// plain, series, file, personal, ticket anchor — so a subscriber sees
// one event per mutation, shaped the same way whatever the table is.
//
// **invariant:** a table mutation publishes exactly one <table>.<action>
// event, and its ResourceID is the mutated row's id. The audit trail
// announces its own rows separately (auditevents.inserted); it never
// speaks for the table it recorded.
func (b *schemaBuilder) publishTableEvent(ctx context.Context, t ir.TableDef, action string, row map[string]any) {
	maybePublishEvent(ctx, b.ds, t, action, row)
}

// maybePublishEvent fires <resource>.<action> on the eventbus when the
// DataSource implements EventPublisher. Shared by the generic resolvers
// (publishTableEvent), the typed ticket mutations, the file upload path
// and the personal fan-out, which insert outside the generic resolvers.
func maybePublishEvent(ctx context.Context, ds DataSource, t ir.TableDef, action string, row map[string]any) {
	maybePublishSavedRowEvent(ctx, ds, t, action, row, savedRowCheck{})
}

// maybePublishSavedRowEvent is the saved-row variant of
// maybePublishEvent: the single updated event of a saved-row table
// carries the prior author and shared group when the write changed
// either, so a subscriber who could see the row before the change
// still receives it.
func maybePublishSavedRowEvent(ctx context.Context, ds DataSource, t ir.TableDef, action string, row map[string]any, prior savedRowCheck) {
	pub, ok := ds.(EventPublisher)
	if !ok {
		return
	}
	// Values that bypass PgxSource's normalization may still arrive as
	// [16]byte from rows.Values(); serialize through the UUID scalar so
	// resource/group ids are the canonical 36-char string. fmt.Sprint on
	// a raw [16]byte yields "[3 61 …]", which no consumer can parse back
	// into a uuid (bugsByID rejects it outright).
	resourceID := ""
	if v, ok := row["id"]; ok {
		resourceID, _ = UUIDScalar.Serialize(v).(string)
	}
	groupID := ""
	if v, ok := row["group_id"]; ok {
		groupID, _ = UUIDScalar.Serialize(v).(string)
	}
	ownerID := ""
	if col := t.Directives.Personal; col != "" {
		if v, ok := row[col]; ok && v != nil {
			ownerID, _ = UUIDScalar.Serialize(v).(string)
			if ownerID == "" {
				ownerID = fmt.Sprint(v)
			}
		}
	}
	// A saved tree filter or board layout has no group_id and no
	// @personal column; its event carries the author and the shared
	// group instead, so the subscription gate can still place a delete
	// once the row is gone.
	if owner, shared, ok := savedFilterEventPlacement(t, row); ok {
		ownerID, groupID = owner, shared
	}
	e := eventbus.Event{
		EventType:    strings.ToLower(t.Name) + "." + action,
		ResourceType: strings.ToLower(t.Name),
		ResourceID:   resourceID,
		GroupID:      groupID,
		OwnerID:      ownerID,
	}
	if action == "updated" && isSavedRowTable(t.Name) && hasSavedRowColumns(t) &&
		(ownerID != prior.owner || groupID != prior.shared) && prior.owner != "" {
		e.PrevOwnerID = prior.owner
		e.PrevGroupID = prior.shared
	}
	_ = pub.Publish(ctx, e)
}

func (b *schemaBuilder) subscriptionFields() graphql.Fields {
	out := graphql.Fields{}
	for _, name := range b.s.TableNames() {
		t := b.s.Tables[name]
		key := lowerFirst(name) + "Events"
		out[key] = b.subscriptionField(name)
		if t.Directives.Scoped && t.Directives.Personal == "" {
			b.boundRootFields[key] = true
		}
	}
	out["events"] = b.bulkSubscriptionField()
	return out
}

// bulkSubscriptionField builds the global `events(types: [String!]):
// Event` subscription. When types is empty or null, the subscription
// fans in events from every table in the schema. When types is set,
// only those resource types flow through.
//
// Plugins prefer this over per-table subscriptions when they cover
// multiple tables (the RAG indexer subscribes to several file blocks +
// the tickets table for description updates). One WS connection, one
// reconnect loop, one filter dispatch.
func (b *schemaBuilder) bulkSubscriptionField() *graphql.Field {
	return &graphql.Field{
		Type: eventObjectType,
		Args: graphql.FieldConfigArgument{
			"types": &graphql.ArgumentConfig{
				Type: graphql.NewList(graphql.NewNonNull(graphql.String)),
			},
		},
		Resolve: func(p graphql.ResolveParams) (any, error) { return p.Source, nil },
		Subscribe: func(p graphql.ResolveParams) (any, error) {
			types := bulkTypesArg(p.Args)
			// Every subject passes its own gate before the stream opens:
			// a table its BeforeSubscribe hooks, a channel its declared
			// access. One refusal refuses the whole subscription — a
			// subscriber told "everything" must be allowed everything.
			subjects, err := b.authorizeSubjects(p.Context, types)
			if err != nil {
				return nil, err
			}
			gate := b.newEventGate(p.Context)
			out := make(chan any)
			merged, cancel := b.mergeSubscriptions(subjects)
			go func() {
				defer close(out)
				defer cancel()
				for {
					select {
					case <-p.Context.Done():
						return
					case e, ok := <-merged:
						if !ok {
							return
						}
						delivered, ok := gate.admit(e, func(eventbus.Event) bool { return true })
						if !ok {
							continue
						}
						e = delivered
						select {
						case out <- e:
						case <-p.Context.Done():
							return
						}
					}
				}
			}()
			return out, nil
		},
	}
}

// bulkTypesArg extracts the types argument, normalising it to a slice
// of strings. Nil / empty list both mean "everything."
func bulkTypesArg(args map[string]any) []string {
	raw, ok := args["types"].([]any)
	if !ok || len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, x := range raw {
		if s, ok := x.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

// tablesForTypes returns the schema table names to subscribe to for a
// given `types` filter. Nil / empty types ⇒ every table; explicit
// types ⇒ that list, with unknown entries dropped here (authorizeSubjects
// re-adds the unknowns as ephemeral channels, after their gate).
func (b *schemaBuilder) tablesForTypes(types []string) []string {
	if len(types) == 0 {
		return b.s.TableNames()
	}
	// Match types against the wire form lowerFirst(Name) — same
	// resource_type the eventbus carries.
	wanted := make(map[string]bool, len(types))
	for _, t := range types {
		wanted[strings.ToLower(t)] = true
	}
	var out []string
	for _, name := range b.s.TableNames() {
		if wanted[strings.ToLower(name)] {
			out = append(out, name)
		}
	}
	return out
}

// mergeSubscriptions opens one event channel per table and fans them
// into a single output. Returns the merged channel and a cancel that
// unsubscribes every underlying channel at once.
//
// **invariant:** if any underlying channel closes — the hub dropped it
// for falling behind — the merged channel closes too. A bulk subscriber
// that silently lost one table while the others kept flowing would
// believe it was current; ending the whole subscription sends it a
// `complete`, and its client reconnects and resyncs.
func (b *schemaBuilder) mergeSubscriptions(tables []string) (<-chan eventbus.Event, func()) {
	merged := make(chan eventbus.Event)
	cancels := make([]func(), 0, len(tables))
	done := make(chan struct{})
	var lostOnce sync.Once
	var wg sync.WaitGroup
	for _, name := range tables {
		ch, cancel := b.es.Subscribe(name)
		cancels = append(cancels, cancel)
		wg.Add(1)
		go func(ch <-chan eventbus.Event) {
			defer wg.Done()
			for {
				select {
				case <-done:
					return
				case e, ok := <-ch:
					if !ok {
						// Dropped (or cancelled): stop every sibling so the
						// merged stream ends rather than thins.
						lostOnce.Do(func() { close(done) })
						return
					}
					select {
					case merged <- e:
					case <-done:
						return
					}
				}
			}
		}(ch)
	}
	// Once every forwarder has stopped — by cancel or by a drop — close
	// merged, so a consumer reading it sees the end of the stream.
	go func() {
		wg.Wait()
		close(merged)
	}()
	cancel := func() {
		lostOnce.Do(func() { close(done) })
		for _, c := range cancels {
			c()
		}
	}
	return merged, cancel
}

func (b *schemaBuilder) subscriptionField(table string) *graphql.Field {
	return &graphql.Field{
		Type: eventObjectType,
		Args: graphql.FieldConfigArgument{
			"filter": &graphql.ArgumentConfig{Type: eventFilterInput},
		},
		Resolve: func(p graphql.ResolveParams) (any, error) {
			return p.Source, nil
		},
		Subscribe: func(p graphql.ResolveParams) (any, error) {
			if err := b.hooks.RunBeforeSubscribe(p.Context, b.s.Tables[table]); err != nil {
				return nil, err
			}
			filter := eventFilterFromArgs(p.Args)
			gate := b.newEventGate(p.Context)
			events, cancel := b.es.Subscribe(table)
			out := make(chan any)
			go func() {
				defer close(out)
				defer cancel()
				for {
					select {
					case <-p.Context.Done():
						return
					case e, ok := <-events:
						if !ok {
							return
						}
						delivered, ok := gate.admit(e, filter.matches)
						if !ok {
							continue
						}
						e = delivered
						select {
						case out <- e:
						case <-p.Context.Done():
							return
						}
					}
				}
			}()
			return out, nil
		},
	}
}

// personalEventVisible enforces @personal delivery: an event for a
// personal table reaches only the subscriber whose id it carries. When
// the event carries no OwnerID (e.g. a delete published without one),
// the resolver refetches the row by id with the subscriber's context
// and drops the event when that read returns nothing or another user's
// row. Non-personal tables and bypass callers always pass. An ephemeral
// channel event carrying an OwnerID (publish recipientID) is delivered
// only to that user's subscriptions, mirroring the table-row check; a
// channel event without an OwnerID keeps today's behavior.
func (b *schemaBuilder) personalEventVisible(ctx context.Context, e eventbus.Event) bool {
	t := b.tableForResourceType(e.ResourceType)
	if t == nil {
		if e.OwnerID == "" {
			return true
		}
		if isPersonalBypass(ctx) {
			return true
		}
		u, ok := auth.UserFromContext(ctx)
		if !ok || u.ID == "" {
			return false
		}
		return e.OwnerID == u.ID
	}
	if t.Directives.Personal == "" {
		return true
	}
	if isPersonalBypass(ctx) {
		return true
	}
	u, ok := auth.UserFromContext(ctx)
	if !ok || u.ID == "" {
		return false
	}
	if e.OwnerID != "" {
		return e.OwnerID == u.ID
	}
	if e.ResourceID == "" || b.ds == nil {
		return false
	}
	row, err := b.ds.GetByID(ctx, *t, []string{t.Directives.Personal}, e.ResourceID)
	if err != nil || row == nil {
		return false
	}
	return ownerIDString(row[t.Directives.Personal]) == u.ID
}

// tableForResourceType resolves an eventbus ResourceType (lowercased
// table name) back to its TableDef. Ephemeral channels match no table
// and return nil.
func (b *schemaBuilder) tableForResourceType(resourceType string) *ir.TableDef {
	for _, name := range b.s.TableNames() {
		if strings.ToLower(name) == strings.ToLower(resourceType) {
			t := b.s.Tables[name]
			return &t
		}
	}
	return nil
}

// outputTypeFor returns the graphql-go type for a DSL field on the
// named table. Enum types are cached so an enum column referenced
// from multiple places (object type, create input, update input,
// filter) produces exactly one graphql.NewEnum per schema build —
// graphql-go refuses two types sharing a name.
func (b *schemaBuilder) outputTypeFor(table string, f ir.FieldDef) graphql.Output {
	switch f.Type.Base {
	case "uuid":
		return UUIDScalar
	case "text":
		return graphql.String
	case "int":
		return graphql.Int
	case "decimal":
		return graphql.Float
	case "bool":
		return graphql.Boolean
	case "date":
		return DateScalar
	case "time":
		return TimeScalar
	case "timestamptz":
		return graphql.DateTime
	case "jsonb":
		return JSONScalar
	case "ltree":
		return LtreeScalar
	case "vector":
		// vector(N) appears on the wire as a list of floats. The
		// scalar list is intentionally not constrained to N — graphql-go
		// can't enforce a list length, and the DB enforces the dim
		// constraint at insert time anyway.
		return graphql.NewList(graphql.NewNonNull(graphql.Float))
	case "enum":
		return b.enumType(table, f)
	}
	return graphql.String
}

// checkEnumValues refuses a DSL enum value that the GraphQL spec
// reserves. A value enum is named exactly as the schema writes the
// value, and the spec forbids true, false and null as enum value names;
// this function checks only those three. The name pattern
// [_A-Za-z][_0-9A-Za-z]* is not checked here: graphql-go's
// assertValidName enforces it when NewEnum builds the value map, so a
// value that breaks the pattern fails there.
func (b *schemaBuilder) checkEnumValues() error {
	for _, tn := range b.s.TableNames() {
		t := b.s.Tables[tn]
		for i := range t.Fields {
			f := &t.Fields[i]
			if f.Type.Base != "enum" {
				continue
			}
			for _, v := range f.Type.EnumValues {
				switch v {
				case "true", "false", "null":
					return fmt.Errorf("schema error: %s.%s: enum value %q is reserved in GraphQL and cannot name an enum value", tn, f.Name, v)
				}
			}
		}
	}
	return nil
}

// enumType is a memoised graphql.NewEnum keyed by (table, field).
// The GraphQL name of each value is the value exactly as the schema
// writes it (`page`, not `PAGE`), so the database, the API and the
// screen agree; clients send and read the stored value unchanged.
// Only value enums are named this way: the column-name, sort and
// series enums are selectors and keep their own names.
// Two tables that each declare a `status` enum get distinct types
// (PersonsStatusEnum, OrdersStatusEnum) — required because
// graphql-go refuses duplicate type names within one schema.
func (b *schemaBuilder) enumType(table string, f ir.FieldDef) *graphql.Enum {
	key := table + "_" + fieldGQLName(f.Name) + "Enum"
	if existing, ok := b.scalarEnums[key]; ok {
		return existing
	}
	values := graphql.EnumValueConfigMap{}
	for _, v := range f.Type.EnumValues {
		values[v] = &graphql.EnumValueConfig{Value: v}
	}
	en := graphql.NewEnum(graphql.EnumConfig{
		Name:   key,
		Values: values,
	})
	b.scalarEnums[key] = en
	return en
}

// mapFromGraphQLInput converts the inbound input map into a column-
// keyed values map suitable for sql.BuildInsert / BuildUpdate. It
// preserves only fields defined on t (so the input scalar dropping
// extras doesn't cause issues) and skips fields with nil values.
func mapFromGraphQLInput(t ir.TableDef, in map[string]any) map[string]any {
	out := map[string]any{}
	for i := range t.Fields {
		f := &t.Fields[i]
		gqlName := fieldGQLName(f.Name)
		v, ok := in[gqlName]
		if !ok {
			continue
		}
		if v == nil {
			// An explicit null for parent_id means "move to root" — the
			// reparent planner treats "" as root. An explicit null for a
			// saved filter's shared_group_id unshares it. All other nulls
			// are dropped (no clearing via GraphQL) to preserve the
			// existing no-clear semantics.
			if f.Name == "parent_id" {
				out[f.Name] = ""
			} else if savedFilterClearsOnNull(t, *f) {
				out[f.Name] = nil
			}
			continue
		}
		if savedFilterClearsOnNull(t, *f) && isSavedFilterNoGroup(v) {
			// The nil UUID is how a client spells null for this column
			// (graphql-go drops an explicit null before it gets here).
			out[f.Name] = nil
			continue
		}
		out[f.Name] = v
	}
	return out
}

// fieldGQLName converts a snake_case DSL column to camelCase for the
// GraphQL field surface. So `first_name` → `firstName`, `id` → `id`.
func fieldGQLName(snake string) string {
	parts := strings.Split(snake, "_")
	if len(parts) == 1 {
		return parts[0]
	}
	out := parts[0]
	for _, p := range parts[1:] {
		if p == "" {
			continue
		}
		out += strings.ToUpper(p[:1]) + p[1:]
	}
	return out
}

// relationFieldName drops a trailing "_id" from the FK column to get
// the relation's GraphQL field name. So `role_id` → `role`. If the
// column doesn't end in _id, the field gets `Related` appended so it
// doesn't collide with the scalar field.
func relationFieldName(f ir.FieldDef) string {
	base := fieldGQLName(strings.TrimSuffix(f.Name, "_id"))
	if base == fieldGQLName(f.Name) {
		base += "Related"
	}
	return base
}

func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	b := []byte(s)
	if b[0] >= 'A' && b[0] <= 'Z' {
		b[0] += 'a' - 'A'
	}
	return string(b)
}

// --- event object type (shared between Subscription and Mutation
// response types if we ever expose the underlying eventbus.Event) ---

var eventObjectType = graphql.NewObject(graphql.ObjectConfig{
	Name: "Event",
	Fields: graphql.Fields{
		"eventType":    eventField("EventType"),
		"resourceType": eventField("ResourceType"),
		"resourceID":   eventField("ResourceID"),
		"actorUserID":  eventField("ActorUserID"),
		"groupID":      eventField("GroupID"),
		"occurredAt":   &graphql.Field{Type: graphql.DateTime, Resolve: occurredAtResolver},
		"payload":      &graphql.Field{Type: JSONScalar, Resolve: payloadResolver},
	},
})

func eventField(key string) *graphql.Field {
	return &graphql.Field{Type: graphql.String, Resolve: func(p graphql.ResolveParams) (any, error) {
		e, ok := p.Source.(eventbus.Event)
		if !ok {
			return nil, fmt.Errorf("engine: event field %q: source is %T", key, p.Source)
		}
		switch key {
		case "EventType":
			return e.EventType, nil
		case "ResourceType":
			return e.ResourceType, nil
		case "ResourceID":
			return e.ResourceID, nil
		case "ActorUserID":
			return e.ActorUserID, nil
		case "GroupID":
			return e.GroupID, nil
		}
		return nil, fmt.Errorf("engine: unknown event field %q", key)
	}}
}

func occurredAtResolver(p graphql.ResolveParams) (any, error) {
	if e, ok := p.Source.(eventbus.Event); ok {
		return e.OccurredAt, nil
	}
	return nil, fmt.Errorf("engine: occurredAt: source is %T", p.Source)
}

// payloadResolver exposes an ephemeral event's inline data. Table mutation
// events have no payload (nil → null); the JSONScalar unmarshals the raw
// bytes so the client sees an object/array/scalar, not a JSON string.
func payloadResolver(p graphql.ResolveParams) (any, error) {
	e, ok := p.Source.(eventbus.Event)
	if !ok {
		return nil, fmt.Errorf("engine: payload: source is %T", p.Source)
	}
	if len(e.Payload) == 0 {
		return nil, nil
	}
	return e.Payload, nil
}

// --- subscription event filter --------------------------------------
//
// eventFilterInput is a single shared input type. Every event has the
// same shape (see eventbus.Event), so per-table filter variants would
// just duplicate the schema without buying anything. Each field
// accepts a list: an event matches a field when its value appears in
// that list, or when the list is omitted. Fields combine with AND.

var eventFilterInput = graphql.NewInputObject(graphql.InputObjectConfig{
	Name: "EventFilter",
	Fields: graphql.InputObjectConfigFieldMap{
		"eventType":    &graphql.InputObjectFieldConfig{Type: graphql.NewList(graphql.NewNonNull(graphql.String))},
		"resourceType": &graphql.InputObjectFieldConfig{Type: graphql.NewList(graphql.NewNonNull(graphql.String))},
		"resourceID":   &graphql.InputObjectFieldConfig{Type: graphql.NewList(graphql.NewNonNull(graphql.String))},
		"groupID":      &graphql.InputObjectFieldConfig{Type: graphql.NewList(graphql.NewNonNull(graphql.String))},
		"actorUserID":  &graphql.InputObjectFieldConfig{Type: graphql.NewList(graphql.NewNonNull(graphql.String))},
	},
})

// eventFilter holds the parsed subscriber-supplied predicate. The zero
// value matches every event — every list is empty.
type eventFilter struct {
	eventType    []string
	resourceType []string
	resourceID   []string
	groupID      []string
	actorUserID  []string
}

// matches reports whether e satisfies the filter: for every populated
// list, e's corresponding field must appear in the list.
func (f eventFilter) matches(e eventbus.Event) bool {
	return inListOrEmpty(f.eventType, e.EventType) &&
		inListOrEmpty(f.resourceType, e.ResourceType) &&
		inListOrEmpty(f.resourceID, e.ResourceID) &&
		inListOrEmpty(f.groupID, e.GroupID) &&
		inListOrEmpty(f.actorUserID, e.ActorUserID)
}

func inListOrEmpty(list []string, v string) bool {
	if len(list) == 0 {
		return true
	}
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

// eventFilterFromArgs reads the optional `filter` argument off a
// subscription resolver's args map. Missing or null values yield a
// zero eventFilter (matches everything).
func eventFilterFromArgs(args map[string]any) eventFilter {
	raw, _ := args["filter"].(map[string]any)
	if raw == nil {
		return eventFilter{}
	}
	return eventFilter{
		eventType:    stringSliceFromArg(raw["eventType"]),
		resourceType: stringSliceFromArg(raw["resourceType"]),
		resourceID:   stringSliceFromArg(raw["resourceID"]),
		groupID:      stringSliceFromArg(raw["groupID"]),
		actorUserID:  stringSliceFromArg(raw["actorUserID"]),
	}
}

func stringSliceFromArg(v any) []string {
	xs, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(xs))
	for _, x := range xs {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
