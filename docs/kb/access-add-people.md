# Adding people: `POST /access/add-people`

`POST /access/add-people` adds members and invites in one call. It is
mounted on the main host behind the ordinary authenticator (session token
or API key; no OAuth, delegated or app token).

## The request

```json
{
  "group_id": "<uuid>",
  "role_id": "<uuid>",
  "entries": ["alice@example.com", "@example.com"],
  "dry_run": false
}
```

An entry is an email address or `@domain`. Addresses are normalised
exactly as sign-in normalises them (trimmed and lowercased); anything
else is a 400 naming the entry.

## Who may call

The permission engine must allow the caller `write` on `memberships`
and `write` on `signuprules`, each with the group's path as the target
path. The role must be defined in that group and must not be an
exception role (`origin` set), nor `system_admin` outside the root
group. A personal group is refused. Each refusal is a 403 or 400 with
one plain sentence.

## The answer

```json
{
  "written": true,
  "steps": [
    { "entry": "alice@example.com", "kind": "membership" },
    { "entry": "@example.com", "kind": "domain_rule" }
  ]
}
```

One step per entry, in the order given, each with `entry`, `kind`,
`reason`, `blocked_at_group` and `replaces_role`. `kind` is one of:

- `membership` — the address belongs to a `human` account that does not
  hold this role in this group; a `Memberships` row is written. A
  disabled person's account is answered `membership` like any other.
- `already_member` — it already holds this role in this group. Nothing
  is written.
- `invite` — no account; an `allow` sign-up rule for this exact
  address, group and role is written. When an `allow` rule for the
  same group and address exists, its role is replaced and
  `replaces_role` names the old role; when it already names this role,
  nothing is written and the kind stays `invite`.
- `domain_rule` — an `@domain` entry; the same as `invite` for the
  domain. Existing accounts at that domain are not touched.
- `blocked` — nothing will be written. `reason` is `deny_rule` when a
  deny sign-up rule would stop the invite or the domain rule (using
  the same matching sign-in uses; `blocked_at_group` is the group's
  name, empty for a rule with no group), or `cannot_add` when the
  address belongs to a service or plugin account. The answer gives no
  further detail.

## Dry run and transaction

With `dry_run` true nothing is written and `written` is false.
Otherwise every `membership`, `invite` and `domain_rule` step is
written in one transaction; if any write fails nothing is written and
the call answers with the error. One audit event `access.add-people`
records the caller, the group, the role and the count of each kind,
never the addresses of blocked entries.

## What the call reveals

The call reveals only whether an entered address has an account that
can be added to the group, and only to a caller allowed to add members
there. Steps carry no display name and no account kind.

The deny matching is the server's own (`fetchSignupRules`,
`resolveSignup`). An auth plugin with different sign-up rules could
decide differently at sign-in.
