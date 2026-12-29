package main

import (
	"context"
	"errors"
	"log"

	"example.com/omni-plugin-search/internal/db"
	"example.com/omni/plugin"
)

// seer is who sees which repo, for the caller of ctx.
//
// A repo's owner says it in one of two ways when it registers the repo:
// allowed_groups, whose members see it, or read_grant, a handler and a group:
// whoever may invoke that handler for that group sees it. A plugin that already
// decides who reads its things with omni's grants names the grant, so that the
// index follows it: a role held in a group above counts, and a member of the group
// without the role does not.
//
// **Ensures:** a grant is asked about once per request, as the caller.
// **On a question omni does not answer:** the repo is not seen, and the error is
// logged.
func (s *server) seer(ctx context.Context) func(db.Repo) bool {
	id, hasID := plugin.IdentityFromContext(ctx)
	asked := map[[2]string]bool{}
	return func(r db.Repo) bool {
		if r.ReadHandler == "" {
			return callerCanSee(r.AllowedGroups, id.GroupIDs, hasID)
		}
		if s.mayInvoke == nil {
			return false
		}
		grant := [2]string{r.ReadHandler, r.ReadGroup}
		ok, known := asked[grant]
		if !known {
			var err error
			ok, err = s.mayInvoke(ctx, r.ReadHandler, r.ReadGroup)
			if err != nil {
				ok = false
				if !errors.Is(err, plugin.ErrNoCaller) {
					log.Printf("search: who sees %q: %v", r.RepoID, err)
				}
			}
			asked[grant] = ok
		}
		return ok
	}
}
