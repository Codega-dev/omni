package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
)

// apiKeyBytes is the entropy of a generated API key.
const apiKeyBytes = 32

// GenerateAPIKey returns a new random API key and the hash to store. The key
// is shown to the caller once; only the hash is ever persisted.
func GenerateAPIKey() (key, hash string, err error) {
	raw := make([]byte, apiKeyBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", "", fmt.Errorf("auth: generating api key: %w", err)
	}
	key = base64.RawURLEncoding.EncodeToString(raw)
	return key, HashAPIKey(key), nil
}

// HashAPIKey returns the stored hash of an API key. An API key is a 256-bit
// random token, so a fast hash (SHA-256) is the right choice: there is
// nothing to brute-force, and — unlike a salted password hash — the hash is
// deterministic, so a presented key resolves to its row with one indexed
// lookup on key_hash. (Passwords, which are low-entropy, still use bcrypt.)
func HashAPIKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// VerifyAPIKey reports whether key matches a stored hash. The comparison is
// constant-time.
func VerifyAPIKey(key, hash string) bool {
	return subtle.ConstantTimeCompare([]byte(HashAPIKey(key)), []byte(hash)) == 1
}
