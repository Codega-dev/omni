package engine

import (
	"context"
	"fmt"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
)

// viewerType is the root viewer field's object: who the caller is.
var viewerType = graphql.NewObject(graphql.ObjectConfig{
	Name:        "Viewer",
	Description: "The authenticated caller.",
	Fields: graphql.Fields{
		"id":   &graphql.Field{Type: graphql.NewNonNull(UUIDScalar), Description: "The caller's Users.id."},
		"kind": &graphql.Field{Type: graphql.String, Description: "human, plugin or service (Users.kind)."},
		"name": &graphql.Field{Type: graphql.String, Description: "Display name (Users.name); null when the account has none."},
	},
})

// ViewerField returns the root query field viewer: the caller's own id,
// kind and name, so a client never has to guess who it is signed in as.
// id and kind come from the request's identity (kind is read from Users
// when the identity does not carry it); name is read from users, the
// Users table, through ds. It returns null for a caller with no user
// identity (an unauthenticated request). It needs
// no grant: a caller may always learn who they are, and it reads only
// the caller's own row.
func ViewerField(ds DataSource, users ir.TableDef) *graphql.Field {
	return &graphql.Field{
		Type:        viewerType,
		Description: "The authenticated caller (id, kind, name); null without a user identity.",
		Resolve: func(p graphql.ResolveParams) (any, error) {
			return viewer(p.Context, ds, users)
		},
	}
}

// viewer resolves the caller's row for ViewerField.
func viewer(ctx context.Context, ds DataSource, users ir.TableDef) (any, error) {
	u, ok := auth.UserFromContext(ctx)
	if !ok || u.ID == "" {
		return nil, nil
	}
	out := map[string]any{"id": u.ID, "kind": u.Kind, "name": nil}
	if ds == nil || users.Name == "" {
		return out, nil
	}
	cols := []string{"id"}
	for _, c := range []string{"name", "kind"} {
		if _, has := users.FieldsByName[c]; has {
			cols = append(cols, c)
		}
	}
	row, err := ds.GetByID(ctx, users, cols, u.ID)
	if err != nil {
		return nil, fmt.Errorf("viewer: read user: %w", err)
	}
	if row == nil {
		return out, nil
	}
	if n, ok := row["name"]; ok && n != nil && fmt.Sprint(n) != "" {
		out["name"] = fmt.Sprint(n)
	}
	if u.Kind == "" {
		if k, ok := row["kind"]; ok && k != nil {
			out["kind"] = fmt.Sprint(k)
		}
	}
	return out, nil
}
