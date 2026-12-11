package main

import (
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/internal/auth"

	"github.com/graphql-go/graphql"
)

func ensurePersonalGroupField(pool *pgxpool.Pool) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(graphql.ID),
		Args: graphql.FieldConfigArgument{
			"groupId": &graphql.ArgumentConfig{Type: graphql.ID},
		},
		Resolve: func(p graphql.ResolveParams) (any, error) {
			u, ok := auth.UserFromContext(p.Context)
			if !ok || u.Kind != "human" {
				return nil, fmt.Errorf("ensurePersonalGroup: caller must be a person")
			}

			targetID := ""
			if v, ok := p.Args["groupId"]; ok && v != nil {
				targetID = fmt.Sprint(v)
			}

			if targetID == "" {
				gs, err := groupResolver(pool)(p.Context)
				if err != nil {
					return nil, err
				}
				bg := resolveBillingGroupID(p.Context, pool, u.ID, gs.Direct)
				if bg == "" {
					return nil, fmt.Errorf("ensurePersonalGroup: no billing group")
				}
				targetID = bg
			} else {
				gs, err := groupResolver(pool)(p.Context)
				if err != nil {
					return nil, err
				}
				visible := map[string]bool{}
				for _, g := range gs.Visible {
					visible[g] = true
				}
				if !visible[targetID] {
					return nil, fmt.Errorf("ensurePersonalGroup: group is not visible")
				}
			}

			var path string
			if err := pool.QueryRow(p.Context,
				`SELECT path::text FROM groups WHERE id = $1::uuid`, targetID).Scan(&path); err != nil {
				return nil, err
			}
			if path == rootGroupPath {
				return nil, fmt.Errorf("ensurePersonalGroup: group is not in an org")
			}

			var orgPath string
			if strings.HasPrefix(path, rootGroupPath+".") {
				parts := strings.Split(path, ".")
				if len(parts) < 2 {
					return nil, fmt.Errorf("ensurePersonalGroup: group is not in an org")
				}
				orgPath = parts[0] + "." + parts[1]
			} else {
				parts := strings.Split(path, ".")
				orgPath = parts[0]
			}

			var orgID string
			if err := pool.QueryRow(p.Context,
				`SELECT id::text FROM groups WHERE path = $1::ltree`, orgPath).Scan(&orgID); err != nil {
				return nil, err
			}

			var name *string
			var email string
			if err := pool.QueryRow(p.Context,
				`SELECT name, email FROM users WHERE id = $1::uuid`, u.ID).Scan(&name, &email); err != nil {
				return nil, err
			}
			displayName := email
			if name != nil && strings.TrimSpace(*name) != "" {
				displayName = *name
			}

			newID := uuid.NewString()
			label := strings.ReplaceAll(newID, "-", "_")
			newPath := orgPath + "." + label

			_, err := pool.Exec(p.Context, `
				INSERT INTO groups (id, name, kind, path, owner_user_id, org_id)
				VALUES ($1::uuid, $2, 'personal', $3::ltree, $4::uuid, $5::uuid)
				ON CONFLICT (owner_user_id, org_id) DO NOTHING`,
				newID, displayName, newPath, u.ID, orgID)
			if err != nil {
				return nil, err
			}

			var id string
			if err := pool.QueryRow(p.Context,
				`SELECT id::text FROM groups WHERE owner_user_id = $1::uuid AND org_id = $2::uuid`,
				u.ID, orgID).Scan(&id); err != nil {
				return nil, err
			}
			return id, nil
		},
	}
}

