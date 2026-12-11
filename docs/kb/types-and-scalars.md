# Types & scalars

Every column has a base type. The parser recognizes a closed set of them
(`gen/parser/parser.go`, `baseTypes`, plus the parametric `enum(...)` and
`vector(N)`), the IR carries each as a `FieldType` (`gen/ir/types.go`), and the
engine maps each to a GraphQL output type (`internal/engine/schema.go`,
`outputTypeFor`). This page is the mapping table and the per-type detail.

The server stays dumb here too: there is no per-application type, no custom
domain scalar baked into the engine. The set below is fixed, generic, and the same
for every schema.

## The mapping at a glance

| DSL type | GraphQL type | Postgres | Source of the scalar |
|---|---|---|---|
| `uuid` | `UUID` (custom scalar) | `uuid` | `engine/scalars.go` `UUIDScalar` |
| `text` | `String` | `text` | graphql-go built-in |
| `int` | `Int` | `int` | graphql-go built-in |
| `decimal` | `Float` | `numeric` | graphql-go built-in |
| `bool` | `Boolean` | `boolean` | graphql-go built-in |
| `date` | `Date` (custom scalar) | `date` | `engine/scalars.go` `DateScalar` |
| `time` | `Time` (custom scalar) | `time` | `engine/scalars.go` `TimeScalar` |
| `timestamptz` | `DateTime` | `timestamptz` | graphql-go built-in |
| `jsonb` | `JSON` (custom scalar) | `jsonb` | `engine/scalars.go` `JSONScalar` |
| `ltree` | `Ltree` (custom scalar) | `ltree` | `engine/scalars.go` `LtreeScalar` |
| `enum(...)` | per-(table,field) GraphQL enum | `text` + check / enum type | `engine/schema.go` `enumType` |
| `vector(N)` | `[Float!]` | `vector(N)` (pgvector) | `engine/schema.go` `outputTypeFor` |

The four custom scalars (`UUID`, `Date`, `Time`, `Ltree`) plus `JSON` are defined in
`internal/engine/scalars.go`. The rest reuse graphql-go's built-ins. The same
GraphQL type is used for a field's output, its create/update input, and the value
side of its filter operators — so the wire form is consistent everywhere a column
appears.

## The base types

### uuid → `UUID`

An RFC-4122 UUID, serialised as a canonical 36-character string. The `UUIDScalar`
validates input: a value that doesn't parse as a UUID is coerced to `nil` so
graphql-go reports a coercion error rather than passing garbage to Postgres. On the
way out it accepts whatever pgx hands back — a `uuid.UUID`, a `[16]byte`, a string,
or raw bytes — and renders the canonical string.

Nearly every table's primary key is `uuid pk default(gen_random_uuid())`.

### text → `String`, int → `Int`, decimal → `Float`, bool → `Boolean`

The four plain scalars map to graphql-go built-ins with no custom coercion.
`decimal` is stored as Postgres `numeric` but surfaces as a GraphQL `Float`.

### date → `Date`

A calendar date with no time-of-day and no zone. Wire format is ISO-8601
`YYYY-MM-DD` (e.g. `"2026-05-28"`). pgx decodes Postgres `date` as a `time.Time` at
UTC midnight; the scalar formats it back to the date string on output and validates
the string shape on input.

### time → `Time`

A wall-clock time-of-day with no date and no zone. Wire format is ISO-8601
`HH:MM:SS` (e.g. `"09:00:00"`); the shorter `HH:MM` form is accepted on parse but
serialised back in the seconds form. Sub-second precision is intentionally dropped
on the wire — for finer granularity use `timestamptz`.

### timestamptz → `DateTime`

An instant on the timeline, with zone. Maps to graphql-go's built-in `DateTime`
scalar (RFC-3339). This is the type `@timestamps` uses for the auto-added
`created_at` / `updated_at` columns, and the only type a `series` time anchor may
carry.

### jsonb → `JSON`

An arbitrary JSON value — object, array, or scalar. The `JSONScalar` preserves
shape: a client sends `{"foo": 1, "bar": [true]}` verbatim and receives it back
untouched. The engine stores the parsed value and lets pgx encode it for the
Postgres `jsonb` column. Inline literal objects in a query (`data: {foo: 1}`) are
supported — the scalar converts the AST into the same shape variables produce.

### ltree → `Ltree`

A Postgres ltree path — dot-separated labels of `[A-Za-z0-9_]`, e.g.
`"root.org1.team_a"`. The `LtreeScalar` carries it as a string; label validation is
left to Postgres on INSERT/UPDATE. ltree columns get extra hierarchical filter
operators and, under the right table shape, an auto-managed materialized path — see
[Relations & hierarchies](relations-and-hierarchies.md).

## Enums

`enum(a, b, c)` is an inline value list. Each value must be a distinct identifier;
the parser rejects an empty value or a duplicate. The engine builds a **distinct
GraphQL enum type per (table, field)** — two tables that each declare a `status`
enum get separate types, because graphql-go refuses two types sharing a name. The
type is named `<Table>_<field>Enum` and each value is named **exactly as the DSL
writes it** (`enumType` in `engine/schema.go`), so the database, the API and the
screen agree:

```
kind  enum(human, plugin)  default('human')   "account kind"
```

yields a `Users_kindEnum` with values `human` and `plugin`. Clients send and read
`human`, the same string the database holds; the upper-case spelling (`HUMAN`) is
a validation error. A value must be a valid GraphQL name and may not be `true`,
`false` or `null`; the engine refuses a schema that declares one. Only these
value enums are named as written — the selector enums (ORDER BY columns,
`ASC`/`DESC`, aggregate and group-by fields, series options) name columns or
operations, not stored values, and keep their upper-case names.

Enum columns also get a per-(table,field) filter input (`<Table>_<field>EnumFilter`)
whose `_eq` / `_neq` / `_in` / `_nin` values are typed to the enum itself, rather
than the shared scalar filters the plain types use.

## Vectors

`vector(N)` declares an embedding column of dimension `N` (a positive integer),
stored via pgvector. On the wire it appears as `[Float!]` — a list of floats. The
list is intentionally **not** length-constrained in GraphQL (graphql-go can't
enforce a list length); the database enforces the dimension at insert time. Vector
columns get a `_near` filter operator for similarity search, which reshapes the
query's `ORDER BY` + `LIMIT` rather than acting as a `WHERE` clause.

## Nullability

A column is non-nullable by default. The `?` modifier makes it nullable. This drives
the GraphQL type wrapping (`scalarField`, `inputFields`):

- **Output:** a non-nullable column's type is wrapped in `NonNull` (`UUID!`,
  `String!`); a nullable column is the bare type.
- **Create input:** a non-nullable column **without** a `default(...)` is required
  (`NonNull`) — the client must supply it. A non-nullable column **with** a default,
  or a nullable column, is optional.
- **Update input:** every field is optional, so a caller can patch any subset of
  columns.

Two categories of column never appear in inputs regardless of nullability: `hidden`
columns, and the auto-managed ltree `path` (the engine computes it — see
[Relations & hierarchies](relations-and-hierarchies.md)). The primary key is also
omitted from inputs, except a `series` time anchor, which is both the PK and the
value the caller is timestamping.

## See also

- [Schema DSL](schema-dsl.md) — where types are written and the modifiers that
  decorate them.
- [Relations & hierarchies](relations-and-hierarchies.md) — `ltree` and its
  hierarchical filters in depth.
- [Queries & filtering](queries-and-filtering.md) — the filter operators each type
  exposes.
