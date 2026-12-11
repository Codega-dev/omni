// Ticket funnel over the compliance trail, served through the generic
// dwell engine (internal/engine/dwell.go) — the same LEAD/LAG period
// reconstruction, percentile dwell, and tenant-scoped trail scans
// every table's <t>Dwell / <t>Flows fields use. This resolver keeps
// only what is genuinely ticket-specific: the workflow dimension
// (state names, categories, rank over declared transitions) and the
// legacy selection rule (ticketKind scoping the population,
// stateIds selecting states, template-owned states reachable only
// through stateIds). The audit replay itself — the part that used to
// be hand SQL with hand-spelled scope predicates — is engine code
// now, scoped by GroupScope data that cannot be forgotten per query.
//
// Source of truth stays the audit trail: the server remains the sole
// writer, and this resolver only reads. Tickets created before audit
// capture contribute to countNow but have no dwell history; tickets
// with NULL state_id are reported as unassignedCountNow.
package main

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/permissions"
)

// funnelDefaults bound the dwell window when the caller passes no
// from/to: the trailing 30 days. funnelMaxWindow caps the question;
// wider windows must be paged by the caller. funnelQueryTimeout
// bounds the resolver's reads so one widget cannot hold a connection
// (the request chain already caps at queryTimeout in middleware.go).
const (
	funnelDefaultWindow = 30 * 24 * time.Hour
	funnelMaxWindow     = 400 * 24 * time.Hour
	funnelQueryTimeout  = 15 * time.Second
)

// funnelStatesDef / funnelTransitionsDef are the dimension tables the
// funnel reads as display metadata (names, categories, the transition
// graph for ranking). Name-only defs suffice: the reads project
// explicit columns with caller-built predicates, and neither table is
// tenant-scoped. The Tickets def, which drives dwell validation and
// snapshot compilation, arrives full from the caller's IR at wiring.
var (
	funnelStatesDef      = ir.TableDef{Name: "WorkflowStates"}
	funnelTransitionsDef = ir.TableDef{Name: "WorkflowTransitions"}
	funnelTemplatesDef   = ir.TableDef{Name: "TicketTemplates"}
)

// funnelStageRanks places each stage on its workflow's forward axis:
// rank is the longest forward path from a root, where roots are the
// initial states first, then any other state nothing leads into, then
// whatever is left (a cycle with no way in). Edges a depth-first walk
// meets as back edges — a return to a state still on the walk, like
// "changes requested" back to "fix proposed" — are dropped, so loops do
// not stretch the axis. ids gives the tie-break order for roots and
// neighbours, which keeps the result deterministic.
func funnelStageRanks(ids []string, initial map[string]bool, edges [][2]string) map[string]int {
	pos := make(map[string]int, len(ids))
	for i, id := range ids {
		pos[id] = i
	}
	out := make([][]int, len(ids))
	hasIn := make([]bool, len(ids))
	for _, e := range edges {
		f, okF := pos[e[0]]
		t, okT := pos[e[1]]
		if !okF || !okT || f == t {
			continue
		}
		out[f] = append(out[f], t)
		hasIn[t] = true
	}
	for i := range out {
		slices.Sort(out[i])
		out[i] = slices.Compact(out[i])
	}

	const (
		unseen = iota
		onWalk
		done
	)
	state := make([]int, len(ids))
	forward := make([][]int, len(ids))
	var walk func(v int)
	walk = func(v int) {
		state[v] = onWalk
		for _, w := range out[v] {
			switch state[w] {
			case onWalk:
				continue // back edge
			case unseen:
				walk(w)
			}
			forward[v] = append(forward[v], w)
		}
		state[v] = done
	}
	var roots []int
	for i, id := range ids {
		if initial[id] {
			roots = append(roots, i)
		}
	}
	for i := range ids {
		if !hasIn[i] && !initial[ids[i]] {
			roots = append(roots, i)
		}
	}
	for i := range ids {
		roots = append(roots, i)
	}
	for _, r := range roots {
		if state[r] == unseen {
			walk(r)
		}
	}

	// forward is acyclic, so Kahn's order settles every longest path.
	indeg := make([]int, len(ids))
	for _, ws := range forward {
		for _, w := range ws {
			indeg[w]++
		}
	}
	rank := make([]int, len(ids))
	var queue []int
	for i := range ids {
		if indeg[i] == 0 {
			queue = append(queue, i)
		}
	}
	for len(queue) > 0 {
		v := queue[0]
		queue = queue[1:]
		for _, w := range forward[v] {
			rank[w] = max(rank[w], rank[v]+1)
			if indeg[w]--; indeg[w] == 0 {
				queue = append(queue, w)
			}
		}
	}
	ranks := make(map[string]int, len(ids))
	for i, id := range ids {
		ranks[id] = rank[i]
	}
	return ranks
}

// parseFunnelWindow resolves the from/to args (RFC3339) to a
// half-open [from, to) window. Empty args default to the trailing
// funnelDefaultWindow ending now. Windows wider than funnelMaxWindow
// are rejected so callers page instead of scanning the trail.
func parseFunnelWindow(fromS, toS string, now time.Time) (time.Time, time.Time, error) {
	to := now
	if toS != "" {
		t, err := time.Parse(time.RFC3339, toS)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("ticketFunnel: invalid to %q (want RFC3339)", toS)
		}
		to = t
	}
	from := to.Add(-funnelDefaultWindow)
	if fromS != "" {
		t, err := time.Parse(time.RFC3339, fromS)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("ticketFunnel: invalid from %q (want RFC3339)", fromS)
		}
		from = t
	}
	if !from.Before(to) {
		return time.Time{}, time.Time{}, fmt.Errorf("ticketFunnel: from must be before to")
	}
	if to.Sub(from) > funnelMaxWindow {
		return time.Time{}, time.Time{}, fmt.Errorf("ticketFunnel: window exceeds %v — page it", funnelMaxWindow)
	}
	return from, to, nil
}

// parseFunnelStateIDs validates the stateIds arg: a list of canonical
// UUID strings (graphql-go decodes list args as []any). Each id is
// returned in canonical lowercase form so it matches the id::text
// comparisons in the dimension lookup and the dwell values whitelist.
// An absent or empty list means no state filter.
func parseFunnelStateIDs(v any) ([]string, error) {
	if v == nil {
		return nil, nil
	}
	raw, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("ticketFunnel: stateIds must be a list of UUID strings")
	}
	if len(raw) == 0 {
		return nil, nil
	}
	ids := make([]string, 0, len(raw))
	for _, item := range raw {
		s, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("ticketFunnel: stateIds must be a list of UUID strings")
		}
		u, err := uuid.Parse(s)
		if err != nil {
			return nil, fmt.Errorf("ticketFunnel: invalid state id %q (want UUID)", s)
		}
		ids = append(ids, u.String())
	}
	return ids, nil
}

// funnelParams bundles one resolved ticketFunnel call.
type funnelParams struct {
	from, to time.Time
	kind     string
	groups   []string
	stateIDs []string
}

// kindPredicate scopes the ticket population to one kind, for both
// the live counts and the trail's snapshot prefilter. Nil selects
// every kind.
func (fp funnelParams) kindPredicate() *engine.Predicate {
	if fp.kind == "" {
		return nil
	}
	return &engine.Predicate{Op: engine.OpEq, Column: "kind", Value: fp.kind}
}

// dwellOpt renders the call as a generic dwell query over the Tickets
// anchor's state_id: the same scope, window, population filter, and
// value selection the hand SQL used to spell per statement.
func (fp funnelParams) dwellOpt() engine.DwellQueryOpt {
	return engine.DwellQueryOpt{
		Start: fp.from, End: fp.to,
		Predicate:  fp.kindPredicate(),
		Values:     fp.stateIDs,
		GroupScope: fp.groups,
	}
}

// funnelIDText normalises a dimension id to canonical text. Live ids
// arrive as pgx [16]byte; seeds and fixtures use strings. Both
// collapse to the lowercase form the dwell values whitelist carries.
func funnelIDText(v any) string {
	switch g := v.(type) {
	case string:
		return g
	case [16]byte:
		return uuid.UUID(g).String()
	case uuid.UUID:
		return g.String()
	case []byte:
		if id, err := uuid.FromBytes(g); err == nil {
			return id.String()
		}
	}
	return fmt.Sprint(v)
}

// funnelFloat normalises an optional duration to GraphQL Float: nil
// is null (a state nobody touched in the window has no dwell), never
// a typed-nil pointer boxed in any.
func funnelFloat(f *float64) any {
	if f == nil {
		return nil
	}
	return *f
}

// funnelDimension is one workflow state under study, in legacy
// selection order (category, then name): the tie-break the resolver's
// rank sort preserves. stateType/turn are the post-kind vocabulary
// (todo/in_progress/done/dropped; human/computer). ticketKind and
// templateID key the workflow grouping entry-ness is derived per —
// exactly one of them names the workflow, mirroring the schema check.
// isInitial carries the kind's marked default
// (WorkflowStates.is_initial); template-owned rows never carry it.
type funnelDimension struct {
	id, name, category, stateType, turn string
	ticketKind, templateID              string
	isInitial                           bool
}

// funnelCategoryRank reproduces the retired stages query's ORDER BY:
// open, in_progress, done, dropped, then everything else by name.
func funnelCategoryRank(c string) int {
	switch c {
	case "open":
		return 0
	case "in_progress":
		return 1
	case "done":
		return 2
	case "dropped":
		return 3
	}
	return 4
}

// funnelDimensionStates lists the states under study under the legacy
// selection rule: stateIds alone selects states (the only path
// covering template-owned states, whose ticket_kind is NULL);
// otherwise the kind gate selects the kind's states, or every state
// when no kind is given. A kind like 'templatetickets' that names N
// template workflows selects nothing on its own — the per-template
// funnel is kind + stateIds.
//
// The listing reads the post-kind vocabulary (state_type, turn) —
// never the retired kind column. Entry-ness is derived per workflow by
// the caller with funnelEntryIDs, once the in-set transitions are
// known.
func funnelDimensionStates(ctx context.Context, src engine.DataSource, kind string, stateIDs []string) ([]funnelDimension, error) {
	cols := []string{"id", "name", "category", "state_type", "turn", "ticket_kind", "template_id", "is_initial"}
	rows, err := src.List(ctx, funnelStatesDef, cols, engine.ListOptions{})
	if err != nil && strings.Contains(err.Error(), "is_initial") {
		// A database whose WorkflowStates has no is_initial column yet:
		// read without it — every row counts as unmarked and entry-ness
		// degrades to the structural rule rather than failing the funnel.
		rows, err = src.List(ctx, funnelStatesDef, cols[:len(cols)-1], engine.ListOptions{})
	}
	if err != nil {
		return nil, fmt.Errorf("ticketFunnel: states: %w", err)
	}
	selected := make(map[string]bool, len(stateIDs))
	for _, id := range stateIDs {
		selected[id] = true
	}
	var out []funnelDimension
	for _, row := range rows {
		id := funnelIDText(row["id"])
		if len(stateIDs) > 0 {
			if !selected[id] {
				continue
			}
		} else if kind != "" && funnelStringOrEmpty(row["ticket_kind"]) != kind {
			continue
		}
		name, _ := row["name"].(string)
		category, _ := row["category"].(string)
		stateType, _ := row["state_type"].(string)
		turn, _ := row["turn"].(string)
		var templateID string
		if v := row["template_id"]; v != nil {
			templateID = funnelIDText(v)
		}
		out = append(out, funnelDimension{
			id: id, name: name, category: category,
			stateType: stateType, turn: turn,
			ticketKind: funnelStringOrEmpty(row["ticket_kind"]),
			templateID: templateID,
			isInitial:  funnelIsTrue(row["is_initial"]),
		})
	}
	slices.SortFunc(out, func(a, b funnelDimension) int {
		if r := funnelCategoryRank(a.category) - funnelCategoryRank(b.category); r != 0 {
			return r
		}
		return cmpString(a.name, b.name)
	})
	return out, nil
}

// funnelStringOrEmpty renders an optional text column for Go-side
// comparison: absent (or non-text) is "", never "<nil>".
func funnelStringOrEmpty(v any) string {
	s, _ := v.(string)
	return s
}

// funnelOptString renders an optional text column to GraphQL String:
// absent is null (a state that predates state_type/turn convergence
// carries no value), never "" — the vocabulary never writes "" for
// these columns, so "" unambiguously means missing.
func funnelOptString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// funnelEntryIDs marks each selected state's entry-ness with the same
// rule the engine's lookupEntryStateID stamps at ticket creation:
//
//   - Template workflows resolve through the template's declared
//     pointer (TicketTemplates.initial_state_id), read best-effort in
//     one List: a template lookup failure degrades to the structural
//     rule rather than failing the funnel — entry-ness is display
//     metadata, and the fake data sources in tests carry no templates
//     table at all.
//   - Typed-kind workflows resolve through the kind's marked default
//     (WorkflowStates.is_initial), carried on the dimension listing:
//     a selection from a database whose WorkflowStates has no
//     is_initial column yet reads every row unmarked and degrades to
//     the structural rule. One marked state wins exclusively, as in
//     the stamp; several marked states mark none — ambiguous, like a
//     structural tie below — instead of guessing.
//   - Otherwise the entry is structural: the one state of its workflow no
//     in-set transition leads into. Only edges inside the selection
//     count, mirroring the engine's inside-the-workflow filter. A workflow
//     with zero or several such states (a re-entrant entry, an
//     ambiguous workflow) yields no entry — just as the stamp errors
//     instead of guessing — and the rank fallback below still orders
//     the stages.
//
// Workflows are keyed by template_id, else ticket_kind. For kind-gated
// and unscoped funnels the selection IS each workflow's full set, so the
// structural answer is exact; for a stateIds subset it is the entry
// among the selected states, which is what the funnel can rank.
func funnelEntryIDs(ctx context.Context, src engine.DataSource, dim []funnelDimension, edges [][2]string) map[string]bool {
	pointers := map[string]string{}
	if rows, err := src.List(ctx, funnelTemplatesDef,
		[]string{"id", "initial_state_id"}, engine.ListOptions{}); err == nil {
		for _, r := range rows {
			if r["id"] == nil {
				continue
			}
			var target string
			if r["initial_state_id"] != nil {
				target = funnelIDText(r["initial_state_id"])
			}
			if target != "" {
				pointers[funnelIDText(r["id"])] = target
			}
		}
	}
	marks := map[string]bool{}
	for _, d := range dim {
		if d.isInitial {
			marks[d.id] = true
		}
	}
	targeted := make(map[string]bool, len(edges))
	for _, e := range edges {
		targeted[e[1]] = true
	}
	groups := make(map[string][]int, len(dim))
	for i, d := range dim {
		key := "kind:" + d.ticketKind
		if d.templateID != "" {
			key = "template:" + d.templateID
		}
		groups[key] = append(groups[key], i)
	}
	initial := make(map[string]bool, len(dim))
	for key, idxs := range groups {
		// A declared template pointer wins exclusively, as in the
		// stamp: no structural runner-up beside it.
		declared := false
		if tmpl, ok := strings.CutPrefix(key, "template:"); ok {
			if target, ok := pointers[tmpl]; ok {
				for _, i := range idxs {
					if dim[i].id == target {
						initial[target] = true
						declared = true
						break
					}
				}
			}
		}
		if declared {
			continue
		}
		// A typed kind's marked default wins exclusively, as in the
		// stamp: the mark is converged data, the structural rule its
		// fallback. Template-owned rows never carry the mark (the
		// row guard refuses it), so only kind groups read it.
		if _, isTemplate := strings.CutPrefix(key, "template:"); !isTemplate {
			var marked []int
			for _, i := range idxs {
				if marks[dim[i].id] {
					marked = append(marked, i)
				}
			}
			if len(marked) == 1 {
				initial[dim[marked[0]].id] = true
				continue
			}
			if len(marked) > 1 {
				continue
			}
		}
		var unled []int
		for _, i := range idxs {
			if !targeted[dim[i].id] {
				unled = append(unled, i)
			}
		}
		if len(unled) == 1 {
			initial[dim[unled[0]].id] = true
		}
	}
	return initial
}

// funnelIsTrue reads an is_initial cell the way the sources render it:
// pgx bools, stub bools, or the text forms a GraphQL layer may carry.
// Absent is false.
func funnelIsTrue(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "true", "t", "1":
			return true
		}
	}
	return false
}

func cmpString(a, b string) int {
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

// funnelEdges lists the declared transitions among ids, for ranking.
// The whole (small) transition table is read and filtered in Go: no
// uuid-ANY predicate, no scope (workflow metadata is unscoped).
func funnelEdges(ctx context.Context, src engine.DataSource, ids []string) ([][2]string, error) {
	in := make(map[string]bool, len(ids))
	for _, id := range ids {
		in[id] = true
	}
	rows, err := src.List(ctx, funnelTransitionsDef,
		[]string{"from_state_id", "to_state_id"}, engine.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("ticketFunnel: transitions: %w", err)
	}
	var edges [][2]string
	for _, row := range rows {
		f, t := funnelIDText(row["from_state_id"]), funnelIDText(row["to_state_id"])
		if in[f] && in[t] {
			edges = append(edges, [2]string{f, t})
		}
	}
	return edges, nil
}

// ticketFunnelQuery returns the ticketFunnel ExtraQueries field. src
// serves every read: the workflow dimension (display metadata), the
// dwell engine (per-state rests and per-edge flows over state_id),
// and the generated GroupBy/Aggregate (live counts). permEngine gates
// on auditevents/read + tickets/read, and groups scopes every scan to
// the caller's memberships.
//
// stateIds scopes the funnel to explicit workflow state ids. This is
// the only path that covers template-owned states (ticket_kind NULL,
// owned by a TicketTemplates row via template_id): ticketKind cannot
// select them. When stateIds is given it alone selects states;
// ticketKind still scopes the ticket population, so combining them
// shows the selected states for that population. Either may be
// omitted. When stateIds is given, unassignedCountNow is 0 — a ticket
// with no state matches no selected state.
func ticketFunnelQuery(src engine.DataSource, permEngine *permissions.Engine, groups engine.GroupResolver, tickets ir.TableDef) *graphql.Field {
	stageObj := graphql.NewObject(graphql.ObjectConfig{
		Name: "TicketFunnelStage",
		Fields: graphql.Fields{
			"stateId":         &graphql.Field{Type: graphql.String},
			"name":            &graphql.Field{Type: graphql.String},
			"category":        &graphql.Field{Type: graphql.String},
			"stateType":       &graphql.Field{Type: graphql.String, Description: "Lifecycle completeness: todo, in_progress, done, or dropped."},
			"turn":            &graphql.Field{Type: graphql.String, Description: "Whose turn while a ticket rests here: human or computer."},
			"initial":         &graphql.Field{Type: graphql.NewNonNull(graphql.Boolean), Description: "Entry state of its workflow: the template's declared initial state, the typed kind's marked default, else the one state no transition leads into."},
			"rank":            &graphql.Field{Type: graphql.NewNonNull(graphql.Int), Description: "Position on the workflow's forward axis: longest path over declared transitions from the initial state, loops ignored. Stages arrive sorted by it."},
			"countNow":        &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
			"touchedInPeriod": &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
			"avgSecs":         &graphql.Field{Type: graphql.Float},
			"p50Secs":         &graphql.Field{Type: graphql.Float},
			"p90Secs":         &graphql.Field{Type: graphql.Float},
			"currentAvgSecs":  &graphql.Field{Type: graphql.Float, Description: "Mean seconds the tickets in this state now have been in it (since each one's last entry); null when none are known. Not windowed."},
		},
	})
	linkObj := graphql.NewObject(graphql.ObjectConfig{
		Name: "TicketFunnelLink",
		Fields: graphql.Fields{
			"fromStateId": &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
			"toStateId":   &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
			"count":       &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
			"avgSecs":     &graphql.Field{Type: graphql.Float, Description: "Mean seconds the moving tickets spent in fromStateId before this move (whole stay, not clipped to the window); null when no stay is known."},
		},
	})
	funnelObj := graphql.NewObject(graphql.ObjectConfig{
		Name: "TicketFunnel",
		Fields: graphql.Fields{
			"stages":             &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(stageObj)))},
			"links":              &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(linkObj)))},
			"unassignedCountNow": &graphql.Field{Type: graphql.NewNonNull(graphql.Int)},
			"from":               &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
			"to":                 &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		},
	})
	return &graphql.Field{
		Type:        graphql.NewNonNull(funnelObj),
		Description: "Ticket funnel: current count per workflow state plus dwell (avg/p50/p90 seconds) over [from, to), derived from auditevents. stages arrive in workflow order (by rank, from the declared transitions). links counts every in-window state→state move (fromStateId, toStateId, count, avgSecs = mean stay in the source state before the move) under the same scope — the flow half of the stages' stock half; creates, deletes and denied attempts are excluded. from/to are RFC3339 (default: trailing 30d, max 400d window). ticketKind scopes the ticket population (tickets.kind and trail snapshots); stateIds selects explicit states and is the only path covering template-owned states (ticket_kind NULL) — combine both for a per-template funnel of one ticket kind. groupId scopes to one membership. Dwell covers only audited transitions — pre-audit tickets count in countNow with no dwell.",
		Args: graphql.FieldConfigArgument{
			"ticketKind": {Type: graphql.String},
			"stateIds":   {Type: graphql.NewList(graphql.NewNonNull(graphql.String))},
			"from":       {Type: graphql.String},
			"to":         {Type: graphql.String},
			"groupId":    {Type: graphql.String},
		},
		Resolve: func(p graphql.ResolveParams) (any, error) {
			u, ok := auth.UserFromContext(p.Context)
			if !ok || u.ID == "" {
				return nil, fmt.Errorf("ticketFunnel: unauthenticated")
			}
			from, to, err := parseFunnelWindow(
				stringArg(p.Args, "from"), stringArg(p.Args, "to"), time.Now().UTC())
			if err != nil {
				return nil, err
			}
			stateIDs, err := parseFunnelStateIDs(p.Args["stateIds"])
			if err != nil {
				return nil, err
			}
			gset, err := groups(p.Context)
			if err != nil {
				return nil, fmt.Errorf("ticketFunnel: group scope: %w", err)
			}
			gids := gset.Visible
			if gid := stringArg(p.Args, "groupId"); gid != "" {
				allowed := false
				for _, g := range gids {
					if g == gid {
						allowed = true
						break
					}
				}
				if !allowed {
					return nil, fmt.Errorf("ticketFunnel: forbidden")
				}
				gids = []string{gid}
			}
			for _, res := range []string{"auditevents", "tickets"} {
				allowed, err := permEngine.Authorize(p.Context, permissions.Request{
					UserID:            u.ID,
					PermissionVersion: u.PermissionVersion,
					ResourceType:      res,
					Action:            "read",
				})
				if err != nil || !allowed {
					return nil, fmt.Errorf("ticketFunnel: forbidden")
				}
			}
			dq, ok := src.(engine.DwellQuerier)
			if !ok {
				return nil, fmt.Errorf("ticketFunnel: data source does not support dwell queries")
			}
			ctx, cancel := context.WithTimeout(p.Context, funnelQueryTimeout)
			defer cancel()
			fp := funnelParams{
				from:     from,
				to:       to,
				kind:     stringArg(p.Args, "ticketKind"),
				groups:   gids,
				stateIDs: stateIDs,
			}
			dim, err := funnelDimensionStates(ctx, src, fp.kind, fp.stateIDs)
			if err != nil {
				return nil, err
			}
			ids := make([]string, 0, len(dim))
			for _, d := range dim {
				ids = append(ids, d.id)
			}
			edges, err := funnelEdges(ctx, src, ids)
			if err != nil {
				return nil, err
			}
			// Entry-ness follows the creation stamp's rule
			// (funnelEntryIDs); the rank walk below prioritises it
			// the way it used to prioritise kind == "initial".
			initial := funnelEntryIDs(ctx, src, dim, edges)
			stats, err := dq.DwellGroups(ctx, tickets, "state_id", fp.dwellOpt())
			if err != nil {
				return nil, fmt.Errorf("ticketFunnel: dwell: %w", err)
			}
			byValue := make(map[string]engine.DwellGroup, len(stats))
			for _, s := range stats {
				if s.Value != nil {
					byValue[*s.Value] = s
				}
			}
			countRows, err := src.GroupBy(ctx, tickets, []string{"state_id"}, nil, nil, engine.ListOptions{
				Predicate:  fp.kindPredicate(),
				GroupScope: fp.groups,
			})
			if err != nil {
				return nil, fmt.Errorf("ticketFunnel: counts: %w", err)
			}
			counts := make(map[string]int, len(countRows))
			for _, row := range countRows {
				// The shared stub renders NULL group keys as "<nil>"
				// (its Sprint-joined bucket label); production returns
				// untyped nil. Both mean: no state — not a stage.
				if s, ok := row["state_id"].(string); ok && s == "<nil>" {
					continue
				}
				key, isNull := engine.DwellKey(row["state_id"])
				if isNull {
					continue
				}
				counts[key] = toIntShim(row["count"])
			}
			ranks := funnelStageRanks(ids, initial, edges)
			stages := make([]any, 0, len(dim))
			for _, d := range dim {
				st := byValue[d.id]
				stages = append(stages, map[string]any{
					"stateId": d.id, "name": d.name, "category": d.category,
					"stateType": funnelOptString(d.stateType), "turn": funnelOptString(d.turn),
					"initial": initial[d.id],
					"rank":    ranks[d.id], "countNow": counts[d.id], "touchedInPeriod": st.Touched,
					"avgSecs": funnelFloat(st.AvgSecs), "p50Secs": funnelFloat(st.P50Secs),
					"p90Secs": funnelFloat(st.P90Secs), "currentAvgSecs": funnelFloat(st.CurrentAvgSecs),
				})
			}
			sort.SliceStable(stages, func(i, j int) bool {
				return stages[i].(map[string]any)["rank"].(int) < stages[j].(map[string]any)["rank"].(int)
			})
			var unassigned int
			if len(fp.stateIDs) == 0 {
				// A ticket with no state matches no selected state, so
				// the count is 0 whenever stateIds is given.
				pred := &engine.Predicate{Op: engine.OpIsNull, Column: "state_id", Value: true}
				if kp := fp.kindPredicate(); kp != nil {
					pred = &engine.Predicate{Op: engine.OpAnd, Sub: []engine.Predicate{*pred, *kp}}
				}
				agg, err := src.Aggregate(ctx, tickets, nil, nil, engine.ListOptions{
					Predicate:  pred,
					GroupScope: fp.groups,
				})
				if err != nil {
					return nil, fmt.Errorf("ticketFunnel: unassigned: %w", err)
				}
				unassigned = toIntShim(agg["count"])
			}
			flows, err := dq.DwellFlows(ctx, tickets, "state_id", fp.dwellOpt())
			if err != nil {
				return nil, fmt.Errorf("ticketFunnel: flows: %w", err)
			}
			links := []any{}
			for _, f := range flows {
				links = append(links, map[string]any{
					"fromStateId": f.From, "toStateId": f.To, "count": f.Count,
					"avgSecs": funnelFloat(f.AvgSecs),
				})
			}
			return map[string]any{
				"stages":             stages,
				"links":              links,
				"unassignedCountNow": unassigned,
				"from":               from.Format(time.RFC3339),
				"to":                 to.Format(time.RFC3339),
			}, nil
		},
	}
}

// toIntShim normalises a count across DataSources: pgx scans int,
// stubs may hold int64/float64. Production GroupBy/Aggregate return
// int; the shim accepts the family rather than failing the widget.
func toIntShim(v any) int {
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

// stringArg reads an optional string argument.
func stringArg(args map[string]any, key string) string {
	s, _ := args[key].(string)
	return s
}
