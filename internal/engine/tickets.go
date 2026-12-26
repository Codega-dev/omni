package engine

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
	"example.com/omni/ltree"
	"example.com/omni/workflow"
)

// This file is the ticket-kind runtime: the engine half of `ticket Foo
// { ... }` DSL blocks. A ticket kind is stored as two physical rows —
// one in the shared Tickets anchor (identity: kind, tree, title, state,
// people) and one in the kind's extension table (the typed columns) —
// joined 1:1 on a shared uuid. The engine presents them as ONE logical
// object:
//
//   - Reads go through a flattened TableDef whose SQL relation is the
//     anchor⋈extension view (created by gen/migration.GenerateTicketViewDDL,
//     applied by schemaops). Every anchor and extension column is an
//     "own" column of that def, so the generated filter/order/aggregate
//     machinery works across the whole logical object.
//   - Writes go through kind-specific resolvers that split the flattened
//     input by column ownership and write both physical rows in one
//     transaction (TxSource), or sequentially with a compensating
//     delete when the DataSource cannot provide one.
//
// Cross-cutting tables (links, comments, tags, attachments) keep
// FK-ing the anchor and therefore cover every kind uniformly.

// TicketKind bundles the table defs of one expanded ticket kind.
//
// **invariant:** Flat.Name == Ext.Name; Flat has Ticket == nil (its
// SQLName is the bare view name) while Ext keeps Ticket != nil (its
// SQLName is the `_data` extension table); Anchor is the schema's
// TicketAnchorTable def.
type TicketKind struct {
	Flat   ir.TableDef
	Ext    ir.TableDef
	Anchor ir.TableDef
	// Value is the anchor `kind` discriminator for rows of this kind —
	// the lower-cased DSL name, matching the kind's permission resource
	// and event naming.
	Value string
}

// ExpandTicketKinds rewrites s for the engine: every ticket-kind def is
// replaced by its flattened anchor∪extension def (same name, Ticket
// cleared, fields = anchor's then the extension's minus the shared id).
// The returned map carries the original defs for the mutation path,
// keyed by kind name. Schemas without ticket blocks come back unchanged
// with a nil map. Deterministic: expanding the same schema twice yields
// identical results, so independent callers may each expand the original.
//
// **invariant:** only Tables differs from s, and s.Tables is not touched.
func ExpandTicketKinds(s ir.Schema) (ir.Schema, map[string]TicketKind, error) {
	var kindNames []string
	for _, name := range s.TableNames() {
		if s.Tables[name].Ticket != nil {
			kindNames = append(kindNames, name)
		}
	}
	if len(kindNames) == 0 {
		return s, nil, nil
	}
	anchor, ok := s.Tables[ir.TicketAnchorTable]
	if !ok {
		// The parser enforces this; guard for hand-built IR.
		return ir.Schema{}, nil, fmt.Errorf("ticket kinds declared but table %q is missing", ir.TicketAnchorTable)
	}

	// A copy with its own table map: everything else the schema declares
	// (channels, renames, whatever comes next) is not this function's to drop.
	out := s
	out.Tables = make(map[string]ir.TableDef, len(s.Tables))
	for name, t := range s.Tables {
		out.Tables[name] = t
	}
	kinds := make(map[string]TicketKind, len(kindNames))
	for _, name := range kindNames {
		ext := s.Tables[name]
		flat := ir.TableDef{
			Name: name,
			// The engine-relevant directives (Scoped) come from the
			// anchor: a logical ticket is scoped by its anchor row.
			Directives: anchor.Directives,
		}
		flat.Fields = append(flat.Fields, anchor.Fields...)
		for _, f := range ext.Fields {
			if f.Name == "id" {
				continue // the anchor's id IS the extension's id
			}
			flat.Fields = append(flat.Fields, f)
		}
		flat.FieldsByName = make(map[string]*ir.FieldDef, len(flat.Fields))
		for i := range flat.Fields {
			flat.FieldsByName[flat.Fields[i].Name] = &flat.Fields[i]
		}
		out.Tables[name] = flat
		kinds[name] = TicketKind{Flat: flat, Ext: ext, Anchor: anchor, Value: strings.ToLower(name)}
	}
	return out, kinds, nil
}

// isTicketFlat structurally recognises an expanded ticket-kind def: a
// non-anchor table carrying the anchor's tree columns (a parent_id
// referencing the anchor plus an ltree path). Only the engine ever
// constructs defs of this shape — a DSL table can't, because the parser
// rejects FKs into ticket blocks and ExpandTicketKinds is the sole
// producer of anchor-parented path-bearing defs.
func isTicketFlat(t ir.TableDef) bool {
	if t.Name == ir.TicketAnchorTable {
		return false
	}
	f, ok := t.FieldsByName["parent_id"]
	return ok && f.References != nil && f.References.Table == ir.TicketAnchorTable && hasLtreePath(t)
}

// isEngineStampedTicketColumn reports whether f on a flattened ticket
// def is written by the engine, never by clients: `kind` (the
// discriminator, stamped from the mutation's own kind) — `path` is
// handled by isAutoManagedLtreePath.
func isEngineStampedTicketColumn(t ir.TableDef, f ir.FieldDef) bool {
	return isTicketFlat(t) && f.Name == "kind"
}

// registerTicketStateDefault stamps state_id on ticket creates that omit
// it, resolving the owner's entry state (see lookupEntryStateID).
// This is the server-side half of the workflow invariant (every ticket type
// has a workflow with exactly one default; a stateless ticket is never a
// valid row): it covers every engine write path, including raw GraphQL
// clients that bypass the typed store clients.
//
//   - The anchor path covers bare tickets (kind "ticket", the Tickets table
//     itself): the workflow owner is ticket_kind = the row's kind.
//   - Each flattened kind def covers its typed mutations: the owner is
//     ticket_kind = the kind discriminator, except when the input carries
//     a template_id — then the owner is that template (runtime-templated
//     tickets key their workflow on the template, not the kind).
//
// A missing workflow is an error, never a silent stateless row. Schemas
// without a WorkflowStates table skip enforcement (they model no workflow
// at all — e.g. engine-mechanics tests with a minimal Tickets anchor).
func registerTicketStateDefault(s ir.Schema, ds DataSource, h *Hooks, flatKinds map[string]string) {
	// Colocated: the AccessRequests guards register here (rather than in
	// builtin_hooks.go) so the kind's shape validation and deny-warning
	// comment ride the same ticket-hook installation as state defaulting.
	registerAccessRequestsGuards(s, ds, h)
	ws, ok := s.Tables["WorkflowStates"]
	if !ok {
		return
	}
	stamp := func(ctx context.Context, owner string, pred Predicate, input map[string]any) error {
		if v, present := input["state_id"]; present && fmt.Sprint(v) != "" && v != nil {
			return nil // caller named a state explicitly — respect it
		}
		id, err := lookupEntryStateID(ctx, ds, s, ws, owner, pred)
		if err != nil {
			return err
		}
		input["state_id"] = id
		return nil
	}
	h.BeforeCreate(ir.TicketAnchorTable, func(ctx context.Context, _ ir.TableDef, input map[string]any) error {
		kind, _ := input["kind"].(string)
		if kind == "" {
			kind = "ticket" // the anchor column default; the input map doesn't carry it
		}
		return stamp(ctx, "kind "+kind, Predicate{Op: OpEq, Column: "ticket_kind", Value: kind}, input)
	})
	h.BeforeUpdate(ir.TicketAnchorTable, func(_ context.Context, _ ir.TableDef, _ any, input map[string]any) error {
		return rejectStateClear(ir.TicketAnchorTable, input)
	})
	for table, kind := range flatKinds {
		table, kind := table, kind
		h.BeforeCreate(table, func(ctx context.Context, _ ir.TableDef, input map[string]any) error {
			if templateID, _ := input["template_id"].(string); templateID != "" {
				return stamp(ctx, "template", Predicate{Op: OpEq, Column: "template_id", Value: templateID}, input)
			}
			return stamp(ctx, "kind "+kind, Predicate{Op: OpEq, Column: "ticket_kind", Value: kind}, input)
		})
		h.BeforeUpdate(table, func(_ context.Context, _ ir.TableDef, _ any, input map[string]any) error {
			return rejectStateClear(table, input)
		})
	}
}

// lookupEntryStateID returns the id of a workflow owner's entry state —
// the default stamped at creation when the caller names no other state.
// Zero means the workflow was never converged; more than one means two
// vocabularies seeded the same owner and the default is ambiguous — both
// are errors, because either would otherwise file a stateless or
// misrouted ticket.
//
// The entry is declared, not derived from a lifecycle tag:
//
//   - Template owners resolve through the template's own pointer:
//     TicketTemplates.initial_state_id, maintained by the vocabulary's
//     converge. A template with no pointer falls back to the structural
//     rule below, so legacy rows converge without a flag day.
//   - Typed-kind owners (ticket_kind) resolve through the kind's marked
//     default: the WorkflowStates row carrying is_initial, converged by
//     the plugin that owns the kind. A kind with no marked state falls
//     back to the structural rule below, so omni's own seeded workflows
//     (ticket, accessrequests) and kinds converged before the mark
//     existed keep working unchanged.
//   - The structural rule elects the one state no transition leads
//     into. A re-entrant kind with no marked state cannot use the stamp
//     and must name the state at creation; the error says how to mark
//     the default instead.
func lookupEntryStateID(ctx context.Context, ds DataSource, s ir.Schema, ws ir.TableDef, owner string, pred Predicate) (string, error) {
	if pred.Column == "template_id" {
		if id, ok := lookupTemplateEntryStateID(ctx, ds, s, pred.Value); ok {
			return id, nil
		}
	} else if pred.Column == "ticket_kind" {
		if id, ok, err := lookupKindEntryStateID(ctx, ds, ws, owner, pred); err != nil || ok {
			return id, err
		}
	}
	return lookupStructuralEntryStateID(ctx, ds, s, ws, owner, pred)
}

// lookupKindEntryStateID returns the id of the state a typed kind's
// workflow marks as its default (WorkflowStates.is_initial), converged
// by the plugin that owns the kind. ok is false when the table has no
// is_initial column (schemas in tests and older databases), when no row
// of the kind is marked, or when the column is absent from the row —
// the caller falls back to the structural rule. More than one marked
// row of the kind is an error: the mark must be unique, and guessing
// between two would file tickets inconsistently.
func lookupKindEntryStateID(ctx context.Context, ds DataSource, ws ir.TableDef, owner string, pred Predicate) (string, bool, error) {
	if !hasIsInitialColumn(ws) {
		return "", false, nil
	}
	rows, err := ds.List(ctx, ws, []string{"id", "name", "is_initial"}, ListOptions{Predicate: &pred})
	if err != nil {
		return "", false, err
	}
	var names []string
	byName := map[string]string{}
	for _, r := range rows {
		if !isInitialTrue(r["is_initial"]) {
			continue
		}
		name, _ := r["name"].(string)
		names = append(names, name)
		byName[name] = fmt.Sprint(r["id"])
	}
	switch len(names) {
	case 0:
		return "", false, nil
	case 1:
		return byName[names[0]], true, nil
	default:
		sort.Strings(names)
		return "", false, fmt.Errorf("%s has %d default states %q — exactly one is allowed", owner, len(names), names)
	}
}

// hasIsInitialColumn reports whether the WorkflowStates table carries
// the is_initial mark. Schemas in tests and older databases may not —
// every reader of the mark skips when it is absent.
func hasIsInitialColumn(ws ir.TableDef) bool {
	if ws.FieldsByName != nil {
		_, ok := ws.FieldsByName["is_initial"]
		return ok
	}
	for i := range ws.Fields {
		if ws.Fields[i].Name == "is_initial" {
			return true
		}
	}
	return false
}

// isInitialTrue reads a WorkflowStates.is_initial cell the way the
// sources render it: pgx bools, stub bools, or the text forms a
// GraphQL layer may carry. Absent (NULL) is false.
func isInitialTrue(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "true", "t", "1", "yes", "y":
			return true
		}
	}
	return false
}

// lookupTemplateEntryStateID follows a template's declared entry
// pointer. ok is false when the template row is missing or names no
// entry — the caller falls back to the structural rule.
func lookupTemplateEntryStateID(ctx context.Context, ds DataSource, s ir.Schema, templateID any) (id string, ok bool) {
	tmpl, found := s.Tables["TicketTemplates"]
	if !found {
		return "", false
	}
	row, err := ds.GetByID(ctx, tmpl, []string{"initial_state_id"}, templateID)
	if err != nil || row == nil {
		return "", false
	}
	if v := row["initial_state_id"]; v != nil {
		id = fmt.Sprint(v)
	}
	if id == "" {
		return "", false
	}
	return id, true
}

// lookupStructuralEntryStateID returns the one state of a workflow owner
// that no transition leads into. Only edges inside the owner's own state
// set count: a foreign edge pointing in must not disqualify the entry.
func lookupStructuralEntryStateID(ctx context.Context, ds DataSource, s ir.Schema, ws ir.TableDef, owner string, pred Predicate) (string, error) {
	rows, err := ds.List(ctx, ws, []string{"id", "name"}, ListOptions{Predicate: &pred})
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "", fmt.Errorf("no workflow converged for %s — converge its states before filing tickets", owner)
	}
	if len(rows) == 1 {
		return fmt.Sprint(rows[0]["id"]), nil
	}
	tr, ok := s.Tables["WorkflowTransitions"]
	if !ok {
		return "", fmt.Errorf("%s has %d states and no WorkflowTransitions table to elect an entry — converge its transitions before filing tickets", owner, len(rows))
	}
	edges, err := ds.List(ctx, tr, []string{"from_state_id", "to_state_id"}, ListOptions{})
	if err != nil {
		return "", err
	}
	ids := map[string]bool{}
	for _, r := range rows {
		ids[fmt.Sprint(r["id"])] = true
	}
	targeted := map[string]bool{}
	for _, e := range edges {
		from, to := fmt.Sprint(e["from_state_id"]), fmt.Sprint(e["to_state_id"])
		if ids[from] && ids[to] {
			targeted[to] = true
		}
	}
	var names []string
	byName := map[string]string{}
	for _, r := range rows {
		if targeted[fmt.Sprint(r["id"])] {
			continue
		}
		name, _ := r["name"].(string)
		names = append(names, name)
		byName[name] = fmt.Sprint(r["id"])
	}
	switch len(names) {
	case 1:
		return byName[names[0]], nil
	case 0:
		return "", fmt.Errorf("%s has no entry state — every state has an incoming transition; mark the kind's default state (is_initial) or name the state explicitly at creation", owner)
	default:
		sort.Strings(names)
		return "", fmt.Errorf("%s has %d entry states %q — exactly one is allowed", owner, len(names), names)
	}
}

// rejectStateClear forbids nulling a ticket's workflow state post-create.
// Updates patch only the columns they name, so an absent state_id is fine;
// a present-but-empty one is a caller trying to make a ticket stateless.
func rejectStateClear(table string, input map[string]any) error {
	if v, present := input["state_id"]; present && (v == nil || fmt.Sprint(v) == "") {
		return fmt.Errorf("%s: clearing state_id is not allowed — a ticket is always in exactly one state", table)
	}
	return nil
}

// registerTicketLtreeAutoCompute is the ticket-kind variant of
// registerLtreeAutoCompute: same id+path computation, but the parent
// row is looked up in the ANCHOR table, because a ticket's parent may
// be any kind (a requirement nests under a component). Any kind may
// parent any kind — there is no allowed-children table. One
// containment parent (parent_id + ltree path); a second parent is a
// TicketLinks row of kind part_of. Creating or moving under a parent
// the caller cannot read is rejected as not-found.
func registerTicketLtreeAutoCompute(t ir.TableDef, anchor ir.TableDef, ds DataSource, h *Hooks, groups GroupResolver) {
	tableName := t.Name
	h.BeforeCreate(tableName, func(ctx context.Context, _ ir.TableDef, input map[string]any) error {
		newID, ok := input["id"].(string)
		if !ok || newID == "" {
			newID = uuid.NewString()
			input["id"] = newID
		}
		parentID, _ := input["parent_id"].(string)
		var parentPath string
		if parentID != "" {
			pp, err := resolveParent(ctx, ds, anchor, parentID, groups)
			if err != nil {
				return fmt.Errorf("ticket ltree auto-compute: %w", err)
			}
			parentPath = pp
		}
		path, err := ltree.Child(parentPath, newID)
		if err != nil {
			return fmt.Errorf("ticket ltree auto-compute: %w", err)
		}
		if path == "" {
			return fmt.Errorf("ticket ltree auto-compute: computed empty path for %s (parent=%q, id=%s)", tableName, parentID, newID)
		}
		input["path"] = path
		return nil
	})
	h.BeforeUpdate(tableName, func(ctx context.Context, _ ir.TableDef, id any, input map[string]any) error {
		return planReparent(ctx, ds, anchor, anchor, id, input, groups)
	})
}

// registerTicketAnchorGuard rejects direct anchor writes that claim a
// typed kind's discriminator: rows of a typed kind exist only through
// create<Kind>, which also writes the extension row the kind's view
// joins on. Without the guard a direct createTickets(kind:
// "requirements") would mint an anchor row invisible to the kind's view.
func registerTicketAnchorGuard(kindValues map[string]bool, h *Hooks) {
	check := func(input map[string]any) error {
		if v, ok := input["kind"].(string); ok && kindValues[v] {
			return fmt.Errorf("%s: kind %q rows are managed through their typed mutations — use create/update on that kind", ir.TicketAnchorTable, v)
		}
		return nil
	}
	h.BeforeCreate(ir.TicketAnchorTable, func(_ context.Context, _ ir.TableDef, input map[string]any) error {
		return check(input)
	})
	h.BeforeUpdate(ir.TicketAnchorTable, func(_ context.Context, _ ir.TableDef, _ any, input map[string]any) error {
		return check(input)
	})
}

// registerTicketKindFanout publishes kind-channel events for direct anchor
// writes (state–function binding Q6: fan-out). Typed mutations
// (create/update/delete<Kind>) publish their kind event themselves (create
// and update the anchor's too) and never run the anchor's AfterUpdate chain,
// so this hook fires only on the generic anchor path (updateTickets). The anchor's own tickets.updated event is the
// generic resolver's (publishTableEvent); this hook adds only the kind
// event, so kind subscribers see anchor-written state entries that bound
// handlers must observe. Subscribers dedup via the usual refetch-and-compare.
func registerTicketKindFanout(flats map[string]ir.TableDef, anchor ir.TableDef, ds DataSource, h *Hooks) {
	h.AfterUpdate(anchor.Name, func(ctx context.Context, _ ir.TableDef, row map[string]any) error {
		kind, _ := row["kind"].(string)
		if kind == "" {
			return nil
		}
		for _, f := range flats {
			if strings.EqualFold(f.Name, kind) {
				maybePublishEvent(ctx, ds, f, "updated", row)
				break
			}
		}
		return nil
	})
}

// splitTicketValues partitions a flattened input map by column
// ownership. The shared id lands in both maps (it is the anchor's pk
// and the extension's pk=fk).
func splitTicketValues(k TicketKind, values map[string]any) (anchorVals, extVals map[string]any) {
	anchorVals = map[string]any{}
	extVals = map[string]any{}
	for col, v := range values {
		if col == "id" {
			anchorVals[col] = v
			extVals[col] = v
			continue
		}
		if _, ok := k.Anchor.FieldsByName[col]; ok {
			anchorVals[col] = v
			continue
		}
		if _, ok := k.Ext.FieldsByName[col]; ok {
			extVals[col] = v
		}
	}
	return anchorVals, extVals
}

// withTicketTx runs fn atomically when the DataSource supports
// transactions, and directly otherwise (the caller then owns
// compensation). Production always has TxSource (PgxSource); the
// fallback exists for test stubs.
func (b *schemaBuilder) withTicketTx(ctx context.Context, fn func(DataSource) error) error {
	if tx, ok := b.ds.(TxSource); ok {
		return tx.WithTx(ctx, fn)
	}
	return fn(b.ds)
}

// createTicketField builds create<Kind>: one flattened input, two
// physical inserts, one merged return row read back through the view
// inside the same transaction.
func (b *schemaBuilder) createTicketField(k TicketKind, obj *graphql.Object, input *graphql.InputObject) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(obj),
		Args: graphql.FieldConfigArgument{
			"input": &graphql.ArgumentConfig{Type: graphql.NewNonNull(input)},
		},
		Resolve: func(p graphql.ResolveParams) (any, error) {
			if err := b.checkInverseDepth(p, k.Flat, 0); err != nil {
				return nil, err
			}
			raw, _ := p.Args["input"].(map[string]any)
			values := mapFromGraphQLInput(k.Flat, raw)
			// One hook chain — the flattened def's: permission on the
			// kind's own resource, validators over the merged fields,
			// ticket ltree auto-compute (id + path via the anchor),
			// scoped group_id enforcement. The anchor's chain is NOT
			// run; it would gate on the anchor's resource a second time.
			if err := b.hooks.RunBeforeCreate(p.Context, k.Flat, values); err != nil {
				return nil, err
			}
			values["kind"] = k.Value
			if hit, ok := b.checkIdempotencyKey(p.Context, "create"+k.Flat.Name); ok {
				return hit, nil
			}
			anchorVals, extVals := splitTicketValues(k, values)
			var row map[string]any
			insertBoth := func(ds DataSource) error {
				if _, err := ds.Insert(p.Context, k.Anchor, anchorVals, []string{"id"}); err != nil {
					return err
				}
				if _, err := ds.Insert(p.Context, k.Ext, extVals, []string{"id"}); err != nil {
					return err
				}
				var err error
				row, err = ds.GetByID(p.Context, k.Flat, AllColumns(k.Flat), values["id"])
				return err
			}
			if tx, ok := b.ds.(TxSource); ok {
				if err := tx.WithTx(p.Context, insertBoth); err != nil {
					return nil, err
				}
			} else {
				// No transaction available: compensate a half-created
				// ticket by removing the orphan anchor row.
				if _, err := b.ds.Insert(p.Context, k.Anchor, anchorVals, []string{"id"}); err != nil {
					return nil, err
				}
				if _, err := b.ds.Insert(p.Context, k.Ext, extVals, []string{"id"}); err != nil {
					_ = b.ds.Delete(p.Context, k.Anchor, values["id"])
					return nil, err
				}
				var err error
				row, err = b.ds.GetByID(p.Context, k.Flat, AllColumns(k.Flat), values["id"])
				if err != nil {
					return nil, err
				}
			}
			if row == nil {
				return nil, fmt.Errorf("create %s: created ticket %v not visible through its view", k.Flat.Name, values["id"])
			}
			if err := b.hooks.RunAfterCreate(p.Context, k.Flat, row); err != nil {
				return nil, err
			}
			// A typed write fires the kind's event and the anchor's, so
			// a ticketsEvents subscriber (the bound-state runner) sees a
			// ticket created through its typed mutation.
			maybePublishEvent(p.Context, b.ds, k.Flat, "inserted", row)
			maybePublishEvent(p.Context, b.ds, k.Anchor, "inserted", row)
			b.recordIdempotencyKey(p.Context, "create"+k.Flat.Name, row)
			return row, nil
		},
	}
}

// updateTicketField builds update<Kind>: the flattened patch is split
// by ownership; each half updates its physical table (skipped when that
// half is empty), and the merged row is read back through the view.
func (b *schemaBuilder) updateTicketField(k TicketKind, obj *graphql.Object, input *graphql.InputObject) *graphql.Field {
	return &graphql.Field{
		Type: obj,
		Args: graphql.FieldConfigArgument{
			"id":           &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.ID)},
			"input":        &graphql.ArgumentConfig{Type: graphql.NewNonNull(input)},
			"ifUnassigned": &graphql.ArgumentConfig{Type: graphql.Boolean},
		},
		Resolve: func(p graphql.ResolveParams) (any, error) {
			if err := b.checkInverseDepth(p, k.Flat, 0); err != nil {
				return nil, err
			}
			id := p.Args["id"]
			raw, _ := p.Args["input"].(map[string]any)
			values := mapFromGraphQLInput(k.Flat, raw)
			ifUnassigned, _ := p.Args["ifUnassigned"].(bool)
			if ifUnassigned {
				if err := requireTicketTakeAssignee(values); err != nil {
					return nil, err
				}
			}
			hidden, herr := b.hiddenWriteUpdate(p.Context, k.Anchor, k.Flat, id, values)
			if herr != nil {
				return nil, herr
			}
			if hidden {
				// Untyped nil, like the row == nil answer below for a
				// missing id: the same clean null, not a typed nil map.
				return nil, nil
			}
			if err := b.hooks.RunBeforeUpdate(p.Context, k.Flat, id, values); err != nil {
				return nil, err
			}
			if hit, ok := b.checkIdempotencyKey(p.Context, "update"+k.Flat.Name); ok {
				return hit, nil
			}
			move, _ := popSubtreeMove(values)
			// A checked ticket-move state rides the same handoff: the
			// anchor half pops it and carries AND state_id = <checked>.
			// The anchor half runs inside withTicketTx, so the
			// extension half rolls back with it on a lost race.
			checked, hasChecked := popTicketCheckedState(values)
			edge, hasEdge := popTicketTransition(values)
			anchorVals, extVals := splitTicketValues(k, values)
			delete(anchorVals, "id")
			delete(extVals, "id")
			var row map[string]any
			err := b.withTicketTx(p.Context, func(ds DataSource) error {
				if move.Table.Name != "" {
					mover, ok := ds.(SubtreeMover)
					if !ok {
						return fmt.Errorf("%s: changing parent_id post-create is not supported (reparenting requires descendant path rewrite)", k.Flat.Name)
					}
					if _, err := mover.MoveSubtree(p.Context, move.Table, move.OldPath, move.NewParentPath, move.Strip); err != nil {
						return err
					}
					// The subtree rewrite already moved this row's path;
					// drop it from the row UPDATE so the two don't race.
					delete(anchorVals, "path")
				}
				if touch := map[string]any{"id": id}; len(anchorVals) == 0 && len(extVals) > 0 && bumpsUpdatedAt(k.Anchor, touch) {
					// Only the kind's own columns change. The ticket's
					// updated_at lives on the anchor, so the anchor is
					// written too: its id onto itself, for the bump.
					anchorVals = touch
				}
				if len(anchorVals) > 0 {
					r, err := updateTicketAnchorRowIfUnassigned(p.Context, b.s, ds, k.Anchor, id, anchorVals, []string{"id"}, checked, edge, hasChecked, ifUnassigned)
					if err != nil {
						return err
					}
					if r == nil {
						return nil // not found; row stays nil
					}
				}
				if len(extVals) > 0 {
					if _, err := ds.Update(p.Context, k.Ext, id, extVals, []string{"id"}); err != nil {
						return err
					}
				}
				var err error
				row, err = ds.GetByID(p.Context, k.Flat, AllColumns(k.Flat), id)
				return err
			})
			if err != nil || row == nil {
				return nil, err
			}
			if hasEdge {
				recordTicketMoveAllowed(p.Context, b.s, b.ds, id, ticketGroupID(row), checked, canonicalTicketValue(row["state_id"]), edge)
			}
			if err := b.hooks.RunAfterUpdate(p.Context, k.Flat, row); err != nil {
				return nil, err
			}
			// Kind event and anchor event, as on create: a state move
			// made through update<Kind> reaches ticketsEvents subscribers.
			maybePublishEvent(p.Context, b.ds, k.Flat, "updated", row)
			maybePublishEvent(p.Context, b.ds, k.Anchor, "updated", row)
			b.recordIdempotencyKey(p.Context, "update"+k.Flat.Name, row)
			return row, nil
		},
	}
}

// deleteTicketField builds delete<Kind>: one anchor delete — the
// extension row cascades with it (pk=fk ON DELETE CASCADE), so no
// transaction is needed.
func (b *schemaBuilder) deleteTicketField(k TicketKind) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(graphql.Boolean),
		Args: graphql.FieldConfigArgument{
			"id": &graphql.ArgumentConfig{Type: graphql.NewNonNull(graphql.ID)},
		},
		Resolve: func(p graphql.ResolveParams) (any, error) {
			id := p.Args["id"]
			hidden, herr := b.hiddenWriteDelete(p.Context, k.Anchor, k.Flat, id)
			if herr != nil {
				return false, herr
			}
			if hidden {
				// Like a missing id: the delete is a no-op and the
				// resolver answers true, writing nothing.
				return true, nil
			}
			if err := b.hooks.RunBeforeDelete(p.Context, k.Flat, id); err != nil {
				return false, err
			}
			if err := b.ds.Delete(p.Context, k.Anchor, id); err != nil {
				return false, err
			}
			if err := b.hooks.RunAfterDelete(p.Context, k.Flat, id); err != nil {
				return false, err
			}
			maybePublishEvent(p.Context, b.ds, k.Flat, "deleted", map[string]any{"id": id})
			return true, nil
		},
	}
}

// --- AccessRequests workflow (Plan 63) ----------------------------------

// AccessRequests workflow states, converged by the server for this kind:
// requested (entry) → approved | denied.
const (
	AccessRequestsKind      = "accessrequests"
	AccessRequestsRequested = "requested"
	AccessRequestsApproved  = "approved"
	AccessRequestsDenied    = "denied"
)

// AccessRequestsStates is the converged workflow for kind accessrequests:
// exactly one entry (requested) and two terminal states.
func AccessRequestsStates() []map[string]any {
	return []map[string]any{
		{"name": AccessRequestsRequested, "category": "open", "state_type": "todo", "turn": "human"},
		{"name": AccessRequestsApproved, "category": "done", "state_type": "done", "turn": "human"},
		{"name": AccessRequestsDenied, "category": "dropped", "state_type": "dropped", "turn": "human"},
	}
}

// AccessRequestsTransitions is the converged edge set: requested →
// approved and requested → denied. Approved and denied are terminal.
func AccessRequestsTransitions() [][2]string {
	return [][2]string{
		{AccessRequestsRequested, AccessRequestsApproved},
		{AccessRequestsRequested, AccessRequestsDenied},
	}
}

// ValidateAccessRequestCreate rejects anything but exactly one of
// group_role_id and grants. Both set or neither set is a caller bug.
func ValidateAccessRequestCreate(values map[string]any) error {
	role, hasRole := values["group_role_id"]
	grants, hasGrants := values["grants"]
	hasRole = hasRole && role != nil && fmt.Sprint(role) != ""
	hasGrants = hasGrants && grants != nil && fmt.Sprint(grants) != "" && fmt.Sprint(grants) != "null"
	if hasRole == hasGrants {
		return fmt.Errorf("accessrequests: exactly one of group_role_id and grants must be set")
	}
	if origin, ok := values["origin"]; ok && origin != nil && fmt.Sprint(origin) != "" {
		switch fmt.Sprint(origin) {
		case "human", "plugin":
		default:
			return fmt.Errorf("accessrequests: origin must be human or plugin")
		}
	}
	return nil
}

// AccessRequestShape classifies a request row for transition validation:
// "role" when group_role_id is set, "grants" when grants is set.
func AccessRequestShape(row map[string]any) string {
	if v, ok := row["group_role_id"]; ok && v != nil && fmt.Sprint(v) != "" {
		return "role"
	}
	return "grants"
}

// ValidateAccessRequestTransition validates the approval mode against the
// request shape. Modes: membership (role requests only), extend_role
// (grants requests onto an existing role), new_role (grants requests as
// an exception role). A plugin request (origin = plugin) is always a
// grants request whose only mode is extend_role onto its plugin:<name>
// role — it cannot be approved as a new role or a membership.
func ValidateAccessRequestTransition(row map[string]any, mode, roleID string) error {
	shape := AccessRequestShape(row)
	origin, _ := row["origin"].(string)
	if origin == "" && row["origin"] != nil {
		origin = fmt.Sprint(row["origin"])
	}
	isPlugin := origin == "plugin"
	switch mode {
	case "membership":
		if shape != "role" {
			return fmt.Errorf("accessrequests: mode membership is only valid for a role request")
		}
		if isPlugin {
			return fmt.Errorf("accessrequests: a plugin request cannot be approved as a membership")
		}
	case "extend_role":
		if shape != "grants" {
			return fmt.Errorf("accessrequests: mode extend_role is only valid for a grants request")
		}
		if roleID == "" {
			return fmt.Errorf("accessrequests: mode extend_role requires role_id")
		}
	case "new_role":
		if shape != "grants" {
			return fmt.Errorf("accessrequests: mode new_role is only valid for a grants request")
		}
		if isPlugin {
			return fmt.Errorf("accessrequests: a plugin request cannot be approved as a new role")
		}
	default:
		return fmt.Errorf("accessrequests: unknown mode %q — want membership, extend_role, or new_role", mode)
	}
	return nil
}

// workflowStateDef is one state a workflow definition seeds: its name
// plus the reporting, lifecycle and turn classifications. Description
// is seeded only when the WorkflowStates table carries that column.
// initial marks the state a typed kind's creates start in; the mark is
// seeded only when the table carries is_initial, and only on insert.
type workflowStateDef struct {
	name, category, stateType, turn, description string
	initial                                      bool
}

// workflowTransitionDef is one named edge a workflow definition seeds:
// from and to name states in the same definition, name is the verb
// shown on the button, and roles narrows who may cross it.
type workflowTransitionDef struct {
	from, to, name string
	roles          []string
}

// workflowDefinition is one ticket-kind workflow the server seeds at
// boot: the kind discriminator plus the states and named edges that
// kind moves through.
type workflowDefinition struct {
	kind        string
	states      []workflowStateDef
	transitions []workflowTransitionDef
}

// convergeWorkflowDefinition ensures one definition's states and edges
// exist, idempotently. It runs at boot (and in tests) through the
// DataSource so schemas without a WorkflowStates table skip it.
// States match on (ticket_kind, name); transitions match on
// (from, to, name) so a named edge is never mistaken for an unnamed
// one. It never updates and never deletes.
func convergeWorkflowDefinition(ctx context.Context, s ir.Schema, ds DataSource, def workflowDefinition) error {
	ws, ok := s.Tables["WorkflowStates"]
	if !ok {
		return nil
	}
	tr, hasTr := s.Tables["WorkflowTransitions"]
	hasDesc := false
	if ws.FieldsByName != nil {
		_, hasDesc = ws.FieldsByName["description"]
	} else {
		for i := range ws.Fields {
			if ws.Fields[i].Name == "description" {
				hasDesc = true
				break
			}
		}
	}
	hasInitial := hasIsInitialColumn(ws)
	byName := map[string]string{}
	existing, err := ds.List(ctx, ws, []string{"id", "name"}, ListOptions{Predicate: &Predicate{Op: OpEq, Column: "ticket_kind", Value: def.kind}})
	if err != nil {
		return err
	}
	for _, r := range existing {
		if n, _ := r["name"].(string); n != "" {
			byName[n] = fmt.Sprint(r["id"])
		}
	}
	for _, want := range def.states {
		if byName[want.name] != "" {
			continue
		}
		vals := map[string]any{
			"id":          uuid.NewString(),
			"ticket_kind": def.kind,
			"name":        want.name,
			"category":    want.category,
			"state_type":  want.stateType,
			"turn":        want.turn,
		}
		if hasDesc && want.description != "" {
			vals["description"] = want.description
		}
		if hasInitial && want.initial {
			vals["is_initial"] = true
		}
		row, err := ds.Insert(ctx, ws, vals, []string{"id"})
		if err != nil {
			return fmt.Errorf("converge %s state %q: %w", def.kind, want.name, err)
		}
		byName[want.name] = fmt.Sprint(row["id"])
	}
	if !hasTr {
		return nil
	}
	existingEdges, err := ds.List(ctx, tr, []string{"from_state_id", "to_state_id", "name"}, ListOptions{})
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, e := range existingEdges {
		seen[fmt.Sprint(e["from_state_id"])+"->"+fmt.Sprint(e["to_state_id"])+"|"+fmt.Sprint(e["name"])] = true
	}
	for _, e := range def.transitions {
		from, to := byName[e.from], byName[e.to]
		if from == "" || to == "" {
			continue
		}
		key := from + "->" + to + "|" + e.name
		if seen[key] {
			continue
		}
		if _, err := ds.Insert(ctx, tr, map[string]any{
			"id": uuid.NewString(), "from_state_id": from, "to_state_id": to,
			"name":  e.name,
			"roles": e.roles,
		}, []string{"id"}); err != nil {
			return fmt.Errorf("converge %s transition %s->%s %q: %w", def.kind, e.from, e.to, e.name, err)
		}
		seen[key] = true
	}
	return nil
}

// accessRequestsDefinition is the converged workflow for kind
// accessrequests: exactly one entry (requested) and two terminal
// states. Names and roles match what the server has always seeded.
func accessRequestsDefinition() workflowDefinition {
	return workflowDefinition{
		kind: AccessRequestsKind,
		states: []workflowStateDef{
			{name: AccessRequestsRequested, category: "open", stateType: "todo", turn: "human"},
			{name: AccessRequestsApproved, category: "done", stateType: "done", turn: "human"},
			{name: AccessRequestsDenied, category: "dropped", stateType: "dropped", turn: "human"},
		},
		transitions: []workflowTransitionDef{
			{from: AccessRequestsRequested, to: AccessRequestsApproved, name: AccessRequestsRequested + " to " + AccessRequestsApproved, roles: []string{workflow.RoleKindHuman}},
			{from: AccessRequestsRequested, to: AccessRequestsDenied, name: AccessRequestsRequested + " to " + AccessRequestsDenied, roles: []string{workflow.RoleKindHuman}},
		},
	}
}

// ConvergeAccessRequestsWorkflow ensures the three states and two edges
// for kind accessrequests exist, idempotently. It runs at boot (and in
// tests) through the DataSource so schemas without a WorkflowStates
// table skip it. States match on (ticket_kind, name); transitions match
// on (from, to, name) pairs.
func ConvergeAccessRequestsWorkflow(ctx context.Context, s ir.Schema, ds DataSource) error {
	return convergeWorkflowDefinition(ctx, s, ds, accessRequestsDefinition())
}

// --- Conversations workflow (Plan 1024.1) -------------------------------

// Conversations workflow states, converged by the server for this kind:
// a chat sits idle, the model starts and ends turns (idle → running →
// idle), a person archives the session (idle → archived), frees a chat
// stuck in running (Reset: running → idle) and brings back an archived
// one (Reopen: archived → idle). Every state is a human turn: the model
// only ever moves the ticket.
const (
	ConversationsKind     = "conversations"
	ConversationsIdle     = "idle"
	ConversationsRunning  = "running"
	ConversationsArchived = "archived"
)

// ConversationsStates is the converged workflow for kind conversations,
// in order: idle, running, archived. idle is the entry state — it
// carries is_initial so a create that names no state starts there.
func ConversationsStates() []string {
	return []string{ConversationsIdle, ConversationsRunning, ConversationsArchived}
}

// conversationsDefinition is the converged workflow for kind
// conversations. Every state has an incoming edge (running → idle is
// re-entrant), so the structural rule alone could never elect an entry;
// idle carries the is_initial mark instead. The turn edges belong to the
// plugin that streams the reply; Archive, Reset and Reopen belong to the
// person: Archive files the session away, Reset frees a chat stuck in
// running, Reopen brings back an archived one.
func conversationsDefinition() workflowDefinition {
	return workflowDefinition{
		kind: ConversationsKind,
		states: []workflowStateDef{
			{name: ConversationsIdle, category: "open", stateType: "todo", turn: "human", initial: true},
			{name: ConversationsRunning, category: "open", stateType: "in_progress", turn: "human"},
			{name: ConversationsArchived, category: "done", stateType: "done", turn: "human"},
		},
		transitions: []workflowTransitionDef{
			{from: ConversationsIdle, to: ConversationsRunning, name: "Start turn", roles: []string{workflow.RoleKindPlugin}},
			{from: ConversationsRunning, to: ConversationsIdle, name: "End turn", roles: []string{workflow.RoleKindPlugin}},
			{from: ConversationsIdle, to: ConversationsArchived, name: "Archive", roles: []string{workflow.RoleKindHuman}},
			{from: ConversationsRunning, to: ConversationsIdle, name: "Reset", roles: []string{workflow.RoleKindHuman}},
			{from: ConversationsArchived, to: ConversationsIdle, name: "Reopen", roles: []string{workflow.RoleKindHuman}},
		},
	}
}

// ConvergeConversationsWorkflow ensures the three states and five edges
// for kind conversations exist, idempotently, with idle marked is_initial
// when the WorkflowStates table carries the column. It runs at boot (and
// in tests) through the DataSource so schemas without a WorkflowStates
// table skip it. States match on (ticket_kind, name); transitions match
// on (from, to, name) pairs. It never updates and never deletes.
func ConvergeConversationsWorkflow(ctx context.Context, s ir.Schema, ds DataSource) error {
	return convergeWorkflowDefinition(ctx, s, ds, conversationsDefinition())
}

// ticketWorkflowDefinition is the converged workflow for the plain
// ticket kind: the todo → in_progress → done mini-lifecycle mci used
// to seed. Rows match mci's vocabulary exactly so an existing
// database needs no change.
func ticketWorkflowDefinition() workflowDefinition {
	return workflowDefinition{
		kind: "ticket",
		states: []workflowStateDef{
			{name: "todo", category: "open", stateType: "todo", turn: "human", description: "Filed without a specialized kind; needs triage"},
			{name: "in_progress", category: "open", stateType: "in_progress", turn: "human", description: "Being worked"},
			{name: "done", category: "done", stateType: "done", turn: "human", description: "Closed"},
		},
		transitions: []workflowTransitionDef{
			{from: "todo", to: "in_progress", name: "Start", roles: []string{workflow.RoleKindHuman}},
			{from: "in_progress", to: "done", name: "Finish", roles: []string{workflow.RoleKindHuman}},
		},
	}
}

// ConvergeTicketWorkflow ensures the three states and two named edges
// for the plain ticket kind exist, idempotently. It runs at boot (and
// in tests) through the DataSource so schemas without a WorkflowStates
// table skip it. States match on (ticket_kind, name); transitions match
// on (from, to, name). It never updates and never deletes.
func ConvergeTicketWorkflow(ctx context.Context, s ir.Schema, ds DataSource) error {
	return convergeWorkflowDefinition(ctx, s, ds, ticketWorkflowDefinition())
}

// registerAccessRequestsGuards validates the create shape for kind
// accessrequests: exactly one of group_role_id and grants. Transition
// mode validation lives in ValidateAccessRequestTransition, called by
// the materialiser with the admin's chosen payload. An AfterCreate hook
// files the deny warning: a request for a role that carries deny rules
// gets a comment on the ticket naming them, so the approval UI can show
// what else an approval changes.
func registerAccessRequestsGuards(s ir.Schema, ds DataSource, h *Hooks) {
	for _, table := range []string{"AccessRequests", "accessrequests"} {
		t, ok := s.Tables[table]
		if !ok {
			continue
		}
		table := t.Name
		h.BeforeCreate(table, func(_ context.Context, _ ir.TableDef, input map[string]any) error {
			return ValidateAccessRequestCreate(input)
		})
		h.AfterCreate(table, func(ctx context.Context, _ ir.TableDef, row map[string]any) error {
			return warnAccessRequestDenyRules(ctx, s, ds, row)
		})
	}
}

// warnAccessRequestDenyRules comments on a fresh role request when the
// requested role carries deny rules: approving the membership would put
// the principal under those denies. Grants requests and roles without
// denies write nothing. Best-effort — a lookup failure never fails the
// create that already committed.
func warnAccessRequestDenyRules(ctx context.Context, s ir.Schema, ds DataSource, row map[string]any) error {
	roleID := fmt.Sprint(row["group_role_id"])
	if roleID == "" || roleID == "<nil>" {
		return nil
	}
	rp, ok := s.Tables["RolePermissions"]
	if !ok {
		return nil
	}
	denies, err := ds.List(ctx, rp, []string{"resource", "action"}, ListOptions{Predicate: &Predicate{Op: OpAnd, Sub: []Predicate{
		{Op: OpEq, Column: "group_role_id", Value: roleID},
		{Op: OpEq, Column: "effect", Value: "deny"},
	}}})
	if err != nil || len(denies) == 0 {
		return nil
	}
	cc, ok := s.Tables["TicketComments"]
	if !ok {
		return nil
	}
	groupID := fmt.Sprint(row["group_id"])
	if groupID == "" || groupID == "<nil>" {
		return nil
	}
	var names []string
	for _, d := range denies {
		names = append(names, fmt.Sprint(d["action"])+" "+fmt.Sprint(d["resource"]))
	}
	sort.Strings(names)
	vals := map[string]any{
		"id":                uuid.NewString(),
		"group_id":          groupID,
		"ticket_id":         fmt.Sprint(row["id"]),
		"audience":          audienceGroup,
		"audience_group_id": groupID,
		"body":              "Warning: this role carries deny rules (" + strings.Join(names, ", ") + ") — approving puts the principal under them.",
	}
	if owner := fmt.Sprint(row["owner_user_id"]); owner != "" && owner != "<nil>" {
		vals["author_id"] = owner
	}
	_, _ = ds.Insert(ctx, cc, vals, []string{"id"})
	return nil
}
