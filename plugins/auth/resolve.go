package main

import (
	"context"
	"fmt"
	"strings"

	"example.com/omni/plugin"
)

// errSSONotAllowed marks a verified identity that resolves to no user and
// is not eligible for auto-create — answered with 403 upstream, never 500.
// Same contract as errSSONotAllowed in cmd/omni/oidc.go.
//
// It carries the NOT_ALLOWED code so the server honours it as a refusal
// instead of treating it as a fault to work around.
var errSSONotAllowed error = &plugin.CodedError{
	Code:    plugin.CodeNotAllowed,
	Message: "auth: no user for identity and auto-create not permitted",
}

// signupRule is one SignupRules row joined to its group's ltree path. An
// empty path/group means the rule is global (NULL group_id).
type signupRule struct {
	effect string // "allow" | "deny"
	path   string // group's ltree path; "" = global
	group  string // group_id; "" = global
	role   string // role_id; "" = none
}

// placement is where an admitted signup is enrolled: a group and the role
// to grant there. An empty group means "allowed, no membership".
type placement struct {
	group string
	role  string
}

// resolveSignup applies deny-overrides across the group hierarchy to rules
// already filtered to the candidate (its domain, its exact address, or
// "*"). An allow at
// group G survives only if no deny sits at G or any ancestor and no global
// deny exists; deny always wins. Mirrors resolveSignup in
// cmd/omni/oidc.go — keep the two in sync until the server delegates here.
func resolveSignup(rules []signupRule) (placements []placement, allowed bool) {
	var denyPaths []string
	for _, r := range rules {
		if r.effect == "deny" {
			denyPaths = append(denyPaths, r.path)
		}
	}
	covered := func(p string) bool {
		for _, d := range denyPaths {
			if pathCovers(d, p) {
				return true
			}
		}
		return false
	}
	for _, r := range rules {
		if r.effect != "allow" || covered(r.path) {
			continue
		}
		placements = append(placements, placement{group: r.group, role: r.role})
		allowed = true
	}
	return placements, allowed
}

// pathCovers reports whether ancestor's ltree path is an ancestor of (or
// equal to) descendant's. An empty ancestor ("" = global) covers
// everything. Labels are dot-separated, so coverage is an exact match or a
// "<ancestor>." prefix. Mirrors pathCovers in cmd/omni/oidc.go.
func pathCovers(ancestor, descendant string) bool {
	if ancestor == "" {
		return true
	}
	return descendant == ancestor || strings.HasPrefix(descendant, ancestor+".")
}

// emailDomain returns the lowercased domain of an email, or "" if
// malformed. Mirrors emailDomain in cmd/omni/oidc.go.
func emailDomain(email string) string {
	at := strings.LastIndex(email, "@")
	if at < 0 {
		return ""
	}
	return strings.ToLower(email[at+1:])
}

// normalizeEmail lowercases and trims an address for challenge scoping and
// the email driver's subject. OIDC emails are matched case-insensitively
// by the server's lookup; challenges must be exact to avoid duplicate
// rows, hence one canonical form here.
func normalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// Resolver links verified identities to core Users rows through omni's
// GraphQL API — the plugin reads and writes exactly like any other
// client, so permissions, scoping, auditing, and events all apply. It
// never touches Postgres directly (docs/kb/plugins.md:353).
type Resolver struct {
	p *plugin.Plugin
}

// NewResolver builds a Resolver backed by p's GraphQL client.
func NewResolver(p *plugin.Plugin) *Resolver {
	return &Resolver{p: p}
}

/// FindOrLink resolves id to the Users row to mint a bearer for, trying in
// order: an existing (provider, subject) link; an existing user with the
// same email (linked on first sign-in); auto-create when the DB signup
// policy admits the email's domain or exact address. Otherwise
// errSSONotAllowed. Mirrors findOrLink in cmd/omni/oidc.go — same order,
// same gating.
//
// Linking by email is the risky step: it hands an existing account to
// whoever the provider says owns the address. It runs only for providers
// trusted to say so (id.LinkByEmail), never for a plugin service account,
// and never for a member of the root group, whose sign-in methods change
// only deliberately.
func (r *Resolver) FindOrLink(ctx context.Context, id VerifiedIdentity) (userID, kind string, err error) {
	if id.Subject == "" || id.Email == "" || !id.EmailVerified {
		return "", "", errSSONotAllowed
	}
	id.Email = normalizeEmail(id.Email)

	// 1. Already linked on the stable (provider, subject) pair.
	var linked struct {
		OAuthIdentities []struct {
			User struct {
				ID   string `json:"id"`
				Kind string `json:"kind"`
			} `json:"user"`
		} `json:"oAuthIdentities"`
	}
	if qerr := r.p.Query(ctx,
		`query($provider: String!, $subject: String!) {
			oAuthIdentities(filter: { provider: { _eq: $provider }, subject: { _eq: $subject } }) { user { id kind } }
		}`,
		map[string]any{"provider": id.Provider, "subject": id.Subject}, &linked); qerr != nil {
		return "", "", fmt.Errorf("auth: identity lookup: %w", qerr)
	}
	if len(linked.OAuthIdentities) > 0 {
		u := linked.OAuthIdentities[0].User
		return u.ID, u.Kind, nil
	}

	// 2. Existing user with this email: link the identity on first sign-in.
	var byEmail struct {
		Users []struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
		} `json:"users"`
	}
	if qerr := r.p.Query(ctx,
		`query($email: String!) { users(filter: { email: { _eq: $email } }) { id kind } }`,
		map[string]any{"email": id.Email}, &byEmail); qerr != nil {
		return "", "", fmt.Errorf("auth: user lookup: %w", qerr)
	}
	if len(byEmail.Users) > 0 {
		u := byEmail.Users[0]
		if !id.LinkByEmail || u.Kind != "human" {
			return "", "", errSSONotAllowed
		}
		root, rerr := r.inRootGroup(ctx, u.ID)
		if rerr != nil {
			return "", "", rerr
		}
		if root {
			return "", "", errSSONotAllowed
		}
		if lerr := r.linkIdentity(ctx, u.ID, id); lerr != nil {
			return "", "", lerr
		}
		return u.ID, u.Kind, nil
	}

	// 3. No user: consult the DB signup policy (deny-overrides over the
	// group tree). The surviving allow rules name where the new user is
	// enrolled.
	domain := emailDomain(id.Email)
	if domain == "" {
		return "", "", errSSONotAllowed
	}
	rules, ferr := r.fetchSignupRules(ctx, domain, id.Email)
	if ferr != nil {
		return "", "", ferr
	}
	placements, allowed := resolveSignup(rules)
	if !allowed {
		return "", "", errSSONotAllowed
	}
	var created struct {
		CreateUsers *struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
		} `json:"createUsers"`
	}
	if merr := r.p.Mutate(ctx,
		`mutation($email: String!) { createUsers(input: { email: $email }) { id kind } }`,
		map[string]any{"email": id.Email}, &created); merr != nil {
		return "", "", fmt.Errorf("auth: create user: %w", merr)
	}
	if created.CreateUsers == nil {
		return "", "", fmt.Errorf("auth: create user: empty response")
	}
	u := created.CreateUsers
	if lerr := r.linkIdentity(ctx, u.ID, id); lerr != nil {
		return "", "", lerr
	}
	r.enrollPlacements(ctx, u.ID, placements)
	return u.ID, u.Kind, nil
}

// inRootGroup reports whether userID holds any membership in the root
// "system" group.
func (r *Resolver) inRootGroup(ctx context.Context, userID string) (bool, error) {
	var out struct {
		Memberships []struct {
			Group *struct {
				Path string `json:"path"`
			} `json:"group"`
		} `json:"memberships"`
	}
	if err := r.p.Query(ctx,
		`query($userID: UUID!) { memberships(filter: { userId: { _eq: $userID } }) { group { path } } }`,
		map[string]any{"userID": userID}, &out); err != nil {
		return false, fmt.Errorf("auth: membership lookup: %w", err)
	}
	for _, m := range out.Memberships {
		if m.Group != nil && m.Group.Path == rootGroupPath {
			return true, nil
		}
	}
	return false, nil
}

// rootGroupPath is the path of the root group bootstrap seeds; members of
// it are never linked by email. Mirrors rootGroupPath in cmd/omni.
const rootGroupPath = "system"

// linkIdentity records the (provider, subject) → user link. The engine's
// unique constraint makes this idempotent under redelivery; a conflict is
// success, not an error.
func (r *Resolver) linkIdentity(ctx context.Context, userID string, id VerifiedIdentity) error {
	var out struct {
		CreateOAuthIdentities *struct {
			ID string `json:"id"`
		} `json:"createOAuthIdentities"`
	}
	if err := r.p.Mutate(ctx,
		`mutation($userID: UUID!, $provider: String!, $subject: String!, $email: String) {
			createOAuthIdentities(input: { userId: $userID, provider: $provider, subject: $subject, email: $email }) { id }
		}`,
		map[string]any{"userID": userID, "provider": id.Provider, "subject": id.Subject, "email": id.Email}, &out); err != nil {
		// Already linked by a racing sign-in: the unique
		// (provider, subject) pair converged — treat as success.
		if strings.Contains(strings.ToLower(err.Error()), "unique") ||
			strings.Contains(strings.ToLower(err.Error()), "conflict") ||
			strings.Contains(strings.ToLower(err.Error()), "duplicate") {
			return nil
		}
		return fmt.Errorf("auth: link identity: %w", err)
	}
	return nil
}

// fetchSignupRules returns every SignupRules row matching the candidate —
// the row's domain equals the candidate's domain, the candidate's exact
// address, or the "*" wildcard — with its group's ltree path and role for
// hierarchy resolution. One unfiltered list, filtered client-side: rule
// sets are small, and a single query shape survives engine
// filter-dialect drift.
func (r *Resolver) fetchSignupRules(ctx context.Context, domain, address string) ([]signupRule, error) {
	var out struct {
		SignupRules []struct {
			Effect string  `json:"effect"`
			Domain string  `json:"domain"`
			RoleID *string `json:"roleId"`
			Group  *struct {
				ID   string `json:"id"`
				Path string `json:"path"`
			} `json:"group"`
		} `json:"signupRules"`
	}
	if err := r.p.Query(ctx, `{ signupRules { effect domain roleId group { id path } } }`,
		nil, &out); err != nil {
		return nil, fmt.Errorf("auth: fetch signup rules: %w", err)
	}
	var rules []signupRule
	for _, row := range out.SignupRules {
		if !signupRuleMatches(domain, address, row.Domain) {
			continue
		}
		sr := signupRule{effect: row.Effect}
		if row.Group != nil {
			sr.group, sr.path = row.Group.ID, row.Group.Path
		}
		if row.RoleID != nil {
			sr.role = *row.RoleID
		}
		rules = append(rules, sr)
	}
	return rules, nil
}

// signupRuleMatches reports whether a SignupRules row's domain admits the
// candidate: its domain, its exact address, or the "*" wildcard. The
// server-side fetch in cmd/omni/oidc.go expresses the same predicate in
// SQL (`s.domain = $1 OR s.domain = '*' OR s.domain = $2`) — keep the two
// in sync.
func signupRuleMatches(domain, address, row string) bool {
	return row == domain || row == "*" || row == address
}

// enrollPlacements adds a Memberships row per placement naming a group
// and a role, de-duplicated. A global allow (empty group) grants no
// membership; a group allow missing a role is skipped —
// Memberships requires a role — rather than failing the login.
func (r *Resolver) enrollPlacements(ctx context.Context, userID string, placements []placement) {
	seen := map[string]bool{}
	for _, pl := range placements {
		if pl.group == "" || pl.role == "" {
			continue
		}
		key := pl.group + "/" + pl.role
		if seen[key] {
			continue
		}
		seen[key] = true
		var out map[string]any
		_ = r.p.Mutate(ctx,
			`mutation($userID: UUID!, $groupID: UUID!, $roleID: UUID!) {
				createMemberships(input: { userId: $userID, groupId: $groupID, groupRoleId: $roleID }) { id }
			}`,
			map[string]any{"userID": userID, "groupID": pl.group, "roleID": pl.role}, &out)
	}
}
