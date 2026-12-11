# Ephemeral channels the core deployment configures. A channel has no
# table and no rows: the `publish` mutation sends on it and
# `events(types: [...])` listens, and the block is the whole configuration
# of who may do which (see docs/kb/subscriptions-and-events.md). A channel
# no block declares is refused on both ends.
#
# Plugins declare their own channels in their schema fragments (chat.*,
# git.changed); garnish is a human client with no fragment, so the channel
# its collaborative editor rides on is configured here.

channel doc.* "Collaborative editing session for one open document" {
  access open
}
