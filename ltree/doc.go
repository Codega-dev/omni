// Package ltree builds and validates Postgres ltree paths — the materialised
// hierarchy paths the generated server stores for infinitely nestable groups.
//
// Reparenting is supported: a path, once built, moves via a one-statement
// subtree rewrite in the engine (see engine.SubtreeMover); this package
// only constructs and checks paths, it never rewrites a subtree.
//
// **invariant:** a path returned by Child is accepted by Valid.
// **invariant:** every ltree label contains only letters, digits, and
// underscores, and is non-empty.
package ltree
