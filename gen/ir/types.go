package ir

import (
	"sort"
	"strings"
)

// TicketAnchorTable is the name of the shared anchor table every `ticket`
// block extends. Ticket-kind blocks are 1:1 extensions of one anchor row
// (pk = fk = shared uuid); cross-cutting tables (links, comments, tags,
// attachments) FK the anchor, so they cover every kind uniformly.
const TicketAnchorTable = "Tickets"

// Schema is a parsed, validated schema DSL document.
type Schema struct {
	// Tables is keyed by TableDef.Name. Use TableNames for deterministic
	// iteration order.
	Tables map[string]TableDef
	// Renames holds every top-level `rename` block in DSL declaration
	// order. They are row history, not shape: the migration planner
	// turns each into a conditional UPDATE executed after all DDL in
	// the same transaction. Empty when the schema declares none.
	Renames []RenameDef
	// Channels holds every top-level `channel` block in DSL declaration
	// order: the ephemeral pub/sub channels the `publish` mutation may
	// address and the `events(types: [...])` subscription may listen on.
	// A channel has no table and no rows; declaring one is how an
	// operator configures who may use it. An undeclared channel is
	// refused on both ends. Empty when the schema declares none.
	Channels []ChannelDef
}

// RenameDef is one top-level `rename Table { ... }` block: a standing
// fact that rows once known by the match values are now known by the
// set values ("X used to be called Y").
//
// A rename is evaluated against actual rows at apply time — absent old
// rows means the UPDATE matches nothing, a no-op — so directives are
// never version-sequenced and survive version skips: coming from any
// older release just works, with no migration chain to walk. Each new
// rename is one entry here, not a new file; entries accumulate one per
// rename event (adds, drops, and column changes need none).
type RenameDef struct {
	// Table is the DSL table name (e.g. "WorkflowStates"). The
	// planner resolves it to the physical table — ticket kinds map
	// to their `_data` extension tables — so authors always write
	// the DSL name. When the block carries a `table` line, Table is
	// the name the table goes FORWARD by; OldTable is what it was
	// called before.
	Table string
	// OldTable is the DSL name the block's table carried before the
	// rename, from the block's `table <OldName>` line. Empty when the
	// block carries only row or column renames — the table's DSL name
	// never changed. When set, the planner renames the physical table
	// in place (and, for a ticket kind, its `_data` extension table)
	// instead of dropping and recreating it, so the table's rows — and
	// a ticket kind's tickets, comments, links, and history — keep
	// their ids. The old name must not be declared anywhere in the
	// schema: a table renamed away is gone.
	OldTable string
	// Match lists column=value pairs ANDed in the UPDATE's WHERE
	// clause. Non-empty by construction: the parser rejects an
	// empty match, since an unguarded UPDATE would rewrite the
	// whole table.
	Match []RenameAssign
// Set lists column=value pairs for the UPDATE's SET clause.
// Non-empty when the block carries row renames; empty for a
// column-only block. Primary-key columns are rejected
// (changing a row's identity is delete+insert, not a rename).
	Set []RenameAssign
	// Columns lists column renames in this block: a column once
	// called From is now called To. Empty when the block carries
	// only row renames. A block may hold column lines, match/set
	// pairs, or both; `since` applies to all of them.
	Columns []ColumnRename
	// Since records the release that introduced the rename, for the
	// prune policy ("2.x requires 1.5+" lets older entries drop).
	// Empty when the author omitted it.
	Since string
	// Line is the 1-based source line of the block header, so
	// whole-schema validation can report a location.
	Line int
}

// RenameAssign is one column=value pair in a rename's match or set
// list. Value is the DSL spelling (bare identifier or quoted
// string); the planner emits it as a SQL string literal, which
// Postgres coerces to the column's type.
type RenameAssign struct {
	Column string
	Value  string
}

// ColumnRename is one `column <old> <new>` line in a rename block:
// a column of the block's table once called From is now called To.
type ColumnRename struct {
	From string
	To   string
}

// ChannelDef is one top-level `channel NAME ["DESCRIPTION"] { access MODE }`
// block: the configuration of one ephemeral pub/sub channel, or of a
// family of them when NAME ends in `.*`. The name is the event type the
// `publish` mutation sends and `events(types: [...])` listens on.
//
// **invariant:** Name is lower-case, dot-separated, and carries at most
// one `*`, which may only be its last segment — so a pattern matches by
// prefix and an exact name matches itself, and nothing else.
type ChannelDef struct {
	// Name is the channel name or `prefix.*` family pattern, lower-cased
	// by the parser (event types match case-insensitively on the bus).
	Name string
	// Description is the header line's quoted string. Empty when absent.
	Description string
	// Access says who may publish on and subscribe to the channel.
	// Defaults to ChannelGranted when the block carries no access line.
	Access ChannelAccess
	// Line is the 1-based source line of the block header.
	Line int
}

// ChannelAccess is the access mode of a channel block's `access` line.
type ChannelAccess string

const (
	// ChannelOpen lets any authenticated caller publish and subscribe.
	// Anonymous connections are still refused.
	ChannelOpen ChannelAccess = "open"
	// ChannelGranted requires a permission grant on the channel's
	// resource (see ChannelDef.Resource): `write` to publish, `subscribe`
	// to listen. The default.
	ChannelGranted ChannelAccess = "granted"
	// ChannelScoped is ChannelGranted plus group isolation: a publish
	// must name a groupID the publisher belongs to, and a subscriber
	// receives only events for groups in its visible set.
	ChannelScoped ChannelAccess = "scoped"
)

// ChannelAccessModes is the closed vocabulary of the access line.
var ChannelAccessModes = map[ChannelAccess]bool{ChannelOpen: true, ChannelGranted: true, ChannelScoped: true}

// Resource is the permission resource a granted or scoped channel
// authorizes against — "channel:" plus the declared name, pattern
// included, so a grant on `channel:chat.*` covers every room.
func (c ChannelDef) Resource() string { return "channel:" + c.Name }

// Matches reports whether event type name falls under this declaration:
// equal to an exact name, or sharing the prefix of a `.*` pattern.
// Case-insensitive, like the bus.
func (c ChannelDef) Matches(name string) bool {
	name = strings.ToLower(name)
	if strings.HasSuffix(c.Name, ".*") {
		prefix := c.Name[:len(c.Name)-1] // keep the dot: "chat." matches "chat.room", not "chatter"
		return strings.HasPrefix(name, prefix) && len(name) > len(prefix)
	}
	return name == c.Name
}

// ChannelFor resolves an event type to the declaration that configures
// it: an exact name wins over a pattern, and the longest matching pattern
// wins over shorter ones. ok is false for an undeclared channel.
func (s Schema) ChannelFor(name string) (ChannelDef, bool) {
	var best ChannelDef
	found := false
	for _, c := range s.Channels {
		if !c.Matches(name) {
			continue
		}
		exact := !strings.HasSuffix(c.Name, ".*")
		switch {
		case !found,
			exact && strings.HasSuffix(best.Name, ".*"),
			!exact && strings.HasSuffix(best.Name, ".*") && len(c.Name) > len(best.Name):
			best, found = c, true
		}
	}
	return best, found
}

// TableNames returns every table name sorted, so callers can iterate the
// schema deterministically.
func (s Schema) TableNames() []string {
	names := make([]string, 0, len(s.Tables))
	for name := range s.Tables {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// TableDef is one `table`, `series`, `file`, or `ticket` block from the DSL.
//
// **invariant:** FieldsByName has exactly one entry per element of Fields,
// keyed by FieldDef.Name and pointing at that element; Fields preserves DSL
// declaration order.
// **invariant:** Series is non-nil iff this block was declared with the
// `series` keyword. Regular tables have Series == nil.
// **invariant:** File is non-nil iff this block was declared with the
// `file` keyword. Series, File, and Ticket are mutually exclusive.
// **invariant:** Ticket is non-nil iff this block was declared with the
// `ticket` keyword; its first field is then the parser-injected
// `id uuid pk ->Tickets.id` anchor column.
type TableDef struct {
	Name string
	// Description is the header line's quoted string: one line naming what
	// the resource is, for a reader — human or model — who has only the DSL.
	// Empty when the block declares none.
	Description  string
	Fields       []FieldDef
	FieldsByName map[string]*FieldDef
	Directives   TableDirectives
	// Series holds the time-series configuration when the block was
	// declared with `series Foo { ... }`. nil for plain tables.
	Series *SeriesConfig
	// File holds the file-block configuration when the block was
	// declared with `file Foo { ... }`. nil for plain tables.
	File *FileConfig
	// Ticket marks the block as a typed ticket kind: a 1:1 extension of
	// the Tickets anchor table. nil for plain tables.
	Ticket *TicketConfig
}

// SQLName is the physical Postgres relation this table's rows live in.
// Plain tables lower-case their DSL name; ticket-kind extension tables
// take a `_data` suffix because the bare lower-cased name is reserved
// for the engine-managed anchor⋈extension view that serves reads.
func (t TableDef) SQLName() string {
	if t.Ticket != nil {
		return strings.ToLower(t.Name) + "_data"
	}
	return strings.ToLower(t.Name)
}

// FieldDef is one column line within a table block.
type FieldDef struct {
	Name       string
	Type       FieldType
	Nullable   bool
	PrimaryKey bool
	Unique     bool
	Default    string     // inner text of default(...); empty when unset
	Check      string     // inner text of check(...); empty when unset
	References *Reference // foreign-key target; nil when not a foreign key
	// Inverse is the declared list-field name on the referenced table
	// from `inverse(<name>)` on this foreign-key column. Empty when
	// absent; no inverse list field is generated for a foreign key
	// without the modifier.
	Inverse      string
	Filterable   bool
	Sortable     bool
	ABACTarget   bool
	Hidden       bool
	// Searchable opts the column into full-text indexing. Only valid
	// on text columns; the Atlas emitter creates a GIN expression
	// index over to_tsvector(col) so the _search filter operator can
	// use tsquery semantics.
	Searchable bool
	// IsTimeAnchor marks a timestamptz column as the time axis of a
	// series. Exactly one field per series carries this flag; the
	// parser rejects 0 or 2+.
	IsTimeAnchor bool
	// IsHierarchical marks an ltree column as a tag-path column. The
	// migration emitter auto-creates a GIST index; the engine exposes
	// `_descendant_of` / `_ancestor_of` / `_match` filter ops nested in
	// the column's filter input.
	IsHierarchical bool
	Description    string // trailing quoted string; empty when unset

	// Validators are the rules from `validate(...)` on this field, in
	// declaration order. The engine runs them as a built-in
	// before_create / before_update hook; client codegen mirrors the
	// list so the client and server reject the same inputs.
	Validators []ValidateRule
}

// ValidateRule is one named rule from a field's `validate(...)` list.
// Args is the argument list as supplied in the DSL, parsed but not
// interpreted at parse time — each rule's runtime function decides how
// to consume it. A bare `email` has Args nil; `min=3` has Args
// ["3"]; `oneof=draft submitted approved` has Args ["draft",
// "submitted", "approved"].
type ValidateRule struct {
	Kind string
	Args []string
}

// FieldType is a column type: a base type, an enum carrying its values,
// or a vector(N) carrying its dimension.
type FieldType struct {
	Base       string   // uuid, text, int, decimal, bool, date, time, timestamptz, jsonb, ltree, vector, or enum
	EnumValues []string // populated only when Base == "enum"
	// VectorDim is the embedding dimension, populated only when
	// Base == "vector". The migration emitter and the GraphQL output
	// type both consume it.
	VectorDim int
}

// Reference is a foreign-key target written as `->Table.field`.
type Reference struct {
	Table string
	Field string
}

// TableDirectives holds the table-level `@` directives.
type TableDirectives struct {
	Scoped     bool
	Timestamps bool
	Audit      bool
	// Personal names the recipient column for a `@personal(col)`
	// table: every row belongs to one user, and the engine isolates
	// rows by that column (list/read/create/update/delete plus
	// subscription delivery). Empty when the table is not personal.
	Personal string
	// Audited gates READ capture for the compliance trail: only tables
	// carrying @audited record read events (write capture has no
	// opt-out). Full read-accounting is what HIPAA wants for ePHI, but
	// recording every read of every table is a write-amplification
	// footgun, so the default is off.
	Audited     bool
	Permissions *PermissionDefaults // nil when @permissions is absent

	// CompositeUniques is one entry per `@unique(col_a, col_b, ...)`
	// directive. Single-column uniqueness is expressed on the field
	// itself with the `unique` modifier; this slice carries the
	// multi-column constraints, in declaration order.
	CompositeUniques [][]string
}

// PermissionDefaults is the role pair from `@permissions(read: X, write: Y)`.
type PermissionDefaults struct {
	Read  string
	Write string
}

// SeriesConfig carries the time-series-specific shape of a `series Foo
// { ... }` block. Lives on TableDef.Series; nil for regular tables.
//
// **invariant:** TimeAnchor names a field that exists on the owning
// TableDef with Type.Base == "timestamptz" and IsTimeAnchor == true.
type SeriesConfig struct {
	// TimeAnchor is the name of the field marked with the `time`
	// modifier. Drives both `create_hypertable(..., time_column)` and
	// the `time_bucket` argument of every series query.
	TimeAnchor string

	// Retain is the raw-tier retention window from `@retain(<interval>)`.
	// Empty Shorthand means retention is unset; the migration emitter
	// omits `add_retention_policy` in that case.
	Retain Interval

	// Aggregates lists the `@aggregate(bucket=..., retain=..., from=...)`
	// directives in declaration order. v1 parses and records these but
	// does not emit continuous-aggregate DDL; the smart-router stub
	// always reads raw. Phase 8 activates them.
	Aggregates []AggregateTier
}

// AggregateTier is one declared continuous-aggregate level. `From`
// references either "raw" (the source hypertable) or the bucket shorthand
// of an earlier tier (e.g. "1h"), so a tier chain like raw → hourly →
// daily → monthly is expressible in DSL declaration order.
type AggregateTier struct {
	Bucket Interval
	Retain Interval
	From   string // "raw" or another tier's Bucket.Shorthand
}

// Interval is a duration the DSL accepts in shorthand form and the
// migration emitter renders as Postgres interval syntax. Both forms are
// kept so a re-emit of the IR round-trips byte-equal to the source.
//
// **invariant:** PostgresInterval is non-empty whenever Shorthand is.
// "forever" parses with Shorthand="forever" and an empty
// PostgresInterval — the migration emitter treats that as "no retention
// policy" (TimescaleDB has no infinite-retention sentinel).
type Interval struct {
	Shorthand        string // "7d" / "1h" / "1mo" / "forever"
	PostgresInterval string // "7 days" / "1 hour" / "1 month" / ""
}

// StorageConfig is one @storage directive on a file block: the adapter
// name and its key=value configuration pairs.
//
// **invariant:** Adapter is non-empty; Config is non-nil.
type StorageConfig struct {
	// Adapter is the backend name, e.g. "s3", "backblaze", "drive".
	Adapter string
	// Config is the adapter-specific key=value pairs from the directive.
	Config map[string]string
}

// TicketConfig marks a `ticket Foo { ... }` block: a build-time typed
// ticket kind stored as a 1:1 extension of the TicketAnchorTable row that
// carries the shared ticket identity (kind, title, tree, state, people).
// The engine manages the anchor row's lifecycle and serves reads through
// a flattened anchor⋈extension view; cross-cutting tables keep working
// against the anchor untouched.
//
// The struct is deliberately empty for now — the anchor table name is
// fixed (TicketAnchorTable) and no per-kind configuration exists yet. It
// exists as a pointer so "declared with the ticket keyword" is
// represented the same way as Series and File.
type TicketConfig struct{}

// FileConfig carries the file-storage configuration for a `file Foo
// { ... }` block. Lives on TableDef.File; nil for plain tables and
// series blocks.
//
// **invariant:** Storages is non-empty; each Adapter names a storage
// backend registered at server startup. Duplicate adapters within one
// block are not allowed. The parser does not verify adapters exist —
// that check happens when the engine constructs Storage instances.
// **invariant:** when len(Storages) > 1, the owning TableDef has a
// "kind" field injected by the parser (text, filterable, not nullable).
type FileConfig struct {
	// Storages is the ordered list of @storage directives on this block.
	// Exactly one entry for the common single-backend case; multiple
	// entries enable per-row backend dispatch (Option B).
	Storages []StorageConfig

	// MaxSizeBytes is the upper limit on a single uploaded file. 0
	// means "no limit" — the directive @maxsize(...) was absent.
	MaxSizeBytes int64

	// Mimetypes is the whitelist of allowed Content-Type values from
	// @mimetypes(...). Empty means "any type." Wildcards on the
	// subtype are honoured ("image/*" matches "image/png").
	Mimetypes []string
}
