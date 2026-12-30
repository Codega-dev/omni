package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"example.com/omni/internal/auth"
)

// Revocation. A session token (JWT) carries the user's permission_version
// at mint time, and the authenticator rejects it once the stored version
// moves; an account flagged disabled authenticates nowhere. The version
// moves whenever the user's grants change (grantVersionTriggerSQL) and when
// the user signs out everywhere. API keys are rows, revoked by deletion.
//
// Both columns read through to_jsonb(u), which yields NULL instead of an
// error when a column does not exist yet: a server running ahead of its
// schema (SCHEMA_AUTO_MIGRATE=off, change parked) keeps working, with
// version 0 and nobody disabled, exactly as before the columns existed.

var (
	errAccountDisabled = errors.New("auth: account is disabled")
	errAccountGone     = errors.New("auth: account no longer exists")
)

// accountStateSQL reads one user's revocation state, tolerating absent
// columns (see above).
const accountStateSQL = `
SELECT COALESCE((to_jsonb(u)->>'permission_version')::int, 0),
       COALESCE((to_jsonb(u)->>'disabled')::bool, false)
  FROM users u
 WHERE u.id = $1::uuid`

// notDisabledSQL is the predicate key lookups add for the joined users row u.
const notDisabledSQL = `NOT COALESCE((to_jsonb(u)->>'disabled')::bool, false)`

// accountState returns userID's current permission version, refusing a
// disabled or deleted account.
func accountState(ctx context.Context, db adminAuditDB, userID string) (int, error) {
	var version int
	var disabled bool
	err := db.QueryRow(ctx, accountStateSQL, userID).Scan(&version, &disabled)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return 0, errAccountGone
	case err != nil:
		return 0, fmt.Errorf("auth: account state: %w", err)
	case disabled:
		return 0, errAccountDisabled
	}
	return version, nil
}

// versionLookup is the authenticator's staleness check for session tokens:
// the stored version, or an error for a disabled or deleted account.
func versionLookup(db adminAuditDB) auth.VersionLookup {
	return func(ctx context.Context, userID string) (int, error) {
		return accountState(ctx, db, userID)
	}
}

// grantVersionTriggerSQL bumps permission_version for every user whose
// effective grants a row change can affect: the member on a memberships
// change, every holder of a role when the role or its permissions change,
// and every member of a re-parented or deleted group's subtree. A trigger
// rather than an engine hook so no write path (GraphQL, the server's own
// SQL, a plugin) can miss it; schema migration neither manages nor drops
// triggers.
const grantVersionTriggerSQL = `
CREATE OR REPLACE FUNCTION omni_bump_grant_version() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
  roles uuid[] := '{}';
  people uuid[] := '{}';
BEGIN
  IF TG_TABLE_NAME = 'memberships' THEN
    IF TG_OP <> 'INSERT' THEN people := people || OLD.user_id; END IF;
    IF TG_OP <> 'DELETE' THEN people := people || NEW.user_id; END IF;
  ELSIF TG_TABLE_NAME = 'grouproles' THEN
    IF TG_OP <> 'INSERT' THEN roles := roles || OLD.id; END IF;
    IF TG_OP <> 'DELETE' THEN roles := roles || NEW.id; END IF;
  ELSIF TG_TABLE_NAME = 'rolepermissions' THEN
    IF TG_OP <> 'INSERT' THEN roles := roles || OLD.group_role_id; END IF;
    IF TG_OP <> 'DELETE' THEN roles := roles || NEW.group_role_id; END IF;
  ELSIF TG_TABLE_NAME = 'groups' AND TG_OP = 'UPDATE' THEN
    SELECT coalesce(array_agg(DISTINCT m.user_id), '{}') INTO people
      FROM memberships m JOIN groups g ON g.id = m.group_id
     WHERE (OLD.path IS NOT NULL AND g.path <@ OLD.path)
        OR (NEW.path IS NOT NULL AND g.path <@ NEW.path)
        OR m.group_id = OLD.id;
  ELSIF TG_TABLE_NAME = 'groups' THEN
    SELECT coalesce(array_agg(DISTINCT m.user_id), '{}') INTO people
      FROM memberships m JOIN groups g ON g.id = m.group_id
     WHERE (OLD.path IS NOT NULL AND g.path <@ OLD.path)
        OR m.group_id = OLD.id;
  END IF;
  IF array_length(roles, 1) > 0 THEN
    SELECT coalesce(array_agg(DISTINCT m.user_id), '{}') || people INTO people
      FROM memberships m WHERE m.group_role_id = ANY(roles);
  END IF;
  IF array_length(people, 1) > 0 THEN
    UPDATE users SET permission_version = permission_version + 1 WHERE id = ANY(people);
  END IF;
  RETURN NULL;
END $$;

DROP TRIGGER IF EXISTS omni_grant_version ON memberships;
CREATE TRIGGER omni_grant_version AFTER INSERT OR UPDATE OR DELETE ON memberships
  FOR EACH ROW EXECUTE FUNCTION omni_bump_grant_version();
DROP TRIGGER IF EXISTS omni_grant_version ON grouproles;
CREATE TRIGGER omni_grant_version AFTER INSERT OR UPDATE OR DELETE ON grouproles
  FOR EACH ROW EXECUTE FUNCTION omni_bump_grant_version();
DROP TRIGGER IF EXISTS omni_grant_version ON rolepermissions;
CREATE TRIGGER omni_grant_version AFTER INSERT OR UPDATE OR DELETE ON rolepermissions
  FOR EACH ROW EXECUTE FUNCTION omni_bump_grant_version();
DROP TRIGGER IF EXISTS omni_grant_version ON groups;
CREATE TRIGGER omni_grant_version AFTER UPDATE OF path OR DELETE ON groups
  FOR EACH ROW EXECUTE FUNCTION omni_bump_grant_version();
`

// ensureGrantVersionTrigger installs the grant-change trigger once the
// permission_version column exists. Before that it does nothing: a
// trigger updating a missing column would fail every grant write.
func ensureGrantVersionTrigger(ctx context.Context, db adminAuditDB) error {
	var present bool
	if err := db.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM information_schema.columns
		               WHERE table_schema = current_schema()
		                 AND table_name = 'users' AND column_name = 'permission_version')`).Scan(&present); err != nil {
		return fmt.Errorf("probe permission_version: %w", err)
	}
	if !present {
		return nil
	}
	if _, err := db.Exec(ctx, grantVersionTriggerSQL); err != nil {
		return fmt.Errorf("install grant-version trigger: %w", err)
	}
	return nil
}

// --- Self-service: a signed-in person manages their own credentials. ---

// ownKey is one of the caller's API keys as the key list shows it. The key
// itself is never stored, so it is never shown.
type ownKey struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	LastUsed  *time.Time `json:"last_used,omitempty"`
	Limits    *keyLimits `json:"limits,omitempty"`  // nil: all that its owner may
	Current   bool       `json:"current,omitempty"` // the key this request was made with
}

// selfService serves GET and POST /auth/keys, DELETE /auth/keys/{id}, and
// POST /auth/signout-everywhere for the authenticated person. Each acts
// only on the caller's own credentials, so it needs no grant: the
// ApiKeys table itself stays a root-only write (writescope.go).
type selfService struct {
	db  adminQueryDB
	log *slog.Logger
	// grants revokes a person's OAuth grants; nil means the Postgres store
	// over db.
	grants interface {
		revokeAllUserGrants(ctx context.Context, userID string) (int64, error)
	}
}

// caller is the authenticated person behind r, or false for anyone else
// (plugins, service accounts): self-service is for people.
func (s selfService) caller(r *http.Request) (auth.User, bool) {
	u, ok := auth.UserFromContext(r.Context())
	return u, ok && u.ID != "" && u.Kind == "human"
}

func (s selfService) listKeys(w http.ResponseWriter, r *http.Request) {
	u, ok := s.caller(r)
	if !ok {
		http.Error(w, "self-service is for signed-in people", http.StatusForbidden)
		return
	}
	keys, err := s.keysOf(r.Context(), u)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
}

// keysOf is u's own keys, the newest first.
func (s selfService) keysOf(ctx context.Context, u auth.User) ([]ownKey, error) {
	rows, err := s.db.Query(ctx,
		`SELECT id::text, name, created_at, expires_at, last_used, limits
		   FROM apikeys WHERE user_id = $1::uuid ORDER BY created_at DESC`, u.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := []ownKey{}
	for rows.Next() {
		var k ownKey
		if err := rows.Scan(&k.ID, &k.Name, &k.CreatedAt, &k.ExpiresAt, &k.LastUsed, &k.Limits); err != nil {
			return nil, err
		}
		k.Current = k.ID == u.KeyID
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

func (s selfService) revokeKey(w http.ResponseWriter, r *http.Request) {
	u, ok := s.caller(r)
	if !ok {
		http.Error(w, "self-service is for signed-in people", http.StatusForbidden)
		return
	}
	found, err := s.revokeOwn(r.Context(), u, r.PathValue("id"), r.RemoteAddr)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if !found {
		// Someone else's key and no key at all look the same.
		http.NotFound(w, r)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// revokeOwn deletes the key id if it is u's, and reports whether it was.
func (s selfService) revokeOwn(ctx context.Context, u auth.User, id, ip string) (bool, error) {
	tag, err := s.db.Exec(ctx,
		`DELETE FROM apikeys WHERE id::text = $1 AND user_id = $2::uuid`, id, u.ID)
	if err != nil || tag.RowsAffected() == 0 {
		return false, err
	}
	auditAdmin(ctx, s.db, s.log, adminAuditEvent{Action: "apikey.revoke", ResourceType: "apikeys", ResourceID: id, Message: "revoked by its owner", Source: "auth", RequestIP: ip, ActorID: u.ID, ActorKind: u.Kind})
	return true, nil
}

// signOutEverywhere ends every session, deletes every API key and revokes
// every OAuth grant the caller holds, including the credential making this
// request.
func (s selfService) signOutEverywhere(w http.ResponseWriter, r *http.Request) {
	u, ok := s.caller(r)
	if !ok {
		http.Error(w, "self-service is for signed-in people", http.StatusForbidden)
		return
	}
	if _, err := s.db.Exec(r.Context(),
		`UPDATE users SET permission_version = permission_version + 1 WHERE id = $1::uuid`, u.ID); err != nil {
		http.Error(w, "sign-out needs the permission_version column; apply the current schema", http.StatusServiceUnavailable)
		return
	}
	tag, err := s.db.Exec(r.Context(), `DELETE FROM apikeys WHERE user_id = $1::uuid`, u.ID)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	// OAuth grants (AI clients signed in as this person) end too: a revoked
	// grant refuses refresh, and the access token dies with the version bump
	// above. A server running ahead of its schema has no grants table; that
	// must not fail the sign-out the caller already got.
	var revoker interface {
		revokeAllUserGrants(ctx context.Context, userID string) (int64, error)
	} = pgOAuthStore{db: s.db}
	if s.grants != nil {
		revoker = s.grants
	}
	grants, err := revoker.revokeAllUserGrants(r.Context(), u.ID)
	if err != nil {
		s.log.Warn("signout: revoking oauth grants failed", "err", err)
	}
	auditAdmin(r.Context(), s.db, s.log, adminAuditEvent{Action: "signout.everywhere", ResourceType: "users", ResourceID: u.ID, Message: fmt.Sprintf("sessions ended, %d API keys deleted, %d OAuth grants revoked", tag.RowsAffected(), grants), Source: "auth", RequestIP: r.RemoteAddr, ActorID: u.ID, ActorKind: u.Kind})
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"keys_deleted": tag.RowsAffected(), "grants_revoked": grants})
}
