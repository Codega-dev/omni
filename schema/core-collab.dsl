# Ephemeral channels the core deployment configures. A channel has no
# table and no rows: the `publish` mutation sends on it and
# `events(types: [...])` listens, and the block is the whole configuration
# of who may do which (see docs/kb/subscriptions-and-events.md). A channel
# no block declares is refused on both ends.
#
# Plugins declare their own channels in their schema fragments (chat.*,
# git.changed, doc.wiki.*); garnish is a human client with no fragment, so the
# channel its collaborative editor rides on is configured here.
#
# The events of a session carry the text people are typing, and whoever may
# publish types with them, so it is granted, and no role holds it to begin with:
# co-editing is off until an operator grants `subscribe` and `write` on
# `channel:doc.*` to a role. Session names can be guessed, so that role reaches
# every document. A longer declared name has its own grant: doc.*'s does not
# reach the wiki's pages, doc.wiki.* (plugins/wiki/wiki.dsl).

channel doc.* "Collaborative editing session for one open document" {
  access granted
}
