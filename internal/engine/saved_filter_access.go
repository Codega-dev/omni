package engine

import (
	"context"
	"fmt"
	"sort"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/permissions"
)

// savedFilterAccessGroupType is one group the caller can see shared
// filters in, with what the caller may do there.
var savedFilterAccessGroupType = graphql.NewObject(graphql.ObjectConfig{
	Name:        "SavedTreeFilterAccessGroup",
	Description: "A group whose shared saved tree filters the caller sees, and what the caller may do there.",
	Fields: graphql.Fields{
		"id":        &graphql.Field{Type: graphql.NewNonNull(UUIDScalar)},
		"name":      &graphql.Field{Type: graphql.String},
		"canShare":  &graphql.Field{Type: graphql.NewNonNull(graphql.Boolean), Description: "The caller may share their own filters into this group (it is in their Visible set)."},
		"canCurate": &graphql.Field{Type: graphql.NewNonNull(graphql.Boolean), Description: "The caller is a curator here: write on sharedfilters reaches this group."},
	},
})

// savedFilterAccessType is the root savedTreeFilterAccess object.
var savedFilterAccessType = graphql.NewObject(graphql.ObjectConfig{
	Name:        "SavedTreeFilterAccess",
	Description: "What the caller may do with shared saved tree filters, per group. Reports the enforced rules; grants nothing.",
	Fields: graphql.Fields{
		"groups": &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(savedFilterAccessGroupType)))},
	},
})

// SavedTreeFilterAccessField returns the root query field
// savedTreeFilterAccess, which drives client UI the way
// effectivePermission does: one entry per group in the caller's
// Visible or Ancestors set (every group whose shared filters the caller
// sees), ordered by path, with canShare (SavedFilterCanShare) and
// canCurate (SavedFilterIsCurator at the group's path). Those are the
// same two functions the SavedTreeFilters write hooks call, so the
// report and the enforcement cannot drift. It reports; it grants
// nothing. A caller with no user identity gets an empty list.
//
// **invariant:** the report names (id and name) exactly the caller's
// Visible ∪ Ancestors groups: their own groups and the groups above
// them, root included. It reads them hook-free on purpose, so it needs
// no read grant on groups. It never names a group outside that set.
//
// groups is the Groups table, read through ds for each group's name and
// path; resolver and perms are the engine's own (nil perms: nobody is a
// curator).
func SavedTreeFilterAccessField(ds DataSource, groups ir.TableDef, resolver GroupResolver, perms *permissions.Engine) *graphql.Field {
	return &graphql.Field{
		Type:        graphql.NewNonNull(savedFilterAccessType),
		Description: "Groups whose shared saved tree filters the caller sees, with canShare and canCurate. Empty without a user identity.",
		Resolve: func(p graphql.ResolveParams) (any, error) {
			list, err := savedTreeFilterAccess(p.Context, ds, groups, resolver, perms)
			if err != nil {
				return nil, err
			}
			return map[string]any{"groups": list}, nil
		},
	}
}

// savedTreeFilterAccess builds the groups list for
// SavedTreeFilterAccessField.
//
// **invariant:** the report names (id and name) exactly the caller's
// Visible ∪ Ancestors groups: their own groups and the groups above
// them, root included. It reads them hook-free on purpose, so it needs
// no read grant on groups. It never names a group outside that set.
func savedTreeFilterAccess(ctx context.Context, ds DataSource, groups ir.TableDef, resolver GroupResolver, perms *permissions.Engine) ([]any, error) {
	out := []any{}
	u, ok := auth.UserFromContext(ctx)
	if !ok || u.ID == "" || ds == nil || groups.Name == "" {
		return out, nil
	}
	set, err := savedFilterGroups(ctx, resolver)
	if err != nil {
		return nil, fmt.Errorf("savedTreeFilterAccess: resolve groups: %w", err)
	}
	reach := savedFilterReach(set)
	if len(reach) == 0 {
		return out, nil
	}
	ids := make([]any, 0, len(reach))
	for _, g := range reach {
		ids = append(ids, g)
	}
	rows, err := ds.LookupByIDs(ctx, groups, []string{"id", "name", "path"}, ids)
	if err != nil {
		return nil, fmt.Errorf("savedTreeFilterAccess: read groups: %w", err)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		return groupPathString(rows[i]["path"]) < groupPathString(rows[j]["path"])
	})
	for _, row := range rows {
		id := savedFilterID(row["id"])
		curate, err := SavedFilterIsCurator(ctx, perms, groupPathString(row["path"]))
		if err != nil {
			return nil, fmt.Errorf("savedTreeFilterAccess: curator check: %w", err)
		}
		var name any
		if n := row["name"]; n != nil {
			name = fmt.Sprint(n)
		}
		out = append(out, map[string]any{
			"id":        id,
			"name":      name,
			"canShare":  SavedFilterCanShare(ctx, set, id),
			"canCurate": curate,
		})
	}
	return out, nil
}

// groupPathString renders a Groups.path value as ltree text ("" for
// null), whichever way the source scanned it.
func groupPathString(v any) string {
	switch p := v.(type) {
	case nil:
		return ""
	case string:
		return p
	case []byte:
		return string(p)
	}
	return fmt.Sprint(v)
}
