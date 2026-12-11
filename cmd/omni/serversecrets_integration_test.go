//go:build integration

package main

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
)

// Regression: the JWT signing key and admin token were stored in plaintext,
// so every database backup was an operator credential.
func TestServerSecretsSealing_Integration(t *testing.T) {
	pool := authzTestPool(t)
	ctx := context.Background()
	stored := func() string {
		var v string
		if err := pool.QueryRow(ctx, `SELECT value FROM server_secrets WHERE name = 'jwt_secret'`).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}

	// First boot without a key: plaintext, as before.
	var sec Secrets
	if err := ensureServerSecrets(ctx, pool, &sec); err != nil {
		t.Fatal(err)
	}
	jwt := sec.JWTSecret
	if stored() != jwt {
		t.Fatal("without a key the row must hold the plaintext value")
	}

	// A key added later seals the existing rows and keeps their values.
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	sec = Secrets{ServerSecretsKey: key}
	if err := ensureServerSecrets(ctx, pool, &sec); err != nil {
		t.Fatal(err)
	}
	if got := sec.JWTSecret; got != jwt {
		t.Fatalf("sealing changed the secret: %q, want %q", got, jwt)
	}
	if v := stored(); !strings.HasPrefix(v, sealedPrefix) || strings.Contains(v, jwt) {
		t.Fatalf("row not sealed: %q", v)
	}

	// Without the key, a sealed store refuses to boot rather than
	// minting new secrets.
	sec = Secrets{}
	if err := ensureServerSecrets(ctx, pool, &sec); err == nil {
		t.Fatal("a sealed store must not boot without its key")
	}
}
