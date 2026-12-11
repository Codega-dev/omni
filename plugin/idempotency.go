package plugin

import (
	"context"
	"strings"
)

// Call-scoped idempotency key for mutations. Execute lifts it onto the
// X-Idempotency-Key header; the server returns the original result on
// replay instead of re-applying (user-scoped, 24h window). Hand-set it when
// retrying a side-effecting mutation with a key that is stable for exactly
// one logical write; a key that repeats across distinct writes replays a
// stale success. Bound-state moves do not use it (see BoundRunner.MoveTo).
type idempotencyKey struct{}

// WithIdempotencyKey returns a copy of ctx carrying key. Empty or
// overlong (>128 chars, the server bound) keys ride through as unset.
func WithIdempotencyKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, idempotencyKey{}, key)
}

func idempotencyKeyFromContext(ctx context.Context) (string, bool) {
	key, _ := ctx.Value(idempotencyKey{}).(string)
	key = strings.TrimSpace(key)
	if key == "" || len(key) > 128 {
		return "", false
	}
	return key, true
}
