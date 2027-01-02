package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/permissions"
)

// Limited API keys: a key a person makes for a program, that can do less than
// they can. ApiKeys.limits holds what (keyLimits); apiKeyLookup turns it into
// auth.User.Limit, and the permission engine and the group sets hold the caller to it.

// keyLimits is ApiKeys.limits as stored.
type keyLimits struct {
	Roles  []string `json:"roles"`            // role templates, "<plugin>/<role>"
	Groups []string `json:"groups,omitempty"` // group ids; none = wherever the owner may
}

// limitOf reads a stored limit for a request. A limit that cannot be read limits
// to nothing: the key was made to do less than its owner.
func limitOf(ctx context.Context, db registrationDB, raw string) *auth.Limit {
	if raw == "" || raw == "null" {
		return nil
	}
	var stored keyLimits
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return &auth.Limit{}
	}
	limit := &auth.Limit{Roles: stored.Roles}
	if len(stored.Groups) > 0 {
		limit.InGroups = true
		// A group that is gone leaves the list, and an empty list allows nothing.
		if err := db.QueryRow(ctx, `SELECT COALESCE(array_agg(path::text), '{}') FROM groups WHERE id::text = ANY($1) AND path IS NOT NULL`,
			stored.Groups).Scan(&limit.Groups); err != nil {
			limit.Groups = nil
		}
	}
	return limit
}

// engineLimit reads the caller's limit for the permission engine.
func engineLimit(ctx context.Context) *permissions.Limit {
	u, _ := auth.UserFromContext(ctx)
	if u.Limit == nil {
		return nil
	}
	return &permissions.Limit{Roles: u.Limit.Roles, InGroups: u.Limit.InGroups, Groups: u.Limit.Groups}
}

// resolveCeiling is the permissions.CeilingResolver over Postgres. It goes by
// GroupRoles.template, which only the server writes, and not by a role's name:
// whoever may name a role could otherwise widen other people's keys.
func resolveCeiling(pool *pgxpool.Pool) permissions.CeilingResolver {
	return func(ctx context.Context, templates []string, resource, action string) (bool, error) {
		var allowed bool
		err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM grouproles gr JOIN rolepermissions rp ON rp.group_role_id = gr.id
				WHERE gr.template = ANY($1) AND rp.resource = $2 AND rp.action = $3 AND rp.effect = 'allow'
				  AND (rp.conditions IS NULL OR rp.conditions::text = 'null'))`,
			templates, resource, action).Scan(&allowed)
		return allowed, err
	}
}

// cutToLimit leaves of set the groups that a limited caller's key reaches.
func cutToLimit(ctx context.Context, pool *pgxpool.Pool, limit *auth.Limit, set engine.GroupSet) (engine.GroupSet, error) {
	if limit == nil || !limit.InGroups {
		return set, nil
	}
	rows, err := pool.Query(ctx, `SELECT id::text, path::text FROM groups WHERE id::text = ANY($1) AND path IS NOT NULL`, set.Visible)
	if err != nil {
		return engine.GroupSet{}, err
	}
	defer rows.Close()
	inside := map[string]bool{}
	for rows.Next() {
		var id, path string
		if err := rows.Scan(&id, &path); err != nil {
			return engine.GroupSet{}, err
		}
		inside[id] = limit.Reaches(path)
	}
	if err := rows.Err(); err != nil {
		return engine.GroupSet{}, err
	}
	keep := func(ids []string) []string {
		out := []string{}
		for _, id := range ids {
			if inside[id] {
				out = append(out, id)
			}
		}
		return out
	}
	return engine.GroupSet{Direct: keep(set.Direct), Visible: keep(set.Visible), Ancestors: []string{}}, nil
}

// callerGroupsSQL lists the groups a relayed call names its caller a member of.
// With a limit's paths in $2 it is those inside them, and the limit's own groups
// that a membership above them reaches.
const callerGroupsSQL = `
SELECT DISTINCT g.id::text
FROM memberships m
JOIN groups mg ON mg.id = m.group_id
JOIN groups g ON g.id = mg.id OR ($2::text[] IS NOT NULL AND g.path::text = ANY($2) AND mg.path @> g.path)
WHERE m.user_id = $1
  AND ($2::text[] IS NULL OR g.path <@ ANY($2::text[]::ltree[]))`

// callerGroupPaths is callerGroupsSQL's $2 for a caller: nil when no limit applies.
func callerGroupPaths(ctx context.Context) []string {
	if u, ok := auth.UserFromContext(ctx); ok && u.Limit != nil && u.Limit.InGroups {
		return append([]string{}, u.Limit.Groups...)
	}
	return nil
}

const (
	keyDefaultDays = 90
	keyMaxDays     = 365
	keyMaxName     = 200
)

// makeKeyRequest is the body of POST /auth/keys.
type makeKeyRequest struct {
	Name   string   `json:"name"`
	Days   int      `json:"expires_in_days"`
	Roles  []string `json:"roles"`
	Groups []string `json:"groups"`
}

// check reports what is wrong with the request, for the person who made it.
func (m *makeKeyRequest) check() error {
	m.Name = strings.TrimSpace(m.Name)
	if m.Days == 0 {
		m.Days = keyDefaultDays
	}
	switch {
	case m.Name == "":
		return errors.New("name says what the key is for, and is missing")
	case utf8.RuneCountInString(m.Name) > keyMaxName:
		return fmt.Errorf("name is longer than %d characters", keyMaxName)
	case m.Days < 1 || m.Days > keyMaxDays:
		return fmt.Errorf("expires_in_days is not between 1 and %d", keyMaxDays)
	case len(m.Roles) == 0:
		return errors.New("roles says what the key may do at most, and is missing")
	case len(m.Roles) > 50 || len(m.Groups) > 200:
		return errors.New("too many roles or groups")
	}
	return nil
}

// makeKey serves POST /auth/keys: a key for the caller themselves, held to roles
// and, when given, to groups. The key is in the answer and nowhere else.
func (s selfService) makeKey(w http.ResponseWriter, r *http.Request) {
	u, ok := s.caller(r)
	if !ok {
		http.Error(w, "self-service is for signed-in people", http.StatusForbidden)
		return
	}
	var m makeKeyRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&m); err != nil {
		http.Error(w, "the body is not the JSON this expects", http.StatusBadRequest)
		return
	}
	k, raw, err := s.issueOwn(r.Context(), u, m, r.RemoteAddr)
	var wrong wrongKey
	if errors.As(err, &wrong) {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err != nil {
		s.failed(w, "make a key", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(struct {
		ownKey
		Key string `json:"key"`
	}{k, raw})
}

// wrongKey is what is wrong with a makeKeyRequest, for the person who made it.
type wrongKey string

func (e wrongKey) Error() string { return string(e) }

// issueOwn makes a key for u as m says; raw is the key, which is stored nowhere.
//
// **invariant:** such a key always has a limit. A key that may do all its owner
// may comes from signing in, or from the operator's `omni apikey`.
// **On error:** a wrongKey when m asks for what cannot be.
func (s selfService) issueOwn(ctx context.Context, u auth.User, m makeKeyRequest, ip string) (k ownKey, raw string, err error) {
	if err := m.check(); err != nil {
		return ownKey{}, "", wrongKey(err.Error())
	}
	var unknown []string
	if err := s.db.QueryRow(ctx, `
		SELECT COALESCE(array_agg(want), '{}') FROM unnest($1::text[]) AS want
		WHERE NOT EXISTS (SELECT 1 FROM grouproles WHERE template = want)`, m.Roles).Scan(&unknown); err != nil {
		return ownKey{}, "", fmt.Errorf("check its roles: %w", err)
	}
	if len(unknown) > 0 {
		return ownKey{}, "", wrongKey("no role template " + strings.Join(unknown, ", "))
	}
	// Only a group that a membership reaches: naming another would give a key that
	// opens nothing, and the answer would tell that the group exists.
	if err := s.db.QueryRow(ctx, `
		SELECT COALESCE(array_agg(want), '{}') FROM unnest($1::text[]) AS want
		WHERE NOT EXISTS (
			SELECT 1 FROM memberships mb JOIN groups mg ON mg.id = mb.group_id JOIN groups g ON mg.path @> g.path
			WHERE mb.user_id = $2::uuid AND g.id::text = want)`, m.Groups, u.ID).Scan(&unknown); err != nil {
		return ownKey{}, "", fmt.Errorf("check its groups: %w", err)
	}
	if len(unknown) > 0 {
		return ownKey{}, "", wrongKey("you are in no group " + strings.Join(unknown, ", "))
	}
	raw, hash, err := auth.GenerateAPIKey()
	if err != nil {
		return ownKey{}, "", err
	}
	limits := keyLimits{Roles: m.Roles, Groups: m.Groups}
	stored, err := json.Marshal(limits)
	if err != nil {
		return ownKey{}, "", err
	}
	k = ownKey{Name: m.Name, Limits: &limits}
	if err := s.db.QueryRow(ctx, `
		INSERT INTO apikeys (user_id, key_hash, name, limits, expires_at)
		VALUES ($1::uuid, $2, $3, $4::jsonb, now() + make_interval(days => $5))
		RETURNING id::text, created_at, expires_at`, u.ID, hash, m.Name, string(stored), m.Days).Scan(&k.ID, &k.CreatedAt, &k.ExpiresAt); err != nil {
		return ownKey{}, "", fmt.Errorf("store it: %w", err)
	}
	auditAdmin(ctx, s.db, s.log, adminAuditEvent{Action: "apikey.issue", ResourceType: "apikeys", ResourceID: k.ID,
		Message: m.Name + " (at most " + strings.Join(m.Roles, ", ") + ", " + strconv.Itoa(m.Days) + " days)",
		Source:  "auth", RequestIP: ip, ActorID: u.ID, ActorKind: u.Kind})
	return k, raw, nil
}

func (s selfService) failed(w http.ResponseWriter, what string, err error) {
	if s.log != nil {
		s.log.Error("own keys: "+what, "err", err)
	}
	http.Error(w, "internal error", http.StatusInternalServerError)
}

// keyUsedEvery is how far behind ApiKeys.last_used may be: a program that calls
// all day writes a few rows an hour, not one a request.
const keyUsedEvery = 10 * time.Minute

// noteKeyUse records that a key was used. It is for a person looking at their list
// of keys, so a failure does not fail the request.
func noteKeyUse(ctx context.Context, db registrationDB, keyID string) {
	_, _ = db.Exec(ctx, `UPDATE apikeys SET last_used = now() WHERE id::text = $1`, keyID)
}
