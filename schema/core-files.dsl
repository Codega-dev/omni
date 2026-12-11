# The file primitive: the `file` block plus the folder tree and ACLs that give
# it a place and a permission model. Appendages of the primitive, so core —
# the same argument that keeps the ticket appendages below in core.

table Folders {
  id        uuid   pk  default(gen_random_uuid())
  group_id  uuid       ->Groups.id                      "Scopes the folder tree to one org/group"
  parent_id uuid   ?   ->Folders.id                    "Null = root folder; auto-manages path"
  name      text       filter                           "Display name of this folder segment"
  path      ltree      unique  sort                     "Auto-managed materialized path, do not set manually"

  @timestamps
}

file Files {
  id            uuid        pk  default(gen_random_uuid())
  group_id      uuid        ->Groups.id
  owner_user_id uuid        ->Users.id                  "Accountability owner; always has implicit manager access"
  folder_id     uuid    ?   ->Folders.id                "Containing folder; null = root"
  filename      text
  mime_type     text
  size_bytes    int
  content_hash  text        ?
  storage_key   text        hidden
  confirmed_at  timestamptz ?
  uploaded_at   timestamptz default(now())

  @storage(backblaze, bucket=garnish, region=us-east-005, prefix=garnish)
  @maxsize(50mb)
  @scoped
}

table FileAcls {
  id        uuid  pk  default(gen_random_uuid())
  file_id   uuid  ?   ->Files.id    filter               "non-null for file-level grants; null for folder-level grants"
  folder_id uuid  ?   ->Folders.id  filter               "non-null for folder-level grants; applies to folder and all descendants"
  principal text        filter                           "user:<uuid> | group:<uuid> | *"
  level     text        filter                           "manager | edit | comment | view"

  @timestamps
}

