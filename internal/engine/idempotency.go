package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
)

// Mutation idempotency keys (state–function binding, Phase 3 server
// assist): a client stamps X-Idempotency-Key on a retried mutation and the
// server returns the original result instead of re-applying. Deletes are
// excluded — deleting a missing row is already a safe no-op — as are bulk
// mutations (per-row keys don't compose).
//
// Boundaries, stated plainly:
//   - Keys dedup sequential replays, not concurrent storms. Two in-flight
//     duplicates both execute (relay-overrun stance); the second insert
//     loses and its client still gets its own execution's result.
//   - Keys never cross principals: the lookup always scopes user_id from
//     the verified session, and the compound primary key embeds it.
//   - Rows older than idempotencyTTL are misses (re-executed, overwritten).
//     Abandoned rows are pruned by operators (see the DSL comment).
//   - The table may not exist on servers predating the schema widening —
//     every path treats that as "no key support", never an error.
//   - Recording is best-effort and never fails the mutation (logTransition
//     precedent): a lost record degrades to a future duplicate, while
//     failing the request after a successful write guarantees one.
const (
	idempotencyTable = "IdempotencyKeys"
	idempotencyTTL   = 24 * time.Hour
	maxKeyLength     = 128
)

type idempotencyKey struct{}

// WithIdempotencyKey carries a client-supplied idempotency key on ctx.
// The /query middleware sets it from the X-Idempotency-Key header;
// the SDK client sets it from its own call context.
func WithIdempotencyKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, idempotencyKey{}, key)
}

func idempotencyKeyFromContext(ctx context.Context) (string, bool) {
	key, _ := ctx.Value(idempotencyKey{}).(string)
	key = strings.TrimSpace(key)
	if key == "" || len(key) > maxKeyLength {
		return "", false
	}
	return key, true
}

func idempotencyDef(s ir.Schema) (ir.TableDef, bool) {
	t, ok := s.Tables[idempotencyTable]
	return t, ok
}

func compoundKey(userID, operation, key string) string {
	return userID + "\x00" + operation + "\x00" + key
}

// checkIdempotencyKey returns the stored result when this (user,
// operation, key) already completed fresh. Otherwise it returns
// replayed=false and the caller executes normally.
func (b *schemaBuilder) checkIdempotencyKey(ctx context.Context, operation string) (any, bool) {
	key, ok := idempotencyKeyFromContext(ctx)
	if !ok {
		return nil, false
	}
	t, ok := idempotencyDef(b.s)
	if !ok {
		return nil, false
	}
	u, ok := auth.UserFromContext(ctx)
	if !ok || u.ID == "" {
		return nil, false
	}
	row, err := b.ds.GetByID(ctx, t, []string{"key", "user_id", "result", "created_at"}, compoundKey(u.ID, operation, key))
	if err != nil || row == nil {
		return nil, false
	}
	// Values that bypass PgxSource's normalization may still arrive as
	// [16]byte: serialize through the UUID scalar exactly as
	// maybePublishEvent does, so the scope check compares canonical
	// 36-char strings.
	uid, _ := UUIDScalar.Serialize(row["user_id"]).(string)
	if uid == "" || !strings.EqualFold(uid, u.ID) {
		return nil, false
	}
	if staleRow(row) {
		_ = b.ds.Delete(ctx, t, row["key"])
		return nil, false
	}
	var result any
	if raw, _ := row["result"].([]byte); len(raw) > 0 {
		_ = json.Unmarshal(raw, &result)
	} else if m, ok := row["result"].(map[string]any); ok {
		result = m
	} else if s, ok := row["result"].(string); ok && s != "" {
		_ = json.Unmarshal([]byte(s), &result)
	}
	if result == nil {
		return nil, false
	}
	return result, true
}

// recordIdempotencyKey stores the mutation result under (user, operation,
// key), overwriting any stale row. Best-effort: errors are swallowed — a
// lost record degrades to a future duplicate, while failing the request
// after a successful write guarantees inconsistency.
func (b *schemaBuilder) recordIdempotencyKey(ctx context.Context, operation string, result any) {
	key, ok := idempotencyKeyFromContext(ctx)
	if !ok {
		return
	}
	t, ok := idempotencyDef(b.s)
	if !ok {
		return
	}
	u, ok := auth.UserFromContext(ctx)
	if !ok || u.ID == "" {
		return
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return
	}
	// created_at rides along (stubs don't apply column defaults; postgres
	// would fill now() identically).
	ck := compoundKey(u.ID, operation, key)
	now := time.Now().UTC()
	_ = b.ds.Delete(ctx, t, ck)
	_, _ = b.ds.Insert(ctx, t, map[string]any{
		"key": ck, "user_id": u.ID, "operation": operation,
		"result": string(raw), "created_at": now,
	}, []string{"key"})
}

// staleRow reports whether an idempotency row is past its replay window.
// pgx returns timestamptz as time.Time; stubs may use time.Time or RFC3339
// strings — accept both, treat unparseable as stale (fail toward
// re-execution, never toward a wrong replay).
func staleRow(row map[string]any) bool {
	at, ok := idempotencyTime(row["created_at"])
	if !ok {
		return true
	}
	return time.Since(at) > idempotencyTTL
}

func idempotencyTime(v any) (time.Time, bool) {
	switch t := v.(type) {
	case time.Time:
		return t, true
	case string:
		if parsed, err := time.Parse(time.RFC3339, t); err == nil {
			return parsed, true
		}
	}
	return time.Time{}, false
}

// registerIdempotencyGuard denies direct GraphQL writes to the ledger:
// the server is its sole writer, through check/record above. Reads fall
// under default-deny (no role grants it — never grant it; results
// duplicate rows the caller could usually read anyway).
func registerIdempotencyGuard(h *Hooks) {
	deny := fmt.Errorf("%s: managed by the engine — pass X-Idempotency-Key on the mutation instead", idempotencyTable)
	h.BeforeCreate(idempotencyTable, func(_ context.Context, _ ir.TableDef, _ map[string]any) error {
		return deny
	})
	h.BeforeUpdate(idempotencyTable, func(_ context.Context, _ ir.TableDef, _ any, _ map[string]any) error {
		return deny
	})
	h.BeforeDelete(idempotencyTable, func(_ context.Context, _ ir.TableDef, _ any) error {
		return deny
	})
}
