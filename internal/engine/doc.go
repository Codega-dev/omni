// Package engine is the spike for Landing C — the runtime IR-driven
// GraphQL server. Today it contains exactly enough code to validate
// that graphql-go/graphql can build a usable schema from an ir.Schema
// at runtime and answer queries against a stub data source.
//
// If this spike works, the engine grows to host the SQL builder, the
// dynamic dispatch resolver, the permission integration, and the
// subscription transport. If it doesn't, we switch GraphQL libraries
// (see Landing C design notes) before committing the rest.
//
// **invariant:** none — see individual exported symbols.
package engine
