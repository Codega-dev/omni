# plugins / wiki

Part of [plugin context pages](../index.md). The wiki plugin serves GLFM
markdown pages to garnish's wiki viewer. It reads page bodies from the file
store or through the [git](../git/git.md) plugin over HTTP, derives the sidebar
hierarchy from YAML front matter and directory structure, and serves page
content on demand.

No database tables are used — all state is in-memory: fully built on
startup, then reloaded incrementally on backend change events (and on
`wiki.refresh`), re-downloading only the files that actually changed. This
is the composition pattern the plugin model exists for: the wiki plugin
owns presentation (tree derivation, page serving) and reaches another
plugin for storage, with the server authenticating the hop.

## Handlers

- `wiki.tree {}` — the sidebar node list.
- `wiki.page { slug }` — one page's title and body.
- `wiki.refresh {}` — rebuild from the backend now.

There is no API key to manage: the plugin runs on the server's host and
takes an ephemeral key from the loopback-only `/plugin/bootstrap`
endpoint at startup.

## Permissions manifest

What this plugin may touch is declared in
[`plugins/wiki/permissions.txt`](../../../../plugins/wiki/permissions.txt):
one `<action> <resource>` grant per line, announced at registration and recorded as `declared_permissions`, materialised when an operator approves the AccessRequests ticket the server files (see [Plugins](../../plugins.md) (Permissions)).

## See also

- [Plugins](../../plugins.md) — the plugin model, auth, and the request envelope.
- [git](../git/git.md) — the file backend this plugin reads through.

## Requirements

```omni-table
query: table
table: requirements
columns: [title, origin, coverageState]
hierarchy: parentId
insertDefaults: {"component": "plugins/wiki"}
filter: {"component": {"_in": ["plugins", "plugins/wiki"]}}
```
