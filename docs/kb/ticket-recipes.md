# Ticket recipes

Tickets are rows you file, comment on, and move through a workflow. A ticket
is always in exactly one workflow state; moving it is an ordinary update
mutation that sets `stateId`. This page is the copy-ready GraphQL for the
things models do with tickets. For one kind's fields, required columns
and examples, call `schema_guide` with page `table:<Kind>` (for example
`table:Designs` or `table:Tickets`).

Tickets are group-scoped. The server fills `groupId` when you belong to
exactly one group, so send `groupId` only when you belong to several. The
owner is always you: do not send `ownerUserId`. The server stamps the
kind's default state when you send no `stateId` on create; on later moves
only an edge the caller may cross is accepted (see
[Mutations](mutations.md#moving-a-ticket) for the five move rules).

Every ticket kind shares the anchor fields — `title`, `description` (the
long-form body), `stateId`, `ownerUserId`, `assigneeId`, and the rest.
`description` is an anchor field every kind has.

## Kinds and templates

Two families. **Typed kinds** are schema tables with real columns — every
typed kind has its own `create<Kind>` (for example `createDesigns`); the
`schema_guide` page `table:<Kind>` lists its fields and gives a ready
example. **Templated tickets** (`TemplateTickets`) are runtime types:
an admin defines a **template** with its own workflow and custom fields, and
each ticket carries them in its `data`. List a group's templates first:

```graphql
query {
  ticketTemplates(filter: { groupId: { _eq: "1f3e…" } }) {
    id
    name
    description
    initialState { id name }
  }
}
```

## File a typed ticket

Send only the fields the caller must supply. Select the name or title in
the result so you can say what was created.

```graphql
mutation {
  createDesigns(input: {
    title: "Login fails on retry"
    name: "login-retry"
    designKind: widget
  }) {
    id
    title
    name
  }
}
```

## File a plain ticket

Omit `stateId`: the server stamps the workflow's entry state. `groupId`
is accepted always but may be left out when you belong to exactly one
group; never send `ownerUserId`.

```graphql
mutation {
  createTickets(input: {
    groupId: "1f3e…"
    title: "Login fails on retry"
  }) {
    id
    title
    stateId
  }
}
```

## File a templated ticket

Name the template; `priority` is one of `trivial`, `low`, `medium`, `high`,
`urgent`. Custom fields ride in `data` as JSON. `groupId` may be left out
when you belong to exactly one group.

```graphql
mutation {
  createTemplateTickets(input: {
    groupId: "1f3e…"
    title: "Add dark mode"
    templateId: "9a1e…"
    priority: high
    data: { severity: "high" }
  }) {
    id
    title
    stateId
  }
}
```

## Comment on a ticket

A comment is a `TicketComments` row. `parentId` names the comment this one
replies to (omit it for a top-level note). The default audience is a staff
note; an `external` comment is visible to anyone who can read the ticket and
can never be edited afterwards.

```graphql
mutation {
  createTicketComments(input: {
    groupId: "1f3e…"
    ticketId: "5f0c…"
    body: "Reproduced on staging; the retry sends no token."
  }) {
    id
    body
  }
}
```

## Move a ticket

Read the ticket's current `stateId`, list the edges that leave it, then set
`stateId` to the target of an edge you may cross:

```graphql
query {
  ticketsByID(id: "5f0c…") {
    id
    title
    stateId
  }
}
```

```graphql
query {
  workflowTransitions(filter: { fromStateId: { _eq: "a90c…" } }) {
    name
    toStateId
    toState { id name }
  }
}
```

```graphql
mutation {
  updateTickets(id: "5f0c…", input: { stateId: "9a1e…" }) {
    id
    stateId
  }
}
```

The caller needs the `transition` permission on the kind; then the server
applies the five move rules (same workflow, an edge exists, the caller is
admitted, the guard passes, no trap). Sending the state the ticket is
already in is not a move and passes untouched. A typed kind moves through
its own mutation instead (`updateDesigns`, …) with the same `stateId` input.

## See also

- `table:<Kind>` via `schema_guide` — one kind's fields and examples.
- [Mutations](mutations.md#moving-a-ticket) — the move rules and refusals.
- [Tickets](tickets.md) — templates, workflows, guards, links and comments.
