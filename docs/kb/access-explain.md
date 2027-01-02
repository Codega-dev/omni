# Access explain

`POST /access/explain` answers why the permission engine allows or refuses a
user an action on a resource in a group. It is a read-only explanation of
standing grants, built from the engine's own rule query, not a second
restatement of its conditions.

## The request

```json
{"user_id": "...", "resource": "invoices", "action": "read", "group_id": "..."}
```

- `resource` and `action` are lower-cased, as the engine does. An action
  outside the closed vocabulary (`read`, `write`, `delete`, `subscribe`,
  `invoke`, `transition`, `assign`, `change_owner`) is a 400 naming the
  valid ones.
- An unknown `user_id` or `group_id` is a 404.
- The route mounts on the main host behind the ordinary authenticator:
  session token or API key. It accepts no OAuth, delegated or app token.

## Who may ask

The caller is the user asked about, or the permission engine allows the
caller `write` on `memberships` with the group's path as the target path —
the people who manage access in that group. Anyone else gets a 403 with
one plain sentence.

One narrow exception for a plugin account: when it is not the user asked
about and does not hold that `write`, it may ask whether another user may
`invoke` a handler the plugin itself serves. The `action` must be `invoke`
and the `resource` must be `handler:<name>`, where the server's plugin
registrations name the caller's own account as the handler's owner. The
spelling of the name grants nothing: an unregistered name, another
plugin's handler and the server's own `omni.*` handlers are refused with
the same 403. Any other action (such as `read` on a table) is refused too.

## The answer

| Field | Meaning |
|---|---|
| `verdict` | `yes`, `no`, or `depends` |
| `reason` | `allowed`, `deny_rule`, `no_rule`, `rows_out_of_reach`, `account_disabled`, or `depends_on_row` |
| `anchored_at` | The target path the request is authorized at: empty for `read`, `subscribe` and `invoke`, and for a write to a table that is not anchored; the group's path, or the root group's path, for the tables and pseudo-resources `TargetPaths` and the schema and shared-filter gates anchor. |
| `roles` | Every membership the user holds: `role_id`, `role_name`, `group_id`, `group_path`, `origin`, and `reaches` — true when that membership contributes rules to this question (every membership when `anchored_at` is empty; otherwise the ones the resolver's target-path filter admits). |
| `rules` | Every rule matching the resource and the action among the roles that reach: `role_id`, `role_name`, `group_path`, `effect`, `conditional`. |
| `rows` | `scoped` (the resource is an `@scoped` table), `visible` (the group is in the user's Visible set), and `through_role` / `through_group_path` naming one membership that makes it visible. For a resource that is not scoped, `visible` is true and the two names are empty. |

For the plugin exception above, the answer carries only `verdict`, `reason`
and `anchored_at`. `roles` and `rules` are empty arrays and `rows` is the
zero value (`scoped` and `visible` false, both `through_*` names empty),
because the plugin may not read the explained user's memberships. The
verdict itself is computed in the same order as for any other caller.

## How the verdict follows

In this order:

1. A disabled account is `no`, `account_disabled`.
2. An unconditional deny among `rules` is `no`, `deny_rule`.
3. No allow at all is `no`, `no_rule`.
4. A scoped resource whose rows are not visible is `no`,
   `rows_out_of_reach`.
5. A conditional deny, or allows that are all conditional, is
   `depends`, `depends_on_row`.
6. Otherwise `yes`, `allowed`.

The rules come from the engine's rule query extended with the role and
group columns, shared with the resolver so the two cannot drift. The
Visible set comes from the same code `groupResolver` uses, asked for
the user in the body instead of the caller.

## What is not modelled

The call explains the user's standing grants. It does not model:

- a token bound to a group;
- a workflow edge's own roles;
- comment audiences;
- the row rules of identity tables.

## See also

- [Permissions & scoping](permissions-and-scoping.md)
- [Auth & identity](auth-and-identity.md)
