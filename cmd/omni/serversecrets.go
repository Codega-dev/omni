package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// serverSecretsDDL holds the process secret the server would otherwise have
// to be handed at boot. Keeping it in the database — not in an injected env
// var — means it is generated once and then rides the backup: a replaced
// droplet restores the same JWT signing key, which is the only reason it
// was ever pinned and injected in the first place. Control-plane state,
// like schema_versions and plugins; deliberately not part of the DSL schema.
//
// Riding the backup also means every backup carries the signing key. So
// when SERVER_SECRETS_KEY is set (a secret-manager value, never in the
// database or the backup), each row is sealed with it: a restored droplet
// that also has the key recovers the same secrets, and a stolen backup
// alone yields nothing usable.
const serverSecretsDDL = `
CREATE TABLE IF NOT EXISTS server_secrets (
    name       text PRIMARY KEY,
    value      text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
)`

// retiredOperatorRowName is the server_secrets row of the removed operator
// credential, deleted at start.
const retiredOperatorRowName = "super_admin_token"

// managedServerSecrets maps a Secrets field to its server_secrets row. An
// operator can still override any of these by naming it in the secrets file
// (dev, or a deliberate external value); the stored value is used only when
// the file leaves the field empty.
var managedServerSecrets = []struct {
	name, row string
	field     func(*Secrets) *string
}{
	{"JWT_SECRET", "jwt_secret", func(s *Secrets) *string { return &s.JWTSecret }},
}

// sealedPrefix marks a server_secrets value sealed with SERVER_SECRETS_KEY.
const sealedPrefix = "enc:v1:"

// serverSecretsDB is the slice of pgxpool.Pool the secrets store needs.
type serverSecretsDB interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// ensureServerSecrets generates and persists any managed secret that is
// neither set in the secrets file nor already in the database, then merges
// the resolved value into sec. The process environment is neither read nor
// written. Idempotent: a later boot reuses the stored values, and a key set
// after the fact seals the plaintext rows already there.
func ensureServerSecrets(ctx context.Context, pool serverSecretsDB, sec *Secrets) error {
	if _, err := pool.Exec(ctx, serverSecretsDDL); err != nil {
		return fmt.Errorf("ensure server_secrets: %w", err)
	}
	// The retired operator row authenticates nobody since the token's
	// removal. Delete it when present so backups stop carrying a
	// credential that no longer means anything. Idempotent: a second boot
	// deletes nothing.
	if tag, err := pool.Exec(ctx, `DELETE FROM server_secrets WHERE name = $1`, retiredOperatorRowName); err != nil {
		return fmt.Errorf("remove retired operator row: %w", err)
	} else if tag.RowsAffected() > 0 {
		log.Print("server secrets: deleted retired super_admin_token row (SUPER_ADMIN_TOKEN is no longer used)")
	}
	key, err := serverSecretsKey(sec.ServerSecretsKey)
	if err != nil {
		return err
	}
	if key == nil {
		log.Print("server secrets: SERVER_SECRETS_KEY not set; the JWT signing key is stored in plaintext, so every database backup carries it")
	}
	for _, s := range managedServerSecrets {
		dst := s.field(sec)
		if *dst != "" {
			continue // the secrets file wins; nothing to generate or load
		}
		value, err := getOrCreateServerSecret(ctx, pool, s.row, key)
		if err != nil {
			return fmt.Errorf("server secret %q: %w", s.row, err)
		}
		*dst = value
	}
	return nil
}

// serverSecretsKey decodes SERVER_SECRETS_KEY (from the secrets file): 32
// random bytes, base64. Empty returns nil (plaintext storage, as before the
// key existed); a value that is not a 32-byte key is an error, never a
// silent plaintext fallback.
func serverSecretsKey(raw string) ([]byte, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if key, err := enc.DecodeString(raw); err == nil && len(key) == 32 {
			return key, nil
		}
	}
	return nil, errors.New("SERVER_SECRETS_KEY must be 32 random bytes, base64-encoded (openssl rand -base64 32)")
}

// getOrCreateServerSecret returns the stored value for name, generating a fresh
// 256-bit random one on first call. INSERT ... ON CONFLICT DO NOTHING followed
// by a re-SELECT makes concurrent boots converge on a single stored value. With
// a key, new rows are stored sealed and an existing plaintext row is sealed in
// place.
func getOrCreateServerSecret(ctx context.Context, pool serverSecretsDB, name string, key []byte) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	fresh := base64.RawURLEncoding.EncodeToString(raw)
	stored := fresh
	if key != nil {
		var err error
		if stored, err = sealServerSecret(key, name, fresh); err != nil {
			return "", err
		}
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO server_secrets (name, value) VALUES ($1, $2)
		 ON CONFLICT (name) DO NOTHING`,
		name, stored); err != nil {
		return "", err
	}
	var value string
	if err := pool.QueryRow(ctx,
		`SELECT value FROM server_secrets WHERE name = $1`, name).Scan(&value); err != nil {
		return "", err
	}
	if strings.HasPrefix(value, sealedPrefix) {
		if key == nil {
			return "", errors.New("stored sealed; set SERVER_SECRETS_KEY to the key it was sealed with")
		}
		return openServerSecret(key, name, value)
	}
	if key != nil {
		sealed, err := sealServerSecret(key, name, value)
		if err != nil {
			return "", err
		}
		// Conditional on the old value, so a concurrent boot that sealed it
		// first is left alone.
		if _, err := pool.Exec(ctx,
			`UPDATE server_secrets SET value = $2 WHERE name = $1 AND value = $3`,
			name, sealed, value); err != nil {
			return "", fmt.Errorf("seal existing value: %w", err)
		}
	}
	return value, nil
}

// sealServerSecret encrypts value with AES-256-GCM under key. The row name
// is the additional data, so a sealed value moved to another row fails to
// open instead of becoming that row's secret.
func sealServerSecret(key []byte, name, value string) (string, error) {
	gcm, err := serverSecretsAEAD(key)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	out := gcm.Seal(nonce, nonce, []byte(value), []byte(name))
	return sealedPrefix + base64.RawStdEncoding.EncodeToString(out), nil
}

// openServerSecret reverses sealServerSecret. A wrong key fails loudly: the
// server must not boot on secrets it cannot read, nor quietly mint new ones
// and log every user out.
func openServerSecret(key []byte, name, stored string) (string, error) {
	gcm, err := serverSecretsAEAD(key)
	if err != nil {
		return "", err
	}
	raw, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(stored, sealedPrefix))
	if err != nil || len(raw) < gcm.NonceSize() {
		return "", errors.New("sealed value is malformed")
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], []byte(name))
	if err != nil {
		return "", errors.New("cannot open sealed value: SERVER_SECRETS_KEY is not the key it was sealed with")
	}
	return string(plain), nil
}

func serverSecretsAEAD(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}
