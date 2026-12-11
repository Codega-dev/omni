// Package ir defines the intermediate representation of a parsed schema DSL.
//
// A Schema is the typed tree the code generator consumes: Schema holds
// TableDef values, each TableDef holds an ordered slice of FieldDef plus a
// name-keyed index into it, and each FieldDef carries a column's type,
// constraints, and generator hints.
//
// **invariant:** in a Schema returned by parser.Parse, every TableDef has one
// FieldsByName entry per element of Fields — keyed by FieldDef.Name and
// pointing at that element — and Fields preserves DSL declaration order.
// **invariant:** every non-nil FieldDef.References names a table and field
// that exist elsewhere in the same Schema.
package ir
