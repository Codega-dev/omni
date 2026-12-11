package main

import (
	"context"
	"fmt"
	"log"
	"time"
)

// Mapping reconciliation: authorization owned by omni, executed by the
// plugin. GroupMappings rows (core, edited by administrators) say which
// external group feeds which omni group and role; the implied membership
// set is the external groups' current members. After any /Groups change
// (via afterGroupsChanged), and in a sweep at startup and every 10
// minutes, the plugin ensures a Memberships row (user, group, role,
// origin = "connection:<name>") for each implied membership, and deletes
// Memberships rows carrying that origin that no mapping implies anymore.
//
// Origin discipline: rows with a null origin (a person granted it — UI,
// AccessRequest, CLI) or another connection's origin are never touched;
// the sync removes only what it created. Removing a user from every
// group leaves the account alone — deactivation is only ever
// active:false (or DELETE). One log line per apply; never tokens or
// emails at info level.

// scimMapping is one GroupMappings row.
type scimMapping struct {
	ID           string  `json:"id"`
	Connection   string  `json:"connection"`
	ExternalID   string  `json:"externalId"`
	ExternalName *string `json:"externalName"`
	GroupID      string  `json:"groupId"`
	GroupRoleID  string  `json:"groupRoleId"`
}

// scimManagedMembership is one Memberships row carrying a sync origin.
type scimManagedMembership struct {
	ID          string `json:"id"`
	UserID      string `json:"userId"`
	GroupID     string `json:"groupId"`
	GroupRoleID string `json:"groupRoleId"`
}

// scimOrigin returns the Memberships.origin value this connection owns.
func scimOrigin(connection string) string { return "connection:" + connection }

// afterGroupsChanged reconciles one connection after a /Groups write
// that stuck. A reconciliation fault is logged, never returned: the
// SCIM write already succeeded, and the sweep retries.
func (e *engine) afterGroupsChanged(ctx context.Context, connection string) {
	if err := e.applySCIMMappings(ctx, connection); err != nil {
		log.Printf("auth: scim reconcile %s: %v", connection, err)
	}
}

// runSCIMSweepLoop reconciles every mapped connection once at startup
// and every 10 minutes after. It stops with ctx (the process's signal
// context in main).
func (e *engine) runSCIMSweepLoop(ctx context.Context) {
	e.sweepSCIMOnce(ctx)
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.sweepSCIMOnce(ctx)
		}
	}
}

func (e *engine) sweepSCIMOnce(ctx context.Context) {
	conns, err := e.scimMappedConnections(ctx)
	if err != nil {
		log.Printf("auth: scim sweep: list connections: %v", err)
		return
	}
	for _, c := range conns {
		if err := e.applySCIMMappings(ctx, c); err != nil {
			log.Printf("auth: scim reconcile %s: %v", c, err)
		}
	}
}

// scimMappedConnections returns the distinct connections that own at
// least one GroupMappings row.
func (e *engine) scimMappedConnections(ctx context.Context) ([]string, error) {
	var out struct {
		GroupMappings []struct {
			Connection string `json:"connection"`
		} `json:"groupMappings"`
	}
	if err := e.resolver.p.Query(ctx,
		`query { groupMappings(limit: 10000) { connection } }`,
		nil, &out); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var conns []string
	for _, m := range out.GroupMappings {
		if m.Connection == "" || seen[m.Connection] {
			continue
		}
		seen[m.Connection] = true
		conns = append(conns, m.Connection)
	}
	return conns, nil
}

// applySCIMMappings converges one connection's managed memberships.
// Exactly one info-level line per apply; counts only, no identities.
func (e *engine) applySCIMMappings(ctx context.Context, connection string) error {
	var mappings struct {
		GroupMappings []scimMapping `json:"groupMappings"`
	}
	if err := e.resolver.p.Query(ctx,
		`query($connection: String!) { groupMappings(filter: { connection: { _eq: $connection } }, limit: 10000) { id externalId groupId groupRoleId } }`,
		map[string]any{"connection": connection}, &mappings); err != nil {
		return fmt.Errorf("fetch mappings: %w", err)
	}
	var groups struct {
		AuthExternalGroups []struct {
			ID         string `json:"id"`
			ExternalID string `json:"externalId"`
		} `json:"authExternalGroups"`
	}
	if err := e.resolver.p.Query(ctx,
		`query($connection: String!) { authExternalGroups(filter: { connection: { _eq: $connection } }, limit: 10000) { id externalId } }`,
		map[string]any{"connection": connection}, &groups); err != nil {
		return fmt.Errorf("fetch external groups: %w", err)
	}
	idByExternal := map[string]string{}
	for _, g := range groups.AuthExternalGroups {
		idByExternal[g.ExternalID] = g.ID
	}
	var members struct {
		AuthExternalGroupMembers []struct {
			ExternalGroupID string `json:"externalGroupId"`
			UserID          string `json:"userId"`
		} `json:"authExternalGroupMembers"`
	}
	if err := e.resolver.p.Query(ctx,
		`query($connection: String!) { authExternalGroupMembers(filter: { connection: { _eq: $connection } }, limit: 10000) { externalGroupId userId } }`,
		map[string]any{"connection": connection}, &members); err != nil {
		return fmt.Errorf("fetch external members: %w", err)
	}
	membersByGroup := map[string][]string{}
	for _, m := range members.AuthExternalGroupMembers {
		if m.UserID == "" {
			continue
		}
		membersByGroup[m.ExternalGroupID] = append(membersByGroup[m.ExternalGroupID], m.UserID)
	}

	// The implied set: (user, group, role) triples.
	type triple struct{ user, group, role string }
	implied := map[triple]bool{}
	for _, mp := range mappings.GroupMappings {
		gid, ok := idByExternal[mp.ExternalID]
		if !ok {
			continue // mapped but never pushed: implies nothing yet.
		}
		for _, uid := range membersByGroup[gid] {
			implied[triple{uid, mp.GroupID, mp.GroupRoleID}] = true
		}
	}

	var managed struct {
		Memberships []scimManagedMembership `json:"memberships"`
	}
	if err := e.resolver.p.Query(ctx,
		`query($origin: String!) { memberships(filter: { origin: { _eq: $origin } }, limit: 10000) { id userId groupId groupRoleId } }`,
		map[string]any{"origin": scimOrigin(connection)}, &managed); err != nil {
		return fmt.Errorf("fetch managed memberships: %w", err)
	}
	ensured, removed := 0, 0
	for _, m := range managed.Memberships {
		if implied[triple{m.UserID, m.GroupID, m.GroupRoleID}] {
			delete(implied, triple{m.UserID, m.GroupID, m.GroupRoleID})
			continue
		}
		var gone map[string]any
		if err := e.resolver.p.Mutate(ctx,
			`mutation($id: ID!) { deleteMemberships(id: $id) }`,
			map[string]any{"id": m.ID}, &gone); err != nil {
			return fmt.Errorf("remove stale membership: %w", err)
		}
		removed++
	}
	for t := range implied {
		var made map[string]any
		if err := e.resolver.p.Mutate(ctx,
			`mutation($userID: UUID!, $groupID: UUID!, $roleID: UUID!, $origin: String!) { createMemberships(input: { userId: $userID, groupId: $groupID, groupRoleId: $roleID, origin: $origin }) { id } }`,
			map[string]any{"userID": t.user, "groupID": t.group, "roleID": t.role, "origin": scimOrigin(connection)}, &made); err != nil {
			if !isConflict(err) {
				return fmt.Errorf("ensure membership: %w", err)
			}
			// Raced with another applier: the row exists, which is
			// the whole goal.
		}
		ensured++
	}
	log.Printf("auth: scim reconcile %s: %d ensured, %d removed", connection, ensured, removed)
	return nil
}
