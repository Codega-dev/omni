package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
)

// queryTimeout is the hard per-request timeout for queries and mutations.
// Subscriptions — long-lived WebSocket connections — bypass it.
const queryTimeout = 30 * time.Second

// loadJWTSecret returns the JWT signing key (Secrets.JWTSecret). Falls back to
// an ephemeral per-process key when it is empty (sessions reset on restart).
func loadJWTSecret(configured string) []byte {
	if configured != "" {
		return []byte(configured)
	}
	log.Print("JWT secret: JWT_SECRET not set; using ephemeral key (sessions reset on restart)")
	secret := make([]byte, 32)
	_, _ = rand.Read(secret)
	return secret
}

// newAuthenticator builds the request authenticator around a shared Issuer (the
// same one the SSO login path mints with, so issued and verified tokens use one
// secret).
func newAuthenticator(pool *pgxpool.Pool, issuer *auth.Issuer, plugins *pluginRegistry) *auth.Authenticator {
	return auth.NewAuthenticator(issuer, versionLookup(pool), apiKeyLookup(pool, plugins))
}

// apiKeyLookup resolves a presented API key to its user. In-memory plugin
// keys (from the bootstrap registry) are checked first — no DB round-trip.
// All other keys fall through to the apikeys table.
func apiKeyLookup(pool registrationDB, plugins *pluginRegistry) auth.APIKeyLookup {
	return func(ctx context.Context, key string) (auth.User, error) {
		if name, ok := plugins.lookup(key); ok {
			// A loopback-bootstrapped plugin is backed by a real service-account
			// users row so it can own the rows it creates — an uploaded file
			// requires a non-null owner_user_id, which owner-autofill stamps from
			// this id. Resolve (and lazily provision) that row's UUID rather than
			// using the synthetic plugin name as the id.
			id, err := ensureBootstrapPluginUser(ctx, pool, name)
			if err != nil {
				return auth.User{}, err
			}
			if !pluginIdentityApproved(ctx, pool, id) {
				return auth.User{}, fmt.Errorf("auth: plugin %q is not approved", name)
			}
			return auth.User{ID: id, Kind: "plugin"}, nil
		}
		k, err := lookupKeyVerdict(ctx, pool, auth.HashAPIKey(key))
		if err != nil {
			if isMissingColumn(err) {
				// Pre-trust-gate schema: fall back to the legacy lookup.
				return apiKeyLookupLegacy(ctx, pool, key)
			}
			return auth.User{}, fmt.Errorf("auth: unrecognised API key")
		}
		if k.kind == "plugin" && k.rank != verdictApprovedRank {
			return auth.User{}, fmt.Errorf("auth: plugin identity is not approved")
		}
		if k.useIsOld {
			noteKeyUse(ctx, pool, k.id)
		}
		return auth.User{ID: k.userID, Kind: k.kind, KeyID: k.id, Limit: limitOf(ctx, pool, k.limits)}, nil
	}
}

// pluginIdentifier resolves a plugin credential to its service-account id
// without the trust gate, for the WebSocket registration path only (see
// engine.WebSocketHandler.IdentifyPlugin). A pending plugin must be able to
// say who it is so its row records the identity the operator approves; it
// gains no other access, because the id never becomes a request's user.
// Human keys are refused: only plugin accounts register handlers.
func pluginIdentifier(pool registrationDB, plugins *pluginRegistry) func(context.Context, string) (string, error) {
	return func(ctx context.Context, key string) (string, error) {
		if name, ok := plugins.lookup(key); ok {
			return ensureBootstrapPluginUser(ctx, pool, name)
		}
		var id, kind string
		if err := pool.QueryRow(ctx,
			`SELECT u.id::text, u.kind
			   FROM apikeys a JOIN users u ON u.id = a.user_id
			  WHERE a.key_hash = $1
			    AND (a.expires_at IS NULL OR a.expires_at > now())
			    AND `+notDisabledSQL,
			auth.HashAPIKey(key)).Scan(&id, &kind); err != nil {
			return "", fmt.Errorf("auth: unrecognised API key")
		}
		if kind != "plugin" {
			return "", fmt.Errorf("auth: not a plugin credential")
		}
		return id, nil
	}
}

// verdictApprovedRank is the verdict rank that may act: rejected is 0,
// pending (or no row) is 1, approved is 2. The strictest row wins when
// one identity backs several registrations.
const verdictApprovedRank = 2

// keyVerdictDB is the slice of pgxpool.Pool the key lookup needs; tests
// substitute a fake to pin the trust-gate SQL without a database.
type keyVerdictDB interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// presentedKey is what the database says of a key a caller presented.
type presentedKey struct {
	id       string // the ApiKeys row
	userID   string
	kind     string
	rank     int
	limits   string // ApiKeys.limits; "" when the key has none
	useIsOld bool   // last_used is due to be written
}

// lookupKeyVerdict resolves a key hash to its row and user plus the strictest
// trust-verdict rank across that identity's registration rows. Humans
// (and plugin identities with no row) carry no verdict weight —
// callers gate on kind == "plugin", never on the rank alone.
func lookupKeyVerdict(ctx context.Context, db registrationDB, hash string) (presentedKey, error) {
	const verdict = `SELECT u.id::text, u.kind,
		        COALESCE(MIN(CASE pr.approved WHEN 'rejected' THEN 0 WHEN 'pending' THEN 1 WHEN 'approved' THEN 2 END), 1)`
	const from = `
		   FROM apikeys a JOIN users u ON u.id = a.user_id
		   LEFT JOIN plugins pr ON pr.identity = u.id::text
		  WHERE a.key_hash = $1
		    AND (a.expires_at IS NULL OR a.expires_at > now())
		    AND ` + notDisabledSQL
	var k presentedKey
	err := db.QueryRow(ctx, verdict+`,
		        a.id::text, COALESCE(a.limits::text, ''), COALESCE(a.last_used < now() - make_interval(secs => $2), true)`+from+`
		  GROUP BY u.id, u.kind, a.id, a.limits, a.last_used`,
		hash, keyUsedEvery.Seconds()).Scan(&k.userID, &k.kind, &k.rank, &k.id, &k.limits, &k.useIsOld)
	if isMissingColumn(err) {
		// A server ahead of its schema: no key can have a limit yet.
		k = presentedKey{}
		err = db.QueryRow(ctx, verdict+from+`
		  GROUP BY u.id, u.kind`, hash).Scan(&k.userID, &k.kind, &k.rank)
	}
	return k, err
}

// apiKeyLookupLegacy is the pre-trust-gate key lookup: no verdict join.
// Used only when the approved column does not exist yet.
func apiKeyLookupLegacy(ctx context.Context, db registrationDB, key string) (auth.User, error) {
	var id, kind string
	err := db.QueryRow(ctx,
		`SELECT u.id::text, u.kind
		   FROM apikeys a JOIN users u ON u.id = a.user_id
		  WHERE a.key_hash = $1
		    AND (a.expires_at IS NULL OR a.expires_at > now())
		    AND `+notDisabledSQL,
		auth.HashAPIKey(key)).Scan(&id, &kind)
	if err != nil {
		return auth.User{}, fmt.Errorf("auth: unrecognised API key")
	}
	return auth.User{ID: id, Kind: kind}, nil
}

// pluginIdentityApproved reports whether a plugin service-account id may
// act over HTTP. No registration row (bootstrapped but never announced)
// reads as pending — deny by default. A missing verdict column (pre-gate
// schema) reads as approved: legacy allow, same as the WS path's probe.
func pluginIdentityApproved(ctx context.Context, db registrationDB, id string) bool {
	var rank int
	err := db.QueryRow(ctx,
		`SELECT COALESCE(MIN(CASE approved WHEN 'rejected' THEN 0 WHEN 'pending' THEN 1 WHEN 'approved' THEN 2 END), 1)
		   FROM plugins WHERE identity = $1`, id).Scan(&rank)
	if err != nil {
		if isMissingColumn(err) {
			return true
		}
		return false
	}
	return rank == verdictApprovedRank
}

// isMissingColumn reports Postgres undefined_column (42703): the query
// named a column the schema does not have yet. Callers use it to fall
// back to pre-feature behavior instead of failing.
func isMissingColumn(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42703"
}

// ensureBootstrapPluginUser returns the UUID of the service-account users row
// backing a loopback-bootstrapped plugin, creating it on first use. The email
// mirrors the managed-plugin convention (<name>@localhost), so a plugin that
// re-bootstraps after a restart reuses the same identity and keeps owning the
// rows it created. Idempotent, and safe under concurrent first calls.
func ensureBootstrapPluginUser(ctx context.Context, pool registrationDB, name string) (string, error) {
	email := name + "@localhost"
	var id string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM users WHERE email = $1`, email).Scan(&id); err == nil {
		return id, nil
	}
	if err := pool.QueryRow(ctx,
		`INSERT INTO users (email, kind) VALUES ($1, 'plugin')
		 ON CONFLICT (email) DO UPDATE SET email = EXCLUDED.email
		 RETURNING id::text`, email).Scan(&id); err != nil {
		return "", fmt.Errorf("auth: provision bootstrap plugin user %s: %w", email, err)
	}
	auditAdmin(ctx, pool, nil, adminAuditEvent{Action: "bootstrap.user", ResourceType: "users", ResourceID: id, Message: "bootstrap plugin service account: " + email, Source: "auth", ActorID: id, ActorKind: "plugin", ActorName: name})
	return id, nil
}

// rateLimit applies the plan-resolved limiter to queries and mutations. A
// WebSocket subscription upgrade bypasses it: the limiter charges a request's
// whole duration — meaningless for a long-lived connection — and its hard
// timeout would close the socket.
func rateLimit(limiter *planRateLimiter, next http.Handler) http.Handler {
	limited := limiter.middleware(queryTimeout)(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isWebSocketUpgrade(r) {
			next.ServeHTTP(w, r)
			return
		}
		limited.ServeHTTP(w, r)
	})
}

// pluginRateLimit applies the plan-resolved limiter to /plugin/<handler>
// calls without the query hard timeout. The PluginHTTPHandler already bounds
// every dispatch — DispatchTimeout by default, longer per-handler Timeouts
// where a tool loop needs it — and layering queryTimeout's 30s on top would
// 504 the long handlers before their own budget runs out. Limiting and usage
// charging still apply.
func pluginRateLimit(limiter *planRateLimiter, next http.Handler) http.Handler {
	return limiter.middleware(0)(next)
}

// userIDFromRequest extracts the authenticated user's id, or "" when the
// request carries none — the limiter leaves unauthenticated requests alone.
func userIDFromRequest(r *http.Request) string {
	u, _ := auth.UserFromContext(r.Context())
	return u.ID
}

// idempotencyKey propagates the client's X-Idempotency-Key header onto the
// request context for the engine's mutation dedup (internal/engine
// idempotency.go). Absent or overlong keys ride through as unset —
// dedup is strictly opt-in per mutation.
func idempotencyKey(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(engine.WithIdempotencyKey(r.Context(), r.Header.Get("X-Idempotency-Key"))))
	})
}

// isWebSocketUpgrade reports whether r is a WebSocket upgrade handshake.
func isWebSocketUpgrade(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}
