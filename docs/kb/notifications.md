# Notifications

Garnish apps need an in-app notification feed: "your ticket moved", "a plan
landed", "the server restarts at six". A plugin or the server produces the
notice; a person reads it in a NotificationList widget and taps its button
to land on the page or widget the notice is about. Nothing else in omni
holds such rows: `CommMessages` is the e-mail thread log, `AuditEvents` is
the compliance trail, neither is addressed to a person.

The server itself writes backup-health notices directly (`source` = `system`,
`resource_type` = `backups`, one `scope` = `user` row per enabled human
`system_admin` of the root group, all sharing a `broadcast_id`): `Backups have
stopped` when the newest backup goes stale, and `Backups are running again`
when a fresh one lands, dismissing the open error copies. See
[Backup & recovery](backup-and-recovery.md) for when they fire.

A row is always one recipient's copy. A server-wide notice is fanned out at
creation into one row per user, all sharing a `broadcast_id`, so "mark read"
and "dismiss" are plain updates of the caller's own row, the unread count is
an ordinary aggregate (`read_at is null`), and the live feed is the ordinary
`<table>Events` subscription. The alternative — one shared row plus a
per-user receipts table — would need a "not exists" query shape the generated
GraphQL does not have and a second table in every filter.

## The table

`schema/core-notifications.dsl` (`Notifications`, `@personal(recipient_id)`):

| Column | Meaning |
|---|---|
| `recipient_id` | the user this copy belongs to; `@personal` keys on it |
| `scope` | who the notice was addressed to (`server`, `group`, `user`); every row is still one recipient's copy |
| `group_id` | the group a group-scoped notice was addressed to; null otherwise |
| `broadcast_id` | shared by every copy of one server- or group-wide notice |
| `severity` | `info`, `success`, `warning`, `error` |
| `title`, `body` | headline and supporting line |
| `icon` | icon name; empty = the severity's icon |
| `action_label`, `action_url` | button text and the app URL it opens; empty = no button |
| `source` | producer: a plugin name, `system`, or a table name (open vocabulary) |
| `resource_type`, `resource_id` | the notice's subject when any (lowercased table name, canonical UUID string) |
| `read_at`, `dismissed_at` | null until the recipient reads / dismisses |
| `created_at` | feed order, newest first (`sort`) |

The table is **not** `@scoped`: the recipient is the scope, and a
server-wide notice crosses tenants by design.

## Who may create what

- A **human** caller creates only `scope = 'user'` rows addressed to
  themselves: the hook sets `recipient_id` to the caller's id, rejects a
  different supplied value, and forces `scope` to `'user'`.
- A **plugin** may create `server` and `group`
  notices (unrestricted, like the scoped all-groups bypass). Only a plugin
  caller fans out; a human row never does.

## Fan-out

An `after_create` hook fans out `server` and `group` rows (copies carry
`scope` preserved but a non-null `broadcast_id`; the hook skips any row
that already has one, so a copy never fans out again):

- `server` targets every enabled human user (`Users.kind = human`,
  `disabled = false`).
- `group` targets every enabled human with a membership in the row's
  `group_id` or any group beneath it.
- The original row stays the creator's own copy; the fresh `broadcast_id`
  is written back onto it. A failed copy logs and continues.

A user created later misses past broadcasts. That is accepted and
documented here so no reader invents retroactive delivery.

## The button

`action_url` holds the app URL the button opens (`#/<page>/<widget>`).
Glimmer defines its grammar; see the glimmer nav docs. Empty means no
button.

## See also

- [Permissions & scoping](permissions-and-scoping.md) — the `@personal`
  enforcement and subscription rule.
- [Subscriptions & events](subscriptions-and-events.md) — the live feed.
