// Package embedqueue fills in the vectors of search_chunks rows.
//
// Indexing writes a chunk with a NULL embedding and its embed_input; that row
// is a queue entry. A chunk is PENDING when embedding IS NULL AND embed_input
// IS NOT NULL AND embed_error IS NULL. Its text is keyword-searchable at once
// and becomes searchable by meaning when a lane writes the vector.
//
// A Lane is a name, an embedder, a batch size and a concurrency. Every lane
// claims from the same queue, ordered by (embed_backfill, queued_at), so
// non-backfill work (pushes, edits) is taken first by whichever lane is free.
//
// **invariant:** a batch is claimed with FOR UPDATE SKIP LOCKED in a
// transaction that stays open across the Embed call, so a crashed or cancelled
// worker releases its rows and no chunk is ever embedded by two workers at
// once.
//
// **invariant:** a vector and the clearing of embed_input are written in the
// same transaction as the claim; a row is never left with neither.
//
// **invariant:** a lane goroutine exits only when its context is cancelled (or
// its lane is refused by the parity check); no embedding failure ends it.
//
// **invariant:** Status carries counts, lane names and error text, never chunk
// text.
package embedqueue
