package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// oauthClient is one OAuthClients row: a public client that registered itself.
type oauthClient struct {
	ClientID     string
	Name         string
	RedirectURIs []string
}

// oauthGrant is one OAuthGrants row as the token endpoint sees it.
//
// A grant starts life as a pending authorization code (CodeHash set,
// CodeChallenge set, ExpiresAt the code's 5 minutes). Redeeming the code
// clears CodeChallenge — the "used" marker — stores the first refresh
// hash and moves ExpiresAt to 90 days out; CodeHash stays so that a second
// presentation of the same code is recognised as reuse (RFC 6749 §4.1.2).
type oauthGrant struct {
	ID            string
	ClientID      string
	ClientName    string
	UserID        string
	RefreshHash   string
	CodeHash      string
	CodeChallenge string // "" once the code is redeemed
	RedirectURI   string
	Resource      string
	ExpiresAt     time.Time
	RevokedAt     *time.Time
	CreatedAt     time.Time
}

// Typed store errors the handlers branch on.
var (
	errOAuthNoClient = errors.New("oauth: unknown client")
	errOAuthNoGrant  = errors.New("oauth: no such grant")
)

// oauthRefreshTTL is how long a grant lives after its last refresh, like the
// desktop API key's 90 days.
const oauthRefreshTTL = 90 * 24 * time.Hour

// oauthCodeTTL is how long an authorization code can be redeemed.
const oauthCodeTTL = 5 * time.Minute

// oauthStore is the persistence the OAuth endpoints need. Only hashes of
// codes and refresh tokens cross it.
type oauthStore interface {
	insertClient(ctx context.Context, c oauthClient) error
	client(ctx context.Context, clientID string) (oauthClient, error)

	// insertCode records a pending authorization: a grant carrying the
	// code's hash, a placeholder refresh hash, the PKCE challenge and an
	// expiry oauthCodeTTL away.
	insertCode(ctx context.Context, g oauthGrant) error
	// grantByCode returns the grant a code hash belongs to, redeemed or not.
	grantByCode(ctx context.Context, codeHash string) (oauthGrant, error)
	// redeemCode atomically marks the code used and sets the first refresh
	// hash and the 90-day expiry. It reports false if the code was already
	// used, expired or revoked — only one of two racing callers wins.
	redeemCode(ctx context.Context, codeHash, refreshHash string) (bool, error)
	// grantByRefresh returns the grant a refresh hash belongs to.
	grantByRefresh(ctx context.Context, refreshHash string) (oauthGrant, error)
	// rotateRefresh swaps oldHash for newHash and extends the expiry, only
	// while the grant is live. False means oldHash was no longer current.
	rotateRefresh(ctx context.Context, oldHash, newHash string) (bool, error)
	// revokeGrant sets revoked_at on a grant, whoever owns it.
	revokeGrant(ctx context.Context, id string) error

	// userEmail is the signed-in person's address, for the consent page.
	userEmail(ctx context.Context, userID string) (string, error)

	// userGrants lists a person's live grants, newest first.
	userGrants(ctx context.Context, userID string) ([]oauthGrant, error)
	// revokeUserGrant revokes one of userID's grants; false means it is not
	// theirs (or does not exist).
	revokeUserGrant(ctx context.Context, userID, id string) (bool, error)
	// revokeAllUserGrants revokes every live grant a person holds.
	revokeAllUserGrants(ctx context.Context, userID string) (int64, error)
}

// pgOAuthDB is the slice of pgx the Postgres store needs.
type pgOAuthDB interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// pgOAuthStore is the Postgres oauthStore.
type pgOAuthStore struct{ db pgOAuthDB }

func (s pgOAuthStore) insertClient(ctx context.Context, c oauthClient) error {
	uris, _ := json.Marshal(c.RedirectURIs)
	_, err := s.db.Exec(ctx,
		`INSERT INTO oauthclients (client_id, name, redirect_uris) VALUES ($1, $2, $3::jsonb)`,
		c.ClientID, c.Name, string(uris))
	return err
}

func (s pgOAuthStore) client(ctx context.Context, clientID string) (oauthClient, error) {
	var c oauthClient
	var raw []byte
	err := s.db.QueryRow(ctx,
		`SELECT client_id, name, redirect_uris FROM oauthclients WHERE client_id = $1`, clientID).
		Scan(&c.ClientID, &c.Name, &raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return oauthClient{}, errOAuthNoClient
	}
	if err != nil {
		return oauthClient{}, fmt.Errorf("oauth: client lookup: %w", err)
	}
	if err := json.Unmarshal(raw, &c.RedirectURIs); err != nil {
		return oauthClient{}, fmt.Errorf("oauth: client redirect_uris: %w", err)
	}
	return c, nil
}

func (s pgOAuthStore) insertCode(ctx context.Context, g oauthGrant) error {
	_, err := s.db.Exec(ctx,
		`INSERT INTO oauthgrants (client_id, user_id, refresh_hash, code_hash, code_challenge, redirect_uri, resource, expires_at)
		      VALUES ($1, $2::uuid, $3, $4, $5, $6, $7, now() + $8 * interval '1 second')`,
		g.ClientID, g.UserID, g.RefreshHash, g.CodeHash, g.CodeChallenge, g.RedirectURI, g.Resource, int64(oauthCodeTTL/time.Second))
	return err
}

// grantColumns is the SELECT list scanGrant reads; a join on oauthclients
// supplies the client's display name.
const grantColumns = `g.id::text, g.client_id, COALESCE(c.name, g.client_id), g.user_id::text,
       g.refresh_hash, COALESCE(g.code_hash, ''), COALESCE(g.code_challenge, ''),
       COALESCE(g.redirect_uri, ''), g.resource, g.expires_at, g.revoked_at, g.created_at`

const grantFrom = ` FROM oauthgrants g LEFT JOIN oauthclients c ON c.client_id = g.client_id`

func scanGrant(row pgx.Row) (oauthGrant, error) {
	var g oauthGrant
	err := row.Scan(&g.ID, &g.ClientID, &g.ClientName, &g.UserID, &g.RefreshHash, &g.CodeHash,
		&g.CodeChallenge, &g.RedirectURI, &g.Resource, &g.ExpiresAt, &g.RevokedAt, &g.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return oauthGrant{}, errOAuthNoGrant
	}
	return g, err
}

func (s pgOAuthStore) grantByCode(ctx context.Context, codeHash string) (oauthGrant, error) {
	return scanGrant(s.db.QueryRow(ctx, `SELECT `+grantColumns+grantFrom+` WHERE g.code_hash = $1`, codeHash))
}

func (s pgOAuthStore) grantByRefresh(ctx context.Context, refreshHash string) (oauthGrant, error) {
	return scanGrant(s.db.QueryRow(ctx, `SELECT `+grantColumns+grantFrom+` WHERE g.refresh_hash = $1`, refreshHash))
}

func (s pgOAuthStore) redeemCode(ctx context.Context, codeHash, refreshHash string) (bool, error) {
	tag, err := s.db.Exec(ctx,
		`UPDATE oauthgrants
		    SET code_challenge = NULL, refresh_hash = $2, expires_at = now() + $3 * interval '1 second'
		  WHERE code_hash = $1 AND code_challenge IS NOT NULL AND revoked_at IS NULL AND expires_at > now()`,
		codeHash, refreshHash, int64(oauthRefreshTTL/time.Second))
	return tag.RowsAffected() == 1, err
}

func (s pgOAuthStore) rotateRefresh(ctx context.Context, oldHash, newHash string) (bool, error) {
	tag, err := s.db.Exec(ctx,
		`UPDATE oauthgrants
		    SET refresh_hash = $2, expires_at = now() + $3 * interval '1 second'
		  WHERE refresh_hash = $1 AND code_challenge IS NULL AND revoked_at IS NULL AND expires_at > now()`,
		oldHash, newHash, int64(oauthRefreshTTL/time.Second))
	return tag.RowsAffected() == 1, err
}

func (s pgOAuthStore) revokeGrant(ctx context.Context, id string) error {
	_, err := s.db.Exec(ctx, `UPDATE oauthgrants SET revoked_at = now() WHERE id = $1::uuid AND revoked_at IS NULL`, id)
	return err
}

func (s pgOAuthStore) userGrants(ctx context.Context, userID string) ([]oauthGrant, error) {
	rows, err := s.db.Query(ctx,
		`SELECT `+grantColumns+grantFrom+`
		  WHERE g.user_id = $1::uuid AND g.revoked_at IS NULL AND g.code_challenge IS NULL AND g.expires_at > now()
		  ORDER BY g.created_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []oauthGrant
	for rows.Next() {
		g, err := scanGrant(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (s pgOAuthStore) revokeUserGrant(ctx context.Context, userID, id string) (bool, error) {
	tag, err := s.db.Exec(ctx,
		`UPDATE oauthgrants SET revoked_at = COALESCE(revoked_at, now()) WHERE id::text = $1 AND user_id = $2::uuid`, id, userID)
	return tag.RowsAffected() == 1, err
}

func (s pgOAuthStore) revokeAllUserGrants(ctx context.Context, userID string) (int64, error) {
	tag, err := s.db.Exec(ctx, `UPDATE oauthgrants SET revoked_at = now() WHERE user_id = $1::uuid AND revoked_at IS NULL`, userID)
	return tag.RowsAffected(), err
}

func (s pgOAuthStore) userEmail(ctx context.Context, userID string) (string, error) {
	var email string
	err := s.db.QueryRow(ctx, `SELECT email FROM users WHERE id = $1::uuid`, userID).Scan(&email)
	return email, err
}
