package audit

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5/pgconn"

	"example.com/omni/internal/auth"
)

// Exec runs a parameterized statement — the subset of pgx.Tx that Write needs.
// A pgx.Tx satisfies it; a resolver hands Write the mutation's own
// transaction, so the audit row and the mutation commit together.
type Exec interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Entry is one audited change: the action, the resource it touched, and the
// before/after row snapshots. Before is nil for a create, After for a delete.
type Entry struct {
	Action       string // e.g. "create_invoices"
	ResourceType string // the database table name
	ResourceID   string // the affected row's id; "" when there is none
	Before       any    // pre-mutation row snapshot, or nil
	After        any    // post-mutation row snapshot, or nil
}

// insertSQL casts every parameter so the write never depends on the driver
// inferring a column's type — nil parameters become SQL NULL.
const insertSQL = `INSERT INTO audit_log
  (user_id, action, resource_type, resource_id, before_state, after_state)
  VALUES ($1::uuid, $2::text, $3::text, $4::uuid, $5::jsonb, $6::jsonb)`

// Write records e as one audit_log row on exec. The actor is the authenticated
// user from ctx, if any; the before/after snapshots are stored as JSON.
func Write(ctx context.Context, exec Exec, e Entry) error {
	before, err := marshalState(e.Before)
	if err != nil {
		return err
	}
	after, err := marshalState(e.After)
	if err != nil {
		return err
	}
	_, err = exec.Exec(ctx, insertSQL,
		nullable(actorID(ctx)),
		e.Action,
		e.ResourceType,
		nullable(e.ResourceID),
		before,
		after,
	)
	return err
}

// actorID returns the authenticated user's id, or "" when the request carries
// no user.
func actorID(ctx context.Context) string {
	if u, ok := auth.UserFromContext(ctx); ok {
		return u.ID
	}
	return ""
}

// nullable maps an empty string to nil, so a uuid column receives SQL NULL
// rather than a cast error.
func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// marshalState encodes a row snapshot as a JSON string, or nil when there is
// no snapshot.
func marshalState(v any) (any, error) {
	if v == nil {
		return nil, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return string(b), nil
}
