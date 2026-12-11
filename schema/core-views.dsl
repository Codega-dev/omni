# Saved views: glimmer screens an AI client writes over MCP and garnish opens.
# A view is plain text that omni stores and never executes; a row with a text
# column is reachable through the existing `mutate` tool, so omni gains no tool
# and no semantics. Rows are bound to the caller's groups by @scoped.

table SavedViews {
  id            uuid  pk  default(gen_random_uuid())
  group_id      uuid      ->Groups.id  filter    "Required by @scoped"
  owner_user_id uuid      ->Users.id             "Author, stamped on create"
  name          text      filter sort            "Unique within the group; how a view is addressed"
  title         text      sort                   "Shown in the list of views"
  source        text      check(length(source) <= 262144)  "The view's .glimmer.go text (max 256 KiB). Stored, never executed by omni"

  @unique(group_id, name)
  @audit
  @timestamps
  @scoped
}

# Saved tree filters: named filters for one bound table, so they follow a
# person across machines. A filter is plain text that omni stores and never
# interprets; garnish encodes a Tree's state with EncodeTreeQuery and decodes
# it with DecodeTreeQuery, and a row garnish cannot decode is skipped when
# listing.
#
# A private filter belongs to a person; a shared filter belongs to a group.
# shared_group_id null means private to the author. Set, the filter is shared
# with that group and every group beneath it: the direction grants travel (a
# filter shared at acme reaches acme.sales and acme.support), not the
# direction @scoped rows are visible. The table is not @scoped; the server
# enforces who sees and who changes a row (RegisterSavedFilterHooks):
#
#   - Its author sees it, and for a shared filter so does every member of the
#     group it is shared with, of a group above it, or of a group beneath it.
#   - Anyone may share their own filter into a group they belong to (directly
#     or through a group above it). Sharing changes no data.
#   - A shared filter may be changed or deleted by its author and by a curator
#     of its group: a caller holding write on the pseudo-resource
#     sharedfilters with reach to that group (granted there, on an ancestor,
#     or in root), the way schema works. The author may share, move within
#     the groups they could share into, or unshare; a curator who is not the
#     author may only unshare (shared_group_id back to null, private to its
#     author again). Only a curator changes owner_user_id, and only on a
#     shared filter (handing it on when its author leaves).
#   - A private filter is changed and deleted by its author alone; nobody
#     else sees it.
#   - A row that predates sharing has a null shared_group_id, so it stays
#     private to its author.
#
# Each person's default filter for a table is a pointer they own, in
# SavedTreeFilterDefaults, so a person can make someone else's shared filter
# their default. There is no group-wide default and no per-filter share list.

table SavedTreeFilters {
  id              uuid  pk  default(gen_random_uuid())
  owner_user_id   uuid      ->Users.id   filter    "Author, stamped on create"
  shared_group_id uuid  ?   ->Groups.id  filter    "Null = private to the author; set = shared with this group and every group beneath it"
  scope_key       text      filter                  "Which table this filter belongs to, e.g. pages.Tickets/Tree1"
  name            text      sort                    "How a filter is addressed; unique within the owner's scope"
  query           text      check(length(query) <= 16384)  "The EncodeTreeQuery text (max 16 KiB). Stored, never interpreted by omni"

  @unique(owner_user_id, scope_key, name)
  @audit
  @timestamps
}

# Saved tree filter defaults: each person's "default filter for this table",
# a pointer the person owns (@personal), so a person can make someone else's
# shared filter their default without touching that filter. One per person
# and scope. filter_id deliberately has no foreign key: a filter may be
# deleted or unshared while someone points at it, and neither may be blocked
# by, or fail because of, another person's pointer. A reader ignores a
# pointer to a filter they cannot see.

table SavedTreeFilterDefaults {
  id         uuid  pk  default(gen_random_uuid())
  user_id    uuid      ->Users.id  filter    "Whose default this is; @personal keys on it, stamped on create"
  scope_key  text      filter                "Which table the default applies to, e.g. pages.Tickets/Tree1"
  filter_id  uuid                            "The SavedTreeFilters row to apply. No foreign key on purpose: deleting or unsharing a filter is never blocked by, and never fails because of, someone's pointer; a reader ignores a pointer to a filter they cannot see"

  @unique(user_id, scope_key)
  @timestamps
  @personal(user_id)
}

# Saved board layouts: how a person arranged the lanes of one kanban board
# (which values show in which lane, the lane titles, their order), so the
# arrangement follows them across machines. A layout is plain text that omni
# stores and never interprets; glimmer encodes it with EncodeKanbanLayout and
# decodes it with DecodeKanbanLayout.
#
# A layout is always private to its owner: one per person and board, with no
# name, no default and no sharing, so there is no shared_group_id. The table
# is not @scoped; the server enforces who sees and who changes a row with the
# private-row rules of SavedTreeFilters (RegisterSavedFilterHooks): the owner
# is stamped on create, only the owner sees, changes or deletes a row, and the
# owner never changes. A writer lists first, then updates the row when one
# exists and creates it when none does.

table SavedBoardLayouts {
  id              uuid  pk  default(gen_random_uuid())
  owner_user_id   uuid      ->Users.id   filter    "Owner, stamped on create"
  scope_key       text      filter                  "Which board this layout belongs to, e.g. pages.Board/Board1"
  layout          text      check(length(layout) <= 16384)  "The EncodeKanbanLayout text (max 16 KiB). Stored, never interpreted by omni"

  @unique(owner_user_id, scope_key)
  @audit
  @timestamps
}
