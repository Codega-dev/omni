# Web apps: the stored model behind publishing a compiled web app onto a
# running server. A group has at most one app (WebApps, one row per group);
# each publish records an immutable WebAppVersions row; the app's bytes live
# in WebAppFiles, the same file primitive Files uses, stored under the apps
# prefix. Serving and the publish route live in cmd/omni (apps.go); see
# docs/kb/web-apps.md.

table WebApps {
  id               uuid  pk  default(gen_random_uuid())
  group_id         uuid  unique  ->Groups.id                  "One app per group"
  live_version_id  uuid  ?  ->WebAppVersions.id               "Currently served version; server-written"
  client_id        text  ?  unique  hidden                    "The OAuth client that belongs to the app; server-written — a GraphQL write that sets it is refused"

  @timestamps
  @scoped
}

table WebAppVersions {
  id            uuid          pk  default(gen_random_uuid())
  group_id      uuid          ->Groups.id
  label         text          ?                                "Human label for the version"
  created_by    uuid          ->Users.id
  published_at  timestamptz   ?                                "When this version went live; server-written"

  @timestamps
  @scoped
}

file WebAppFiles {
  id            uuid          pk  default(gen_random_uuid())
  group_id      uuid          ->Groups.id
  version_id    uuid          ->WebAppVersions.id  filter
  path          text                                         "Path inside the app, forward slashes (index.html, assets/app.js)"
  filename      text
  mime_type     text
  size_bytes    int
  content_hash  text          ?
  storage_key   text          hidden
  confirmed_at  timestamptz   ?
  uploaded_at   timestamptz   default(now())

  @storage(backblaze, bucket=garnish, region=us-east-005, prefix=apps)
  @maxsize(200mb)
  @scoped
}