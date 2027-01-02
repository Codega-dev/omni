// Package omnichat is the client side of omni's chat: what a glimmer
// application needs to chat through omni without owning a GraphQL
// client or re-implementing the conversation bookkeeping.
//
// A conversation is a Conversations ticket; its thread is the ticket's
// TicketComments rows with TicketCommentTurns facts beside them. The
// package reads and writes those rows through the Transport the
// application supplies (its own GraphQL client), calls the chat
// plugin's handlers through the same Transport, and talks to omni's
// /v1 and /mcp routes over HTTP directly.
//
// # Invariants
//
//   - The package never imports a garnish package. It depends only on
//     glimmer (llmchat and inputs) and the standard library, so it
//     builds for the browser (GOOS=js GOARCH=wasm) and any application
//     can adopt it without pulling in another application's code.
//   - The package never owns a GraphQL client. Every query, mutation
//     and plugin call goes through Config.Transport, and every upload
//     through Transport.Upload. A fake Transport therefore exercises
//     the whole package without a server.
//   - The first List in one process for one person calls
//     chat.conversations.import once and waits for it, so the recent
//     list includes conversations copied from the old chat tables.
//     The import runs at most once per person per process, across
//     every Store built from the same Config.
//   - Archive is refused while a turn is streaming, with an error
//     telling the person to stop the reply first; the ticket moves to
//     archived only through the workflow state, never by deleting.
//   - A tool row for a mutate call whose result created rows carries
//     Meta["filed"] with the comma-joined ids, in History.Rows and in
//     live tool results alike (filedIDs).
//   - A tool needs approval unless the server reports it read-only
//     and its owner is omni, mci or search, or one that the application
//     trusts too (NewToolSource). An absent read-only hint means the
//     tool writes.
//   - Service is one per chat tab. It owns one llmchat.Session; the
//     session is primed from a stored conversation on Open, and a
//     fresh Respond creates a conversation, publishes it, and sets
//     the X-Omni-Conversation header. Cancelling Respond's context
//     stops the saved turn, so Stop in the Chat does not leave a
//     turn running server-side.
package omnichat
