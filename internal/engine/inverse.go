package engine

import (
	"context"
	"errors"
	"fmt"

	"example.com/omni/gen/ir"
	"github.com/graphql-go/graphql"
	"github.com/graphql-go/graphql/language/ast"
)

// MaxInverseDepth caps how deeply inverse list fields may nest in one
// query. Forward relation fields do not count. Queries nesting deeper
// are refused with an error naming the limit before any SQL runs.
const MaxInverseDepth = 3

// inverseRef is one declared inverse list field: the child table holds
// the foreign key (fkCol) pointing at the parent's refCol, exposed on
// the parent type as name.
type inverseRef struct {
	child  ir.TableDef
	fkCol  string
	refCol string
	name   string
}

// inversesForTarget returns every declared inverse list field that
// belongs on target's GraphQL type: every foreign key whose reference
// targets it, plus — when target is a typed ticket kind — every
// foreign key that references the Tickets anchor id, since a kind's
// row carries the anchor's id.
func (b *schemaBuilder) inversesForTarget(target string) []inverseRef {
	var out []inverseRef
	isKind := false
	if _, ok := b.ticketKinds[target]; ok {
		isKind = true
	}
	for _, childName := range b.s.TableNames() {
		child := b.s.Tables[childName]
		for i := range child.Fields {
			f := &child.Fields[i]
			if f.Inverse == "" || f.References == nil {
				continue
			}
			if f.References.Table == target {
				out = append(out, inverseRef{child: child, fkCol: f.Name, refCol: f.References.Field, name: f.Inverse})
			} else if isKind && f.References.Table == ir.TicketAnchorTable && f.References.Field == "id" {
				out = append(out, inverseRef{child: child, fkCol: f.Name, refCol: f.References.Field, name: f.Inverse})
			}
		}
	}
	return out
}

// findInverse returns the declared inverse behind fieldName on target's
// type, or false when no foreign key declares it there.
func (b *schemaBuilder) findInverse(target, fieldName string) (inverseRef, bool) {
	for _, inv := range b.inversesForTarget(target) {
		if inv.name == fieldName {
			return inv, true
		}
	}
	return inverseRef{}, false
}

// inverseField builds the GraphQL field for one declared inverse: a
// non-null list of non-null child rows taking the child's filter,
// orderBy and limit (rows per parent).
func (b *schemaBuilder) inverseField(parent ir.TableDef, inv inverseRef) *graphql.Field {
	childObj := b.objectTypes[inv.child.Name]
	return &graphql.Field{
		Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(childObj))),
		Args: graphql.FieldConfigArgument{
			"filter":  &graphql.ArgumentConfig{Type: b.filterInputs[inv.child.Name]},
			"orderBy": &graphql.ArgumentConfig{Type: graphql.NewList(graphql.NewNonNull(b.orderClauseInput(inv.child)))},
			"limit":   &graphql.ArgumentConfig{Type: graphql.Int},
		},
		Resolve: func(p graphql.ResolveParams) (any, error) {
			return b.resolveInverse(p, parent, inv)
		},
	}
}

// resolveInverse is the per-row inverse resolver. It serves the stashed
// batch when the parent list prefetched it; otherwise (a ...ByID result,
// a row reached through a forward relation field, a create or update
// result) it fetches for that one parent through the same batch code as
// a batch of one, so scoping and hooks apply unchanged.
func (b *schemaBuilder) resolveInverse(p graphql.ResolveParams, parent ir.TableDef, inv inverseRef) (any, error) {
	row, ok := p.Source.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("engine: inverse %q: source is %T", inv.name, p.Source)
	}
	alias := inverseAlias(p)
	if errVal, ok := row[inverseErrKey(alias)]; ok && errVal != nil {
		if err, ok := errVal.(error); ok && err != nil {
			return nil, err
		}
	}
	if stashed, ok := row[inverseStashKey(alias)]; ok {
		if stashed == nil {
			return []map[string]any{}, nil
		}
		if rows, ok := stashed.([]map[string]any); ok {
			return rows, nil
		}
		return stashed, nil
	}
	// Single-parent path: nothing was stashed (ByID, a forward relation
	// row, a create/update result). Fetch for this one parent through
	// the same batch code so scoping and hooks apply unchanged.
	selSets := selectionSetsOf(p.Info.FieldASTs)
	if err := b.runInverseBatch(p.Context, []map[string]any{row}, parent, inv, alias, p.Args, selSets, p.Info.Fragments, p.Info.VariableValues, projectionFor(b.s, inv.child, selSets, p.Info.Fragments)); err != nil {
		return nil, err
	}
	if errVal, ok := row[inverseErrKey(alias)]; ok && errVal != nil {
		if err, ok := errVal.(error); ok && err != nil {
			return nil, err
		}
	}
	if stashed, ok := row[inverseStashKey(alias)]; ok {
		if stashed == nil {
			return []map[string]any{}, nil
		}
		if rows, ok := stashed.([]map[string]any); ok {
			return rows, nil
		}
		return stashed, nil
	}
	return []map[string]any{}, nil
}

// inverseAlias returns the response alias for an inverse field resolver:
// the path key when it is a string, else the field name.
func inverseAlias(p graphql.ResolveParams) string {
	if p.Info.Path != nil {
		if s, ok := p.Info.Path.Key.(string); ok && s != "" {
			return s
		}
	}
	if len(p.Info.FieldASTs) > 0 && p.Info.FieldASTs[0] != nil {
		if a := p.Info.FieldASTs[0].Alias; a != nil && a.Value != "" {
			return a.Value
		}
		if n := p.Info.FieldASTs[0].Name; n != nil {
			return n.Value
		}
	}
	return fmt.Sprint(p.Info.FieldName)
}

// responseKey returns the GraphQL response key for a field node: its alias
// when present, otherwise its name. graphql-go merges field nodes that
// share a response key.
func responseKey(f *ast.Field) string {
	if f == nil {
		return ""
	}
	if f.Alias != nil && f.Alias.Value != "" {
		return f.Alias.Value
	}
	if f.Name != nil {
		return f.Name.Value
	}
	return ""
}

// inverseStashKey is the parent-row key holding one alias instance's
// prefetched children. It includes the response alias so two aliases
// of the same field with different arguments do not share a result.
func inverseStashKey(alias string) string { return "__inverse_" + alias }

// inverseErrKey parallels the stash key for a batch failure: a
// RunBeforeList refusal fails the field the same way it fails the
// top-level list.
func inverseErrKey(alias string) string { return "__inverseErr_" + alias }

// checkInverseDepth is the step 6 depth gate. Stubbed to nil until the
// limit is implemented so step 4 builds.
func (b *schemaBuilder) checkInverseDepth(p graphql.ResolveParams, t ir.TableDef, _ int) error {
	return b.rejectDeepInverse(p.Info.FieldASTs, p.Info.Fragments, t, 0)
}

// rejectDeepInverse walks a selection refusing inverse nesting deeper
// than MaxInverseDepth. Forward relation fields do not count. Inline
// and named fragments are walked like collectSelections. The error
// names the limit.
func (b *schemaBuilder) rejectDeepInverse(fieldASTs []*ast.Field, fragments map[string]ast.Definition, table ir.TableDef, depth int) error {
	for _, top := range fieldASTs {
		if top == nil || top.SelectionSet == nil {
			continue
		}
		if err := b.rejectDeepInSelection(top.SelectionSet, fragments, table, depth); err != nil {
			return err
		}
	}
	return nil
}

func (b *schemaBuilder) rejectDeepInSelection(selSet *ast.SelectionSet, fragments map[string]ast.Definition, table ir.TableDef, depth int) error {
	for _, node := range immediateFieldNodes(selSet, fragments) {
		if node.Name == nil {
			continue
		}
		if inv, ok := b.findInverse(table.Name, node.Name.Value); ok {
			next := depth + 1
			if next > MaxInverseDepth {
				return fmt.Errorf("inverse nesting exceeds limit of %d: field %q on %q nests %d deep", MaxInverseDepth, inv.name, table.Name, next)
			}
			if node.SelectionSet != nil {
				if err := b.rejectDeepInSelection(node.SelectionSet, fragments, inv.child, next); err != nil {
					return err
				}
			}
			continue
		}
		if target, ok := b.forwardTarget(table, node.Name.Value); ok {
			if node.SelectionSet != nil {
				if err := b.rejectDeepInSelection(node.SelectionSet, fragments, target, depth); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// forwardTarget returns the target table behind a forward relation field
// name on table's type, or false when the field is not a forward relation.
func (b *schemaBuilder) forwardTarget(table ir.TableDef, fieldName string) (ir.TableDef, bool) {
	for i := range table.Fields {
		f := &table.Fields[i]
		if f.References == nil {
			continue
		}
		if relationFieldName(*f) == fieldName {
			if target, ok := b.s.Tables[f.References.Table]; ok {
				return target, true
			}
		}
	}
	return ir.TableDef{}, false
}

// inverseBatch is one alias instance of an inverse field: the declared
// reference, the response alias, the coerced arguments and the
// sub-selection to prefetch beneath it.
type inverseBatch struct {
	inv     inverseRef
	alias   string
	args    map[string]any
	selSets []*ast.SelectionSet
	cols    []string
}

// prefetchInverses batches every selected inverse field of parentRows.
// Called from the list resolver after the rows are fetched (and after
// the forward prefetch), so each selected inverse costs one child SQL
// statement for all parents. Nested levels recurse through
// prefetchChildLevel, keeping one statement per relation per level.
func (b *schemaBuilder) prefetchInverses(p graphql.ResolveParams, parent ir.TableDef, rows []map[string]any) error {
	if len(rows) == 0 {
		return nil
	}
	batches := b.collectInverseBatches(parent, p.Info.FieldASTs, p.Info.Fragments, p.Info.VariableValues)
	for _, batch := range batches {
		if err := b.runInverseBatch(p.Context, rows, parent, batch.inv, batch.alias, batch.args, batch.selSets, p.Info.Fragments, p.Info.VariableValues, batch.cols); err != nil {
			return err
		}
	}
	return nil
}

// collectInverseBatches finds every inverse field selected on parent's
// type: one batch per alias instance (two aliases of the same field
// with different arguments are two batches, two statements).
func (b *schemaBuilder) collectInverseBatches(parent ir.TableDef, fieldASTs []*ast.Field, fragments map[string]ast.Definition, varVals map[string]any) []inverseBatch {
	var out []inverseBatch
	for _, listNode := range fieldASTs {
		if listNode == nil || listNode.SelectionSet == nil {
			continue
		}
		for _, node := range immediateFieldNodes(listNode.SelectionSet, fragments) {
			if node.Name == nil {
				continue
			}
			inv, ok := b.findInverse(parent.Name, node.Name.Value)
			if !ok {
				continue
			}
			alias := node.Name.Value
			if node.Alias != nil && node.Alias.Value != "" {
				alias = node.Alias.Value
			}
			// selSets aggregates every inverse field node sharing this
			// node's name across the parent level.
			var selSets []*ast.SelectionSet
			for _, ln := range fieldASTs {
				if ln == nil || ln.SelectionSet == nil {
					continue
				}
				for _, n := range immediateFieldNodes(ln.SelectionSet, fragments) {
					if n == nil || n.Name == nil || n.Name.Value != node.Name.Value {
						continue
					}
					if responseKey(n) != responseKey(node) {
						continue
					}
					if _, ok := b.findInverse(parent.Name, n.Name.Value); !ok {
						continue
					}
					if n.SelectionSet != nil {
						selSets = append(selSets, n.SelectionSet)
					}
				}
			}
			args := b.coerceInverseArgs(inv, node.Arguments, varVals)
			cols := projectionFor(b.s, inv.child, selSets, fragments)
			out = append(out, inverseBatch{inv: inv, alias: alias, args: args, selSets: selSets, cols: cols})
		}
	}
	return out
}

// runInverseBatch fetches one alias instance for all parents in one
// child List: the predicate fk IN (parents) ANDed onto the field's own
// filter, the partition option when limit is given, one RunBeforeList,
// one ds.List, one RunAfterRead per child row, grouped by FK value and
// stashed per parent under the alias key. Then the child rows' own
// selected relations are prefetched the same way.
func (b *schemaBuilder) runInverseBatch(ctx context.Context, parents []map[string]any, parent ir.TableDef, inv inverseRef, alias string, args map[string]any, selSets []*ast.SelectionSet, fragments map[string]ast.Definition, varVals map[string]any, cols []string) error {
	if len(parents) == 0 {
		return nil
	}
	opt := listOptionsFromArgs(inv.child, args)
	vals := distinctParentValues(parents, inv.refCol)
	if len(vals) == 0 {
		for _, parentRow := range parents {
			parentRow[inverseStashKey(alias)] = []map[string]any{}
		}
		return nil
	}
	inPred := Predicate{Op: OpIn, Column: inv.fkCol, Value: vals}
	if opt.Predicate != nil {
		combined := *opt.Predicate
		opt.Predicate = &Predicate{Op: OpAnd, Sub: []Predicate{combined, inPred}}
	} else {
		cp := inPred
		opt.Predicate = &cp
	}
	if opt.Limit > 0 {
		opt.PartitionBy = inv.fkCol
		opt.PartitionLimit = opt.Limit
		opt.Limit = 0
		opt.Offset = 0
	}
	if err := b.hooks.RunBeforeList(ctx, inv.child, &opt); err != nil {
		for _, parentRow := range parents {
			parentRow[inverseErrKey(alias)] = err
			parentRow[inverseStashKey(alias)] = []map[string]any{}
		}
		return nil
	}
	fetched, err := b.ds.List(ctx, inv.child, cols, opt)
	if err != nil {
		for _, parentRow := range parents {
			parentRow[inverseErrKey(alias)] = err
			parentRow[inverseStashKey(alias)] = []map[string]any{}
		}
		return nil
	}
	// Group by FK value first so an AfterRead failure can fail only
	// its own parent's field.
	groups := map[string][]map[string]any{}
	parentErrs := map[string]error{}
	for _, row := range fetched {
		k := fmt.Sprint(row[inv.fkCol])
		if err := b.hooks.RunAfterRead(ctx, inv.child, row); err != nil {
			if errors.Is(err, errRowHidden) {
				continue
			}
			parentErrs[k] = err
		}
		groups[k] = append(groups[k], row)
	}
	for _, parentRow := range parents {
		k := fmt.Sprint(parentRow[inv.refCol])
		if err, bad := parentErrs[k]; bad {
			parentRow[inverseErrKey(alias)] = err
			parentRow[inverseStashKey(alias)] = []map[string]any{}
			continue
		}
		kids := groups[k]
		if kids == nil {
			kids = []map[string]any{}
		}
		// Drop children whose AfterRead failed when only some of a
		// parent's rows failed: the parent still fails (above), so
		// this only serves the no-failure path.
		parentRow[inverseStashKey(alias)] = kids
	}
	// Prefetch the child rows' own selected relations (forward and
	// inverse) so the statement count stays one per relation per level.
	var live []map[string]any
	for _, parentRow := range parents {
		if _, bad := parentRow[inverseErrKey(alias)]; bad {
			continue
		}
		if kids, ok := parentRow[inverseStashKey(alias)].([]map[string]any); ok {
			live = append(live, kids...)
		}
	}
	if len(live) == 0 {
		return nil
	}
	return b.prefetchChildLevel(ctx, live, inv.child, selSets, fragments, varVals)
}

// prefetchChildLevel prefetches the selected forward relations (one
// LookupByIDs each) and inverse batches (one List each) beneath an
// already-fetched child set, recursing to any depth the query selects.
func (b *schemaBuilder) prefetchChildLevel(ctx context.Context, rows []map[string]any, table ir.TableDef, selSets []*ast.SelectionSet, fragments map[string]ast.Definition, varVals map[string]any) error {
	hasNonNil := false
	for _, ss := range selSets {
		if ss != nil {
			hasNonNil = true
			break
		}
	}
	if len(rows) == 0 || !hasNonNil {
		return nil
	}
	var nodes []*ast.Field
	for _, ss := range selSets {
		nodes = append(nodes, immediateFieldNodes(ss, fragments)...)
	}
	// Forward relations: same pattern as prefetchRelations, driven by
	// this level's selection set instead of the top-level info.
	selected := map[string]bool{}
	for _, n := range nodes {
		if n.Name != nil {
			selected[n.Name.Value] = true
		}
	}
	for i := range table.Fields {
		f := &table.Fields[i]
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
		fetched, err := b.ds.LookupByIDs(ctx, target, projectionFor(b.s, target, childSelectionSets(selSets, fragments, relName), fragments), ids)
		if err != nil {
			return err
		}
		byID := make(map[string]map[string]any, len(fetched))
		for _, r := range fetched {
			byID[fmt.Sprint(r["id"])] = r
		}
		key := "__rel_" + relName
		for _, parentRow := range rows {
			if rel, ok := byID[fmt.Sprint(parentRow[f.Name])]; ok {
				parentRow[key] = rel
			} else {
				parentRow[key] = nil
			}
		}
	}
	// Inverse relations beneath this level.
	for _, node := range nodes {
		if node.Name == nil {
			continue
		}
		inv, ok := b.findInverse(table.Name, node.Name.Value)
		if !ok {
			continue
		}
		alias := node.Name.Value
		if node.Alias != nil && node.Alias.Value != "" {
			alias = node.Alias.Value
		}
		var thoseSets []*ast.SelectionSet
		for _, n := range nodes {
			if n == nil || n.Name == nil || n.Name.Value != node.Name.Value {
				continue
			}
			if responseKey(n) != responseKey(node) {
				continue
			}
			if _, ok := b.findInverse(table.Name, n.Name.Value); !ok {
				continue
			}
			if n.SelectionSet != nil {
				thoseSets = append(thoseSets, n.SelectionSet)
			}
		}
		args := b.coerceInverseArgs(inv, node.Arguments, varVals)
		cols := projectionFor(b.s, inv.child, thoseSets, fragments)
		if err := b.runInverseBatch(ctx, rows, table, inv, alias, args, thoseSets, fragments, varVals, cols); err != nil {
			return err
		}
	}
	return nil
}

// distinctParentValues collects the distinct non-nil referenced-column
// values across parent rows for the fk IN (...) predicate.
func distinctParentValues(rows []map[string]any, col string) []any {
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

// immediateFieldNodes returns the Field nodes directly selected in
// selSet, walking inline and named fragments the way collectSelections
// does. Nested selection sets are not traversed: each level collects
// only its own fields.
func immediateFieldNodes(selSet *ast.SelectionSet, fragments map[string]ast.Definition) []*ast.Field {
	var out []*ast.Field
	if selSet == nil {
		return out
	}
	for _, sel := range selSet.Selections {
		switch s := sel.(type) {
		case *ast.Field:
			out = append(out, s)
		case *ast.InlineFragment:
			if s.SelectionSet != nil {
				out = append(out, immediateFieldNodes(s.SelectionSet, fragments)...)
			}
		case *ast.FragmentSpread:
			if def, ok := fragments[s.Name.Value].(*ast.FragmentDefinition); ok && def.SelectionSet != nil {
				out = append(out, immediateFieldNodes(def.SelectionSet, fragments)...)
			}
		}
	}
	return out
}

// coerceInverseArgs converts an inverse alias node's argument ASTs into
// the Go args map listOptionsFromArgs consumes, resolving variables.
// Only filter, orderBy and limit are defined; unknown arguments are
// dropped the way graphql-go drops unmatched args.
func (b *schemaBuilder) coerceInverseArgs(inv inverseRef, argASTs []*ast.Argument, varVals map[string]any) map[string]any {
	out := map[string]any{}
	byName := map[string]*ast.Argument{}
	for _, a := range argASTs {
		if a != nil && a.Name != nil {
			byName[a.Name.Value] = a
		}
	}
	if a, ok := byName["filter"]; ok {
		if v := valueFromInputAST(a.Value, b.filterInputs[inv.child.Name], varVals); v != nil {
			out["filter"] = v
		}
	}
	if a, ok := byName["orderBy"]; ok {
		orderType := graphql.NewList(graphql.NewNonNull(b.orderClauseInput(inv.child)))
		if v := valueFromInputAST(a.Value, orderType, varVals); v != nil {
			out["orderBy"] = v
		}
	}
	if a, ok := byName["limit"]; ok {
		if v := valueFromInputAST(a.Value, graphql.Int, varVals); v != nil {
			out["limit"] = v
		}
	}
	return out
}

// valueFromInputAST coerces a value AST against an input type, resolving
// variables. It mirrors graphql-go's private valueFromAST using only the
// public type surface (NonNull, List, InputObject, Scalar, Enum).
func valueFromInputAST(v ast.Value, t graphql.Input, vars map[string]any) any {
	if v == nil {
		return nil
	}
	if vv, ok := v.(*ast.Variable); ok {
		if vv.Name == nil || vars == nil {
			return nil
		}
		return vars[vv.Name.Value]
	}
	switch tt := t.(type) {
	case *graphql.NonNull:
		return valueFromInputAST(v, tt.OfType, vars)
	case *graphql.List:
		if lv, ok := v.(*ast.ListValue); ok {
			out := make([]any, 0, len(lv.Values))
			for _, item := range lv.Values {
				out = append(out, valueFromInputAST(item, tt.OfType, vars))
			}
			return out
		}
		return []any{valueFromInputAST(v, tt.OfType, vars)}
	case *graphql.InputObject:
		ov, ok := v.(*ast.ObjectValue)
		if !ok {
			return nil
		}
		byName := map[string]*ast.ObjectField{}
		for _, f := range ov.Fields {
			if f != nil && f.Name != nil {
				byName[f.Name.Value] = f
			}
		}
		obj := map[string]any{}
		for name, field := range tt.Fields() {
			if of, ok := byName[name]; ok {
				if coerced := valueFromInputAST(of.Value, field.Type, vars); coerced != nil {
					obj[name] = coerced
				}
			} else if field.DefaultValue != nil {
				obj[name] = field.DefaultValue
			}
		}
		return obj
	case *graphql.Scalar:
		return tt.ParseLiteral(v)
	case *graphql.Enum:
		return tt.ParseLiteral(v)
	}
	return nil
}
