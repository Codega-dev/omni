package storage

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"strings"
	"time"
)

// buildServiceAccountJWT creates a signed JWT for Google's two-legged
// OAuth2 service-account flow (RFC 7523). The JWT is RS256-signed with
// the PEM private key and carries a 1-hour lifetime.
func buildServiceAccountJWT(issuer, privateKeyPEM, audience, scope string) (string, error) {
	block, _ := pem.Decode([]byte(privateKeyPEM))
	if block == nil {
		return "", fmt.Errorf("jwt: no PEM block found in private key")
	}
	var rsaKey *rsa.PrivateKey
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		var ok bool
		rsaKey, ok = k.(*rsa.PrivateKey)
		if !ok {
			return "", fmt.Errorf("jwt: private key is not RSA")
		}
	} else {
		k2, err2 := x509.ParsePKCS1PrivateKey(block.Bytes)
		if err2 != nil {
			return "", fmt.Errorf("jwt: parse private key: %w (PKCS8: %v)", err2, err)
		}
		rsaKey = k2
	}

	now := time.Now().Unix()
	header := jwtSegment(map[string]string{"alg": "RS256", "typ": "JWT"})
	payload := jwtSegment(map[string]any{
		"iss":   issuer,
		"scope": scope,
		"aud":   audience,
		"iat":   now,
		"exp":   now + 3600,
	})
	sigInput := header + "." + payload

	h := sha256.Sum256([]byte(sigInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, rsaKey, crypto.SHA256, h[:])
	if err != nil {
		return "", fmt.Errorf("jwt: sign: %w", err)
	}
	return sigInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// jwtSegment base64url-encodes the JSON-marshalled value.
func jwtSegment(v any) string {
	b, _ := json.Marshal(v)
	return base64.RawURLEncoding.EncodeToString(b)
}

// jwtScopes joins multiple OAuth2 scopes into the space-separated string
// the token endpoint expects.
func jwtScopes(scopes ...string) string {
	return strings.Join(scopes, " ")
}
