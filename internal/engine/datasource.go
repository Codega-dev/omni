package engine

import (
	"context"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/eventbus"
)

// DataSource is the engine's persistence port. Production wires it to
// a pgx pool (see pgxsource.go); tests stand in stubs. Every method
// receives ctx for cancellation and deadlines.
//
// Row maps use the DSL field names as keys (lowercase snake_case),
// matching ir.FieldDef.Name — not the GraphQL camelCase or any Go
// identifier. The engine's GraphQL adapter does the rename in one
// place when it resolves a field.
//
// **invariant:** every method that returns a row map populates keys
// for every requested column, even when the underlying value is NULL
// (the map value is then nil).
type DataSource interface {
	// List returns rows of t projecting cols, filtered/ordered/paged
	// by opt. A zero ListOptions value yields every row in natural
	// (primary-key ascending) order.
	List(ctx context.Context, t ir.TableDef, cols []string, opt ListOptions) ([]map[string]any, error)

	// GetByID returns one row, or nil if not found.
	GetByID(ctx context.Context, t ir.TableDef, cols []string, id any) (map[string]any, error)

	// ListByForeignKey returns rows of t where fkCol = fkValue. The
	// engine uses this to satisfy nested selections through a FK.
	ListByForeignKey(ctx context.Context, t ir.TableDef, cols []string, fkCol string, fkValue any) ([]map[string]any, error)

	// LookupByIDs returns the rows of t whose primary key appears in
	// ids. Order is not guaranteed; the caller reshuffles by id. An
	// empty ids slice returns an empty result with no DB round-trip.
	// This is the swap point for switching to a DataLoader when
	// cross-resolver dedup becomes a measured concern.
	LookupByIDs(ctx context.Context, t ir.TableDef, cols []string, ids []any) ([]map[string]any, error)

	// Insert persists values (column-keyed) and returns the inserted
	// row projecting returningCols. The primary key is always
	// included in returningCols even if the caller omits it.
	Insert(ctx context.Context, t ir.TableDef, values map[string]any, returningCols []string) (map[string]any, error)

	// Update sets values on the row identified by id and returns the
	// updated row projecting returningCols. Returns nil row if no
	// row matches.
	Update(ctx context.Context, t ir.TableDef, id any, values map[string]any, returningCols []string) (map[string]any, error)

	// Delete removes the row identified by id. Returns nil even when
	// no row was deleted — callers decide whether absence is an error.
	Delete(ctx context.Context, t ir.TableDef, id any) error

	// Aggregate computes a single-row aggregate over t. numericCols
	// are the columns to apply sum/avg over (typically int and
	// decimal); orderableCols are the columns min/max applies to
	// (numeric + timestamptz + text + uuid). The result is a flat
	// map keyed "count", "sum_<col>", "avg_<col>", "min_<col>",
	// "max_<col>"; the GraphQL layer reshapes it into the nested
	// aggregate type.
	Aggregate(ctx context.Context, t ir.TableDef, numericCols, orderableCols []string, opt ListOptions) (map[string]any, error)

	// GroupBy computes per-group aggregates. byCols are the columns
	// to group on. The result is one map per group, each carrying
	// the key columns plus the same aggregate keys as Aggregate.
	GroupBy(ctx context.Context, t ir.TableDef, byCols, numericCols, orderableCols []string, opt ListOptions) ([]map[string]any, error)
}

// TxSource is the optional DataSource capability for multi-statement
// atomicity. WithTx runs fn against a DataSource whose calls all share
// one transaction, committed iff fn returns nil and rolled back
// otherwise. Sources that cannot provide it (test stubs) simply don't
// implement it; callers type-assert and fall back to sequential calls
// with compensating cleanup.
//
// The ticket-kind mutation path is the first consumer (anchor row +
// extension row must commit together); the dormant audit-log design
// wants the same capability.
type TxSource interface {
	WithTx(ctx context.Context, fn func(DataSource) error) error
}

// CheckedUpdater is the optional DataSource capability for a
// compare-and-set UPDATE: the write applies only when checkCol still
// holds checkVal, so two movers that both read state A cannot both
// succeed. A nil row with a nil error means the predicate did not
// match — the caller decides whether the row moved or vanished.
type CheckedUpdater interface {
	UpdateChecked(ctx context.Context, t ir.TableDef, id any, values map[string]any, returningCols []string, checkCol string, checkVal any) (map[string]any, error)
}

// MatchUpdater is the optional DataSource capability for a
// null-safe multi-column compare-and-set UPDATE: the write applies
// only when every match column still holds its matched value (a nil
// match value means the column must be NULL). A nil row with a nil
// error means the id or one matched column no longer holds, and
// nothing was written.
type MatchUpdater interface {
	UpdateMatching(ctx context.Context, t ir.TableDef, id any, values map[string]any, returningCols []string, match map[string]any) (map[string]any, error)
}

// SubtreeMover is the optional DataSource capability for reparenting:
// one UPDATE rewrites the moved row's path and every descendant's path
// atomically. oldPath is the moving row's current path, newParentPath
// is the new parent's path ("" = move to root), and strip is
// nlevel(oldPath)-1 — the subpath offset where the moving row's own
// label starts. Descendants' updated_at is deliberately untouched.
//
// Sources without this capability (test stubs) return the legacy "not
// supported" error from the reparent planner, so stub tests stay
// meaningful.
type SubtreeMover interface {
	MoveSubtree(ctx context.Context, t ir.TableDef, oldPath, newParentPath string, strip int) (int64, error)
}

// EventSource is what the engine asks for subscription streams and, for
// ephemeral publishes, in-process delivery. The production wiring is
// *eventbus.Hub (Postgres LISTEN feeds Subscribe); the interface lets tests
// stand in a synthetic publisher.
type EventSource interface {
	Subscribe(resourceType string) (<-chan eventbus.Event, func())
	// Publish delivers an event to in-process subscribers — the ephemeral
	// `publish` mutation path (no table, no pg_notify).
	Publish(e eventbus.Event)
}
