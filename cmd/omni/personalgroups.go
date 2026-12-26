package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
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

			var path, targetKind string
			var targetOrgID *string
			if err := pool.QueryRow(p.Context,
				`SELECT path::text, kind, org_id::text FROM groups WHERE id = $1::uuid`, targetID).
				Scan(&path, &targetKind, &targetOrgID); err != nil {
				return nil, err
			}

			var orgPath, orgID string
			if path == rootGroupPath {
				// The root group is its own org: the personal group is a
				// direct child of system.
				orgPath, orgID = rootGroupPath, targetID
			} else if targetKind == "personal" {
				// The target is itself a personal group: its org is the
				// one it was created in, never the path shape.
				if targetOrgID == nil || *targetOrgID == "" {
					return nil, fmt.Errorf("ensurePersonalGroup: personal group has no org")
				}
				orgID = *targetOrgID
				if err := pool.QueryRow(p.Context,
					`SELECT path::text FROM groups WHERE id = $1::uuid`, orgID).Scan(&orgPath); err != nil {
					return nil, err
				}
			} else {
				// A group at or under a personal group: resolve the org
				// from that personal group's org_id, not from the path.
				var ancestorOrgID *string
				err := pool.QueryRow(p.Context,
					`SELECT org_id::text FROM groups WHERE kind = 'personal' AND path @> $1::ltree ORDER BY nlevel(path) DESC LIMIT 1`, path).
					Scan(&ancestorOrgID)
				if err == nil && ancestorOrgID != nil && *ancestorOrgID != "" {
					orgID = *ancestorOrgID
					if err := pool.QueryRow(p.Context,
						`SELECT path::text FROM groups WHERE id = $1::uuid`, orgID).Scan(&orgPath); err != nil {
						return nil, err
					}
				} else if !errors.Is(err, pgx.ErrNoRows) {
					return nil, err
				} else {
					if strings.HasPrefix(path, rootGroupPath+".") {
						parts := strings.Split(path, ".")
						orgPath = parts[0] + "." + parts[1]
					} else {
						parts := strings.Split(path, ".")
						orgPath = parts[0]
					}
					if err := pool.QueryRow(p.Context,
						`SELECT id::text FROM groups WHERE path = $1::ltree`, orgPath).Scan(&orgID); err != nil {
						return nil, err
					}
				}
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
