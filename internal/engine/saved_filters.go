package engine

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/eventbus"
	"example.com/omni/internal/permissions"
)

// savedFiltersTable is the table RegisterSavedFilterHooks guards: one
// person's named filter for one bound table, private to its author or
// shared with a group.
const savedFiltersTable = "SavedTreeFilters"

// savedBoardLayoutsTable is one person's arrangement of one kanban
// board's lanes. It has no shared_group_id, so every row is private and
// RegisterSavedFilterHooks applies the private-row rules alone.
const savedBoardLayoutsTable = "SavedBoardLayouts"

// savedRowTables are the tables RegisterSavedFilterHooks guards with one
// set of rules: an author column (owner_user_id) and, where the table
// has one, a shared group (shared_group_id). A table without the shared
// column holds only private rows.
var savedRowTables = []string{savedFiltersTable, savedBoardLayoutsTable}

// savedRowNouns names a row of each guarded table in a refusal.
var savedRowNouns = map[string]string{savedFiltersTable: "filter", savedBoardLayoutsTable: "layout"}

// SharedFiltersResource is the pseudo-resource a curator holds write on.
// A RolePermissions rule allowing write on sharedfilters in a group, in
// an ancestor of it, or in root makes its holders curators of that
// group's shared filters, exactly as write on schema gates a group's
// fragment. It is not a table, and no other action on it means
// anything.
const SharedFiltersResource = "sharedfilters"

// savedRowNotFound is what a caller who may not see a row of table gets
// from every path ("savedtreefilters: not found"): the same words whether
// the row is hidden or absent, so existence never leaks.
func savedRowNotFound(table string) error {
	return fmt.Errorf("%s: not found", strings.ToLower(table))
}

// errSavedFilterShareRefused refuses a share into a group outside the
// caller's Visible set, in the same words whether the group exists.
var errSavedFilterShareRefused = fmt.Errorf("savedtreefilters: a filter may be shared only into a group you belong to (directly or through a group above it)")

// RegisterSavedFilterHooks installs who-sees and who-changes rules on
// SavedTreeFilters and SavedBoardLayouts (savedRowTables), one
// implementation for both. SavedBoardLayouts has no shared_group_id, so
// each of its rows is a private row and only the rules for a private
// row below ever apply to it. The read side is a row filter, not an ABAC rule, and
// applies to every read path the way the TicketComments audience filter
// does:
//
//   - BeforeList ANDs the visibility rule onto the query (lists,
//     aggregates, grouped counts), keeping any filter the caller sent.
//   - AfterRead drops a hidden row as "not found", which covers by-id
//     reads, relation traversal and prefetch.
//   - The subscription gate (savedFilterEventVisible, through
//     gate.admit) delivers an event to whoever may see the row before
//     or after the change.
//
// A row is visible to its author, and when shared_group_id is set to a
// caller whose Visible or Ancestors set holds that group: a member of
// the group, of a group beneath it, or of a group above it. A filter
// shared at acme therefore reaches a member of acme.sales — the
// direction grants travel, not the direction @scoped rows are visible.
// No user identity means no rows; a missing resolver or a failed
// lookup hides every row but the caller's own.
//
// The write side sits on top of the table gate (write or delete on
// the table from the wildcard permission hook still applies):
//
//   - Create stamps the caller as owner, refuses a different supplied
//     owner_user_id, and refuses a shared_group_id the caller may not
//     share into (SavedFilterCanShare).
//   - Update and delete read the stored row first. A private row is
//     changed only by its author; anyone else gets "not found". A
//     shared row is changed by its author or a curator of its group
//     (SavedFilterIsCurator); another caller who sees it gets a clear
//     refusal, one who does not gets "not found".
//   - shared_group_id: the author may set it to null or to any group
//     they may share into; a curator who is not the author may only
//     set it to null.
//   - owner_user_id: only a curator, and only on a shared row.
//   - A patch value equal to the stored value is not a change.
//
// perms answers the curator question; nil means nobody is a curator. A
// plugin caller is unrestricted throughout, as for
// @personal.
//
// An update is a compare-and-set: it writes only while the stored owner
// and shared group are the ones the rules judged. A concurrent move,
// unshare or hand-on makes the write apply nothing, and the caller gets
// the refusal a fresh check gives.
func RegisterSavedFilterHooks(s ir.Schema, h *Hooks, ds DataSource, resolver GroupResolver, perms *permissions.Engine) {
	if h == nil {
		return
	}
	for _, name := range savedRowTables {
		t, ok := s.Tables[name]
		if !ok || !hasSavedRowColumns(t) {
			continue
		}
		guard := savedFilterGuard{ds: ds, resolver: resolver, perms: perms,
			table: name, prefix: strings.ToLower(name), noun: savedRowNouns[name], shareable: hasSharedColumn(t)}
		guard.groups, guard.hasGroups = s.Tables["Groups"]
		guard.register(h)
	}
}

// register installs the hooks of RegisterSavedFilterHooks on g.table.
func (g savedFilterGuard) register(h *Hooks) {
	resolver := g.resolver
	h.BeforeList(g.table, func(ctx context.Context, _ ir.TableDef, opt *ListOptions) error {
		if isPersonalBypass(ctx) {
			return nil
		}
		u, ok := auth.UserFromContext(ctx)
		if !ok || u.ID == "" {
			// No identity, no rows: the primary key is never null.
			andGate(opt, Predicate{Op: OpIsNull, Column: "id", Value: true})
			return nil
		}
		any_ := []Predicate{{Op: OpEq, Column: "owner_user_id", Value: u.ID}}
		if !g.shareable {
			andGate(opt, any_[0])
			return nil
		}
		set, err := savedFilterGroups(ctx, resolver)
		if err != nil {
			return fmt.Errorf("saved filter visibility: resolve groups: %w", err)
		}
		if reach := savedFilterReach(set); len(reach) > 0 {
			in := make([]any, 0, len(reach))
			for _, g := range reach {
				in = append(in, g)
			}
			any_ = append(any_, Predicate{Op: OpIn, Column: "shared_group_id", Value: in})
		}
		andGate(opt, Predicate{Op: OpOr, Sub: any_})
		return nil
	})
	h.AfterRead(g.table, func(ctx context.Context, _ ir.TableDef, row map[string]any) error {
		ok, err := savedFilterRowVisible(ctx, resolver, row)
		if err != nil {
			return err
		}
		if !ok {
			return savedRowNotFound(g.table)
		}
		return nil
	})
	h.BeforeCreate(g.table, func(ctx context.Context, _ ir.TableDef, input map[string]any) error {
		if isPersonalBypass(ctx) {
			return nil
		}
		return g.authorizeCreate(ctx, input)
	})
	h.BeforeUpdate(g.table, func(ctx context.Context, t ir.TableDef, id any, input map[string]any) error {
		if isPersonalBypass(ctx) {
			if g.ds == nil {
				return nil
			}
			row, err := g.ds.GetByID(ctx, t, savedRowColumns(t), id)
			if err != nil || row == nil {
				return nil
			}
			input[savedRowCheckKey] = savedRowCheck{
				owner:   savedFilterID(row["owner_user_id"]),
				shared:  savedFilterID(row["shared_group_id"]),
				guarded: false,
			}
			return nil
		}
		check, err := g.judgeChange(ctx, t, id, input)
		if err != nil {
			return err
		}
		check.guarded = true
		input[savedRowCheckKey] = check
		return nil
	})
	h.BeforeDelete(g.table, func(ctx context.Context, t ir.TableDef, id any) error {
		if isPersonalBypass(ctx) {
			return nil
		}
		return g.authorizeChange(ctx, t, id, nil)
	})
}

// SavedFilterCanShare reports whether the caller in ctx, whose resolved
// groups are set, may share a filter into groupID: the group is in the
// caller's Visible set (a membership in it or in a group above it). It
// is the one answer to "may this caller share into G", used by the
// create and update hooks and by the savedTreeFilterAccess report, so
// the report and the enforcement cannot drift. A plugin
// caller may share anywhere.
func SavedFilterCanShare(ctx context.Context, set GroupSet, groupID string) bool {
	if isPersonalBypass(ctx) {
		return true
	}
	gid := savedFilterID(groupID)
	return gid != "" && contains(set.Visible, gid)
}

// SavedFilterIsCurator reports whether the caller in ctx curates the
// shared filters of the group whose ltree path is groupPath: the
// permission engine allows write on the pseudo-resource sharedfilters
// at that path (a grant in the group, an ancestor, or root), asked the
// way authorizeSchemaWrite asks about schema. It is the one answer to
// "is this caller a curator of G", used by the update and delete hooks
// and by the savedTreeFilterAccess report. Without a permission engine,
// a user identity or a path, nobody is a curator. A plugin
// caller is unrestricted.
func SavedFilterIsCurator(ctx context.Context, perms *permissions.Engine, groupPath string) (bool, error) {
	if isPersonalBypass(ctx) {
		return true, nil
	}
	u, ok := auth.UserFromContext(ctx)
	if !ok || u.ID == "" || perms == nil || groupPath == "" {
		return false, nil
	}
	return perms.Authorize(ctx, permissions.Request{
		UserID:       u.ID,
		ResourceType: SharedFiltersResource,
		Action:       permissions.ActionWrite,
		TargetPath:   groupPath,
	})
}

// savedFilterGuard holds what the write rules read for one guarded
// table: the stored row, the caller's groups, a group's path, and the
// permission engine. prefix and noun word its refusals; shareable is
// false for a table without shared_group_id, whose rows are all private.
type savedFilterGuard struct {
	table     string
	prefix    string
	noun      string
	shareable bool
	ds        DataSource
	resolver  GroupResolver
	perms     *permissions.Engine
	groups    ir.TableDef
	hasGroups bool
}

// authorizeCreate stamps the caller as owner and checks the share.
func (g savedFilterGuard) authorizeCreate(ctx context.Context, input map[string]any) error {
	u, ok := auth.UserFromContext(ctx)
	if !ok || u.ID == "" {
		return fmt.Errorf("%s: requires an authenticated user", g.prefix)
	}
	if v := savedFilterID(input["owner_user_id"]); v != "" && v != savedFilterID(u.ID) {
		return fmt.Errorf("%s: owner_user_id belongs to another user; a %s is created by its author", g.prefix, g.noun)
	}
	input["owner_user_id"] = u.ID
	gid := savedFilterID(input["shared_group_id"])
	if gid == "" {
		return nil
	}
	set, err := savedFilterGroups(ctx, g.resolver)
	if err != nil {
		return fmt.Errorf("%s: resolve groups: %w", g.prefix, err)
	}
	if !SavedFilterCanShare(ctx, set, gid) {
		return errSavedFilterShareRefused
	}
	return nil
}

// savedRowCheck is the judgement the BeforeUpdate hook stashes for the
// update resolver: the stored owner and shared group the rules judged,
// as canonical ids with "" for null.
type savedRowCheck struct {
	owner   string
	shared  string
	guarded bool
	again   func(ctx context.Context) (savedRowCheck, error)
}

// savedRowCheckKey is the reserved input-map key carrying the judged
// owner and shared group from the BeforeUpdate hook to the update
// resolver, the same handoff as ticketCheckedStateKey. It is never a
// DSL column: the generic update resolver pops it before any SQL is
// built, and the file-confirm (files.go) and ticket-update
// (tickets.go) BeforeUpdate call sites never receive a saved-row
// table, so the key never reaches a DataSource as a column.
const savedRowCheckKey = "__saved_row_check__"

// popSavedRowCheck removes the judged saved-row check from the input,
// reporting whether one was present.
func popSavedRowCheck(input map[string]any) (savedRowCheck, bool) {
	v, ok := input[savedRowCheckKey]
	if !ok {
		return savedRowCheck{}, false
	}
	delete(input, savedRowCheckKey)
	check, _ := v.(savedRowCheck)
	return check, true
}

// updateSavedRow writes a saved-row update as a compare-and-set on the
// owner and shared group the rules judged. When ds offers MatchUpdater
// and the check is guarded, the write carries owner_user_id and, where
// the table has one, shared_group_id (nil when the judged value is the
// empty string). A nil row is a lost race or a vanished row: a fresh
// judgement decides the refusal, or authorises a retry. After 3
// attempts in total the mutation refuses without writing. Otherwise
// (no capability, or not guarded) it is a plain Update. It returns the
// check whose write won, so the event can carry the prior placement.
func updateSavedRow(ctx context.Context, ds DataSource, t ir.TableDef, id any, values map[string]any, returningCols []string, check savedRowCheck) (map[string]any, savedRowCheck, error) {
	if check.guarded {
		if mu, ok := ds.(MatchUpdater); ok {
			buildMatch := func(c savedRowCheck) map[string]any {
				match := map[string]any{"owner_user_id": c.owner}
				if hasSharedColumn(t) {
					if c.shared == "" {
						match["shared_group_id"] = nil
					} else {
						match["shared_group_id"] = c.shared
					}
				}
				return match
			}
			for attempt := 0; attempt < 3; attempt++ {
				row, err := mu.UpdateMatching(ctx, t, id, values, returningCols, buildMatch(check))
				if err != nil {
					return nil, check, err
				}
				if row != nil {
					return row, check, nil
				}
				fresh, err := check.again(ctx)
				if err != nil {
					return nil, check, err
				}
				fresh.guarded = true
				check = fresh
			}
			prefix := strings.ToLower(t.Name)
			noun, ok := savedRowNouns[t.Name]
			if !ok || noun == "" {
				noun = "row"
			}
			return nil, check, fmt.Errorf("%s: the %s changed while it was being updated; nothing was written", prefix, noun)
		}
	}
	row, err := ds.Update(ctx, t, id, values, returningCols)
	return row, check, err
}

// authorizeChange decides an update (patch non-nil) or a delete (patch
// nil) of the stored row id. Every failure to establish the caller, the
// row or the caller's groups refuses. It stays as the delete entry
// point and judges through judgeChange.
func (g savedFilterGuard) authorizeChange(ctx context.Context, t ir.TableDef, id any, patch map[string]any) error {
	_, err := g.judgeChange(ctx, t, id, patch)
	return err
}

// judgeChange applies the update and delete rules and returns the
// stored owner and shared group it judged, as canonical ids with "" for
// null. Again re-runs the same judgement on the same id and patch.
func (g savedFilterGuard) judgeChange(ctx context.Context, t ir.TableDef, id any, patch map[string]any) (savedRowCheck, error) {
	judge := func() (savedRowCheck, error) {
		u, ok := auth.UserFromContext(ctx)
		if !ok || u.ID == "" || g.ds == nil {
			return savedRowCheck{}, savedRowNotFound(g.table)
		}
		row, err := g.ds.GetByID(ctx, t, savedRowColumns(t), id)
		if err != nil {
			return savedRowCheck{}, err
		}
		if row == nil {
			return savedRowCheck{}, savedRowNotFound(g.table)
		}
		owner := savedFilterID(row["owner_user_id"])
		shared := savedFilterID(row["shared_group_id"])
		isOwner := owner == savedFilterID(u.ID)
		if shared == "" && !isOwner {
			return savedRowCheck{}, savedRowNotFound(g.table)
		}
		// A table without shared_group_id never needs the caller's groups:
		// its rows are private, and the owner is the only caller left here.
		var set GroupSet
		if g.shareable {
			set, err = savedFilterGroups(ctx, g.resolver)
			if err != nil {
				return savedRowCheck{}, fmt.Errorf("%s: resolve groups: %w", g.prefix, err)
			}
		}
		if !isOwner && !savedFilterReaches(set, shared) {
			return savedRowCheck{}, savedRowNotFound(g.table)
		}
		// The curator question is asked at most once, and only when the
		// answer matters: a non-author on a shared row, or an owner change.
		path := ""
		curatorAsked, curator := false, false
		isCurator := func() (bool, error) {
			if !curatorAsked {
				curatorAsked = true
				path = g.groupPath(ctx, shared)
				c, err := SavedFilterIsCurator(ctx, g.perms, path)
				if err != nil {
					return false, fmt.Errorf("savedtreefilters: curator check: %w", err)
				}
				curator = c
			}
			return curator, nil
		}
		groupLabel := func() string {
			if path != "" {
				return path
			}
			return "its group"
		}
		if !isOwner {
			c, err := isCurator()
			if err != nil {
				return savedRowCheck{}, err
			}
			if !c {
				return savedRowCheck{}, fmt.Errorf("savedtreefilters: only the author or a curator of %s may change a shared filter", groupLabel())
			}
		}
		if patch == nil {
			check := savedRowCheck{owner: owner, shared: shared}
			patchCopy := patch
			check.again = func(ctx context.Context) (savedRowCheck, error) {
				return g.judgeChange(ctx, t, id, patchCopy)
			}
			return check, nil
		}
		if v, present := patch["shared_group_id"]; present {
			if next := savedFilterID(v); next != shared {
				switch {
				case next == "":
					// Unshare: the author, or a curator (established above).
				case !isOwner:
					return savedRowCheck{}, fmt.Errorf("savedtreefilters: a curator who is not the author may only unshare a filter (sharedGroupId %s), not move it", SavedFilterNoGroup)
				case !SavedFilterCanShare(ctx, set, next):
					return savedRowCheck{}, errSavedFilterShareRefused
				}
			}
		}
		// The owner rule is judged on the row as it will be after this patch:
		// a hand-on is for a shared filter whose author leaves, so an update
		// that unshares and changes the owner at once (a curator taking an
		// author's filter private to someone else) is refused.
		sharedAfter := shared
		if v, present := patch["shared_group_id"]; present {
			sharedAfter = savedFilterID(v)
		}
		if v, present := patch["owner_user_id"]; present {
			if next := savedFilterID(v); next != owner {
				if shared == "" || sharedAfter == "" {
					return savedRowCheck{}, fmt.Errorf("%s: a private %s's owner never changes", g.prefix, g.noun)
				}
				c, err := isCurator()
				if err != nil {
					return savedRowCheck{}, err
				}
				if !c {
					return savedRowCheck{}, fmt.Errorf("savedtreefilters: only a curator of %s may hand a shared filter to a new owner", groupLabel())
				}
			}
		}
		check := savedRowCheck{owner: owner, shared: shared}
		patchCopy := make(map[string]any, len(patch))
		for k, v := range patch {
			if k == savedRowCheckKey {
				continue
			}
			patchCopy[k] = v
		}
		check.again = func(ctx context.Context) (savedRowCheck, error) {
			return g.judgeChange(ctx, t, id, patchCopy)
		}
		return check, nil
	}
	return judge()
}

// groupPath returns the ltree path of groupID, "" when it cannot be
// read (and a group whose path is unknown has no curator).
func (g savedFilterGuard) groupPath(ctx context.Context, groupID string) string {
	if !g.hasGroups || g.ds == nil || groupID == "" {
		return ""
	}
	row, err := g.ds.GetByID(ctx, g.groups, []string{"id", "path"}, groupID)
	if err != nil || row == nil {
		return ""
	}
	return groupPathString(row["path"])
}

// savedFilterClearsOnNull reports whether f is a column a GraphQL input
// may set to null: true only for SavedTreeFilters.shared_group_id, where
// null is how a filter is unshared (made private to its author again).
// Every other column keeps the engine's no-clear rule.
//
// The GraphQL library this server runs (graphql-go v0.8.1) cannot carry
// a null to a resolver: a null literal is a syntax error and a null
// variable is dropped during coercion. So for this column the nil UUID
// (SavedFilterNoGroup) is the spelling of null, written as SQL NULL; an
// explicit null that does arrive is honoured the same way.
func savedFilterClearsOnNull(t ir.TableDef, f ir.FieldDef) bool {
	return t.Name == savedFiltersTable && f.Name == "shared_group_id"
}

// SavedFilterNoGroup is the value a client sends as sharedGroupId to
// mean "no group": unshare on update, private on create. It is the nil
// UUID, the only null-like value the UUID input scalar accepts; the
// engine stores it as NULL and never as a group reference.
const SavedFilterNoGroup = "00000000-0000-0000-0000-000000000000"

// isSavedFilterNoGroup reports whether v is SavedFilterNoGroup.
func isSavedFilterNoGroup(v any) bool {
	return savedFilterID(v) == SavedFilterNoGroup
}

// isSavedRowTable reports whether name is one of savedRowTables.
func isSavedRowTable(name string) bool {
	for _, n := range savedRowTables {
		if n == name {
			return true
		}
	}
	return false
}

// hasSavedRowColumns reports whether t has the shape the saved-row rules
// read: an author. A shared group is optional (hasSharedColumn).
func hasSavedRowColumns(t ir.TableDef) bool {
	_, owner := t.FieldsByName["owner_user_id"]
	return owner
}

// hasSharedColumn reports whether t's rows may be shared with a group.
func hasSharedColumn(t ir.TableDef) bool {
	_, shared := t.FieldsByName["shared_group_id"]
	return shared
}

// savedRowColumns is what the write and subscription rules read of a
// stored row: the id, the author, and the shared group when t has one.
func savedRowColumns(t ir.TableDef) []string {
	if hasSharedColumn(t) {
		return []string{"id", "owner_user_id", "shared_group_id"}
	}
	return []string{"id", "owner_user_id"}
}

// andGate ANDs gate onto the list options, keeping whatever filter the
// caller sent (a Predicate tree or the legacy equality map).
func andGate(opt *ListOptions, gate Predicate) {
	switch {
	case opt.Predicate != nil:
		opt.Predicate = &Predicate{Op: OpAnd, Sub: []Predicate{*opt.Predicate, gate}}
	case len(opt.Filter) > 0:
		sub := make([]Predicate, 0, len(opt.Filter)+1)
		for k, v := range opt.Filter {
			if v != nil {
				sub = append(sub, Predicate{Op: OpEq, Column: k, Value: v})
			}
		}
		opt.Predicate = &Predicate{Op: OpAnd, Sub: append(sub, gate)}
		opt.Filter = nil
	default:
		opt.Predicate = &gate
	}
}

// savedFilterGroups resolves the caller's group set. Without a resolver
// the set is empty, so only the caller's own filters stay visible.
func savedFilterGroups(ctx context.Context, resolver GroupResolver) (GroupSet, error) {
	if resolver == nil {
		return GroupSet{}, nil
	}
	return resolver(ctx)
}

// savedFilterReach is every group whose shared filters the caller sees:
// Visible (the group itself and every group beneath a membership) and
// Ancestors (every group above one), deduplicated.
func savedFilterReach(set GroupSet) []string {
	seen := make(map[string]bool, len(set.Visible)+len(set.Ancestors))
	out := make([]string, 0, len(set.Visible)+len(set.Ancestors))
	for _, list := range [][]string{set.Visible, set.Ancestors} {
		for _, g := range list {
			if g != "" && !seen[g] {
				seen[g] = true
				out = append(out, g)
			}
		}
	}
	return out
}

// savedFilterReaches reports whether a filter shared with groupID
// reaches a caller with set.
func savedFilterReaches(set GroupSet, groupID string) bool {
	return groupID != "" && (contains(set.Visible, groupID) || contains(set.Ancestors, groupID))
}

// savedFilterID normalises a user or group id from a row or a patch to
// canonical UUID text, so a stored [16]byte, a pasted upper-case id and
// the context's canonical id compare equal. "" means null.
func savedFilterID(v any) string {
	s := ownerIDString(v)
	if s == "" || s == "<nil>" {
		return ""
	}
	if id, err := uuid.Parse(s); err == nil {
		return id.String()
	}
	return s
}

// savedFilterRowVisible applies the visibility rule to one row.
func savedFilterRowVisible(ctx context.Context, resolver GroupResolver, row map[string]any) (bool, error) {
	if isPersonalBypass(ctx) {
		return true, nil
	}
	u, ok := auth.UserFromContext(ctx)
	if !ok || u.ID == "" {
		return false, nil
	}
	if savedFilterID(row["owner_user_id"]) == savedFilterID(u.ID) {
		return true, nil
	}
	gid := savedFilterID(row["shared_group_id"])
	if gid == "" {
		return false, nil
	}
	set, err := savedFilterGroups(ctx, resolver)
	if err != nil {
		return false, fmt.Errorf("saved filter visibility: resolve groups: %w", err)
	}
	return savedFilterReaches(set, gid), nil
}

// savedFilterEventPlacement is what an event of a saved-row table
// (SavedTreeFilters, SavedBoardLayouts) carries so a delete can still be
// placed once the row is gone: the author as OwnerID and the shared
// group as GroupID ("" when private, always "" for a board layout).
func savedFilterEventPlacement(t ir.TableDef, row map[string]any) (owner, group string, ok bool) {
	if !isSavedRowTable(t.Name) || !hasSavedRowColumns(t) {
		return "", "", false
	}
	return savedFilterID(row["owner_user_id"]), savedFilterID(row["shared_group_id"]), true
}

// savedFilterPriorView returns the prior view of an updated saved-row
// event: the event with OwnerID and GroupID replaced by the Prev*
// values and both Prev* fields cleared. It reports false for any other
// event.
func savedFilterPriorView(e eventbus.Event) (eventbus.Event, bool) {
	if !strings.HasSuffix(e.EventType, ".updated") || e.PrevOwnerID == "" {
		return eventbus.Event{}, false
	}
	isSaved := false
	for _, name := range savedRowTables {
		if e.ResourceType == strings.ToLower(name) {
			isSaved = true
			break
		}
	}
	if !isSaved {
		return eventbus.Event{}, false
	}
	view := e
	view.OwnerID = e.PrevOwnerID
	view.GroupID = e.PrevGroupID
	view.PrevOwnerID = ""
	view.PrevGroupID = ""
	return view, true
}

// savedFilterPriorVisible reports whether the prior view of a saved-row
// update is visible to the subscriber, judging the prior owner and group
// with the visibility rule without refetching.
func (b *schemaBuilder) savedFilterPriorVisible(ctx context.Context, view eventbus.Event) bool {
	row := map[string]any{"owner_user_id": view.OwnerID, "shared_group_id": view.GroupID}
	vis, err := savedFilterRowVisible(ctx, b.groups, row)
	return err == nil && vis
}

// savedFilterEventVisible is the subscription half of the visibility
// rule: an event for a saved filter or board layout reaches whoever may
// see the row before or after the change. The row is refetched by id
// and judged with the subscriber's context; a delete event (the row is
// gone) is judged on the author and shared group the event carries, and
// any other event with no row is dropped. An update that moved the row
// out of a subscriber's reach still reaches them through the prior
// view in gate.admit.
func (b *schemaBuilder) savedFilterEventVisible(ctx context.Context, e eventbus.Event) bool {
	var t ir.TableDef
	found := false
	for _, name := range savedRowTables {
		if e.ResourceType == strings.ToLower(name) {
			t, found = b.s.Tables[name]
			break
		}
	}
	if !found || !hasSavedRowColumns(t) || isPersonalBypass(ctx) {
		return true
	}
	if e.ResourceID == "" || b.ds == nil {
		return false
	}
	row, err := b.ds.GetByID(ctx, t, savedRowColumns(t), e.ResourceID)
	if err != nil {
		return false
	}
	if row == nil {
		if !strings.HasSuffix(e.EventType, ".deleted") || e.OwnerID == "" {
			return false
		}
		row = map[string]any{"owner_user_id": e.OwnerID, "shared_group_id": e.GroupID}
	}
	vis, err := savedFilterRowVisible(ctx, b.groups, row)
	return err == nil && vis
}
