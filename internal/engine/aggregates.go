package engine

import (
	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
)

// aggregateBundle bundles a table's aggregate-related GraphQL types so
// the schema builder can wire both the simple <table>Aggregate query
// and the <table>GroupedBy query without re-deriving the per-table
// column sets each time.
type aggregateBundle struct {
	// aggregateFields is the inner type carrying count + sum/avg/min/max.
	aggregateFields *graphql.Object
	// aggregateOuter wraps aggregateFields in `{ aggregate: ... }` to
	// match the Hasura-style envelope.
	aggregateOuter *graphql.Object
	// groupedOuter is one row of the GroupedBy list, with `key` and
	// `aggregate` fields.
	groupedOuter *graphql.Object
	// groupByEnum is the enum of column names a caller can group on.
	groupByEnum *graphql.Enum
	// numericCols / orderableCols are the column lists baked into the
	// inner types, surfaced here for the resolver.
	numericCols   []string
	orderableCols []string
}

// buildAggregates constructs the per-table aggregate type cluster.
// Numeric columns (int, decimal) drive sum/avg/min/max; non-numeric
// orderable columns (date, time, timestamptz, text) drive min/max only.
// uuid is excluded — Postgres has no min/max(uuid).
func (b *schemaBuilder) buildAggregates(t ir.TableDef) aggregateBundle {
	numeric := numericColumns(t)
	orderable := orderableColumns(t)

	sumFields := graphql.Fields{}
	avgFields := graphql.Fields{}
	for _, c := range numeric {
		// Coerce sum/avg into float so the GraphQL type stays uniform
		// regardless of whether the column is int or decimal.
		sumFields[fieldGQLName(c)] = aggregateScalarField(c, graphql.Float, "sum_"+c)
		avgFields[fieldGQLName(c)] = aggregateScalarField(c, graphql.Float, "avg_"+c)
	}
	minFields := graphql.Fields{}
	maxFields := graphql.Fields{}
	for _, c := range orderable {
		ft := b.outputTypeFor(t.Name, *t.FieldsByName[c])
		minFields[fieldGQLName(c)] = aggregateScalarField(c, ft, "min_"+c)
		maxFields[fieldGQLName(c)] = aggregateScalarField(c, ft, "max_"+c)
	}

	sumObj := nullableObject(t.Name+"SumFields", sumFields)
	avgObj := nullableObject(t.Name+"AvgFields", avgFields)
	minObj := nullableObject(t.Name+"MinFields", minFields)
	maxObj := nullableObject(t.Name+"MaxFields", maxFields)

	aggFields := graphql.NewObject(graphql.ObjectConfig{
		Name: t.Name + "AggregateFields",
		Fields: graphql.Fields{
			"count": &graphql.Field{
				Type: graphql.NewNonNull(graphql.Int),
				Resolve: func(p graphql.ResolveParams) (any, error) {
					row, _ := p.Source.(map[string]any)
					return toInt(row["count"]), nil
				},
			},
			"sum": &graphql.Field{Type: sumObj, Resolve: passthroughResolver},
			"avg": &graphql.Field{Type: avgObj, Resolve: passthroughResolver},
			"min": &graphql.Field{Type: minObj, Resolve: passthroughResolver},
			"max": &graphql.Field{Type: maxObj, Resolve: passthroughResolver},
		},
	})

	aggregateOuter := graphql.NewObject(graphql.ObjectConfig{
		Name: t.Name + "Aggregate",
		Fields: graphql.Fields{
			"aggregate": &graphql.Field{Type: aggFields, Resolve: passthroughResolver},
		},
	})

	// Group-by support: each grouped row carries a `key` object (the
	// values of the grouped columns) plus the same `aggregate` block.
	keyFields := graphql.Fields{}
	for i := range t.Fields {
		f := &t.Fields[i]
		if f.Hidden {
			continue
		}
		col := f.Name
		fieldType := b.outputTypeFor(t.Name, *f)
		keyFields[fieldGQLName(col)] = &graphql.Field{
			Type: fieldType,
			Resolve: func(p graphql.ResolveParams) (any, error) {
				row, _ := p.Source.(map[string]any)
				return row[col], nil
			},
		}
	}
	keyObj := graphql.NewObject(graphql.ObjectConfig{
		Name:   t.Name + "GroupKey",
		Fields: keyFields,
	})
	groupedOuter := graphql.NewObject(graphql.ObjectConfig{
		Name: t.Name + "GroupedBy",
		Fields: graphql.Fields{
			"key":       &graphql.Field{Type: keyObj, Resolve: passthroughResolver},
			"aggregate": &graphql.Field{Type: aggFields, Resolve: passthroughResolver},
		},
	})

	// Enum of column names that can be grouped on. The values reuse
	// the column name (snake_case) so the resolver can pass them
	// straight to BuildGroupBy.
	enumValues := graphql.EnumValueConfigMap{}
	for i := range t.Fields {
		f := &t.Fields[i]
		if f.Hidden {
			continue
		}
		enumValues[stringUpper(f.Name)] = &graphql.EnumValueConfig{Value: f.Name}
	}
	groupByEnum := graphql.NewEnum(graphql.EnumConfig{
		Name:   t.Name + "GroupByField",
		Values: enumValues,
	})

	return aggregateBundle{
		aggregateFields: aggFields,
		aggregateOuter:  aggregateOuter,
		groupedOuter:    groupedOuter,
		groupByEnum:     groupByEnum,
		numericCols:     numeric,
		orderableCols:   orderable,
	}
}

func aggregateScalarField(_ string, ft graphql.Output, sourceKey string) *graphql.Field {
	return &graphql.Field{
		Type: ft,
		Resolve: func(p graphql.ResolveParams) (any, error) {
			row, _ := p.Source.(map[string]any)
			return row[sourceKey], nil
		},
	}
}

func passthroughResolver(p graphql.ResolveParams) (any, error) {
	return p.Source, nil
}

// nullableObject is a tiny helper that wraps a fields map in a
// graphql.Object — kept here because the inline form would be
// repeated four times in buildAggregates.
func nullableObject(name string, fields graphql.Fields) *graphql.Object {
	if len(fields) == 0 {
		// graphql-go rejects objects with zero fields. Tables with no
		// numeric/orderable columns get a dummy placeholder.
		fields["_"] = &graphql.Field{
			Type:        graphql.Boolean,
			Description: "this table has no fields of this aggregate kind",
			Resolve:     func(graphql.ResolveParams) (any, error) { return nil, nil },
		}
	}
	return graphql.NewObject(graphql.ObjectConfig{Name: name, Fields: fields})
}

func numericColumns(t ir.TableDef) []string {
	var out []string
	for i := range t.Fields {
		f := &t.Fields[i]
		if f.Hidden {
			continue
		}
		if f.Type.Base == "int" || f.Type.Base == "decimal" {
			out = append(out, f.Name)
		}
	}
	return out
}

func orderableColumns(t ir.TableDef) []string {
	var out []string
	for i := range t.Fields {
		f := &t.Fields[i]
		if f.Hidden {
			continue
		}
		switch f.Type.Base {
		// uuid is intentionally excluded: Postgres has no min/max aggregate for
		// it, so MIN(uuid)/MAX(uuid) errors ("function min(uuid) does not exist")
		// and breaks GroupBy/aggregate for any table with a uuid column (id, FKs).
		case "int", "decimal", "date", "time", "timestamptz", "text":
			out = append(out, f.Name)
		}
	}
	return out
}

func toInt(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int32:
		return int(x)
	case int64:
		return int(x)
	case float64:
		return int(x)
	}
	return 0
}

func stringUpper(s string) string {
	// Avoid importing strings just for ToUpper at the call site.
	b := make([]byte, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		b[i] = c
	}
	return string(b)
}
