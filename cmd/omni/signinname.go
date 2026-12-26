package main

import (
	"context"
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5"

	"example.com/omni/internal/auth"
)

// fillNameSQL names a person's account that has no name. The condition is part of
// the write, so a name somebody gives the account at the same moment stays.
const fillNameSQL = `UPDATE users SET name = $2
      WHERE id = $1::uuid AND kind = 'human' AND NOT disabled AND (name IS NULL OR name !~ '[^[:space:]]')
  RETURNING id::text`

// fillEmptyName gives user the name its sign-in provider knows it by, when the
// account has none. It runs for new and existing accounts, after the sign-in
// has succeeded, and a failure is logged and does not undo the sign-in.
//
// A signing flow does not come through here: a proof changes no account, and a
// name must not first appear on the signature it is printed on.
//
// **Requires:** names from an ID token that passed every check of the sign-in.
// **invariant:** a name that is there is never changed, whoever set it, so what a
// person calls themself at the provider later changes nothing here.
// **Ensures:** a change is in the audit trail as an update of the account, with
// the provider it came from.
func (h *oidcHandler) fillEmptyName(r *http.Request, user auth.User, provider string, names auth.ProfileNames) {
	name := names.Display()
	if name == "" || h.pool == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), auditDBTimeout)
	defer cancel()
	var id string
	err := h.pool.QueryRow(ctx, fillNameSQL, user.ID, name).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return
	}
	if err != nil {
		h.log.Error("oidc: the account's name was not filled in", "err", err)
		return
	}
	auditAdmin(ctx, h.pool, h.log, adminAuditEvent{Action: "update", ResourceType: "users", ResourceID: id,
		Before: map[string]any{"name": nil}, After: map[string]any{"name": name},
		Message: "name taken from the sign-in provider " + provider + "; the account had none",
		Source:  "auth", RequestIP: r.RemoteAddr, ActorID: user.ID, ActorKind: user.Kind})
}
