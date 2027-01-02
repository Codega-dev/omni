# Owned signature vocabulary. The plugin announces this as its fragment in the
# registration frame; it is a PROPOSAL until an operator approves it via
# /schema/apply with the plugin name as the fragment, and the server never
# applies it on its own. Until then signing is unavailable and every other wiki
# feature works.
#
# Migration stays the server's job: this file declares vocabulary, never DDL.
#
# WikiSignatures: every row is an event and the plugin only ever inserts: who has signed is
# worked out from the rows (plugins/wiki/internal/sign), never stored.

table WikiSignatures {
  id            uuid        pk  default(gen_random_uuid())
  kind          enum(signed, withdrawn, published, corrected) filter "What happened"
  repo          text        default('') filter "The repository's configured name; empty when the plugin has none"
  draft         text        filter           "The draft it happened in"
  request_id    uuid        ?   filter       "The draft's request for signatures; draft names are used again, this is not"
  page_path     text        filter           "The page, relative to the repository root"
  user_id       uuid        ?   filter       "users.id of the person the server vouched for"
  email         text        filter           "The person's address, trimmed and lower-cased"
  seq           int                          "This row's place among the person's rows for the page in this request, from 1"
  name          text                         "The person's name on their account at the time"
  title         text        default('')      "The job title they gave"
  meaning       text        default('')      "What the signature means: approved"
  fingerprint   text                         "What was signed: the page without its signed key, and its images"
  page_version  text        default('')      "The page's own version, as written in it"
  draft_commit  text        default('')      "The draft commit the page was read at"
  trunk_commit  text        default('')      "The commit that reached the published pages, on published and corrected rows"
  auth_method   text        default('')      "How the person signed in again: oidc or email"
  auth_time     timestamptz ?                "When the person signed in again"
  batch_id      uuid        filter           "The act of recording this row belongs to"
  batch_size    int         default(1)       "How many rows that act records; none counts until all exist"
  refers_to     uuid        ?                "The row a withdrawal or publish is about"
  reason        text        default('')      "Why, when the person gave a reason"

  @unique(request_id, page_path, email, seq)
  @timestamps
}

# What people say of the search, and the questions it had no answer to: what is
# missing from the wiki or hard to find. The plugin only adds rows.
table WikiSearchFeedback {
  id          uuid  pk  default(gen_random_uuid())
  kind        enum(reported, unanswered) filter "Somebody reported a result, or there was no answer"
  repo        text  default('') filter "The repository's configured name"
  query       text                     "What was searched for"
  page_path   text  default('') filter "The result it is about, relative to the repository root; empty when it is about all of them"
  page_title  text  default('')        "The page's title at the time"
  comment     text  default('')        "What the person wrote"
  user_id     uuid  ?   filter         "users.id of the person the server vouched for"
  email       text  default('')        "The person's address at the time"

  @timestamps
}

# Which version of a page a translation was made from, or found to say the same as.
# The plugin only ever inserts. Without the table everything about translations still
# works, and how old one is goes by the times of its and the page's commits.
table WikiTranslations {
  id             uuid  pk  default(gen_random_uuid())
  repo           text  default('') filter "The repository's configured name; empty when the plugin has none"
  path           text  filter             "The translation, relative to the wiki's root"
  version        text  filter             "The version of the translation (its git blob id)"
  source_path    text                     "The page it translates"
  source_version text                     "The version of that page it says the same as"
  how            enum(translated, confirmed) "Whether a model translated it, or somebody looked at both and found them alike"
  user_id        uuid  ?                  "users.id of the person who asked for the one or did the other"

  @unique(repo, path, version, source_version)
  @timestamps
}

# Fired when what the wiki answers has changed: the published pages, or a
# draft's pages or details. The payload is {draft, head?, paths?} and never any
# page's text. Every wiki role is granted its subscription (roles.txt).
channel wiki.changed "Fired when the published pages or a draft change; subscribers re-read" {
  access granted
}

# People editing one page of a draft together. The events carry what they type,
# so only those who may save the page have it (roles.txt): a reader reads what
# has been saved. garnish names a session doc.wiki.<draft id, escaped><page path>.
# This name is longer than core's doc.*, so it alone decides here.
channel doc.wiki.* "Co-editing session of one page of a wiki draft" {
  access granted
}

# The same two for a repository that belongs to a group (WIKI_REPOSITORIES). An
# event names the group, and only those take part whose grant reaches it, so an
# editor of one repository neither hears nor types into a draft of another.
# The payload of wiki.repo.changed also has repo, the repository's name; garnish
# names a session doc.wiki_repo.<group id>/<repo>/<draft id, escaped><page path>.
channel wiki.repo.* "Fired when a repository of a group changes; subscribers re-read" {
  access scoped
}

channel doc.wiki_repo.* "Co-editing session of one page of a draft in a repository of a group" {
  access scoped
}

# Drafts waiting to be published at a set time. A row is gone once the draft is
# published, the schedule is cancelled, or the draft has changed. Only the plugin
# writes here: whoever could, could publish in another person's name.
table WikiSchedules {
  id               uuid        pk  default(gen_random_uuid())
  repo             text        default('') filter "The repository's name; empty for the first"
  draft            text        filter           "The draft"
  head             text                         "The draft commit that was scheduled; a draft changed since is not published"
  publish_at       timestamptz sort             "When to publish"
  message          text        default('')      "What the publish is to say"
  minor_correction bool        default(false)   "Publish with the signatures the published pages have"
  skip_change_logs bool        default(false)   "Publish though a guide's own page says nothing of the change"
  user_id          uuid                         "users.id of the person who scheduled it, who must still be allowed to publish at that time"
  email            text        default('')      "Their address at the time"
  state            enum(waiting, failed) default('waiting') "failed: the time came and it was not published"
  attempts         int         default(0)       "How often publishing broke off"
  last_error       text        default('')      "Why it was not published"

  @unique(repo, draft)
  @timestamps
}
