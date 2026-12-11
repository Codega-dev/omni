// Package eventbus carries mutation events from Postgres to in-process
// GraphQL subscribers — the hand-written half of Phase A13.
//
// A mutation calls Notify inside its transaction, emitting pg_notify on the
// "events" channel, so the event commits with the mutation or not at all. A
// Listener LISTENs on that channel and republishes every notification through
// a Hub, which fans it out to the subscription resolvers' channels.
//
// **invariant:** a Hub delivers an event only to subscribers whose resource
// type matches it; a subscriber that cannot keep up is dropped, never blocked.
package eventbus
